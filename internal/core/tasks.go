// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/contract"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/scheduler/queue"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// TaskStore manages the tasks and task_events tables. It enforces the state
// machine, attempt lifecycle, idempotency, and cascade cancellation.
//
// All mutating methods take an owner: the node that currently holds (or is
// claiming) the task lease. Transitions are rejected if owner does not match
// the stored owner_node, except for the terminal cancel that the parent may
// force downward.
type TaskStore struct {
	db     *sql.DB
	logger *slog.Logger
	now    func() int64
	// preTxHook, when set, fires inside withTx before BeginTx — the test seam
	// for "a concurrent commit lands between the caller's last unlocked read
	// and the guarded write". Under storage.Open's _txlock=immediate that is
	// the only window such a commit can still hit: once BEGIN IMMEDIATE runs
	// the txn holds the write lock, so a hook staged mid-transaction (like
	// the now-hook used to do) would deadlock against the lock it races.
	preTxHook func()
	// onReview, when set, is called whenever a task enters review (needs human
	// analysis). It must not block: the daemon wires it to a fire-and-forget
	// notification path.
	onReview   func(Task)
	onReviewMu sync.RWMutex
	// onEvent, when set, is called after every task event is appended, with the
	// task id and event type. It is a display-only progress feed (the ask engine
	// bridges it to the CLI status line during a synchronous Submit). The callback
	// MUST NOT touch the store and MUST NOT block: it runs on the goroutine that
	// recorded the event, inside its transaction.
	onEvent   func(taskID, typ string, data any)
	hub       *eventHub
	onEventMu sync.RWMutex
	// eventKey/eventPub sign each recorded event's chain hash with the node's
	// Ed25519 identity (P2-9). Nil on stores opened without a key (read-only
	// tools, tests that never wired one) — unsigned events stay legal; they
	// just carry no attestation.
	eventKey  ed25519.PrivateKey
	eventPub  ed25519.PublicKey
	eventKeyM sync.RWMutex
	// skippedRows counts rows a list read had to drop because the driver
	// could not convert them (a NULL in a column the schema calls text, a
	// type that drifted under an older daemon). Without it the only trace is
	// a log line, and "the board shows fewer tasks than the table holds"
	// reads as a UI bug rather than a data one.
	skippedRows atomic.Int64
}

// eventHubs routes task-event notifications to every TaskStore sharing one
// *sql.DB. Two store objects in the same process can wrap the same database
// handle — the scheduler's and a fixture's, an ask engine's and the store a
// driver hands back — and a write through one must still wake listeners
// registered on the other, or the shared-file notification path silently
// degrades to polling. Entries live for the process: stores are long-lived
// per daemon run, and the map is bounded by the number of distinct *sql.DB
// handles a process opens (one in practice).
var eventHubs = struct {
	sync.Mutex
	m map[*sql.DB]*eventHub
}{m: make(map[*sql.DB]*eventHub)}

// eventHub fans one database's events out to every registered listener.
// Callbacks fire synchronously inside the writer's transaction — they must
// not touch the store or block, same contract as SetOnEvent.
type eventHub struct {
	mu        sync.Mutex
	listeners map[uint64]func(taskID, typ string, data any)
	next      uint64
}

func hubFor(db *sql.DB) *eventHub {
	eventHubs.Lock()
	defer eventHubs.Unlock()
	h := eventHubs.m[db]
	if h == nil {
		h = &eventHub{listeners: make(map[uint64]func(taskID, typ string, data any))}
		eventHubs.m[db] = h
	}
	return h
}

// NewTaskStore wraps a DB. now may be nil (defaults to Unix time).
func NewTaskStore(db *sql.DB, logger *slog.Logger) *TaskStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &TaskStore{
		db:     db,
		logger: logger,
		now:    storage.Now,
		hub:    hubFor(db),
	}
}

// NewSigningTaskStore wraps NewTaskStore and, when a node identity is
// persisted in settings, wires the event signer (P2-9). Every caller that
// writes events — daemon, ask-engine helpers, CLI verbs — gets the same
// attestation without re-plumbing the key through each constructor. The
// key lookup runs here, before any of the store's transactions, so the
// single-connection pool never sees a nested read.
func NewSigningTaskStore(db *sql.DB, logger *slog.Logger) *TaskStore {
	s := NewTaskStore(db, logger)
	if pub, priv, ok := LoadNodeKey(db); ok {
		s.SetEventSigner(pub, priv)
	}
	return s
}

// SetEventSigner installs the node identity used to sign recorded events
// (P2-9). The key must be resolved BEFORE any transaction opens — a lazy
// settings read from inside recordEventTx would run on a different pooled
// connection (or deadlock outright on a single-conn :memory: store), seeing
// committed state rather than the tx's own view. Signing is pure-CPU once
// the key is in memory.
func (s *TaskStore) SetEventSigner(pub ed25519.PublicKey, priv ed25519.PrivateKey) {
	s.eventKeyM.Lock()
	defer s.eventKeyM.Unlock()
	s.eventPub, s.eventKey = pub, priv
}

// SetOnReview installs the callback fired when a task transitions into review.
// The callback is invoked on its own goroutine so a slow consumer (e.g. a push
// send) never stalls the state machine.
func (s *TaskStore) SetOnReview(fn func(Task)) {
	s.onReviewMu.Lock()
	s.onReview = fn
	s.onReviewMu.Unlock()
}

// SetOnEvent installs (or clears, with nil) the per-event observer fired after
// every task event is appended. It is a best-effort, display-only feed: the
// callback must not touch the store or block, since it runs synchronously on
// the recording goroutine. The ask engine uses it to surface live route/exec/
// judge progress while a synchronous Submit blocks.
func (s *TaskStore) SetOnEvent(fn func(taskID, typ string, data any)) {
	s.onEventMu.Lock()
	s.onEvent = fn
	s.onEventMu.Unlock()
}

// AddOnEvent registers a concurrent-safe per-event observer fired after every task
// event is appended by ANY TaskStore sharing this database handle — see eventHub.
// Returns an unsubscribe function that removes the listener.
func (s *TaskStore) AddOnEvent(fn func(taskID, typ string, data any)) func() {
	if fn == nil {
		return func() {}
	}
	s.hub.mu.Lock()
	s.hub.next++
	id := s.hub.next
	s.hub.listeners[id] = fn
	s.hub.mu.Unlock()

	return func() {
		s.hub.mu.Lock()
		delete(s.hub.listeners, id)
		s.hub.mu.Unlock()
	}
}

// Create inserts a new task in submitted state with a fresh UUIDv7 id.
func (s *TaskStore) Create(ctx context.Context, parentID, project, title, owner string, chain []string) (Task, error) {
	taskID, err := util.UUIDv7()
	if err != nil {
		return Task{}, fmt.Errorf("uuid: %w", err)
	}
	return s.CreateWithID(ctx, taskID, parentID, project, title, owner, chain, false)
}

// CreateWithID inserts a task with an explicit id. The id is the cross-node
// idempotency key, so delegated tasks keep the delegator's id. remote is
// stamped into the row so executor-side policy can tell wire-authored intent
// apart from a local submit regardless of what the chain claims. Returns
// ErrConflict if the id already exists.
func (s *TaskStore) CreateWithID(ctx context.Context, taskID, parentID, project, title, owner string, chain []string, remote bool) (Task, error) {
	if taskID == "" {
		var err error
		taskID, err = util.UUIDv7()
		if err != nil {
			return Task{}, fmt.Errorf("uuid: %w", err)
		}
	}
	attemptID, err := util.UUIDv7()
	if err != nil {
		return Task{}, fmt.Errorf("uuid: %w", err)
	}
	now := s.now()
	chainJSON, _ := json.Marshal(chain)

	t := Task{
		TaskID: taskID, ParentID: parentID, Project: project, Title: title,
		State: StateSubmitted, OwnerNode: owner, AttemptID: attemptID,
		StateVersion: 0, Chain: chain, Remote: remote, CreatedAt: now, UpdatedAt: now,
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks (task_id, parent_id, project, title, state, owner_node,
				attempt_id, state_version, chain_json, remote, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.TaskID, t.ParentID, t.Project, t.Title, t.State, t.OwnerNode,
			t.AttemptID, t.StateVersion, string(chainJSON), remote, now, now); err != nil {
			return fmt.Errorf("insert task: %w", err)
		}
		sessionID, err := s.attachAskRoundTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		t.SessionID = sessionID
		if parentID != "" {
			if err := checkConversationTaskTx(ctx, tx, taskID); err != nil {
				return err
			}
		}
		return s.recordEventTx(ctx, tx, taskID, EvSubmit, map[string]any{
			"parent": parentID, "owner": owner,
		})
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// Get loads one task.
func (s *TaskStore) Get(ctx context.Context, taskID string) (Task, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	return s.scanTask(row)
}

// rowScanner is satisfied by both *sql.Row and *sql.Rows, so Get's single-row
// read and every list query share one hydration path.
type rowScanner interface {
	Scan(...any) error
}

// scanTask reads one taskColumns row into a Task. JSON columns that fail to
// decode leave their fields zeroed — the row itself is still usable (a
// damaged requires_json must not strand the task's state machine) — and are
// logged so a corrupt column is visible instead of silently reading as empty.
//
// Columns the base schema declares without NOT NULL (parent_id, project,
// title, chain_json, created_at, updated_at) come in through Null* first.
// Scanning one of them into a plain string aborts on the first NULL row, and
// scanTasks aborts the whole list with it: a single row written before a
// column existed took down /api/tasks for every task. A NULL here means "not
// recorded", which is the same thing the zero value says.
func (s *TaskStore) scanTask(row rowScanner) (Task, error) {
	var t Task
	var parentID, project, title sql.NullString
	var chainJSON sql.NullString
	var createdAt, updatedAt sql.NullInt64
	var intent, spec, result sql.NullString
	var lease sql.NullInt64
	var contextType, contextHash, risk, resource, requiresJSON sql.NullString
	var approvalDisposition, operationDecision sql.NullString
	var complexity sql.NullFloat64
	var sessionID, resourceKeysJSON, workDir, execWorkDir sql.NullString
	var agentSession, agentSessionNode, agentSessionAdapter sql.NullString
	var scheduled int
	var remote int
	var screenOut int
	var isolated int
	var planID, stageID, needsJSON, inputsJSON, outputArt, scopePathsJSON sql.NullString
	var verification sql.NullString
	if err := row.Scan(&t.TaskID, &parentID, &project, &title, &t.State, &t.OwnerNode,
		&t.AttemptID, &t.StateVersion, &chainJSON, &intent, &spec,
		&result, &contextType, &contextHash, &complexity, &risk, &resource,
		&requiresJSON, &approvalDisposition, &operationDecision, &lease,
		&createdAt, &updatedAt, &t.Authorized,
		&t.Priority, &t.Seq, &sessionID, &resourceKeysJSON, &workDir, &execWorkDir, &scheduled,
		&planID, &stageID, &needsJSON, &inputsJSON, &outputArt,
		&t.Transport, &t.DeadlineUnix, &t.DelegationBudget, &t.TokenBudget,
		&agentSession, &agentSessionNode, &agentSessionAdapter, &t.AuthSig, &t.AuthPub, &t.AuthTs,
		&remote, &screenOut, &t.SpawnDepth, &t.SpawnCap, &scopePathsJSON, &isolated, &verification, &t.DeliveryAcceptAttempt); err != nil {
		return Task{}, err
	}
	t.ParentID = parentID.String
	t.Project = project.String
	t.Title = title.String
	t.CreatedAt = createdAt.Int64
	t.UpdatedAt = updatedAt.Int64
	t.Verification = verification.String
	t.Isolate = isolated != 0
	decode := func(col, raw string, v any) {
		if raw == "" {
			return
		}
		if err := json.Unmarshal([]byte(raw), v); err != nil {
			s.logger.Warn("decode task json column", "task", t.TaskID, "col", col, "err", err)
		}
	}
	decode("chain_json", chainJSON.String, &t.Chain)
	decode("requires_json", requiresJSON.String, &t.Requires)
	decode("resource_keys_json", resourceKeysJSON.String, &t.ResourceKeys)
	decode("scope_paths_json", scopePathsJSON.String, &t.ScopePaths)
	decode("needs_json", needsJSON.String, &t.Needs)
	decode("input_artifacts_json", inputsJSON.String, &t.Inputs)
	t.Intent = intent.String
	t.SpecJSON = spec.String
	t.ResultJSON = result.String
	t.ContextType = contextType.String
	t.ContextHash = contextHash.String
	t.Complexity = complexity.Float64
	t.Risk = risk.String
	t.ResourceJSON = resource.String
	t.ApprovalDisposition = parseApprovalDisposition(approvalDisposition.String)
	t.OperationDecisionJSON = operationDecision.String
	t.LeaseExpires = lease.Int64
	t.SessionID = sessionID.String
	t.WorkDir = workDir.String
	t.ExecWorkDir = execWorkDir.String
	t.Scheduled = scheduled != 0
	t.PlanID = planID.String
	t.StageID = stageID.String
	t.OutputArtifact = outputArt.String
	t.AgentSessionID = agentSession.String
	t.AgentSessionNode = agentSessionNode.String
	t.AgentSessionAdapter = agentSessionAdapter.String
	t.Remote = remote != 0
	t.ScreenOutput = screenOut != 0
	return t, nil
}

// SetScreenOutput marks the task as having produced display content: its
// output artifact rides the mesh-only rule on every node that holds this
// row. Stamped by the executor when its run resolves a screen_sensing
// actuator, and by each delegator hop adopting a flagged task_result.
func (s *TaskStore) SetScreenOutput(ctx context.Context, taskID string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET screen_output=1 WHERE task_id=?`, taskID); err != nil {
		return fmt.Errorf("set screen_output: %w", err)
	}
	return nil
}

// CheckRow is one persisted acceptance check result: the evidence behind a
// verification verdict, readable by `panda task verdict` and the panel long
// after the run.
type CheckRow struct {
	Phase      string `json:"phase"`
	CheckID    string `json:"check_id"`
	Kind       string `json:"kind"`
	Command    string `json:"command,omitempty"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	OutputHead string `json:"output_head,omitempty"`
	OutputTail string `json:"output_tail,omitempty"`
	Reason     string `json:"reason,omitempty"`
	CreatedAt  int64  `json:"created_at"`
}

// RecordCheck persists one acceptance check outcome. Recording is best-effort
// relative to the verdict: a failed insert must not hide the verdict itself,
// so callers log the error and continue.
func (s *TaskStore) RecordCheck(ctx context.Context, taskID string, r contract.Result) error {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO task_checks (task_id, phase, check_id, kind, command, status,
			exit_code, duration_ms, output_head, output_tail, reason, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		taskID, r.Phase, r.CheckID, r.Kind, r.Command, string(r.Status),
		r.ExitCode, r.DurationMS, r.OutputHead, r.OutputTail, r.Reason, s.now()); err != nil {
		return fmt.Errorf("record check: %w", err)
	}
	return nil
}

// Checks returns a task's check rows in execution order.
func (s *TaskStore) Checks(ctx context.Context, taskID string) ([]CheckRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT phase, check_id, kind, command, status, exit_code, duration_ms,
			output_head, output_tail, reason, created_at
		FROM task_checks WHERE task_id=? ORDER BY id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("load checks: %w", err)
	}
	defer rows.Close()
	var out []CheckRow
	for rows.Next() {
		var r CheckRow
		if err := rows.Scan(&r.Phase, &r.CheckID, &r.Kind, &r.Command, &r.Status,
			&r.ExitCode, &r.DurationMS, &r.OutputHead, &r.OutputTail, &r.Reason, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetVerification stamps the contract verdict on the task row. Empty clears
// it (a retried task starts without a verdict).
func (s *TaskStore) SetVerification(ctx context.Context, taskID, status string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET verification=? WHERE task_id=?`, status, taskID); err != nil {
		return fmt.Errorf("set verification: %w", err)
	}
	return nil
}

// transition moves taskID from -> to if the move is legal and owner holds
// the lease. If stateVersion is >= 0 it must match the stored version.
// Returns ErrConflict on state/version/owner mismatch, ErrInvalid on an
// illegal transition.
func (s *TaskStore) transition(ctx context.Context, taskID, from, to, owner, event string, data any) error {
	return s.transitionToReview(ctx, taskID, from, to, owner, event, data, "")
}

// transitionToReview is transition with an explicit review disposition. Every
// new transition into review must provide one; an empty value remains reserved
// for legacy rows that predate the typed review protocol.
func (s *TaskStore) transitionToReview(ctx context.Context, taskID, from, to, owner, event string, data any, disposition ApprovalDisposition, expectAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != from {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, from)
	}
	if cur.OwnerNode != owner {
		return fmt.Errorf("%w: task %s owner=%s, caller %s", ErrConflict, taskID, cur.OwnerNode, owner)
	}
	if !CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegal, from, to)
	}
	attemptID := cur.AttemptID
	if len(expectAttempt) > 0 && expectAttempt[0] != "" {
		if cur.AttemptID != expectAttempt[0] {
			return fmt.Errorf("%w: task %s attempt superseded (%s -> %s)", ErrConflict, taskID, expectAttempt[0], cur.AttemptID)
		}
		attemptID = expectAttempt[0]
	}
	if to == StateReview {
		if !validApprovalDisposition(disposition) {
			return fmt.Errorf("invalid approval disposition %q", disposition)
		}
		if err := s.applyReviewCAS(ctx, taskID, from, owner, attemptID, event, data, nil, disposition); err != nil {
			return err
		}
	} else if err := s.applyCAS(ctx, taskID, from, to, owner, attemptID, event, data, nil); err != nil {
		return err
	}
	s.logger.Debug("task transition", "task", taskID, "from", from, "to", to, "owner", owner)
	if to == StateReview {
		updated, err := s.Get(ctx, taskID)
		if err != nil {
			return err
		}
		s.notifyReview(updated)
	}
	return nil
}

// notifyReview fires the review hook without blocking the transition. A task
// snapshot (not a pointer) is passed so the callback owns its copy and the
// goroutine is free to outlive the transition. The hook is registered code,
// so it runs under panic recovery: a panicking callback logs and dies with
// the goroutine instead of taking the daemon down with it.
func (s *TaskStore) notifyReview(t Task) {
	s.onReviewMu.RLock()
	fn := s.onReview
	s.onReviewMu.RUnlock()
	if fn == nil {
		return
	}
	guard.Go(s.logger, "store: review hook "+t.TaskID, nil, func() { fn(t) })
}

// withTx runs fn inside a single SQLite transaction, committing on success and
// rolling back on any error (P2-1). State UPDATEs and their audit-event INSERTs
// must commit or fail together: a crash between them would silently drop the
// event and break the audit trail (and DispatchTarget/DeclinedBy, which read
// authorization facts from task_events).
func (s *TaskStore) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.preTxHook != nil {
		s.preTxHook()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	// Rollback on panic too: the event listeners run inside the callback, and
	// one panicking listener would otherwise leave a BEGIN IMMEDIATE holding
	// the write lock until the process dies. Commit makes the deferred
	// Rollback a no-op.
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// recordEventTx is recordEvent inside an existing transaction. It links the
// new row into the per-task audit chain by computing the previous event's hash
// and storing it as prev_hash (A3).
func (s *TaskStore) recordEventTx(ctx context.Context, tx *sql.Tx, taskID, typ string, data any) error {
	var raw []byte
	switch v := data.(type) {
	case []byte:
		raw = v
	default:
		raw, _ = json.Marshal(v)
	}
	raw = security.RedactJSON(raw)
	ts := s.now()

	var prevHash string
	var prev struct {
		PrevHash string
		TS       int64
		Type     string
		DataJSON string
	}
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(prev_hash, ''), ts, type, data_json FROM task_events
		 WHERE task_id=? ORDER BY id DESC LIMIT 1`, taskID).Scan(
		&prev.PrevHash, &prev.TS, &prev.Type, &prev.DataJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read prev event: %w", err)
	}
	if err == nil {
		prevHash = hashEvent(prev.PrevHash, taskID, prev.TS, prev.Type, prev.DataJSON)
	}

	// P2-9: sign the row's own chain hash — the 32-byte commitment to every
	// field plus its position — so the signature covers content AND place in
	// one primitive. Pure-CPU: the key materialized at store-open time, and
	// a missing key just leaves the columns empty (legacy shape).
	var sig, sigPub string
	s.eventKeyM.RLock()
	if s.eventKey != nil {
		sig = hex.EncodeToString(ed25519.Sign(s.eventKey, []byte(hashEvent(prevHash, taskID, ts, typ, string(raw)))))
		sigPub = hex.EncodeToString(s.eventPub)
	}
	s.eventKeyM.RUnlock()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO task_events (task_id, ts, type, data_json, prev_hash, sig, sig_pub) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		taskID, ts, typ, string(raw), prevHash, sig, sigPub)
	if err != nil {
		return fmt.Errorf("record event %s: %w", typ, err)
	}
	// Bump the task's updated_at so an appended event alone (progress, trace,
	// judge — events that do not change state) still moves the row's freshness
	// stamp. The web panel's change detector fingerprints (id, state, updated_at);
	// without this bump, tool/route/delegation events never flip the fingerprint
	// and the console silently misses them until the next state change.
	// A no-op when the caller (applyCAS/applyState) already set updated_at to the
	// same tick in this transaction.
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET updated_at=? WHERE task_id=? AND updated_at<?`,
		ts, taskID, ts); err != nil {
		return fmt.Errorf("bump updated_at for %s: %w", taskID, err)
	}
	// Notify the display-only observer (best-effort). Fired synchronously on this
	// goroutine, still inside the tx — the callback is contractually forbidden
	// from touching the store or blocking, so this cannot deadlock the connection.
	s.onEventMu.RLock()
	fn := s.onEvent
	s.onEventMu.RUnlock()
	var extraListeners []func(taskID, typ string, data any)
	if s.hub != nil {
		s.hub.mu.Lock()
		extraListeners = make([]func(taskID, typ string, data any), 0, len(s.hub.listeners))
		for _, l := range s.hub.listeners {
			extraListeners = append(extraListeners, l)
		}
		s.hub.mu.Unlock()
	}
	if fn != nil {
		fn(taskID, typ, data)
	}
	for _, l := range extraListeners {
		l(taskID, typ, data)
	}
	return nil
}

// applyCAS writes the new state + event atomically, succeeding only if the
// stored (state, owner_node) still match what the caller read. This closes the
// TOCTOU window between the Get-and-check and the UPDATE (P1-2): without the
// state/owner guard, two concurrent transitions can both pass their pre-checks
// and overwrite each other. Returns ErrConflict when the guard fails.
func (s *TaskStore) applyCAS(ctx context.Context, taskID, from, to, owner, attemptID, event string, data, result any) error {
	return s.applyTransition(ctx, taskID, from, to, owner, attemptID, event, data, result, true)
}

// applyState writes the new state + event atomically, succeeding only if the
// stored state still matches `from`. Unlike applyCAS it does not require the
// stored owner to match `owner` (which it also rewrites): remote result
// handlers legitimately move ownership from executor back to delegator. The
// state guard is what prevents a concurrent timeout/cancel from being
// overwritten by a result that read the pre-transition state.
func (s *TaskStore) applyState(ctx context.Context, taskID, from, to, owner, attemptID, event string, data, result any) error {
	return s.applyTransition(ctx, taskID, from, to, owner, attemptID, event, data, result, false)
}

func (s *TaskStore) applyTransition(ctx context.Context, taskID, from, to, owner, attemptID, event string, data, result any, checkOwner bool, expectVersion ...int) error {
	now := s.now()
	dataJSON, _ := json.Marshal(data)
	var resultJSON any
	if result != nil {
		b, _ := json.Marshal(result)
		resultJSON = string(b)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		query := `UPDATE tasks SET state=?, owner_node=?, attempt_id=?, state_version=state_version+1,
			result_json=COALESCE(?, result_json), updated_at=?
			WHERE task_id=? AND state=?`
		args := []any{to, owner, attemptID, resultJSON, now, taskID, from}
		if checkOwner {
			query += " AND owner_node=?"
			args = append(args, owner)
		}
		// Attempt fencing (lease-reroute split-brain): every caller passes the
		// CURRENT attempt, so requiring it here closes the Get→UPDATE gap —
		// without it, a lease-expired task's killed runner could defer-fail
		// the row after a requeue already rotated attempt_id and a fresh run
		// re-entered the same state under the new attempt.
		if attemptID != "" {
			query += " AND attempt_id=?"
			args = append(args, attemptID)
		}
		if len(expectVersion) > 0 {
			query += " AND state_version=?"
			args = append(args, expectVersion[0])
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("update task state: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// owner in the message is the claimant, which is only meaningful
			// when the guard actually checked it — on the unchecked path it
			// is just who wanted to write, not who holds the row.
			if checkOwner {
				return fmt.Errorf("%w: task %s state=%s owner=%s", ErrConflict, taskID, from, owner)
			}
			return fmt.Errorf("%w: task %s state=%s", ErrConflict, taskID, from)
		}
		return s.recordEventTx(ctx, tx, taskID, event, dataJSON)
	})
}

func validApprovalDisposition(disposition ApprovalDisposition) bool {
	switch disposition {
	case ApprovalAcceptWork, ApprovalResumeExecution, ApprovalNeedsChangedInput, ApprovalAdmissionReview, ApprovalSelfMerge:
		return true
	default:
		return false
	}
}

// applyReviewCAS atomically parks locally-owned work in review, persists how a
// later approval must behave, clears lease pressure, stores any produced result,
// and appends the review event.
func (s *TaskStore) applyReviewCAS(ctx context.Context, taskID, from, owner, attemptID, event string, data, result any, disposition ApprovalDisposition) error {
	return s.applyReview(ctx, taskID, from, owner, attemptID, event, data, result, disposition, true)
}

// applyReviewState is the remote-result counterpart: ownership may move back to
// the delegator, but the source state is still guarded against terminal races.
func (s *TaskStore) applyReviewState(ctx context.Context, taskID, from, owner, attemptID, event string, data, result any, disposition ApprovalDisposition) error {
	return s.applyReview(ctx, taskID, from, owner, attemptID, event, data, result, disposition, false)
}

func (s *TaskStore) applyReview(ctx context.Context, taskID, from, owner, attemptID, event string, data, result any, disposition ApprovalDisposition, checkOwner bool) error {
	if !validApprovalDisposition(disposition) {
		return fmt.Errorf("invalid approval disposition %q", disposition)
	}
	now := s.now()
	dataJSON, _ := json.Marshal(data)
	var resultJSON any
	if result != nil {
		b, _ := json.Marshal(result)
		resultJSON = string(b)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		query := `UPDATE tasks SET state=?, owner_node=?, attempt_id=?, state_version=state_version+1,
			result_json=COALESCE(?, result_json), approval_disposition=?, lease_expires_at=NULL, updated_at=?
			WHERE task_id=? AND state=?`
		args := []any{StateReview, owner, attemptID, resultJSON, string(disposition), now, taskID, from}
		if checkOwner {
			query += " AND owner_node=?"
			args = append(args, owner)
		}
		if attemptID != "" {
			query += " AND attempt_id=?"
			args = append(args, attemptID)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("park task for review: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s state=%s owner=%s", ErrConflict, taskID, from, owner)
		}
		return s.recordEventTx(ctx, tx, taskID, event, dataJSON)
	})
}

// recordEvent appends to task_events. The data parameter is either a map or
// already-marshaled JSON bytes.
func (s *TaskStore) recordEvent(ctx context.Context, taskID, typ string, data any) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return s.recordEventTx(ctx, tx, taskID, typ, data)
	})
}

// RecordEvent is the exported recordEvent for collaborators outside core
// (the panel's session finalizer marks summary turns this way).
func (s *TaskStore) RecordEvent(ctx context.Context, taskID, typ string, data any) error {
	return s.recordEvent(ctx, taskID, typ, data)
}

// Queue transitions submitted -> queued.
func (s *TaskStore) Queue(ctx context.Context, taskID, owner string) error {
	return s.transition(ctx, taskID, StateSubmitted, StateQueued, owner, EvQueue, nil)
}

// Dispatch transitions queued -> dispatched and records the target node.
func (s *TaskStore) Dispatch(ctx context.Context, taskID, owner, target string) error {
	return s.transition(ctx, taskID, StateQueued, StateDispatched, owner, EvDelegate,
		map[string]any{"target": target})
}

// RetargetDelegation records a new delegation target for a task that is
// already dispatched — e.g. the local queue scheduler forwarding its claim to
// a capable peer. State and owner stay unchanged; only the EvDelegate audit
// event is appended, which is what DispatchTarget and isCurrentExecutor
// authenticate the peer's result/decline against.
func (s *TaskStore) RetargetDelegation(ctx context.Context, taskID, target string) error {
	// A park→redeliver round (task_outbox offline custody) re-runs the whole
	// send path, which would otherwise stamp an identical delegate row per
	// flush. The audit only needs the retarget when the aim actually moved —
	// DispatchTarget reads the newest row either way.
	if prev, err := s.DispatchTarget(ctx, taskID); err == nil && prev == target {
		return nil
	}
	return s.recordEvent(ctx, taskID, EvDelegate, map[string]any{"target": target, "by": "queue-forward"})
}

// RouteFallbackPeer returns the peer named by the newest route_fallback
// event — the node routing intended before the link failed and the task ran
// locally. "" means the task went exactly where routing decided.
func (s *TaskStore) RouteFallbackPeer(ctx context.Context, taskID string) string {
	var data string
	err := s.db.QueryRowContext(ctx,
		`SELECT data_json FROM task_events WHERE task_id=? AND type=? ORDER BY id DESC LIMIT 1`,
		taskID, EvRouteFallback).Scan(&data)
	if err != nil {
		return ""
	}
	var d struct {
		Intended string `json:"intended"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return ""
	}
	return d.Intended
}

// DispatchTarget returns the node this task was most recently dispatched to,
// read from the task_events audit trail (Dispatch records the target on its
// EvDelegate event). "" means the task was never dispatched. Wire handlers use
// it to authenticate result/decline/accept senders before acceptance moves
// the lease (P1-1/2/3).
func (s *TaskStore) DispatchTarget(ctx context.Context, taskID string) (string, error) {
	var data string
	err := s.db.QueryRowContext(ctx,
		`SELECT data_json FROM task_events WHERE task_id=? AND type=? ORDER BY id DESC LIMIT 1`,
		taskID, EvDelegate).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("dispatch target: %w", err)
	}
	var d struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return "", fmt.Errorf("parse delegate event: %w", err)
	}
	return d.Target, nil
}

// DeclineRecord is one refusal on a task's audit trail: the declining
// executor and the reason it stated ("capacity full", "node draining").
// Code is the machine-readable refusal class (DeclineCodeTrust* and
// friends) when the wire payload carried one — empty for legacy peers.
type DeclineRecord struct {
	By     string
	Reason string
	Code   string
}

// DeclineTrail returns every refusal this task collected, oldest first.
func (s *TaskStore) DeclineTrail(ctx context.Context, taskID string) ([]DeclineRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT data_json FROM task_events WHERE task_id=? AND type=? ORDER BY id`,
		taskID, EvDecline)
	if err != nil {
		return nil, fmt.Errorf("decline trail: %w", err)
	}
	defer rows.Close()
	var out []DeclineRecord
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var d struct {
			By     string `json:"by"`
			Reason string `json:"reason"`
			Code   string `json:"code"`
		}
		if err := json.Unmarshal([]byte(data), &d); err == nil && d.By != "" {
			out = append(out, DeclineRecord{By: d.By, Reason: d.Reason, Code: d.Code})
		}
	}
	return out, rows.Err()
}

// DeclinedBy returns every node that has declined this task, read from the
// task_events audit trail (Decline records the declining executor as "by").
// The re-router (P1-5) excludes them so a task cannot bounce back to a node
// that already refused it — that is what bounds the decline/re-route loop.
func (s *TaskStore) DeclinedBy(ctx context.Context, taskID string) ([]string, error) {
	trail, err := s.DeclineTrail(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(trail))
	for _, d := range trail {
		out = append(out, d.By)
	}
	return out, nil
}

// RetryCount returns the number of retries recorded on a task's audit trail
// (one EvRetry event per RequeueForRetry). Unlike the in-memory loop detector — whose
// counters reset with the process — this count survives daemon restarts, so a
// deterministically failing task cannot earn an unbounded number of attempts
// by crashing and restarting its node between retries (S2-6).
func (s *TaskStore) RetryCount(ctx context.Context, taskID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_events WHERE task_id=? AND type=?`,
		taskID, EvRetry).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("retry count: %w", err)
	}
	return n, nil
}

// HardRetries counts automatic failure retries since the latest explicit
// operator retry. The persisted failure budget (S2-6) still survives process
// restarts; only a deliberate retry grants a fresh allowance. A
// checkpoint retry resumes a timed-out session rather than re-attempting a
// failure, so it must not draw down the allowance meant for "this keeps
// failing": counting it here would let five checkpoint slices exhaust a
// budget the hard failures beneath them never used.
func (s *TaskStore) HardRetries(ctx context.Context, taskID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_events
		 WHERE task_id=? AND type=?
		   AND COALESCE(json_extract(data_json, '$.checkpoint'), 0)=0
		   AND id > COALESCE((SELECT MAX(id) FROM task_events WHERE task_id=? AND type=?
		     AND json_extract(data_json, '$.manual')=1), 0)`,
		taskID, EvRetry, taskID, EvRetry).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("hard retry count: %w", err)
	}
	return n, nil
}

// CheckpointRetries counts resumable-checkpoint retries — EvRetry events
// flagged checkpoint — recorded since the task's most recent review park.
// A checkpoint is a run that hit its wall-clock bound with a live session:
// interrupted progress, not a failure, so it draws a budget separate from
// RetryCount's hard-failure one. Counting only post-review events is the
// semantics a human re-queue implies: "keep going" grants a fresh set of
// resumed rounds, while S2-6's all-time hard-failure count stays untouched.
func (s *TaskStore) CheckpointRetries(ctx context.Context, taskID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM task_events
		 WHERE task_id=? AND type=?
		   AND COALESCE(json_extract(data_json, '$.checkpoint'), 0)=1
		   AND id > COALESCE((
		     SELECT MAX(id) FROM task_events WHERE task_id=? AND type=?), 0)`,
		taskID, EvRetry, taskID, EvReview).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("checkpoint retry count: %w", err)
	}
	return n, nil
}

// QueuedDelegatedRemotely lists this node's queued tasks whose most recent
// dispatch targeted a DIFFERENT node: delegations handed to a peer that came
// back to queued (a restart's Recover, a decline) with nobody left to drive
// them. Left alone they are orphans — no local scheduler adopts a row whose
// work belongs on another device, and the upstream nodes only notice when
// their own leases expire. The orphan sweep (rescueOrphanedForwards)
// re-routes or fails them; see it for the full lifecycle.
func (s *TaskStore) QueuedDelegatedRemotely(ctx context.Context, self string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks t
		 WHERE t.state=? AND t.owner_node=?
		   AND EXISTS (SELECT 1 FROM task_events e WHERE e.task_id=t.task_id AND e.type=?)`,
		StateQueued, self, EvDelegate)
	if err != nil {
		return nil, fmt.Errorf("queued delegated tasks: %w", err)
	}
	defer rows.Close()
	tasks, err := s.scanTasks(rows)
	if err != nil {
		return nil, err
	}
	// Keep only tasks whose latest dispatch went elsewhere; a locally
	// dispatched (or never dispatched) queued row is the queue scheduler's
	// business, not the delegation sweep's.
	out := make([]Task, 0, len(tasks))
	for _, t := range tasks {
		target, err := s.DispatchTarget(ctx, t.TaskID)
		if err != nil {
			s.logger.Warn("orphan sweep: dispatch target", "task", t.TaskID, "err", err)
			continue
		}
		if target != "" && target != self {
			out = append(out, t)
		}
	}
	return out, nil
}

// Accept transitions dispatched -> running and transfers the lease to the
// executor (owner). The UPDATE carries a state guard (P1-3): without it a
// concurrent cancel/timeout between the pre-check and the write could be
// overwritten, resurrecting a closed task. The wire handler additionally
// authenticates the sender against the recorded dispatch target.
func (s *TaskStore) Accept(ctx context.Context, taskID, owner string, expectAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateDispatched {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateDispatched)
	}
	// A wire accept pins the dispensation it claims: a stale accept for an
	// attempt the row already rotated past must not mark the fresh
	// dispensation running — the executor it names is running OLD work.
	exp := ""
	if len(expectAttempt) > 0 {
		exp = expectAttempt[0]
	}
	if exp != "" && cur.AttemptID != exp {
		return fmt.Errorf("%w: task %s attempt=%s, want %s", ErrConflict, taskID, cur.AttemptID, exp)
	}
	// Acceptance is the moment the lease transfers from the delegator to the
	// executor. The state guard ensures a concurrent cancel/expire wins; the
	// optional attempt predicate closes the read-then-write window for a
	// re-route that landed between the two.
	where := "task_id=? AND state=?"
	args := []any{taskID, StateDispatched}
	if exp != "" {
		where += " AND attempt_id=?"
		args = append(args, exp)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		execArgs := append([]any{StateRunning, owner, s.now()}, args...)
		res, err := tx.ExecContext(ctx,
			`UPDATE tasks SET state=?, owner_node=?, state_version=state_version+1, updated_at=? WHERE `+where,
			execArgs...)
		if err != nil {
			return fmt.Errorf("accept task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s accepted concurrently", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvAccept, map[string]any{"owner": owner})
	})
}

// Decline rejects a dispatched task, moving it back to queued and releasing
// the lease so the parent can route elsewhere. Only a dispatched task may be
// declined; this prevents overriding a task that already started running.
// by is the declining executor (the wire sender): while the task is
// dispatched the stored owner is still the delegator, so the decliner must be
// passed explicitly — the re-router (P1-5) excludes it from future candidacy.
func (s *TaskStore) Decline(ctx context.Context, taskID, parent, reason, code, by string, expectAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateDispatched {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateDispatched)
	}
	// A caller that pins the decline to a dispensation (the wire's attempt_id)
	// must see that attempt still standing — a row rotated between the fence
	// check and this write belongs to the newer dispensation.
	exp := ""
	if len(expectAttempt) > 0 {
		exp = expectAttempt[0]
	}
	if exp != "" && cur.AttemptID != exp {
		return fmt.Errorf("%w: task %s attempt=%s, want %s", ErrConflict, taskID, cur.AttemptID, exp)
	}
	// Guarded UPDATE because the lease changes hands (executor -> parent): the
	// state/owner guard ensures a concurrent accept/decline cannot both win,
	// and the optional attempt predicate closes the read-then-write window.
	dataJSON, _ := json.Marshal(map[string]any{"reason": reason, "by": by, "code": code})
	where := "task_id=? AND state=? AND owner_node=?"
	args := []any{taskID, StateDispatched, cur.OwnerNode}
	if exp != "" {
		where += " AND attempt_id=?"
		args = append(args, exp)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		execArgs := append([]any{StateQueued, parent, s.now()}, args...)
		res, err := tx.ExecContext(ctx,
			`UPDATE tasks SET state=?, owner_node=?, state_version=state_version+1, updated_at=? WHERE `+where,
			execArgs...)
		if err != nil {
			return fmt.Errorf("decline task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s declined concurrently", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvDecline, dataJSON)
	})
}

// SetWaitingContext moves dispatched -> waiting_context.
func (s *TaskStore) SetWaitingContext(ctx context.Context, taskID, owner string) error {
	return s.transition(ctx, taskID, StateDispatched, StateWaitingCtx, owner, EvProgress,
		map[string]any{"waiting": "context"})
}

// Resume moves waiting_context -> running once the context snapshot has been
// fetched and verified. Only the lease holder (executor) may resume.
func (s *TaskStore) Resume(ctx context.Context, taskID, owner string) error {
	return s.transition(ctx, taskID, StateWaitingCtx, StateRunning, owner, EvProgress,
		map[string]any{"resumed": "context"})
}

// Complete transitions running -> done and stores the result.
func (s *TaskStore) Complete(ctx context.Context, taskID, owner string, result any) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateRunning {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateRunning)
	}
	if err := objectiveResultEvidence(cur, result); err != nil {
		return err
	}
	return s.applyCAS(ctx, taskID, StateRunning, StateDone, owner, cur.AttemptID, EvResult, result, result)
}

// CompleteAttempt is Complete scoped to one attempt — the split-brain fence
// for runner-side verdicts. A runner whose row was rotated (lease-expiry
// reroute -> requeue -> re-run) still holds its old attempt id; without the
// check its deferred Complete would read state=running on the FRESH attempt's
// row and stamp the stale run's result onto work it no longer owns.
func (s *TaskStore) CompleteAttempt(ctx context.Context, taskID, owner, attemptID string, result any) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateRunning {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateRunning)
	}
	if cur.AttemptID != attemptID {
		return fmt.Errorf("%w: task %s attempt superseded (%s -> %s)", ErrConflict, taskID, attemptID, cur.AttemptID)
	}
	if err := objectiveResultEvidence(cur, result); err != nil {
		return err
	}
	return s.applyCAS(ctx, taskID, StateRunning, StateDone, owner, attemptID, EvResult, result, result)
}

// reviewProtected reports whether a parked review row must ignore a late
// remote verdict. An accept-work park holds a human verdict on FINISHED
// output — a wire result arriving while that verdict is pending must not
// close it. The pre-execution gates (resume_execution consent,
// needs_changed_input questions) differ: their question is "may this run /
// with what input", and a remote terminal result means reality already
// answered it — the other side approved, a resume raced in, or the run
// ended on its own. Converging there keeps a one-sided approval from
// stranding this copy in review forever (the headless-delegator case).
func reviewProtected(t Task) bool {
	return t.State == StateReview && t.ApprovalDisposition == ApprovalAcceptWork &&
		!(t.Isolate && t.DeliveryAcceptAttempt != "" && t.DeliveryAcceptAttempt == t.AttemptID)
}

// CompleteFromRemote records a remote executor's final result on the
// delegator's copy. The delegator may be in submitted/queued/dispatched/
// running — or parked in a consent/question review, which the remote verdict
// resolves. An accept-work review stays protected (reviewProtected), and the
// owner is moved to the delegator (who holds the parent-side lease).
func (s *TaskStore) CompleteFromRemote(ctx context.Context, taskID, owner string, result any, wireAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if Terminal(cur.State) {
		return nil // already closed; keep first result
	}
	if reviewProtected(cur) {
		return nil // accept-work verdict still pending; a wire result must not close it
	}
	if err := objectiveResultEvidence(cur, result); err != nil {
		return err
	}
	// The CAS attempt is the one the wire reported, not a reflexive re-read:
	// a rotation landing between Get and UPDATE is caught, not silently
	// adopted into the guard.
	attemptID := cur.AttemptID
	if len(wireAttempt) > 0 && wireAttempt[0] != "" {
		attemptID = wireAttempt[0]
	}
	if err := s.applyState(ctx, taskID, cur.State, StateDone, owner, attemptID, EvResult, result, result); err != nil {
		if errors.Is(err, ErrConflict) {
			return nil // a concurrent transition closed it first; keep that outcome
		}
		return err
	}
	s.logger.Debug("remote completion recorded", "task", taskID, "from", cur.State)
	return nil
}

// ReviewFromRemote records that a remote executor parked the task for human
// review. Unlike Review, which is the local retry-loop transition from failed,
// a remote result may arrive while the delegator's copy is submitted, queued,
// dispatched, or running. The state is still guarded so a concurrent terminal
// transition wins and cannot be overwritten by a late result.
func (s *TaskStore) ReviewFromRemote(ctx context.Context, taskID, owner string, result any, disposition ApprovalDisposition, wireAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if Terminal(cur.State) {
		return nil
	}
	if reviewProtected(cur) {
		return nil // do not let a late result redefine the finished work a human is judging
	}
	// A consent/question park receiving a fresh remote review means the
	// executor re-parked (it ran — approved elsewhere — then asked a new
	// question): applyReviewState rewrites the parked payload and
	// disposition in place and notifyReview surfaces the new question.
	if !validApprovalDisposition(disposition) {
		// Old peers did not carry the typed field. Preserve compatibility, but
		// resume only from explicit pre-execution authorization evidence.
		disposition = ApprovalAcceptWork
		if commander.IsAuthorizationRefusal(reviewEvidence(result)) {
			disposition = ApprovalResumeExecution
		}
	}
	attemptID := cur.AttemptID
	if len(wireAttempt) > 0 && wireAttempt[0] != "" {
		attemptID = wireAttempt[0]
	}
	if err := s.applyReviewState(ctx, taskID, cur.State, owner, attemptID, EvReview, result, result, disposition); err != nil {
		if errors.Is(err, ErrConflict) {
			return nil
		}
		return err
	}
	updated, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	s.notifyReview(updated)
	return nil
}

func reviewEvidence(result any) string {
	switch v := result.(type) {
	case bus.TaskResultPayload:
		return v.Stderr
	case *bus.TaskResultPayload:
		if v != nil {
			return v.Stderr
		}
	case string:
		return v
	}
	b, _ := json.Marshal(result)
	return string(b)
}

// Fail transitions a task to failed. Allowed from running/dispatched/
// waiting_context/review.
func (s *TaskStore) Fail(ctx context.Context, taskID, owner, reason string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	var from string
	switch cur.State {
	case StateRunning, StateDispatched, StateWaitingCtx, StateReview:
		from = cur.State
	default:
		return fmt.Errorf("%w: cannot fail from %s", ErrIllegal, cur.State)
	}
	return s.transition(ctx, taskID, from, StateFailed, owner, EvResult,
		map[string]any{"failed": reason})
}

// FailAttempt is Fail scoped to one attempt — see CompleteAttempt. Runner
// verdict paths use it so a superseded attempt's late write returns
// ErrConflict instead of failing the fresh attempt's live row.
func (s *TaskStore) FailAttempt(ctx context.Context, taskID, owner, attemptID, reason string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	var from string
	switch cur.State {
	case StateRunning, StateDispatched, StateWaitingCtx, StateReview:
		from = cur.State
	default:
		return fmt.Errorf("%w: cannot fail from %s", ErrIllegal, cur.State)
	}
	if cur.AttemptID != attemptID {
		return fmt.Errorf("%w: task %s attempt superseded (%s -> %s)", ErrConflict, taskID, attemptID, cur.AttemptID)
	}
	return s.applyCAS(ctx, taskID, from, StateFailed, owner, attemptID, EvResult,
		map[string]any{"failed": reason}, nil)
}

// RequeueForRetry is the atomic form of the retry loop's three-step move
// (RotateAttempt -> Requeue -> Dispatch to self): mint a fresh attempt_id, move
// the task failed -> dispatched, and append both the EvRetry and EvDelegate
// audit events in ONE transaction. Splitting those steps (the old retryOnce)
// left the row in queued or carried the stale attempt_id if the node crashed or
// lost the owner guard mid-sequence — a half-retry the audit trail could not
// distinguish from a completed one. The state+owner guard keeps the same
// exactly-once semantics as the separate calls; on conflict nothing is written.
// Returns the new attempt id.
func (s *TaskStore) RequeueForRetry(ctx context.Context, taskID, owner string, checkpoint bool, expectAttempt ...string) (string, error) {
	aid, err := util.UUIDv7()
	if err != nil {
		return "", fmt.Errorf("uuid: %w", err)
	}
	// A checkpoint retry resumes a session-minted run that hit its
	// wall-clock bound — progress interrupted, not a failure — so the audit
	// event is flagged for CheckpointRetries to count on its own budget.
	var retryData map[string]any
	if checkpoint {
		retryData = map[string]any{"checkpoint": true}
	}
	exp := ""
	if len(expectAttempt) > 0 {
		exp = expectAttempt[0]
	}
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := checkConversationTaskTx(ctx, tx, taskID); err != nil {
			return err
		}
		query := `
			UPDATE tasks SET state=?, attempt_id=?, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=? AND owner_node=?`
		args := []any{StateDispatched, aid, s.now(), taskID, StateFailed, owner}
		if exp != "" {
			// The retry loop's read-check can stale between verdict and
			// requeue: a concurrent rotation (lease settle, adopt) then
			// would have us rotating someone else's failed attempt.
			query += ` AND attempt_id=?`
			args = append(args, exp)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("requeue for retry: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s owner=%s not in failed state", ErrConflict, taskID, owner)
		}
		if err := s.recordEventTx(ctx, tx, taskID, EvRetry, retryData); err != nil {
			return err
		}
		return s.recordEventTx(ctx, tx, taskID, EvDelegate, map[string]any{"target": owner})
	}); err != nil {
		return "", err
	}
	return aid, nil
}

// Review transitions a failed task to review, pausing a task that has spent its
// retry budget for human analysis ("pause → analyze"; see docs/design/routing-and-scheduling.md). A reviewer
// may later send it back to queued, mark it done, or fail it.
func (s *TaskStore) Review(ctx context.Context, taskID, owner, reason string) error {
	return s.ReviewWithDisposition(ctx, taskID, owner, reason, ApprovalNeedsChangedInput)
}

func (s *TaskStore) ReviewWithDisposition(ctx context.Context, taskID, owner, reason string, disposition ApprovalDisposition) error {
	return s.transitionToReview(ctx, taskID, StateFailed, StateReview, owner, EvReview,
		map[string]any{"reason": reason}, disposition)
}

// ReviewWithDispositionAttempt is ReviewWithDisposition scoped to one attempt:
// the run loop's verdict paths carry the runner's captured attempt_id so a
// superseded run parks nothing on the fresh attempt's row.
func (s *TaskStore) ReviewWithDispositionAttempt(ctx context.Context, taskID, owner, attemptID, reason string, disposition ApprovalDisposition) error {
	return s.transitionToReview(ctx, taskID, StateFailed, StateReview, owner, EvReview,
		map[string]any{"reason": reason}, disposition, attemptID)
}

func (s *TaskStore) ReviewAttempt(ctx context.Context, taskID, owner, attemptID, reason string) error {
	return s.ReviewWithDispositionAttempt(ctx, taskID, owner, attemptID, reason, ApprovalNeedsChangedInput)
}

// Pause transitions a running task to review, pausing it for human analysis
// after a deterministic intercept such as scope drift (docs/design/execution-and-defense.md "拦截 →
// 暂停 → 分析"). It is the running-state counterpart of Review (which pauses a
// failed task after its retry budget is spent) and never enters the retry loop,
// because a deterministic intercept will not improve on retry.
func (s *TaskStore) Pause(ctx context.Context, taskID, owner, reason string) error {
	return s.PauseWithDisposition(ctx, taskID, owner, reason, ApprovalNeedsChangedInput)
}

func (s *TaskStore) PauseWithDisposition(ctx context.Context, taskID, owner, reason string, disposition ApprovalDisposition) error {
	return s.transitionToReview(ctx, taskID, StateRunning, StateReview, owner, EvReview,
		map[string]any{"reason": reason}, disposition)
}

// PauseWithDispositionAttempt is PauseWithDisposition scoped to one attempt —
// see ReviewWithDispositionAttempt.
func (s *TaskStore) PauseWithDispositionAttempt(ctx context.Context, taskID, owner, attemptID, reason string, disposition ApprovalDisposition) error {
	return s.transitionToReview(ctx, taskID, StateRunning, StateReview, owner, EvReview,
		map[string]any{"reason": reason}, disposition, attemptID)
}

func (s *TaskStore) PauseAttempt(ctx context.Context, taskID, owner, attemptID, reason string) error {
	return s.PauseWithDispositionAttempt(ctx, taskID, owner, attemptID, reason, ApprovalNeedsChangedInput)
}

// PauseWithResult transitions a running task to review while preserving the
// execution result, so the human reviewer sees what was done as well as why it
// needs sign-off (supervision loop terminal: an irreversible task, or one that
// exhausted its round budget without satisfying the success criteria).
func (s *TaskStore) PauseWithResult(ctx context.Context, taskID, owner string, result any) error {
	return s.pauseWithResultDisposition(ctx, taskID, owner, result, ApprovalAcceptWork, "awaiting approval")
}

// PauseDrift parks a running task whose agent overstepped its declared scope.
// The drift message is preserved as the result so the human reviewing sees
// exactly what left the scope, and the disposition is AcceptWork: approving
// accepts the work as done (the reviewer saw the diff), rejecting fails it.
// The old NeedsChangedInput disposition made approve error out — a finished
// task with no route to done.
//
// changed is the round's FULL workdir footprint, not the strayed subset. A
// reviewer deciding whether to accept a drift needs the work the agent did in
// scope as much as the file that left it — recording only the stray paths left
// the task page reporting a run that changed nothing but its build artifact,
// and the conversation's "改动 N 个文件" counting the wrong files.
//
// ok:true in the stored result: the agent's run succeeded and drift is a
// policy intercept, not an execution failure — an approving human accepts the
// work, so the approve receipt must not report (and exit) as a failure.
func (s *TaskStore) PauseDrift(ctx context.Context, taskID, owner, reason string, changed []string, stats []fileStat) error {
	return s.pauseDrift(ctx, taskID, owner, reason, changed, stats)
}

// PauseDriftAttempt is PauseDrift scoped to one attempt — see
// ReviewWithDispositionAttempt for why the runner passes its attempt id.
func (s *TaskStore) PauseDriftAttempt(ctx context.Context, taskID, owner, attemptID, reason string, changed []string, stats []fileStat) error {
	return s.pauseDrift(ctx, taskID, owner, reason, changed, stats, attemptID)
}

func (s *TaskStore) pauseDrift(ctx context.Context, taskID, owner, reason string, changed []string, stats []fileStat, expectAttempt ...string) error {
	result := map[string]any{"drift": true, "ok": true, "stderr": reason}
	if len(changed) > 0 {
		result["files_changed"] = changed
	}
	if len(stats) > 0 {
		result["files_stat"] = stats
	}
	return s.pauseWithResultDisposition(ctx, taskID, owner, result, ApprovalAcceptWork, reason, expectAttempt...)
}

// PauseForAnswer parks a running task in review on an agent's clarification
// question (Q4): the partial result is preserved like PauseWithResult, but
// the disposition resumes execution — the user's answer travels back on
// task_resume and folds into the re-run's intent.
func (s *TaskStore) PauseForAnswer(ctx context.Context, taskID, owner string, result any) error {
	return s.pauseWithResultDisposition(ctx, taskID, owner, result, ApprovalResumeExecution, "awaiting approval")
}

// Attempt-scoped runner variants — see CompleteAttempt.
func (s *TaskStore) PauseWithResultAttempt(ctx context.Context, taskID, owner, attemptID string, result any) error {
	return s.pauseWithResultDisposition(ctx, taskID, owner, result, ApprovalAcceptWork, "awaiting approval", attemptID)
}

func (s *TaskStore) PauseForAnswerAttempt(ctx context.Context, taskID, owner, attemptID string, result any) error {
	return s.pauseWithResultDisposition(ctx, taskID, owner, result, ApprovalResumeExecution, "awaiting approval", attemptID)
}

func (s *TaskStore) pauseWithResultDisposition(ctx context.Context, taskID, owner string, result any, disposition ApprovalDisposition, reason string, expectAttempt ...string) error {
	return s.pauseWithReviewResult(ctx, taskID, owner, result, disposition, map[string]any{"reason": reason}, expectAttempt...)
}

func (s *TaskStore) pauseWithReviewResult(ctx context.Context, taskID, owner string, result any, disposition ApprovalDisposition, review map[string]any, expectAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateRunning {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateRunning)
	}
	attemptID := cur.AttemptID
	if len(expectAttempt) > 0 && expectAttempt[0] != "" {
		if cur.AttemptID != expectAttempt[0] {
			return fmt.Errorf("%w: task %s attempt superseded (%s -> %s)", ErrConflict, taskID, expectAttempt[0], cur.AttemptID)
		}
		attemptID = expectAttempt[0]
	}
	if err := s.applyReviewCAS(ctx, taskID, StateRunning, owner, attemptID, EvReview, review, result, disposition); err != nil {
		return err
	}
	updated, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	s.notifyReview(updated)
	return nil
}

// ApprovalDisposition describes what approving a reviewed task must do.
// AcceptWork accepts work that already ran; ResumeExecution grants consent to
// a task that parked before producing work and must be executed exactly once.
type ApprovalDisposition string

const (
	ApprovalAcceptWork        ApprovalDisposition = "accept_work"
	ApprovalResumeExecution   ApprovalDisposition = "resume_execution"
	ApprovalNeedsChangedInput ApprovalDisposition = "needs_changed_input"
	// ApprovalAdmissionReview marks a task parked before any work by THIS
	// node's inbound admission gate (trust-zone accept review). It resumes
	// on a local approve like resume_execution, but unlike it a wire
	// task_resume may never un-park it: the gate belongs to this node's
	// operator, and the delegator — who is also the suspect the gate exists
	// for — must not talk the executor out of its own review.
	ApprovalAdmissionReview ApprovalDisposition = "admission_review"
	// ApprovalSelfMerge marks a review row carrying a self-evolution patch-set
	// merge proposal (docs/design/routing-and-scheduling.md). Approving it runs the merge pipeline —
	// worktree apply, gate, build, StageLocal, Apply — never agent execution,
	// so it deliberately does NOT appear in resumesOnApprove: the queue
	// scheduler must never pick the row up as ordinary work, and a bare
	// store.Approve (no pipeline in the process) is refused outright.
	ApprovalSelfMerge ApprovalDisposition = "self_merge"
)

// resumesOnApprove reports whether approving a parked row should put it back
// through the execute-exactly-once path rather than accepting stored work.
func resumesOnApprove(d ApprovalDisposition) bool {
	return d == ApprovalResumeExecution || d == ApprovalAdmissionReview
}

func parseApprovalDisposition(raw string) ApprovalDisposition {
	switch ApprovalDisposition(raw) {
	case ApprovalAcceptWork, ApprovalResumeExecution, ApprovalNeedsChangedInput, ApprovalAdmissionReview, ApprovalSelfMerge:
		return ApprovalDisposition(raw)
	default:
		return ""
	}
}

// ApprovalDisposition classifies the latest review parking without exposing
// the audit-event encoding to callers.
func (s *TaskStore) ApprovalDisposition(ctx context.Context, taskID string) (ApprovalDisposition, error) {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return ApprovalAcceptWork, err
	}
	if cur.State != StateReview {
		return ApprovalAcceptWork, fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateReview)
	}
	if cur.ApprovalDisposition != "" {
		return cur.ApprovalDisposition, nil
	}
	if s.reviewFromAuthorizationRefusal(ctx, taskID) {
		return ApprovalResumeExecution, nil
	}
	return ApprovalAcceptWork, nil
}

// Approve accepts a reviewed task. A task that parked before execution moves
// to an unscheduled queued state carrying consent; Core.ResumeApproved claims
// it immediately. Work that already ran is accepted directly into done.
func (s *TaskStore) Approve(ctx context.Context, taskID string) error {
	disposition, err := s.ApprovalDisposition(ctx, taskID)
	if err != nil {
		return err
	}
	if disposition == ApprovalNeedsChangedInput {
		return fmt.Errorf("%w: task %s", ErrApprovalNeedsChangedInput, taskID)
	}
	// A self-merge row's approval IS the merge pipeline (gate, build, swap).
	// A bare store approve would mark the proposal done while the patch set
	// never merged — approve must go through ResumeApproved on a Core that
	// has the self-evolution manager wired.
	if disposition == ApprovalSelfMerge {
		return fmt.Errorf("%w: task %s is a self-merge proposal — approve it through the merge pipeline (panda approve on a self_evolution-enabled node)", ErrIllegal, taskID)
	}
	resume := resumesOnApprove(disposition)
	// Guarded UPDATE (P2-8): a concurrent reject/approve must not both win.
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		if resume {
			// Approval itself does not assign queue ownership, but it MUST stay
			// schedulable: callers that stop here (rather than following with
			// ResumeApproved's claim) would otherwise leave a queued row with
			// scheduled=0 — a state ListReady never selects, stranding the task
			// invisibly. With scheduled=1 the queue scheduler adopts it like any
			// other queued row.
			res, err = tx.ExecContext(ctx, `
				UPDATE tasks SET state=?, authorized=1, scheduled=1, state_version=state_version+1, updated_at=?
				WHERE task_id=? AND state=?`,
				StateQueued, s.now(), taskID, StateReview)
		} else {
			// Consent cannot prove a missing postcondition. Read inside the
			// same transaction as the terminal update so a re-park cannot race
			// a stale approval into done. Legacy verdict-only rows count too.
			var resultJSON string
			var objectiveTask Task
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(result_json, ''), COALESCE(spec_json, ''), COALESCE(parent_id, ''), COALESCE(plan_id, '') FROM tasks WHERE task_id=?`, taskID).Scan(&resultJSON, &objectiveTask.SpecJSON, &objectiveTask.ParentID, &objectiveTask.PlanID); err != nil {
				return err
			}
			if needsFollowupResult(resultJSON) {
				return ErrApprovalNeedsFollowup
			}
			var stored bus.TaskResultPayload
			_ = json.Unmarshal([]byte(resultJSON), &stored)
			if err := objectiveResultEvidence(objectiveTask, stored); err != nil {
				return err
			}
			res, err = tx.ExecContext(ctx, `
				UPDATE tasks SET state=?, state_version=state_version+1, updated_at=?
				WHERE task_id=? AND state=?`,
				StateDone, s.now(), taskID, StateReview)
		}
		if err != nil {
			return fmt.Errorf("approve task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s approved concurrently", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvReview, map[string]any{
			"approved": true,
			"resumed":  resume,
		})
	})
}

// ClaimApproved atomically grants consent and claims a resume-required review
// for foreground execution. expectedOwner is the exact persisted owner used by
// the SQL compare-and-swap; newOwner is the current participant taking the
// lease. Keeping those identities separate permits an authorized restart to
// transfer ownership without weakening the exactly-once guard.
func (s *TaskStore) ClaimApproved(ctx context.Context, taskID, expectedOwner, newOwner, target string) error {
	disposition, err := s.ApprovalDisposition(ctx, taskID)
	if err != nil {
		return err
	}
	if disposition == ApprovalNeedsChangedInput {
		return fmt.Errorf("%w: task %s", ErrApprovalNeedsChangedInput, taskID)
	}
	if !resumesOnApprove(disposition) {
		return fmt.Errorf("%w: task %s disposition=%s", ErrConflict, taskID, disposition)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, owner_node=?, authorized=1, scheduled=0,
				state_version=state_version+2, updated_at=?
			WHERE task_id=? AND state=? AND owner_node=?
				AND (approval_disposition IN (?, ?) OR approval_disposition IS NULL OR approval_disposition='')`,
			StateDispatched, newOwner, s.now(), taskID, StateReview, expectedOwner,
			string(ApprovalResumeExecution), string(ApprovalAdmissionReview))
		if err != nil {
			return fmt.Errorf("claim approved task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s approval claimed concurrently", ErrConflict, taskID)
		}
		if err := s.recordEventTx(ctx, tx, taskID, EvReview, map[string]any{
			"approved": true,
			"resumed":  true,
		}); err != nil {
			return err
		}
		return s.recordEventTx(ctx, tx, taskID, EvDelegate, map[string]any{"target": target})
	})
}

// RequeueForContinue commits the continue directive and the queue transition
// in the same transaction. The version guard prevents a stale request from
// claiming a later review of the same task.
func (s *TaskStore) RequeueForContinue(ctx context.Context, expected Task, directive string) error {
	taskID := expected.TaskID
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, scheduled=1, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=? AND owner_node=? AND state_version=?
				AND approval_disposition=?`,
			StateQueued, s.now(), taskID, StateReview, expected.OwnerNode, expected.StateVersion,
			string(ApprovalAcceptWork))
		if err != nil {
			return fmt.Errorf("requeue for continue: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return s.explainContinueConflict(ctx, tx, taskID)
		}
		msg, err := postUserNoteTx(ctx, tx, taskID, directive, nil, MsgGradeSteer)
		if err != nil {
			return err
		}
		if err := s.recordEventTx(ctx, tx, taskID, EvUserMsg, map[string]any{
			"mode": "continue", "text": msg.Body, "seq": msg.SenderSeq,
		}); err != nil {
			return err
		}
		return s.recordEventTx(ctx, tx, taskID, EvReview, map[string]any{"continued": true})
	})
}

// explainContinueConflict turns an empty continue CAS into the reason it was
// empty. "claimed concurrently" is only one of three possibilities and was the
// least likely one: a row parked for changed input (a model-config refusal, an
// exhausted turn budget) can never satisfy the accept_work guard, so operators
// were told about a race that never happened while the real fix — changing the
// configuration the park named — went unstated.
func (s *TaskStore) explainContinueConflict(ctx context.Context, tx *sql.Tx, taskID string) error {
	var state, disposition string
	err := tx.QueryRowContext(ctx, `
		SELECT state, COALESCE(approval_disposition,'')
		FROM tasks WHERE task_id=?`, taskID).Scan(&state, &disposition)
	if err != nil {
		return fmt.Errorf("%w: task %s continue claimed concurrently", ErrConflict, taskID)
	}
	switch {
	case state != StateReview:
		return fmt.Errorf("%w: task %s is %s — only a review park can continue", ErrConflict, taskID, state)
	case disposition == "":
		return fmt.Errorf("%w: task %s has no approval disposition — continue requires accept_work", ErrConflict, taskID)
	case disposition != string(ApprovalAcceptWork):
		return fmt.Errorf("%w: task %s is parked as %s — continue requires accept_work", ErrConflict, taskID, disposition)
	default:
		// The review version or owner changed after the caller read it.
		return fmt.Errorf("%w: task %s continue claimed concurrently", ErrConflict, taskID)
	}
}

// reviewFromAuthorizationRefusal is the legacy-row compatibility path. Only a
// review event that itself contains the explicit authorization-refusal sentinel
// may resume. Generic failed events are not evidence that execution never began:
// input, scope and context failures require changed input and must not be replayed.
func (s *TaskStore) reviewFromAuthorizationRefusal(ctx context.Context, taskID string) bool {
	var data string
	err := s.db.QueryRowContext(ctx, `
		SELECT data_json FROM task_events
		WHERE task_id=? AND type=? ORDER BY id DESC LIMIT 1`, taskID, EvReview).Scan(&data)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.Warn("review origin: read event", "task", taskID, "err", err)
		}
		return false
	}
	return commander.IsAuthorizationRefusal(data)
}

// Reject fails a reviewed task, moving it review -> failed. Like Approve, it is
// a human override and does not require the lease.
func (s *TaskStore) Reject(ctx context.Context, taskID, reason string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if cur.State != StateReview {
		return fmt.Errorf("%w: task %s state=%s, want %s", ErrConflict, taskID, cur.State, StateReview)
	}
	// Guarded UPDATE (P2-8): a concurrent approve/reject must not both win.
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=?`,
			StateFailed, s.now(), taskID, StateReview)
		if err != nil {
			return fmt.Errorf("reject task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s rejected concurrently", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvReview, map[string]any{"rejected": reason})
	})
}

// ReconcileDone lands a late remote done on a row a timeout path already
// closed — lease expiry, deadline expiry, a resume window — where the close
// was about silence, not about the work. The executor's real product trumps
// the monitor's pessimistic verdict, but the row keeps its honesty: the
// audit event carries `reconciled: "<from>→done"` so the timeline shows this
// task did not succeed normally, it was overturned by evidence.
//
// The reconcile is only reachable for failed/expired rows whose last word
// was NOT a human decision — failureWasRejected gates the caller. A row
// concurrently closed another way (cancel, a second timeout) wins: the CAS
// keeps first-close semantics.
func (s *TaskStore) ReconcileDone(ctx context.Context, taskID, owner string, result any, from string, wireAttempt ...string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if (from != StateFailed && from != StateExpired) || cur.State != from {
		return fmt.Errorf("%w: task %s no longer has the observed timeout state", ErrConflict, taskID)
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode reconciled result: %w", err)
	}
	var reported struct {
		AttemptID string `json:"attempt_id"`
	}
	_ = json.Unmarshal(resultJSON, &reported)
	attemptID := cur.AttemptID
	if len(wireAttempt) > 0 && wireAttempt[0] != "" {
		attemptID = wireAttempt[0]
	} else if reported.AttemptID != "" {
		attemptID = reported.AttemptID
	}
	if attemptID != cur.AttemptID {
		return fmt.Errorf("%w: task %s reconciliation attempt was superseded", ErrConflict, taskID)
	}
	if err := objectiveResultEvidence(cur, result); err != nil {
		return err
	}
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		rejected, err := failureWasRejectedQuery(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if rejected {
			return fmt.Errorf("%w: task %s was rejected by a human", ErrConflict, taskID)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, owner_node=?, result_json=?,
				lease_expires_at=NULL, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=? AND attempt_id=? AND state_version=?`,
			StateDone, owner, string(resultJSON), now, taskID, from, attemptID, cur.StateVersion)
		if err != nil {
			return fmt.Errorf("reconcile task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s no longer reconcilable", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvResult, map[string]any{
			"reconciled": from + "→done",
			"result":     json.RawMessage(resultJSON),
		})
	})
}

// failureWasRejected preserves a human decision across later result/progress
// audit entries. Only a later retry starts a fresh execution after rejection.
func (s *TaskStore) failureWasRejected(ctx context.Context, taskID string) bool {
	rejected, err := failureWasRejectedQuery(ctx, s.db, taskID)
	if err != nil {
		s.logger.Warn("reconcile check: read rejection evidence", "task", taskID, "err", err)
		return true // Unreadable evidence cannot authorize resurrecting work.
	}
	return rejected
}

func failureWasRejectedQuery(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, taskID string) (bool, error) {
	var rejected bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM task_events e WHERE e.task_id=? AND e.type=?
 AND json_type(e.data_json,'$.rejected') IS NOT NULL
 AND e.id>COALESCE((SELECT MAX(id) FROM task_events WHERE task_id=? AND type=?),0))`,
		taskID, EvReview, taskID, EvRetry).Scan(&rejected)
	return rejected, err
}

// FailFromRemote records a remote executor's failure on the delegator's copy.
// Mirrors CompleteFromRemote — including the same review rule: an accept-work
// park keeps its pending human verdict, while a consent/question park
// converges on the executor's actual outcome.
func (s *TaskStore) FailFromRemote(ctx context.Context, taskID, owner, reason string, wireAttempt ...string) error {
	p := bus.TaskResultPayload{TaskID: taskID, State: StateFailed, Stderr: reason}
	if len(wireAttempt) > 0 {
		p.AttemptID = wireAttempt[0]
	}
	return s.FailResultFromRemote(ctx, taskID, owner, p)
}

// FailResultFromRemote preserves the executor's structured evidence just like
// CompleteFromRemote. A relay's identity is custody, not execution attribution.
func (s *TaskStore) FailResultFromRemote(ctx context.Context, taskID, owner string, result bus.TaskResultPayload) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if Terminal(cur.State) {
		return nil
	}
	if reviewProtected(cur) {
		return nil
	}
	attemptID := cur.AttemptID
	if result.AttemptID != "" {
		attemptID = result.AttemptID
	}
	if err := s.applyState(ctx, taskID, cur.State, StateFailed, owner, attemptID, EvResult,
		map[string]any{"failed": result.Stderr, "result": result}, result); err != nil {
		if errors.Is(err, ErrConflict) {
			return nil // a concurrent transition closed it first; keep that outcome
		}
		return err
	}
	s.logger.Debug("remote failure recorded", "task", taskID, "from", cur.State)
	return nil
}

// CreateFromRemote inserts a task owned by this delegator, adopting the
// executor's attempt_id so a follow-up result (with the same attempt) is not
// mistaken for a stale write. Used when a delegator hears a result for a task
// it never persisted locally.
func (s *TaskStore) CreateFromRemote(ctx context.Context, taskID, title, owner string, attemptID string, chain []string) (Task, error) {
	// remote=false: this row reconstructs a task WE dispatched (the result
	// arrived before/without our copy) — the intent was authored locally.
	t, err := s.CreateWithID(ctx, taskID, "", "", title, owner, chain, false)
	if err != nil {
		return Task{}, err
	}
	if attemptID == "" {
		return t, nil
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE tasks SET attempt_id=? WHERE task_id=?`, attemptID, taskID)
	if err != nil {
		return Task{}, fmt.Errorf("adopt attempt: %w", err)
	}
	t.AttemptID = attemptID
	return t, nil
}

// AdoptAttempt stamps taskID with an attempt_id minted upstream. A delegated
// task carries its attempt along the chain so every node's copy reports the
// same attempt; downstream nodes adopt it instead of minting their own.
// The write is fenced on expectAttempt: the blind UPDATE it replaces could
// overwrite a rotation that landed between the caller's read and its write —
// a lease-rerouted row back in queue would silently wear the wire-reported
// (older) attempt over the fresh one and then authenticate stale results.
func (s *TaskStore) AdoptAttempt(ctx context.Context, taskID, expectAttempt, attemptID string) error {
	if attemptID == "" {
		return nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET attempt_id=? WHERE task_id=? AND attempt_id=?`,
		attemptID, taskID, expectAttempt)
	if err != nil {
		return fmt.Errorf("adopt attempt: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: task %s attempt moved past %s", ErrConflict, taskID, expectAttempt)
	}
	return nil
}

// SetLease stamps lease_expires_at = now + durationMS for a task. The
// timeout monitor fails tasks whose lease expires while still active. A
// non-positive duration is a no-op. The duration is rounded up to a whole
// second so a sub-second lease does not collapse to zero and expire instantly.
func (s *TaskStore) SetLease(ctx context.Context, taskID string, durationMS int64) error {
	return s.SetLeaseAttempt(ctx, taskID, durationMS, "")
}

// SetLeaseAttempt is SetLease fenced on the row's attempt: a progress beat
// from a superseded dispensation — the gate checked attempt, but a rotation
// landed before this write — must not extend the fresh attempt's lease and
// keep a dead run alive for another lease period.
func (s *TaskStore) SetLeaseAttempt(ctx context.Context, taskID string, durationMS int64, attemptID string) error {
	if durationMS <= 0 {
		return nil
	}
	query := `UPDATE tasks SET lease_expires_at=?, updated_at=? WHERE task_id=?`
	args := []any{s.now() + (durationMS+999)/1000, s.now(), taskID}
	if attemptID != "" {
		query += ` AND attempt_id=?`
		args = append(args, attemptID)
	}
	_, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("set lease: %w", err)
	}
	return nil
}

// HeartbeatWait refreshes a task row's liveness while its run sits blocked
// acquiring execution leases: the row is still dispatched and the stranded
// sweeps must see the process is alive. updated_at always moves — the
// stale-claim requeue keys on it — while lease_expires_at only pushes where
// a lease already exists: a queued claim carries none, and stamping one
// would turn a dead waiter's "orphaned claim → requeue" outcome into a
// wrongful "expired → fail" for work that never ran.
func (s *TaskStore) HeartbeatWait(ctx context.Context, taskID string, durationMS int64) error {
	now := s.now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET updated_at=?,
			lease_expires_at=CASE WHEN lease_expires_at IS NOT NULL THEN ? ELSE lease_expires_at END
			WHERE task_id=?`,
		now, now+(durationMS+999)/1000, taskID)
	if err != nil {
		return fmt.Errorf("heartbeat wait: %w", err)
	}
	return nil
}

// ClearLease drops a task's lease deadline entirely. A task parked in the
// outbox waiting on a peer link holds no executor, so nothing it could
// measure would fire legitimately — the DTN deadline (or a human cancel) is
// its bound instead.
func (s *TaskStore) ClearLease(ctx context.Context, taskID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET lease_expires_at=NULL, updated_at=? WHERE task_id=?`,
		s.now(), taskID)
	if err != nil {
		return fmt.Errorf("clear lease: %w", err)
	}
	return nil
}

// SetDeadlineIfUnset stamps an absolute deadline on a task that has none. The
// store-and-forward paths use it: a DTN/parked copy holds no lease, so this
// deadline is its only bound (docs/protocol.md) — and it doubles as the marker that tells
// RequeueStaleClaims a dispatched, lease-less row is legitimate in-flight
// custody, not a claim whose process died before the run began. An explicit
// task deadline is never overwritten.
func (s *TaskStore) SetDeadlineIfUnset(ctx context.Context, taskID string, unix int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET deadline_unix=?, updated_at=? WHERE task_id=? AND COALESCE(deadline_unix,0)=0`,
		unix, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set deadline: %w", err)
	}
	return nil
}

// SetAuthorized persists whether the task's tier-2 (irreversible) commands were
// consented to by the user. It is server-side state (docs/protocol.md): only
// the local entry path sets it, and a delegated task cannot forge authorization
// on the wire because the wire payload no longer carries it.
func (s *TaskStore) SetAuthorized(ctx context.Context, taskID string, authorized bool) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET authorized=?, updated_at=? WHERE task_id=?`,
		authorized, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set authorized: %w", err)
	}
	return nil
}

// SetAuthorizedGrant is SetAuthorized plus the signed consent the delegate
// carried: the grant persists so a later re-dispatch (queue forward, decline
// re-route) re-emits the origin's Ed25519 signature instead of degrading the
// consent to the bare flag on the next hop (P2-8).
func (s *TaskStore) SetAuthorizedGrant(ctx context.Context, taskID, sig, pub string, ts int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET authorized=1, auth_sig=?, auth_pub=?, auth_ts=?, updated_at=? WHERE task_id=?`,
		sig, pub, ts, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set authorized grant: %w", err)
	}
	return nil
}

// SetDetail persists the entry-model-derived task metadata (docs/design/routing-and-scheduling.md
// tasks schema): context type, intent, spec, complexity, risk, and resource
// profile. Called once after creation; the fields default to zero/empty until
// then. A zero TaskDetail clears the fields.
func (s *TaskStore) SetDetail(ctx context.Context, taskID string, d TaskDetail) error {
	requiresJSON, err := json.Marshal(d.Requires)
	if err != nil {
		return fmt.Errorf("marshal requires: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE tasks SET context_type=?, context_hash=?, intent=?, spec_json=?, complexity=?,
			risk=?, resource_json=?, requires_json=?, transport=?, deadline_unix=?, updated_at=?
		WHERE task_id=?`,
		d.ContextType, d.ContextHash, d.Intent, d.SpecJSON, d.Complexity, d.Risk, d.ResourceJSON,
		string(requiresJSON), d.Transport, d.DeadlineUnix,
		s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set detail: %w", err)
	}
	return nil
}

// SetSpawnDepth persists the task's sub-agent generation (docs/design/routing-and-scheduling.md Depth on the
// wire). Stamped at spawn on the parent side and adopted from the payload on
// a delegate accept — never recomputed from the chain, which records routing
// hops, not spawn generations.
func (s *TaskStore) SetSpawnDepth(ctx context.Context, taskID string, depth int) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET spawn_depth=?, updated_at=? WHERE task_id=?`,
		depth, s.now(), taskID); err != nil {
		return fmt.Errorf("set spawn depth: %w", err)
	}
	return nil
}

// SetSpawnCap persists the tightest delegation.max_depth the task inherited
// (0 = none — local config applies). Stamped at spawn from the parent's
// effective cap and adopted at delegate-accept from the payload's max_depth.
func (s *TaskStore) SetSpawnCap(ctx context.Context, taskID string, cap int) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET spawn_cap=?, updated_at=? WHERE task_id=?`,
		cap, s.now(), taskID); err != nil {
		return fmt.Errorf("set spawn cap: %w", err)
	}
	return nil
}

// SetIsolate persists the isolated-execution mode of a delegated child:
// true keeps every later run (requeue, resume, restart) on a private copy of
// the project tree with nothing shared locked. Stamped at spawn from the
// delegate request and adopted at delegate-accept from the payload.
func (s *TaskStore) SetIsolate(ctx context.Context, taskID string, isolate bool) error {
	v := 0
	if isolate {
		v = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET isolate=?, updated_at=? WHERE task_id=?`,
		v, s.now(), taskID); err != nil {
		return fmt.Errorf("set isolate: %w", err)
	}
	return nil
}

// SetScopePaths persists the project-relative directories a delegated child
// declared it owns. Stamped at spawn from the delegate request and adopted at
// delegate-accept from the payload, so a later requeue/forward re-derives the
// same scope leaf locks instead of widening the claim to the whole project.
func (s *TaskStore) SetScopePaths(ctx context.Context, taskID string, paths []string) error {
	raw := ""
	if len(paths) > 0 {
		b, err := json.Marshal(paths)
		if err != nil {
			return fmt.Errorf("marshal scope paths: %w", err)
		}
		raw = string(b)
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET scope_paths_json=?, updated_at=? WHERE task_id=?`,
		raw, s.now(), taskID); err != nil {
		return fmt.Errorf("set scope paths: %w", err)
	}
	return nil
}

// SetDelegationBudget persists the remaining mesh-wide delegation budget the
// task carries (docs/design/routing-and-scheduling.md). Stamped on creation — locally at submit,
// remotely when a delegate envelope adopts the payload's budget — so a
// restarted node cannot re-mint budget the mesh already spent.
func (s *TaskStore) SetDelegationBudget(ctx context.Context, taskID string, budget int) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET delegation_budget=?, updated_at=? WHERE task_id=?`,
		budget, s.now(), taskID); err != nil {
		return fmt.Errorf("set delegation budget: %w", err)
	}
	return nil
}

// SetTokenBudget persists the remaining mesh-wide token quota the task
// carries (docs/design/routing-and-scheduling.md). Stamped on creation — locally at submit when the
// caller declared one, remotely when a delegate envelope adopts the wire's
// remainder — so a restarted node cannot re-mint quota the mesh already spent.
func (s *TaskStore) SetTokenBudget(ctx context.Context, taskID string, budget int64) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET token_budget=?, updated_at=? WHERE task_id=?`,
		budget, s.now(), taskID); err != nil {
		return fmt.Errorf("set token budget: %w", err)
	}
	return nil
}

// SpendTokens atomically bills n tokens against the task's remaining quota
// and returns what is left: 0 means the task is unbounded (legacy), a
// positive value is the spendable remainder, and -1 marks exhaustion. The
// decrement is a single UPDATE so a concurrent judge charge and adapter
// charge cannot both spend the same remainder; crossing zero lands on the
// -1 sentinel instead of wrapping back to "unbounded".
func (s *TaskStore) SpendTokens(ctx context.Context, taskID string, n int64) (int64, error) {
	if n <= 0 {
		var cur int64
		if err := s.db.QueryRowContext(ctx,
			`SELECT token_budget FROM tasks WHERE task_id=?`, taskID).Scan(&cur); err != nil {
			return 0, fmt.Errorf("read token budget: %w", err)
		}
		return cur, nil
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET token_budget = CASE
			WHEN token_budget = 0 THEN 0
			WHEN token_budget - ? <= 0 THEN -1
			ELSE token_budget - ? END,
			updated_at=? WHERE task_id=?`,
		n, n, s.now(), taskID); err != nil {
		return 0, fmt.Errorf("spend token budget: %w", err)
	}
	var cur int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT token_budget FROM tasks WHERE task_id=?`, taskID).Scan(&cur); err != nil {
		return 0, fmt.Errorf("read token budget: %w", err)
	}
	return cur, nil
}

// CountActive returns the number of this node's tasks currently occupying an
// execution slot (running or waiting_context). The capacity-driven
// accept/decline check (DCPS τ_adp mapping; see docs/design/routing-and-scheduling.md) compares it against
// the card's MaxConcurrent before accepting delegated work.
func (s *TaskStore) CountActive(ctx context.Context, owner string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tasks WHERE owner_node=? AND state IN ('running','waiting_context') AND (children_wait_attempt='' OR children_wait_attempt != attempt_id)`,
		owner).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count active tasks: %w", err)
	}
	return n, nil
}

// CountScheduledActive counts execution slots this node is actually spending:
// every row running or waiting_context under this node's ownership (scheduled
// or not — a delegated task accepted here burns the same CPU a queued one
// does, and a queue scheduler blind to it would over-admit past the card's
// MaxConcurrent), plus queued claims still in the dispatched window below.
// Rows may be owned by any submitter and adopted across process instances
// (e.g. a restarted panel sidecar), which is why owner_node, not scheduled,
// is the "executing here" test.
//
// A row running with owner_node=<peer> is the DELEGATOR'S copy of work the
// peer executes (handleAccept stamps the executor as owner): it must not
// count — the peer's own budget covers the execution, and counting it here
// would park this node's queue for the whole remote run.
//
// A dispatched row occupies a LOCAL slot only while its dispatch target is
// this node: forwardScheduled re-targets the claim to a peer (RetargetDelegation
// records the new EvDelegate target) and the peer then runs it, so the row sits
// 'dispatched' while the work happens elsewhere. Counting it anyway double-books
// capacity — the executor charges the slot on its own CountActive, and this node
// would refuse fresh claims on a budget the peer is spending. The latest
// delegate event is the authority: a corrective retarget back to self after a
// failed send restores the row to locally-claimed, which is exactly what it is.
func (s *TaskStore) CountScheduledActive(ctx context.Context, self string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM tasks t
		WHERE (t.state IN ('running','waiting_context') AND t.owner_node = ? AND (t.children_wait_attempt='' OR t.children_wait_attempt != t.attempt_id))
		  OR (t.scheduled=1 AND t.state = 'dispatched' AND COALESCE(
		           (SELECT json_extract(e.data_json, '$.target')
		            FROM task_events e
		            WHERE e.task_id = t.task_id AND e.type = ?
		            ORDER BY e.id DESC LIMIT 1), ?) = ?)`,
		self, EvDelegate, self, self).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count scheduled active: %w", err)
	}
	return n, nil
}

// SetExecWorkDir records the workspace a task actually executed in — the
// effective directory (node work dir, stage dir, project dir) derived at run
// start, which the row had no field for: work_dir is a submitter PIN and
// stays empty for ordinary tasks. Observability metadata for the queue board
// and task show ("where did this run?").
func (s *TaskStore) SetExecWorkDir(ctx context.Context, taskID, workDir string) error {
	workDir = strings.TrimSpace(workDir)
	// Deliberately no state_version bump: this is observability metadata (the
	// directory a run derived), not a state-machine move, and bumping the
	// version would invalidate concurrent CAS writes that raced the run start.
	_, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET exec_work_dir=?, updated_at=? WHERE task_id=?`,
		workDir, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set exec work dir: %w", err)
	}
	return nil
}

// SetWorkDir pins a task to its originating workspace without assigning queue
// ownership. Inline asks use it before returning a review result so detached
// approval can resume in the same session worktree.
func (s *TaskStore) SetWorkDir(ctx context.Context, taskID, workDir string) error {
	workDir = strings.TrimSpace(workDir)
	res, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET work_dir=?, state_version=state_version+1, updated_at=?
		WHERE task_id=?`, workDir, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set work dir: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetQueueMeta stamps the queue-scheduling metadata on a task and marks it
// scheduled (owned by the local queue scheduler). Called once by Enqueue
// before the task enters queued state.
func (s *TaskStore) SetQueueMeta(ctx context.Context, taskID string, priority int, sessionID, workDir string, resourceKeys []string) error {
	keysJSON, err := json.Marshal(resourceKeys)
	if err != nil {
		return fmt.Errorf("marshal resource keys: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE tasks SET priority=?, session_id=?, work_dir=?, resource_keys_json=?, scheduled=1, updated_at=?
		WHERE task_id=?`,
		priority, sessionID, workDir, string(keysJSON), s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set queue meta: %w", err)
	}
	return nil
}

// SetResourceKeys persists a task's queue/exec resource keys without the
// scheduled flag SetQueueMeta carries. It exists for delegated rows whose
// lock set is derived at accept time (a scoped child's leaf keys) — those
// rows are already dispatched and must not be marked queue-owned.
func (s *TaskStore) SetResourceKeys(ctx context.Context, taskID string, resourceKeys []string) error {
	keysJSON, err := json.Marshal(resourceKeys)
	if err != nil {
		return fmt.Errorf("marshal resource keys: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE tasks SET resource_keys_json=?, updated_at=? WHERE task_id=?`,
		string(keysJSON), s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set resource keys: %w", err)
	}
	return nil
}

// SetPriority changes a task's queue priority. Only meaningful before the
// task finishes; the board and scheduler read it on their next tick.
func (s *TaskStore) SetPriority(ctx context.Context, taskID string, priority int) error {
	if priority < PriorityHigh || priority > PriorityLow {
		return fmt.Errorf("priority %d out of range", priority)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET priority=?, updated_at=? WHERE task_id=?`,
		priority, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set priority: %w", err)
	}
	return nil
}

// SetSeq sets the manual (drag) ordering value. 0 clears it back to pure
// priority/FIFO placement.
func (s *TaskStore) SetSeq(ctx context.Context, taskID string, seq int64) error {
	if seq < 0 {
		return fmt.Errorf("seq must be >= 0")
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET seq=?, updated_at=? WHERE task_id=?`,
		seq, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set seq: %w", err)
	}
	return nil
}

// SetSessionID links a task to a panel conversation after the fact (session
// asks learn the task id only once the engine returns it).
func (s *TaskStore) SetSessionID(ctx context.Context, taskID, sessionID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET session_id=?, updated_at=? WHERE task_id=?`,
		sessionID, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set session id: %w", err)
	}
	return nil
}

// SetAgentSessionID persists the adapter conversation handle for the task
// (breakpoint mooring; see docs/design/routing-and-scheduling.md). Written every round as the session evolves and
// cleared when the run ends, so a task that is interrupted mid-flight
// resumes its agent session while a finished one never drags a dead handle
// into a re-run.
func (s *TaskStore) SetAgentSessionID(ctx context.Context, taskID, sessionID string) error {
	return s.SetAgentSession(ctx, taskID, sessionID, "", "")
}

// SetAgentSession writes the handle together with the node and adapter that
// minted it. The executor passes its own id and the adapter file that ran;
// a delegator learning a remote session from a task_result passes through
// the reported pair — which is what lets a later re-dispatch offer
// ResumeSessionID only to a run that can actually consume it.
func (s *TaskStore) SetAgentSession(ctx context.Context, taskID, sessionID, node, adapter string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET agent_session_id=?, agent_session_node=?, agent_session_adapter=?, updated_at=? WHERE task_id=?`,
		sessionID, node, adapter, s.now(), taskID)
	if err != nil {
		return fmt.Errorf("set agent session: %w", err)
	}
	return nil
}

// ListReady returns every task waiting for the local queue scheduler: queued
// and marked scheduled. Ordering happens in the scheduler's policy, not here.
func (s *TaskStore) ListReady(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE state = ? AND scheduled = 1`, StateQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// ListReadySummaries is the scheduler's polling projection: the six columns a
// ReadyTask actually reads, not the forty-odd of a full row. The queue poll
// used to drag spec_json/intent/result_json blobs through the wire for every
// queued task every 400ms–2s; a 100KB spec now stays on disk until the task
// is claimed and the runner loads it for real.
func (s *TaskStore) ListReadySummaries(ctx context.Context) ([]queue.ReadyTask, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, project, priority, seq, created_at, resource_keys_json, work_dir,
			CASE WHEN json_valid(spec_json)
				 THEN COALESCE(json_extract(spec_json, '$.node'), '') ELSE '' END,
         COALESCE(plan_id, ''),
         CASE WHEN json_valid(resource_json) THEN COALESCE(json_extract(resource_json, '$.critical_path_rank'), 0) ELSE 0 END
		 FROM tasks WHERE state = ? AND scheduled = 1`, StateQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []queue.ReadyTask
	for rows.Next() {
		var t queue.ReadyTask
		var keysJSON, workDir sql.NullString
		// work_dir is nullable: a row enqueued before a work directory was
		// pinned (or written by an older build) carries NULL, and scanning it
		// into a string failed the whole ready set — which stops the queue
		// scheduler outright, since it treats "cannot list" as "nothing to run".
		if err := rows.Scan(&t.ID, &t.Project, &t.Priority, &t.Seq, &t.CreatedAt, &keysJSON, &workDir, &t.Pin, &t.PlanID, &t.CriticalPathRank); err != nil {
			return nil, err
		}
		t.WorkDir = workDir.String
		if keysJSON.Valid {
			_ = json.Unmarshal([]byte(keysJSON.String), &t.ResourceKeys)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ClaimLocal moves a queued task to dispatched-to-self for the queue
// scheduler. Unlike Dispatch it does not require the caller to already own
// the task: scheduled tasks are a node-local pool any running scheduler
// instance may adopt (e.g. after a panel restart left them queued). The
// state-guarded UPDATE is the race arbiter — exactly one claimant wins.
func (s *TaskStore) ClaimLocal(ctx context.Context, taskID, node string, capacity ...int) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if len(capacity) > 0 && capacity[0] > 0 {
			n, err := countExecutionSlots(ctx, tx, node)
			if err != nil {
				return err
			}
			if n >= capacity[0] {
				return ErrConflict
			}
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, owner_node=?, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=?`,
			StateDispatched, node, now, taskID, StateQueued)
		if err != nil {
			return fmt.Errorf("claim task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s not queued (claimed concurrently)", ErrConflict, taskID)
		}
		return s.recordEventTx(ctx, tx, taskID, EvDelegate, map[string]any{"target": node, "by": "queue"})
	})
}

// ReclaimClaimed moves a queued row this node owns back to dispatched.
//
// The queue scheduler's claim→run window is one goroutine (ClaimLocal →
// runScheduled → Accept). Task recovery can land inside that window: its
// dispatched → queued branch moves the row back under the runner, and the
// runner's run() refuses a row that is not in a runnable state ("cannot run
// task in state queued") — the task is then lost, which is exactly what
// recovery was supposed to prevent.
//
// The claim is still ours — the scheduler's resource-key registry holds the
// task's keys for the run's duration, so no other runner can take it — so
// the row is restored to the state the run expects instead of being dropped.
//
// The guard is the same shape ClaimLocal uses, plus the owner: state=queued
// AND owner=this node. A row owned by someone else is never touched, and a
// row this node does not own cannot be stolen by the reclaim.
func (s *TaskStore) ReclaimClaimed(ctx context.Context, taskID, node string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE tasks SET state=?, state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=? AND owner_node=?`,
			StateDispatched, now, taskID, StateQueued, node)
		if err != nil {
			return fmt.Errorf("reclaim task: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s not queued for %s", ErrConflict, taskID, node)
		}
		return s.recordEventTx(ctx, tx, taskID, EvDelegate, map[string]any{"target": node, "by": "queue-reclaim"})
	})
}

// leaseExpiredReason composes the failure reason for a lease that ran out.
//
// A bare "lease expired" hides the one fact worth having afterwards: what the
// run was doing when it ran out. A wedged adapter and a slow-but-alive one
// leave the same row behind, and the only place that difference was ever
// written down is the task's own progress notes — the silence heartbeat names
// how long it had been quiet, a tool note names the step it reached. Folding
// the newest one into the reason makes the failure readable in the result
// digest, the CLI and the board without opening the event timeline.
func (s *TaskStore) leaseExpiredReason(ctx context.Context, taskID string) string {
	const base = "lease expired"
	note := s.lastProgressNote(ctx, taskID)
	if note == "" {
		return base
	}
	return base + " (last activity: " + note + ")"
}

// lastProgressNote returns the newest progress note recorded for a task, or ""
// when it never emitted one (a task that died before its adapter started).
func (s *TaskStore) lastProgressNote(ctx context.Context, taskID string) string {
	var data string
	err := s.db.QueryRowContext(ctx,
		`SELECT data_json FROM task_events
		 WHERE task_id = ? AND type = 'progress' AND data_json IS NOT NULL
		 ORDER BY ts DESC, id DESC LIMIT 1`, taskID).Scan(&data)
	if err != nil {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal([]byte(data), &payload) != nil {
		return ""
	}
	note, _ := payload["note"].(string)
	return clipRunes(strings.TrimSpace(note), leaseNoteLimit)
}

// leaseNoteLimit caps the folded note: the reason rides into every digest that
// shows a failure, and an adapter note is a status line, not a report.
const leaseNoteLimit = 120

// ExpiredRow is one active row whose lease or absolute deadline has lapsed.
// The scan returns it without acting so the caller can first release whatever
// execution resources the row still holds — a local agent subprocess, a
// parked-context reservation, a downstream executor still burning tokens —
// before SettleExpired decides the row's fate.
type ExpiredRow struct {
	TaskID string
	State  string
	Owner  string
	// AttemptID is the dispensation whose lease lapsed — the settle-time
	// downstream cancel carries it so a copy already superseded by a newer
	// delegation survives the kill order.
	AttemptID string
	// Deadline marks an absolute-lifetime expiry (DTN bound; see docs/protocol.md): those
	// settle terminally regardless of retry budget — the bundle outlived
	// its lifetime and re-running cannot extend it.
	Deadline bool
	// Rerouted is the settle outcome: the row re-queued for another run
	// rather than recording a terminal verdict.
	Rerouted bool
}

// Expiry outcomes reported by SettleExpired.
const (
	ExpiryFailed   = "failed"   // terminal verdict recorded on the row
	ExpiryRerouted = "rerouted" // re-queued under a fresh attempt
	ExpirySkipped  = "skipped"  // a concurrent transition settled it first
)

// ScanExpired returns every active row past its lease or absolute deadline.
// review is deliberately absent from the lease scan: a task paused for human
// analysis has no deadline pressure, and the monitor must never kill it out
// from under the reviewer (P1-8).
func (s *TaskStore) ScanExpired(ctx context.Context) ([]ExpiredRow, error) {
	now := s.now()
	// A row whose lease AND deadline both lapsed appears twice — once per
	// arm. Deadline rows sort first so the absolute bound always settles
	// before the recoverable lease path can re-queue the task past its own
	// lifetime; the surviving lease entry then skips on the moved state.
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, state, owner_node, attempt_id, 0 AS is_deadline FROM tasks
		 WHERE lease_expires_at > 0 AND lease_expires_at < ?
		   AND state IN ('dispatched','waiting_context','running')
		 UNION ALL
		 SELECT task_id, state, owner_node, attempt_id, 1 FROM tasks
		 WHERE deadline_unix > 0 AND deadline_unix < ?
		   AND state IN ('submitted','queued','dispatched','waiting_context','running')
		 ORDER BY is_deadline DESC`,
		now, now)
	if err != nil {
		return nil, fmt.Errorf("scan expired: %w", err)
	}
	var out []ExpiredRow
	for rows.Next() {
		var r ExpiredRow
		var deadline int
		if err := rows.Scan(&r.TaskID, &r.State, &r.Owner, &r.AttemptID, &deadline); err != nil {
			rows.Close()
			return nil, err
		}
		r.Deadline = deadline != 0
		out = append(out, r)
	}
	rows.Close()
	return out, rows.Err()
}

// SettleExpired gives one scanned row its expiry verdict.
//
// A deadline expiry is terminal outright: the task's lifetime is over and no
// re-queue can extend it (running rows fail like a lease so the monitor kills
// the subprocess; anything earlier is marked expired — the distinction the
// 'expired' state exists to carry).
//
// A lease expiry means the supervising executor stopped renewing — process
// dead, link partitioned, supervisor goroutine lost — while the work itself
// was never adjudicated. With retry budget left the row re-queues under a
// fresh attempt so the scheduler re-decides where it runs: a dead executor's
// task re-routes to a live peer instead of dying on the lease; a self-owned
// run re-runs locally and can resume its minted session. The persisted retry
// budget bounds the loop — once spent, the row fails exactly as before.
func (s *TaskStore) SettleExpired(ctx context.Context, r ExpiredRow, selfNode string) (string, error) {
	t, err := s.Get(ctx, r.TaskID)
	if err != nil {
		return ExpirySkipped, nil // the row is gone — nothing left to settle
	}
	if t.State != r.State || Terminal(t.State) {
		return ExpirySkipped, nil // a concurrent transition moved it on
	}
	// The deadline wins over the lease whenever it is past — a lease-only
	// scan entry must not re-queue a task whose absolute lifetime already
	// ran out, and a deadline stamped between scan and settle binds anyway.
	// It is also task-scoped: the fresh row's own column is re-evaluated, so
	// an attempt that rotated after the scan still dies when its time ran out.
	deadline := r.Deadline || (t.DeadlineUnix > 0 && t.DeadlineUnix < s.now())
	if deadline {
		if err := s.finishExpired(ctx, t, true, "deadline exceeded"); err != nil {
			if errors.Is(err, ErrConflict) {
				return ExpirySkipped, nil
			}
			return ExpirySkipped, err
		}
		return ExpiryFailed, nil
	}
	// The lease evidence, by contrast, is dispensation-scoped: it convicts
	// the scanned attempt only. A row that rotated between scan and settle
	// holds a fresh custody whose own lease is alive — re-queueing or
	// failing it on A's verdict would kill a run we never proved dead; its
	// own scan row will judge it.
	if r.AttemptID != "" && t.AttemptID != r.AttemptID {
		return ExpirySkipped, nil
	}
	hard, herr := s.HardRetries(ctx, r.TaskID)
	if herr != nil {
		s.logger.Warn("expiry settle: retry count failed", "task", r.TaskID, "err", herr)
	}
	if herr == nil && hard < maxPersistedRetries {
		if err := s.requeueExpiredRun(ctx, t, selfNode); err != nil {
			if errors.Is(err, ErrConflict) {
				return ExpirySkipped, nil // an accept/result landed mid-settle
			}
			return ExpirySkipped, err
		}
		s.logger.Info("task lease expired — re-queued for re-route", "task", r.TaskID, "prev_owner", t.OwnerNode)
		return ExpiryRerouted, nil
	}
	// The monitor acts on behalf of the lease holder regardless of the stored
	// owner (a crashed process may no longer hold it). The verdict still binds
	// the scanned attempt — a row rotated in the Get→fail gap is fresh custody.
	if err := s.finishExpired(ctx, t, false, s.leaseExpiredReason(ctx, r.TaskID)); err != nil {
		if errors.Is(err, ErrConflict) {
			return ExpirySkipped, nil
		}
		return ExpirySkipped, err
	}
	s.logger.Info("task failed by timeout", "task", r.TaskID)
	return ExpiryFailed, nil
}

// finishExpired commits the timeout and its audit event only while the expiry
// is still true. A renewal between Get and UPDATE wins against a lease scan;
// an absolute deadline remains independent of the renewed lease.
func (s *TaskStore) finishExpired(ctx context.Context, t Task, deadline bool, reason string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		state, event := StateFailed, EvResult
		data := map[string]any{"failed": reason}
		predicate := `lease_expires_at > 0 AND lease_expires_at < ?`
		if deadline {
			predicate = `deadline_unix > 0 AND deadline_unix < ?`
			if t.State != StateRunning {
				state, event = StateExpired, EvExpire
				data = map[string]any{"reason": reason}
			}
		}
		body, err := json.Marshal(data)
		if err != nil {
			return err
		}
		var result any = string(body)
		if state == StateExpired {
			result = nil // expiration preserves any previously stored work
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?, result_json=COALESCE(?,result_json), lease_expires_at=NULL,
			state_version=state_version+1, updated_at=?
			WHERE task_id=? AND state=? AND owner_node=? AND attempt_id=? AND `+predicate,
			state, result, now, t.TaskID, t.State, t.OwnerNode, t.AttemptID, now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrConflict
		}
		return s.recordEventTx(ctx, tx, t.TaskID, event, data)
	})
}

// requeueExpiredRun returns an expired active row to the queue under a fresh
// attempt so the scheduler re-decides where it runs. The attempt rotation is
// the split-brain fence: a partitioned executor's late beats and results keep
// carrying the old attempt and drop as stale, while the cleared delegate
// target and reclaimed owner revoke its executor credentials.
//
// A session handle minted by another node can never be resumed here (or on
// whichever peer the re-run lands), so remote-custody rows drop it; a
// self-owned run keeps its handle so the re-run can resume the checkpoint.
func (s *TaskStore) requeueExpiredRun(ctx context.Context, t Task, selfNode string) error {
	aid, err := util.UUIDv7()
	if err != nil {
		return fmt.Errorf("uuid: %w", err)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// The evicted executor is whoever held custody when the lease
		// lapsed: the recorded owner once accepted, or the dispatch target
		// when the row was still awaiting accept. Recording it on the retry
		// event lets the re-router exclude the node without poisoning the
		// decline trail (a pin targeting it must still be able to wait).
		var prevTarget string
		{
			var data []byte
			if err := tx.QueryRowContext(ctx,
				`SELECT data_json FROM task_events WHERE task_id=? AND type=? ORDER BY id DESC LIMIT 1`,
				t.TaskID, EvDelegate).Scan(&data); err == nil {
				var d struct {
					Target string `json:"target"`
				}
				_ = json.Unmarshal(data, &d)
				prevTarget = d.Target
			}
		}
		evicted := t.OwnerNode
		if evicted == "" || evicted == selfNode {
			evicted = prevTarget
		}
		if evicted == selfNode {
			evicted = ""
		}
		q := `UPDATE tasks SET state=?, owner_node=?, attempt_id=?,
			lease_expires_at=NULL, scheduled=1,
			state_version=state_version+1, updated_at=?`
		args := []any{StateQueued, selfNode, aid, s.now()}
		if t.OwnerNode != selfNode {
			// The columns are NOT NULL — an empty string is the cleared form
			// (SetAgentSession writes "" for absent handles).
			q += `, agent_session_id='', agent_session_node='', agent_session_adapter=''`
		}
		q += ` WHERE task_id=? AND state=? AND owner_node=? AND attempt_id=?
			AND lease_expires_at > 0 AND lease_expires_at < ?
			AND (deadline_unix IS NULL OR deadline_unix <= 0 OR deadline_unix >= ?)`
		args = append(args, t.TaskID, t.State, t.OwnerNode, t.AttemptID, s.now(), s.now())
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("requeue expired run: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: task %s moved during expiry settle", ErrConflict, t.TaskID)
		}
		if err := s.recordEventTx(ctx, tx, t.TaskID, EvRetry,
			map[string]any{"reroute": true, "reason": "lease expired", "executor": evicted}); err != nil {
			return err
		}
		// Clear the dispatch aim: until the scheduler re-dispatches, nobody
		// is the current executor — the lapsed one least of all.
		return s.recordEventTx(ctx, tx, t.TaskID, EvDelegate,
			map[string]any{"target": "", "by": "lease-reroute"})
	})
}

// EvictedExecutors returns the nodes whose custody of this task lapsed — the
// "executor" stamped on each expiry-reroute retry event. The re-router
// excludes them so a task does not get handed straight back to a node that
// already went silent once, while a hard pin (which bypasses scoring) still
// names its own destination.
func (s *TaskStore) EvictedExecutors(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT data_json FROM task_events WHERE task_id=? AND type=? ORDER BY id`,
		taskID, EvRetry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var d struct {
			Reroute  bool   `json:"reroute"`
			Executor string `json:"executor"`
		}
		if json.Unmarshal(data, &d) == nil && d.Reroute && d.Executor != "" {
			out = append(out, d.Executor)
		}
	}
	return out, rows.Err()
}

// ExpireTasks settles every expired row in one shot — the simple path for
// callers that hold no per-task runtime state to release (a fresh process at
// startup owns no running executions). The daemon monitor instead scans,
// settles, then cancels exactly the runs that held the lapsed leases, so a
// dying runner's deferred verdict never beats the settle to the row.
func (s *TaskStore) ExpireTasks(ctx context.Context, selfNode string) ([]ExpiredRow, error) {
	rows, err := s.ScanExpired(ctx)
	if err != nil {
		return nil, err
	}
	var settled []ExpiredRow
	for _, r := range rows {
		outcome, err := s.SettleExpired(ctx, r, selfNode)
		if err != nil {
			s.logger.Warn("expire task", "task", r.TaskID, "err", err)
			continue
		}
		switch outcome {
		case ExpiryRerouted:
			r.Rerouted = true
			s.logger.Info("task re-queued by expiry", "task", r.TaskID)
			settled = append(settled, r)
		case ExpiryFailed:
			if r.Deadline {
				s.logger.Info("task expired by deadline", "task", r.TaskID)
			}
			settled = append(settled, r)
		}
		// ExpirySkipped rows are reported as unsettled — nothing acted on them.
	}
	return settled, nil
}

// DeleteTerminal drops a row that reached a closed verdict
// (done/failed/cancelled/expired). It exists for one purpose: an expiry
// re-route can land back on a node whose stale copy of the task already
// closed — replace the dead row so the fresh attempt can run. Active and
// review-parked rows refuse: a live execution or a pending human decision
// owns the identity. The task_events audit trail is keyed by task_id and is
// deliberately left in place — it keeps the previous attempt's history under
// the same id.
func (s *TaskStore) DeleteTerminal(ctx context.Context, taskID string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM tasks WHERE task_id=? AND state IN ('done','failed','cancelled','expired')`,
		taskID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: task %s not in a closed state", ErrConflict, taskID)
	}
	return nil
}

// MarkExpired moves a non-terminal task straight to expired, bypassing the
// ordinary transition table: a deadline reached while dispatched or queued is
// not a failure of the work, it is the bundle's lifetime ending — the
// distinction the 'expired' state exists to carry.
func (s *TaskStore) MarkExpired(ctx context.Context, taskID, reason string) error {
	return s.MarkExpiredAttempt(ctx, taskID, "", reason)
}

// MarkExpiredAttempt is MarkExpired bound to one dispensation: a parked-custody
// expiry (outbox TTL, a bundle that fails verification) convicts the attempt
// that custody was taken on — a row that rotated since is a fresh custody the
// stale verdict must not kill. An empty attempt degenerates to MarkExpired.
func (s *TaskStore) MarkExpiredAttempt(ctx context.Context, taskID, attemptID, reason string) error {
	q := `UPDATE tasks SET state='expired', lease_expires_at=NULL, updated_at=?
		 WHERE task_id=? AND state NOT IN ('done','failed','cancelled','expired')`
	args := []any{s.now(), taskID}
	if attemptID != "" {
		q += ` AND attempt_id=?`
		args = append(args, attemptID)
	}
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	return s.recordEvent(ctx, taskID, "expired", map[string]any{"reason": reason})
}

// ForceFail fails an active task regardless of owner. Used by the timeout
// monitor and restart recovery when the owner may be gone.
func (s *TaskStore) ForceFail(ctx context.Context, taskID, reason string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if Terminal(cur.State) {
		return nil
	}
	// Guarded by both state and owner (applyCAS, not apply): a task that a
	// concurrent transition already closed must not be overwritten back to
	// failed. Owner matches the value just read, so only a concurrent owner
	// change (which means someone else is actively working the task) loses.
	if err := s.applyCAS(ctx, taskID, cur.State, StateFailed, cur.OwnerNode, cur.AttemptID, EvResult,
		map[string]any{"failed": reason}, map[string]any{"failed": reason}); err != nil {
		if errors.Is(err, ErrConflict) {
			if after, gerr := s.Get(ctx, taskID); gerr == nil && Terminal(after.State) {
				return nil // already closed concurrently; nothing to force
			}
		}
		return err
	}
	return nil
}

// ForceFailAttempt is the dispensation-scoped form of ForceFail: the admin
// verdict (a context fetch declined, an artifact push gone bad) stands down
// only the attempt it was raised against. A row that rotated past that
// attempt mid-wait keeps its fresh dispensation; an empty attemptID
// degenerates to ordinary ForceFail semantics for pre-attempt rows.
func (s *TaskStore) ForceFailAttempt(ctx context.Context, taskID, attemptID, reason string) error {
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if Terminal(cur.State) {
		return nil
	}
	if attemptID != "" && cur.AttemptID != attemptID {
		return nil // the dispensation this verdict belonged to is already gone
	}
	if err := s.applyCAS(ctx, taskID, cur.State, StateFailed, cur.OwnerNode, cur.AttemptID, EvResult,
		map[string]any{"failed": reason}, map[string]any{"failed": reason}); err != nil {
		if errors.Is(err, ErrConflict) {
			if after, gerr := s.Get(ctx, taskID); gerr == nil && Terminal(after.State) {
				return nil
			}
		}
		return err
	}
	return nil
}

// Recover normalizes tasks left in an active state by a previous process
// instance. Running/waiting_context rows carrying a session checkpoint minted
// on this node return to queued — the retry's session affinity resumes the
// same agent conversation, so a daemon restart costs a re-dispatch instead of
// the whole interrupted exploration. The remainder become failed (execution
// was interrupted and nothing consumable survived); dispatched/submitted
// return to queued for re-dispatch. Returns the number of tasks touched.
//
// review is deliberately excluded: a task parked for human sign-off has no
// executing process to lose, so a restart must not discard the queue of things
// waiting on a person — every other path in this file protects that invariant
// (CompleteFromRemote / FailFromRemote / ReviewFromRemote return early on
// StateReview, ExpireTasks excludes it), and Recover runs unconditionally on
// every daemon start. The interrupted rows also keep their result_json so the
// evidence of what ran survives, and each transition is written to the audit
// chain rather than mutating state_version silently.
//
// selfNode is this node's runtime identity — it gates the resume predicate
// because an agent session handle is only consumable on the node whose
// adapter minted it: a checkpoint learned from a peer (agent_session_node =
// env.From) must still take the interrupted path rather than queuing a run
// that cannot resume.
//
// Resume is only safe HERE, at startup: the node-identity lock proves the
// previous executor process is gone before Recover runs, so no zombie runner
// can race the requeued clone. The mid-life twin (FailStaleLeaseless) cannot
// make that assumption and keeps failing.
func (s *TaskStore) Recover(ctx context.Context, selfNode string) (int, error) {
	var failed, requeued int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		// Every batch is gated on owner_node = self: custody, not just state.
		// A running row owned by another node is a delegated-out execution
		// this process only tracks — the remote run survives this restart,
		// and its result lands through the relay. Killing it here (observed
		// live: a node2-pinned run marked interrupted while node2 was
		// executing it) reports a verdict the executor never gave.
		n, err := s.recoverBatchTx(ctx, tx, []string{StateRunning, StateWaitingCtx}, StateQueued, "resumed",
			`AND owner_node = ?
			 AND agent_session_id IS NOT NULL AND agent_session_id != ''
			 AND (agent_session_node IS NULL OR agent_session_node = '' OR agent_session_node = ?)`,
			selfNode, selfNode)
		if err != nil {
			return fmt.Errorf("recover resumable tasks: %w", err)
		}
		requeued += n
		n, err = s.recoverBatchTx(ctx, tx, []string{StateRunning, StateWaitingCtx}, StateFailed, "interrupted",
			`AND owner_node = ?`, selfNode)
		if err != nil {
			return fmt.Errorf("recover active tasks: %w", err)
		}
		failed = n
		// Rows parked in task_outbox are NOT requeued: their custody is the
		// parked bundle itself, delivered by the flush on the peer's next
		// connect — moving them to queued would double-hand them (outbox +
		// scheduler racing to forward). Sent-but-unaccepted forwards ARE
		// requeued — the queue re-runs forwardScheduled, the resend dedups
		// on the peer's task_id, and the orphan sweep is the reaper for a
		// delivery that truly never lands (same policy the mid-life
		// RequeueStaleClaims applies).
		n, err = s.recoverBatchTx(ctx, tx, []string{StateDispatched}, StateQueued, "requeued",
			`AND NOT EXISTS (SELECT 1 FROM task_outbox o WHERE o.task_id = tasks.task_id)`)
		if err != nil {
			return fmt.Errorf("recover dispatched tasks: %w", err)
		}
		requeued += n
		// An unreleased plan stage also sits in submitted, but it is scheduled
		// and held back by its dependency graph: moving it to queued would hand
		// it to ListReady (queued + scheduled=1), which runs it immediately on
		// NULL inputs ahead of its predecessors. Its plan stays in PendingPlans
		// and the sweep releases it — or fails it — exactly as if the restart
		// never happened. Non-plan submitted rows are unscheduled asks awaiting
		// a first dispatch, so they requeue safely.
		// remote = 0 is the trust-admission boundary: an inbound delegate
		// that died between CreateWithID(remote=true) and admitDelegate was
		// never admitted, and requeueing it here would run/forward it with
		// the accept policy bypassed. The mid-life sweep
		// (CancelStaleRemoteSubmits) terminalizes those instead.
		n, err = s.recoverBatchTx(ctx, tx, []string{StateSubmitted}, StateQueued, "requeued",
			`AND (plan_id IS NULL OR plan_id = '') AND remote = 0`)
		if err != nil {
			return fmt.Errorf("recover submitted tasks: %w", err)
		}
		requeued += n
		return nil
	})
	if err != nil {
		return 0, err
	}
	s.logger.Info("task recovery", "failed", failed, "requeued", requeued)
	return failed + requeued, nil
}

// RequeueStaleSubmitted is Recover's submitted branch narrowed to rows that
// sat untouched past cutoff — the mid-life backstop for the startup pass. A
// submitted row still moves while its submitter lives (create → route →
// dispatch all write it); one whose process died between create and dispatch
// stays visible to nobody until the next restart (observed: a panda ask
// killed mid-route left a row parked for hours — scheduled=0, no plan, no
// route event). Requeueing stamps scheduled=1 so ListReady picks the work up
// exactly like a post-restart recovery, and the cutoff keeps a healthy
// submit — whose routing prep is seconds, not minutes — out of the batch.
// remote=0 is deliberate: an inbound delegate that died mid-admission must
// not be slipped past the trust-zone review gate by a requeue — it is
// cancelled instead (CancelStaleRemoteSubmits) and the delegator re-routes
// on its own timeout.
func (s *TaskStore) RequeueStaleSubmitted(ctx context.Context, cutoff int64) (int, error) {
	var n int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = s.recoverBatchTx(ctx, tx, []string{StateSubmitted}, StateQueued, "requeued",
			`AND remote = 0 AND (plan_id IS NULL OR plan_id = '') AND updated_at < ?
				AND NOT EXISTS (SELECT 1 FROM task_outbox o WHERE o.task_id = tasks.task_id)`, cutoff)
		return err
	})
	return n, err
}

// CancelStaleRemoteSubmits terminalizes the remote half of the submitted
// stranding class: an inbound delegate whose handler died between row
// creation and its admission outcome (dispatch, forward, decline, or the
// trust-zone review park) can never legitimately resume here — the delegator
// is already timing the wait on its own copy and will re-route when it
// expires. Requeueing instead would run work the admission gate never
// admitted, so the verdict is cancelled: honest, terminal, and visible in
// the audit chain.
func (s *TaskStore) CancelStaleRemoteSubmits(ctx context.Context, cutoff int64) (int, error) {
	var n int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = s.recoverBatchTx(ctx, tx, []string{StateSubmitted}, StateCancelled, "cancelled",
			`AND remote = 1 AND (plan_id IS NULL OR plan_id = '') AND updated_at < ?
				AND NOT EXISTS (SELECT 1 FROM task_outbox o WHERE o.task_id = tasks.task_id)`, cutoff)
		return err
	})
	return n, err
}

// RequeueStaleClaims requeues dispatched rows this node claimed for the
// local queue scheduler and never accepted — the claim-orphan class. The
// claim→run window is one goroutine (ClaimLocal → runScheduled → Accept),
// so a row still dispatched, self-owned, lease-free and untouched past the
// cutoff is a claim whose process died before the run began: ExpireTasks
// never sees it (lease_expires_at IS NULL), ListReady never sees it (state
// moved off queued), and Recover only runs at restart. Same guard set as
// the submitted requeue plus the outbox custody exclusion — a parked
// forward's delivery is owed by the flush, not the scheduler.
func (s *TaskStore) RequeueStaleClaims(ctx context.Context, owner string, cutoff int64) (int, error) {
	var n int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = s.recoverBatchTx(ctx, tx, []string{StateDispatched}, StateQueued, "requeued",
			`AND owner_node = ? AND lease_expires_at IS NULL
				AND COALESCE(deadline_unix,0) = 0 AND updated_at < ?
				AND NOT EXISTS (SELECT 1 FROM task_outbox o WHERE o.task_id = tasks.task_id)`,
			owner, cutoff)
		return err
	})
	return n, err
}

// FailStaleLeaseless fails running rows owned by this node that carry no
// lease and no deadline — Recover's "interrupted" verdict applied mid-life.
// renewLease stamps a lease the moment a run starts and keeps stamping it
// (each stamp bumps updated_at), so a self-owned running row with a NULL
// lease untouched this long is an execution whose supervisor died before
// the first renewal — and the lease-expiry path that normally reaps runs
// requires lease_expires_at > 0, so nothing else ever engages.
// waiting_context stays out: a context pull can legitimately outlast the
// window while the delegator pushes a large snapshot, and the wait's bound
// is the delegation's own lease/outbox machinery, not this sweep. Lease-
// exempt DTN runs carry deadline_unix and are excluded; remote-executed
// copies are owned by their executor and never match owner.
func (s *TaskStore) FailStaleLeaseless(ctx context.Context, owner string, cutoff int64) (int, error) {
	var n int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = s.recoverBatchTx(ctx, tx, []string{StateRunning}, StateFailed, "interrupted",
			`AND owner_node = ? AND lease_expires_at IS NULL
				AND COALESCE(deadline_unix,0) = 0 AND updated_at < ?`,
			owner, cutoff)
		return err
	})
	return n, err
}

// recoverBatchTx moves every task in one of from's states to to, clearing the
// lease and appending an EvRecover event per task so the audit chain stays
// complete. It leaves result_json untouched. extraWhere carries the batch's
// exclusion predicate (parked outbox custody, unreleased plan stages).
//
// Every requeued row is stamped scheduled=1: queued without it is invisible
// to ListReady, so a dispatch that restarted mid-flight would otherwise park
// in a queue no scheduler ever reads — the stranded "went away but nobody
// did it" class. The failed batch keeps scheduled untouched (a dead row has
// no claim to a queue slot until a human or a retry re-arms it).
func (s *TaskStore) recoverBatchTx(ctx context.Context, tx *sql.Tx, from []string, to, disposition, extraWhere string, extraArgs ...any) (int, error) {
	ph := make([]string, len(from))
	args := make([]any, 0, len(from))
	for i, st := range from {
		ph[i] = "?"
		args = append(args, st)
	}
	args = append(args, extraArgs...)
	query := `SELECT task_id, state FROM tasks WHERE state IN (` + strings.Join(ph, ",") + `)`
	if extraWhere != "" {
		query += " " + extraWhere
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	type row struct{ id, state string }
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.state); err != nil {
			rows.Close()
			return 0, err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	now := s.now()
	requeue := to == StateQueued
	for _, r := range found {
		set := `UPDATE tasks SET state=?, state_version=state_version+1, updated_at=?,
			lease_expires_at=NULL WHERE task_id=?`
		if requeue {
			// scheduled=1 is what makes the requeue real — an unscheduled
			// queued row is one ListReady will never select.
			set = `UPDATE tasks SET state=?, scheduled=1, state_version=state_version+1, updated_at=?,
				lease_expires_at=NULL WHERE task_id=?`
		}
		if _, err := tx.ExecContext(ctx, set, to, now, r.id); err != nil {
			return 0, err
		}
		// The failure's cause rides the recover event itself: the re-push
		// and fold readers build their payload from the result trail, and
		// without a reason they synthesized "task is failed" — the
		// delegator saw a generic failure while the executor's own log said
		// "interrupted" (observed live: killing the Pi mid-bench surfaced
		// as "task is failed" on the Mac). The row's result_json is
		// deliberately left untouched (the evidence of what ran), and a
		// separate EvResult would steal the "recover is the last event"
		// invariant the audit chain keeps — so the reason is a `failed`
		// field on the recover event, the same key every other failure
		// writer uses.
		ev := map[string]any{"from": r.state, "to": to, "disposition": disposition}
		if to == StateFailed {
			ev["failed"] = disposition
		}
		if err := s.recordEventTx(ctx, tx, r.id, EvRecover, ev); err != nil {
			return 0, err
		}
	}
	return len(found), nil
}

// Cancel marks a task cancelled if it is still active. Cancellation is the
// one transition the parent may force regardless of lease ownership, to
// support cascade from a cancelled parent — but it still must be a legal move
// per the state machine, so a stale caller cannot force a task into a state
// the table does not allow. Callers authorizing the *source* of the cancel do
// so upstream (see Core.handleCancel).
//
// The pre-check and the guarded UPDATE below are not atomic, so a cancel can
// race the execute loop's own transitions (dispatched→running on accept,
// queued→dispatched on re-dispatch). A zero-row update used to fail with
// ErrConflict right there — silently dropping a cancel that was fully legal a
// millisecond later and letting the task run to completion under nodes that
// believed it cancelled (the cancel-propagation CI flake). Instead, re-read
// and retry: a task that reached a terminal state wins (done keeps its
// recorded result, a concurrent cancel is idempotent success); a task that
// merely moved between active states is still cancellable, and the loop lands
// the cancel on the fresh state.
func (s *TaskStore) Cancel(ctx context.Context, taskID string) error {
	_, err := s.cancelUnsettled(ctx, taskID)
	return err
}

func (s *TaskStore) cancelUnsettled(ctx context.Context, taskID string) (bool, error) {
	for attempt := 0; attempt < 5; attempt++ {
		cur, err := s.Get(ctx, taskID)
		if err != nil {
			return false, err
		}
		if Terminal(cur.State) {
			return false, nil // already done/cancelled/expired
		}
		if cur.State == StateFailed {
			events, err := s.Events(ctx, taskID)
			if err != nil {
				return false, err
			}
			if !RecoveryPending(events) {
				return false, nil // preserve the settled error and its cause
			}
		}
		if !CanTransition(cur.State, StateCancelled) {
			return false, fmt.Errorf("%w: %s -> %s", ErrIllegal, cur.State, StateCancelled)
		}
		// Guarded UPDATE (P1-4): a concurrent Complete between the pre-check and
		// this write must win — overwriting done back to cancelled would lose the
		// recorded result.
		conflicted := false
		if err := s.withTx(ctx, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state=?, state_version=state_version+1, updated_at=?
				WHERE task_id=? AND state=?`,
				StateCancelled, s.now(), taskID, cur.State)
			if err != nil {
				return fmt.Errorf("cancel task: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				conflicted = true // state moved under us; retry with fresh state
				return nil
			}
			return s.recordEventTx(ctx, tx, taskID, EvCancel, map[string]any{"from": cur.State})
		}); err != nil {
			return false, err
		}
		if !conflicted {
			return true, nil
		}
	}
	return false, fmt.Errorf("%w: task %s cancelled concurrently", ErrConflict, taskID)
}

// CancelCascade cancels taskID and every descendant. Descendants are found by
// parent_id links; the walk recurses so multi-level trees behave. A visited set
// guards against a parent_id cycle, which would otherwise recurse forever. When
// the cancelled row is a plan stage, its sibling stages are cancelled too —
// stages carry no parent_id, so without the plan sweep a stage cancel would
// strand the rest of the plan mid-flight, blocked stages waiting forever on
// predecessors that can now never complete. The returned slice lists the tasks
// actually transitioned to cancelled — already-terminal tasks are skipped, not
// included.
func (s *TaskStore) CancelCascade(ctx context.Context, taskID string) ([]string, error) {
	var cancelled []string
	visited := make(map[string]bool)
	if err := s.cancelCascade(ctx, taskID, visited, &cancelled); err != nil {
		return nil, err
	}
	return cancelled, nil
}

func (s *TaskStore) cancelCascade(ctx context.Context, taskID string, visited map[string]bool, cancelled *[]string) error {
	if visited[taskID] {
		return nil // already walked; a cycle in parent_id must not recurse forever
	}
	visited[taskID] = true
	cur, err := s.Get(ctx, taskID)
	if err != nil {
		return err
	}
	if !Terminal(cur.State) {
		changed, err := s.cancelUnsettled(ctx, taskID)
		if err != nil {
			return err
		}
		if changed {
			*cancelled = append(*cancelled, taskID)
		}
	}
	children, err := s.Children(ctx, taskID)
	if err != nil {
		return err
	}
	for _, c := range children {
		if Terminal(c.State) {
			continue
		}
		if err := s.cancelCascade(ctx, c.TaskID, visited, cancelled); err != nil {
			return err
		}
	}
	// Plan siblings: a stage is the unit of cancellation for its plan — the
	// surviving stages' dependency graph can never resolve once one stage is
	// gone, so they are cancelled wholesale rather than left to linger in
	// submitted until a sweep notices (they never would: the sweep only
	// releases, it does not reap). Only the orchestrating node's local rows are
	// touched; a stage executing remotely unwinds through forwardCancelDownstream.
	if cur.PlanID != "" {
		siblings, err := s.PlanStages(ctx, cur.PlanID)
		if err != nil {
			return err
		}
		for _, sib := range siblings {
			if Terminal(sib.State) || visited[sib.TaskID] {
				continue
			}
			if err := s.cancelCascade(ctx, sib.TaskID, visited, cancelled); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrTaskActive reports a delete attempted on a task that is still executing
// (dispatched / running / waiting_context / review). Those rows must be
// cancelled first: deleting one out from under a live executor would strand
// its result handling and lease renewals against a task that no longer exists.
var ErrTaskActive = errors.New("task is active")

// ErrPlanDependency reports that a finished stage still supplies an active
// successor. A successor may fetch its inputs after it has been queued.
var ErrPlanDependency = errors.New("finished stage still supplies an active plan stage")

// Deletable reports whether a task in state s may be removed from the store:
// anything not yet claimed (submitted/queued) and every terminal state. The
// active states refuse with ErrTaskActive — see Delete.
func Deletable(s string) bool {
	switch s {
	case StateSubmitted, StateQueued,
		StateDone, StateFailed, StateCancelled, StateExpired:
		return true
	}
	return false
}

// Delete removes a task and its whole subtree from the store: the tasks rows,
// their event timelines, delegation metrics and any parked outbox deliveries.
// Only deletable states go (see Deletable); an active task anywhere in the
// subtree refuses with ErrTaskActive so a running executor never has its row
// pulled out from under it — cancel first, then delete. Returns how many task
// rows were removed.
func (s *TaskStore) Delete(ctx context.Context, taskID string) (int, error) {
	var ids []string
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		// Claiming work and creating a child use the same writer lock as
		// finding and deleting the complete subtree.
		rows, err := tx.QueryContext(ctx, `WITH RECURSIVE tree(id) AS (
			SELECT task_id FROM tasks WHERE task_id=?
			UNION SELECT t.task_id FROM tasks t JOIN tree ON t.parent_id=tree.id
		) SELECT t.task_id,t.state,COALESCE(t.plan_id,'') FROM tasks t JOIN tree ON t.task_id=tree.id`, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var producers []string
		for rows.Next() {
			var id, state, planID string
			if err := rows.Scan(&id, &state, &planID); err != nil {
				return err
			}
			if !Deletable(state) {
				return fmt.Errorf("%w: %s is %s — cancel it first", ErrTaskActive, id, state)
			}
			ids = append(ids, id)
			if state == StateDone && planID != "" {
				producers = append(producers, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return sql.ErrNoRows
		}
		for _, id := range producers {
			var needed bool
			err := tx.QueryRowContext(ctx, `WITH RECURSIVE successors(plan_id,stage_id,state) AS (
				SELECT plan_id,stage_id,state FROM tasks WHERE task_id=?
				UNION SELECT t.plan_id,t.stage_id,t.state FROM tasks t JOIN successors s ON t.plan_id=s.plan_id
				WHERE EXISTS(SELECT 1 FROM json_each(CASE WHEN json_valid(t.needs_json) THEN t.needs_json ELSE '[]' END) WHERE value=s.stage_id)
			) SELECT EXISTS(SELECT 1 FROM successors WHERE state NOT IN ('done','failed','cancelled','expired'))`, id).Scan(&needed)
			if err != nil {
				return err
			}
			if needed {
				return ErrPlanDependency
			}
		}
		return deleteTaskRowsTx(ctx, tx, ids)
	}); err != nil {
		return 0, err
	}
	return len(ids), nil
}

// ClearQueue empties the board: every non-terminal task is cancelled first
// (the same local-row semantics as CancelCascade — a remote executor is told
// through the engine's cancel path, not here), then every task row and its
// satellites are deleted in one transaction. Returns how many tasks were
// cancelled and how many rows were deleted.
func (s *TaskStore) ClearQueue(ctx context.Context) (cancelled, deleted int, err error) {
	tasks, err := s.ListByState(ctx, "")
	if err != nil {
		return 0, 0, err
	}
	if len(tasks) == 0 {
		return 0, 0, nil
	}
	for _, t := range tasks {
		if Terminal(t.State) {
			continue
		}
		// Plain Cancel per task (not CancelCascade): the loop already visits
		// every row, so the subtree walk would only repeat work. A cancel that
		// races a concurrent completion is idempotent — terminal states skip.
		if err := s.Cancel(ctx, t.TaskID); err == nil {
			cancelled++
		}
	}
	if err := s.deleteTaskRows(ctx, nil); err != nil {
		return cancelled, 0, err
	}
	return cancelled, len(tasks), nil
}

// deleteTaskRows removes the given task ids (nil = every task) together with
// their satellite rows: event timeline, delegation metrics and any parked
// result outbox deliveries. A parked cancel addresses a remote copy that can
// still be running even after the local row has gone. Keep it until delivered.
// Artifacts and the audit chain are content-addressed history and also stay.
func (s *TaskStore) deleteTaskRows(ctx context.Context, ids []string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return deleteTaskRowsTx(ctx, tx, ids)
	})
}

func deleteTaskRowsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	// Deleting task rows first lets their round snapshots see the task events
	// that still describe the verdict.
	tables := append([]string{"tasks"}, taskSatellites...)
	if ids == nil {
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
				return fmt.Errorf("clear %s: %w", table, err)
			}
		}
		return nil
	}
	for _, id := range ids {
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE task_id = ?", id); err != nil {
				return fmt.Errorf("delete %s from %s: %w", id, table, err)
			}
		}
	}
	return nil
}

// TaskOutboxPending reports whether a parked outbox delivery exists for
// taskID — the "waiting for peer link" sub-state of a dispatched row: the
// task is not running anywhere, it is in this node's custody awaiting the
// target's next connect. Both dispatch (task_outbox) and approval
// (resume_outbox) custody count — a parked resume is the same parked
// delivery from the user's point of view. Callers that render task state
// use it to stop showing "dispatched" for work sitting in a mailbox.
func (s *TaskStore) TaskOutboxPending(ctx context.Context, taskID string) bool {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM task_outbox WHERE task_id = ?) +
		        (SELECT COUNT(*) FROM resume_outbox WHERE task_id = ?)`,
		taskID, taskID).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// Children lists direct children of taskID.
func (s *TaskStore) Children(ctx context.Context, parentID string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE parent_id = ?`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// Idle reports whether the store has no in-flight tasks (running, dispatched,
// or waiting for context). It mirrors Core.Idle so callers that only hold a
// *TaskStore (the web panel) can gate on the same condition without a Core.
func (s *TaskStore) Idle(ctx context.Context) bool {
	for _, state := range []string{StateRunning, StateDispatched, StateWaitingCtx} {
		if tasks, err := s.ListByState(ctx, state); err == nil && len(tasks) > 0 {
			return false
		}
	}
	return true
}

// AmbiguousTaskIDError reports that a task-id prefix matched more than one task.
// It carries the candidates so a CLI can show the user what to disambiguate
// between instead of only saying that it could not decide.
type AmbiguousTaskIDError struct {
	Ref        string
	Candidates []string
}

func (e *AmbiguousTaskIDError) Error() string {
	return fmt.Sprintf("ambiguous task id %s (%d matches)", e.Ref, len(e.Candidates))
}

// resolveCandidates caps how many matches a prefix lookup reports. Three is
// enough to show the user the collision without printing a page of ids.
const resolveCandidates = 3

// ResolveTaskID turns a user-typed task reference into a full task id. An exact
// id is returned unchanged (a full id always wins, so a prefix that happens to
// be another task's whole id is never surprising); otherwise the ref is matched
// as a prefix.
//
// This exists because every listing surface abbreviates a task id to its first
// UUID group — that is the only way a row fits a terminal — and an id a user can
// read but not type is not an id. Prefixes do collide: UUIDv7 puts a millisecond
// timestamp in exactly those leading bytes, so two tasks submitted in the same
// second share the group. That is why the ambiguous case is an error with
// candidates rather than a newest-wins guess: acting on the wrong task is worse
// than asking.
func (s *TaskStore) ResolveTaskID(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", sql.ErrNoRows
	}
	var exact string
	err := s.db.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, ref).Scan(&exact)
	if err == nil {
		return exact, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id FROM tasks WHERE task_id LIKE ? ORDER BY created_at DESC LIMIT ?`,
		ref+"%", resolveCandidates+1)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		found = append(found, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", sql.ErrNoRows
	case 1:
		return found[0], nil
	default:
		if len(found) > resolveCandidates {
			found = found[:resolveCandidates]
		}
		return "", &AmbiguousTaskIDError{Ref: ref, Candidates: found}
	}
}

// RenameProject moves every task from one project name to another and reports how
// many moved. A project's name appears on its tasks as data, so renaming the
// project without renaming them would leave the tasks pointing at a project that
// no longer exists — visible immediately as an empty `panda queue --project`.
func (s *TaskStore) RenameProject(ctx context.Context, oldName, newName string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET project = ? WHERE project = ?`, newName, oldName)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListByState returns tasks filtered by state ("" = all), newest first.
// Callers that display a bounded view should use ListByStateLimit so a long
// task history cannot make one listing read the whole table.
func (s *TaskStore) ListByState(ctx context.Context, state string) ([]Task, error) {
	return s.ListByStateLimit(ctx, state, 0)
}

// ListByStateLimit is ListByState capped at limit rows; limit <= 0 reads the
// full set. The cap exists because a daemon's task table only grows — the
// board/listing surfaces want the newest rows, not the archive.
func (s *TaskStore) ListByStateLimit(ctx context.Context, state string, limit int) ([]Task, error) {
	return s.listTasks(ctx, state, "", "created_at DESC", limit)
}

// ListRecentByState orders by updated_at — the "recent activity" ordering the
// queue board and watch loops sort to client-side anyway — and caps the read.
func (s *TaskStore) ListRecentByState(ctx context.Context, state string, limit int) ([]Task, error) {
	return s.listTasks(ctx, state, "", "updated_at DESC", limit)
}

// ListByProject returns the tasks of one project, newest first. Filtering in
// SQL keeps a project listing from reading every other project's rows.
func (s *TaskStore) ListByProject(ctx context.Context, project string) ([]Task, error) {
	return s.listTasks(ctx, "", project, "created_at DESC", 0)
}

// ListBySession returns the tasks one conversation spawned, newest first. The
// chat's orchestration card reads this: the question is "what did THIS thread
// start, and what is still moving", which neither the state nor the project
// filter can answer — a thread can span states, and a project spans threads.
// Uncapped on purpose: filtering a capped board read would silently drop the
// oldest rows of the very list the card claims is complete, and a single
// thread's task count stays small by construction.
func (s *TaskStore) ListBySession(ctx context.Context, sessionID string) ([]Task, error) {
	if sessionID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE session_id = ? ORDER BY created_at DESC`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// ProjectStateCounts counts tasks grouped by project and state — one GROUP BY
// for the whole listing, so a per-project work summary (the console's project
// cards) does not cost a COUNT query per project row. Only named projects
// appear; tasks outside a project are nobody's summary.
func (s *TaskStore) ProjectStateCounts(ctx context.Context) (map[string]map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project, state, COUNT(*) FROM tasks WHERE project != '' GROUP BY project, state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]int{}
	for rows.Next() {
		var project, state string
		var n int
		if err := rows.Scan(&project, &state, &n); err != nil {
			return nil, err
		}
		if out[project] == nil {
			out[project] = map[string]int{}
		}
		out[project][state] = n
	}
	return out, rows.Err()
}

// ListActive returns the tasks that can still move — everything outside the
// terminal set (done/cancelled/expired). Unlike the archive it is naturally
// small: the completed history a daemon accumulates never enters it, which is
// what makes it the right read for a poll loop watching for stalls.
func (s *TaskStore) ListActive(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+taskColumns+` FROM tasks WHERE state NOT IN (?, ?, ?) ORDER BY created_at DESC`,
		StateDone, StateCancelled, StateExpired)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// CountByState counts tasks filtered by state ("" = all) — the shape
// count-only consumers (status summaries, clear-confirmations) should use
// instead of hydrating every row just to len() it.
func (s *TaskStore) CountByState(ctx context.Context, state string) (int, error) {
	q := `SELECT COUNT(*) FROM tasks`
	var args []any
	if state != "" {
		q += " WHERE state = ?"
		args = append(args, state)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *TaskStore) listTasks(ctx context.Context, state, project, order string, limit int) ([]Task, error) {
	q := `SELECT ` + taskColumns + ` FROM tasks`
	var conds []string
	var args []any
	if state != "" {
		conds = append(conds, "state = ?")
		args = append(args, state)
	}
	if project != "" {
		conds = append(conds, "project = ?")
		args = append(args, project)
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY " + order
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// settledStates are the histories retention may delete: the four states a
// task cannot leave except through a fresh user action. review is excluded —
// it parks for a human and must never age out unseen — and so are the live
// states, which a sweep must not touch regardless of age.
var settledStates = []string{StateDone, StateFailed, StateCancelled, StateExpired}

// retentionSweepBatch bounds one delete transaction. A monolithic first
// sweep of a long-lived daemon — tens of thousands of settled rows — would
// hold the write lock while every other writer queues behind it for the
// full scan. Deleting in batches keeps each transaction short; the sweep's
// hourly cadence re-runs until the backlog is gone.
const retentionSweepBatch = 2000

// taskSatellites are the per-task tables deleted alongside a tasks row: the
// event timeline, routing metrics, and pending task and result deliveries.
// The cancel outbox has its own lifetime because the remote copy can outlive
// this row and still needs the stop signal.
var taskSatellites = []string{
	"task_events", "delegation_metrics", "result_outbox",
	"task_outbox", "artifact_push_outbox", "resume_outbox",
}

// DeleteSettledBefore removes settled tasks (done/failed/cancelled/expired)
// whose updated_at predates cutoff, together with their satellite rows —
// the retention sweep's delete path. Returns the number of task rows removed.
// The delete re-checks state and age inside the transaction, so a task a user
// requeued between batches is never swept out from under them.
func (s *TaskStore) DeleteSettledBefore(ctx context.Context, cutoff int64) (int, error) {
	ph := make([]string, len(settledStates))
	for i := range settledStates {
		ph[i] = "?"
	}
	// An old stage can still supply artifacts to a newer running stage. Keep
	// the graph intact until the entire plan reaches terminal states.
	pred := `state IN (` + strings.Join(ph, ",") + `) AND updated_at < ?
		AND (plan_id='' OR NOT EXISTS(SELECT 1 FROM tasks pending WHERE pending.plan_id=tasks.plan_id
			AND pending.state NOT IN ('done','failed','cancelled','expired')))`
	predArgs := func() []any {
		args := make([]any, 0, len(settledStates)+1)
		for _, st := range settledStates {
			args = append(args, st)
		}
		return append(args, cutoff)
	}
	total := 0
	for {
		rows, err := s.db.QueryContext(ctx,
			`SELECT task_id FROM tasks WHERE `+pred+` LIMIT ?`,
			append(predArgs(), retentionSweepBatch)...)
		if err != nil {
			return total, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return total, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		deleted, err := s.deleteSettledBatch(ctx, ids, pred, predArgs)
		total += deleted
		if err != nil {
			return total, err
		}
		if len(ids) < retentionSweepBatch {
			return total, nil
		}
	}
}

// deleteSettledBatch removes one batch of candidate ids in a single
// transaction. The tasks delete re-asserts the settled/age predicate — a
// task the user requeued (failed is settled until retried) since the select
// does not match its guard and survives, satellites and all.
func (s *TaskStore) deleteSettledBatch(ctx context.Context, ids []string, pred string, predArgs func() []any) (int, error) {
	deleted := 0
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.ExecContext(ctx,
				`DELETE FROM tasks WHERE task_id = ? AND `+pred,
				append([]any{id}, predArgs()...)...)
			if err != nil {
				return fmt.Errorf("delete settled task %s: %w", id, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue // requeued out of the settled set since the select
			}
			for _, table := range taskSatellites {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE task_id = ?", id); err != nil {
					return fmt.Errorf("delete %s from %s: %w", id, table, err)
				}
			}
			deleted++
		}
		return nil
	})
	return deleted, err
}

// TerminalSessionTasksWithoutEvent returns the terminal tasks that are linked
// to a session and lack an event of the given type — the exact set the
// panel's session finalizer turns into assistant turns. The finalizer runs
// every few seconds, and the former shape (load every task row, then load
// every task's full event timeline to look for the marker) re-read a board's
// worth of payloads on every pass, forever: already-summarized tasks never
// leave the terminal set. One NOT EXISTS probe per candidate — over the
// existing task_events(task_id) index — replaces it, and the marker type
// stays the caller's constant (the panel owns it).
//
// The marker is scoped to the attempt it reported (data.attempt_id). A task
// that fails and is retried rotates its attempt id, so the report filed for
// the failed attempt must not silence the one owed for the attempt that
// actually finished — with a task-scoped marker the thread's last word on a
// retried task stayed the stale failure forever. Markers written before the
// field existed carry no attempt id and keep the old reading: one report per
// task, never a second one for a row nobody retried.
func (s *TaskStore) TerminalSessionTasksWithoutEvent(ctx context.Context, typ string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks t
		WHERE t.session_id != '' AND t.state IN (?, ?, ?, ?)
		  AND NOT EXISTS (SELECT 1 FROM task_events e
		                  WHERE e.task_id = t.task_id AND e.type = ?
		                    AND (COALESCE(json_extract(e.data_json, '$.attempt_id'), '') = ''
		                         OR json_extract(e.data_json, '$.attempt_id') = t.attempt_id))
		ORDER BY t.created_at DESC`,
		StateDone, StateFailed, StateCancelled, StateExpired, typ)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return s.scanTasks(rows)
}

// TaskStamp is the minimal per-task triple a change-detection digest needs:
// identity, lifecycle state, and the mutation clock. Pulling the full row for
// this (spec_json, result_json, intent…) would read every task's payload on
// every poll.
type TaskStamp struct {
	ID        string
	State     string
	UpdatedAt int64
}

// TaskStamps lists the digest input for every task — the panel's SSE
// change detector calls this once per poll window instead of scanning the
// full task rows. Ordered by id so the digest is order-stable.
func (s *TaskStore) TaskStamps(ctx context.Context) ([]TaskStamp, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT task_id, state, updated_at FROM tasks ORDER BY task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskStamp
	for rows.Next() {
		var t TaskStamp
		if err := rows.Scan(&t.ID, &t.State, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ExistingTaskIDs reports which of the given ids still have a row — one
// batched IN query instead of a Get per id. The dir-reaping sweep uses it to
// tell orphaned workdirs from live ones without paying a SELECT per dir, and
// the PK index keeps each batch cheap however large the table grows.
// Batches of 500 stay well inside SQLite's bound-variable limit.
func (s *TaskStore) ExistingTaskIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	const batch = 500
	for i := 0; i < len(ids); i += batch {
		j := i + batch
		if j > len(ids) {
			j = len(ids)
		}
		chunk := ids[i:j]
		marks := strings.Repeat("?,", len(chunk))
		args := make([]any, len(chunk))
		for k, id := range chunk {
			args[k] = id
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT task_id FROM tasks WHERE task_id IN (`+marks[:len(marks)-1]+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// Events returns the event timeline for a task, oldest first.
func (s *TaskStore) Events(ctx context.Context, taskID string) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_id, ts, type, data_json, COALESCE(prev_hash, ''), COALESCE(sig, ''), COALESCE(sig_pub, '') FROM task_events
		 WHERE task_id = ? ORDER BY id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.TaskID, &e.TS, &e.Type, &e.DataJSON, &e.PrevHash, &e.Sig, &e.SigPub); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EventsSince returns the events recorded for taskID after the given event
// id, oldest first — the incremental read a poll loop uses to follow a task
// timeline without re-reading it whole. A cursor of 0 reads the full history
// (the same rows Events returns); callers then advance their cursor to the
// last row's ID.
func (s *TaskStore) EventsSince(ctx context.Context, taskID string, afterID int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_id, ts, type, data_json, COALESCE(prev_hash, ''), COALESCE(sig, ''), COALESCE(sig_pub, '') FROM task_events
		 WHERE task_id = ? AND id > ? ORDER BY id ASC`, taskID, afterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.TaskID, &e.TS, &e.Type, &e.DataJSON, &e.PrevHash, &e.Sig, &e.SigPub); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecentEvents returns the newest limit rows for taskID in chronological
// order. The live chat row needs the tail of a long run, not its whole
// history: a 28-minute agent can write thousands of rows, and the full chain
// stays one click away on the task page.
func (s *TaskStore) RecentEvents(ctx context.Context, taskID string, limit int) ([]Event, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_id, ts, type, data_json, COALESCE(prev_hash, ''), COALESCE(sig, ''), COALESCE(sig_pub, '') FROM task_events
		 WHERE task_id = ? ORDER BY id DESC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.TaskID, &e.TS, &e.Type, &e.DataJSON, &e.PrevHash, &e.Sig, &e.SigPub); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// VerifyTaskEventChain verifies the per-task hash chain for taskID: every
// row's prev_hash links correctly, every signature verifies under the key
// this verifier trusts, and no unsigned row follows a signed one. It returns
// nil if the chain is intact, or an error describing the first break.
//
// Two rules bind the signatures to a trust anchor rather than to themselves
// (P2-9 hardening):
//
//   - Expected key: when the store knows this node's identity (the daemon's
//     signing store, or a CLI store built by NewSigningTaskStore), a
//     signature must be BY THAT KEY. Verifying against whatever key a row
//     names would let anyone with DB write access re-sign the whole chain
//     with a keypair of their own — the signature would prove "some key
//     attested this", which is exactly what a forger can arrange.
//   - No gap: once a signed row exists, every later row must be signed, so
//     stripping signatures off the tail of the chain is detected. Rows
//     recorded before this node ever had a key form a legacy unsigned
//     prefix — there is nothing to check them against — but the boundary
//     between the two may not move.
//
// The residual is inherent to an in-DB anchor: a writer who rewrites the
// ENTIRE legacy prefix (or a database that never had a key) leaves nothing
// to contradict, which is why external notarization of the chain head stays
// on the roadmap.
func (s *TaskStore) VerifyTaskEventChain(ctx context.Context, taskID string) error {
	events, err := s.Events(ctx, taskID)
	if err != nil {
		return fmt.Errorf("load events: %w", err)
	}
	s.eventKeyM.RLock()
	expected := ""
	if s.eventPub != nil {
		expected = hex.EncodeToString(s.eventPub)
	}
	s.eventKeyM.RUnlock()

	var prevHash string
	signedSeen := false
	for i, e := range events {
		if e.PrevHash != prevHash {
			return fmt.Errorf("event %d (id=%d) prev_hash mismatch: got %s, want %s",
				i+1, e.ID, e.PrevHash, prevHash)
		}
		h := hashEvent(e.PrevHash, e.TaskID, e.TS, e.Type, e.DataJSON)
		if e.Sig == "" {
			if signedSeen {
				return fmt.Errorf("event %d (id=%d) unsigned after signed events — signature stripped", i+1, e.ID)
			}
		} else {
			if expected != "" && e.SigPub != expected {
				return fmt.Errorf("event %d (id=%d) signed by key %s, want this node's key %s",
					i+1, e.ID, e.SigPub, expected)
			}
			if err := verifyEventSig(e.SigPub, h, e.Sig); err != nil {
				return fmt.Errorf("event %d (id=%d) signature invalid: %w", i+1, e.ID, err)
			}
			signedSeen = true
		}
		prevHash = h
	}
	return nil
}

// verifyEventSig checks a row's signature against the recomputed chain hash
// and the public key the row names. A torn signature block (sig without
// pub, undecodable hex) fails closed — a field can only go missing by
// deletion, which is exactly what verification exists to expose.
func verifyEventSig(sigPub, chainHash, sig string) error {
	pub, err := hex.DecodeString(sigPub)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("bad sig_pub")
	}
	raw, err := hex.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return errors.New("bad sig encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(chainHash), raw) {
		return errors.New("ed25519 verify failed")
	}
	return nil
}

// Event is one task_events row.
type Event struct {
	ID       int64
	TaskID   string
	TS       int64
	Type     string
	DataJSON string
	PrevHash string
	// Sig/SigPub are the P2-9 attestation: the Ed25519 signature over this
	// row's chain hash and the public key that produced it (both hex). Empty
	// on rows recorded before event signing or by a store without a key.
	Sig    string
	SigPub string
}

// RotateAttempt mints a new attempt_id for a retry/transfer. The caller must
// hold the lease (owner); the update is owner-guarded like every other
// mutating method, so a stale node cannot rotate another owner's attempt.
func (s *TaskStore) RotateAttempt(ctx context.Context, taskID, owner string) (string, error) {
	aid, err := util.UUIDv7()
	if err != nil {
		return "", fmt.Errorf("uuid: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE tasks SET attempt_id=?, state_version=state_version+1, updated_at=? WHERE task_id=? AND owner_node=?`,
		aid, s.now(), taskID, owner)
	if err != nil {
		return "", fmt.Errorf("rotate attempt: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("%w: task %s owner mismatch", ErrConflict, taskID)
	}
	return aid, nil
}

// TaskStore is a stateful DB wrapper; methods use sql.Tx semantics only where
// atomicity matters. The single-writer connection (storage.Open) serializes
// writes already.

// taskColumns is the shared SELECT list for task rows. Kept in one place so
// Get/Children/ListByState/scanTasks stay in lock-step as the schema grows.
const taskColumns = `task_id, parent_id, project, title, state, owner_node, attempt_id,
	state_version, chain_json, intent, spec_json, result_json,
	context_type, context_hash, complexity, risk, resource_json, requires_json,
	approval_disposition, operation_decision_json, lease_expires_at, created_at, updated_at, authorized,
	priority, seq, session_id, resource_keys_json, work_dir, exec_work_dir, scheduled,
	plan_id, stage_id, needs_json, input_artifacts_json, output_artifact,
	transport, deadline_unix, delegation_budget, token_budget, agent_session_id, agent_session_node,
	agent_session_adapter, auth_sig, auth_pub, auth_ts, remote, screen_output, spawn_depth, spawn_cap, scope_paths_json, isolate, verification, delivery_accept_attempt`

func (s *TaskStore) scanTasks(rows *sql.Rows) ([]Task, error) {
	var out []Task
	for i := 0; rows.Next(); i++ {
		t, err := s.scanTask(rows)
		if err != nil {
			// One undecodable row must not strand the whole listing: the board
			// would read "no tasks" while the table is full. Skip it, keep
			// reading, and leave the reason in the log — the row itself stays
			// in the database for repair. The counter is the difference
			// between "fewer tasks" and "this database has a broken column".
			s.skippedRows.Add(1)
			s.logger.Warn("skip undecodable task row", "row", i, "err", err)
			continue
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SkippedRows reports how many task rows list reads have dropped because the
// driver could not decode them. Zero on a healthy database; a number that
// keeps climbing means a column drifted and every listing is quietly short.
func (s *TaskStore) SkippedRows() int64 { return s.skippedRows.Load() }
