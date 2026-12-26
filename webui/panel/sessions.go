// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/activity"
	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/conversation"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/log"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// ---- Session CRUD ----

// sessionWorktrees resolves the repository a session's worktree belongs to.
// The recorded worktree path is authoritative; a session created before this
// fix (or one whose project changed) falls back to its project's work dir.
// The handler-level Worktrees remains the last resort for a node whose
// storage.work_path is itself a repository.
func (h *handler) sessionWorktrees(sess *sessions.Session) *sessions.Worktrees {
	if sess == nil {
		return nil
	}
	if sess.Worktree != "" {
		// worktreeDir layout: <repo>/.openpanda/worktrees/<id>.
		repo := filepath.Dir(filepath.Dir(filepath.Dir(sess.Worktree)))
		if wt, err := sessions.OpenWorktrees(repo); err == nil {
			return wt
		}
	}
	// An older session has no recorded worktree. Only resolve a repository
	// when this id's worktree directory actually exists there; otherwise the
	// handler answers "no git worktree" instead of guessing.
	if sess.Project != "" && h.projectStore != nil {
		if p, err := h.projectStore.Get(sess.Project); err == nil {
			if dir := p.UsableWorkDir(); dir != "" {
				if wt, err := sessions.OpenWorktrees(dir); err == nil {
					if _, statErr := os.Stat(wt.Path(sess.ID)); statErr == nil {
						return wt
					}
				}
			}
		}
	}
	if h.worktrees != nil {
		if _, statErr := os.Stat(h.worktrees.Path(sess.ID)); statErr == nil {
			return h.worktrees
		}
	}
	return nil
}

// newSessionWorktrees picks the base for a session about to be created: the
// project's own work dir when it is a repository, otherwise the handler's
// configured fallback.
func (h *handler) newSessionWorktrees(project string) *sessions.Worktrees {
	if project != "" && h.projectStore != nil {
		if p, err := h.projectStore.Get(project); err == nil {
			if dir := p.UsableWorkDir(); dir != "" {
				if wt, err := sessions.OpenWorktrees(dir); err == nil {
					return wt
				}
			}
		}
	}
	return h.worktrees
}

// cleanTeam trims, dedupes and validates a roster off the wire. The rule
// (including the 16-agent ceiling) lives in sessions.CleanTeam so the console,
// the REPL/TUI /team command and the bare conversation's roster file all
// validate identically.
func cleanTeam(in []string) ([]string, error) {
	return sessions.CleanTeam(in)
}

// listSessions serves GET /api/sessions — chat sessions, optionally filtered by ?project=.
func (h *handler) listSessions(w http.ResponseWriter, r *http.Request) {
	var list []*sessions.Session
	var err error
	if projectParam, ok := r.URL.Query()["project"]; ok && len(projectParam) > 0 {
		list, err = h.sessions.ListByProject(projectParam[0])
	} else {
		list, err = h.sessions.List()
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("list sessions failed"))
		return
	}
	if list == nil {
		list = []*sessions.Session{}
	}
	// The rail renders titles, not transcripts. Side conversations are the
	// biggest thing a session file carries and the list has no use for them —
	// with several chats per thread they would dominate the payload.
	for _, sess := range list {
		sess.SideChats = nil
		sess.SideTurns = nil
	}
	writeJSON(w, list)
}

// createSession serves POST /api/sessions — starts a session, carving its git
// worktree when the work path is a repository (isolation is best-effort: a
// non-repo work path still gets a session, just without a worktree). If
// project is not specified, it inherits the active project if set.
func (h *handler) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title   string   `json:"title"`
		Project string   `json:"project"`
		Team    []string `json:"team"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	project := strings.TrimSpace(req.Project)
	if project == "" && h.projectStore != nil {
		if act, err := h.projectStore.Active(); err == nil && act != "" {
			project = act
		}
	}
	team, err := cleanTeam(req.Team)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	sess, err := h.sessions.Create(strings.TrimSpace(req.Title), project)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The roster is written after creation so the create path stays a single
	// store call: a thread born with a team is a thread created and then told
	// who works on it, which is also how the composer's later edits arrive.
	if len(team) > 0 {
		if err := h.sessions.SetTeam(sess.ID, team); err == nil {
			sess, _ = h.sessions.Get(sess.ID)
		}
	}
	if wt := h.newSessionWorktrees(project); wt != nil {
		if path, err := wt.Ensure(r.Context(), sess.ID); err == nil {
			_ = h.sessions.SetWorktree(sess.ID, path, sessions.Branch(sess.ID))
			sess, _ = h.sessions.Get(sess.ID)
		}
	}
	writeJSON(w, sess)
}

// forkResponse is the forked session plus an optional partial-success warning.
// A fork whose code state could not be carried over completely still returns
// the child — the thread exists and is usable — but the caller has to be told
// that the checkout it is about to read does not match the history it just
// copied. The field is additive: a client that only knows Session ignores it.
type forkResponse struct {
	*sessions.Session
	Warning string `json:"warning,omitempty"`
}

// forkSession serves POST /api/sessions/{id}/fork — splits the thread at a
// turn boundary into a child session. Body: {"at": N} (0/absent copies the
// whole thread). In a repository the child's worktree branches off the
// parent's branch so it inherits the parent's code state.
func (h *handler) forkSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		At int `json:"at"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	parent, err := h.sessions.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	child, err := h.sessions.Fork(parent.ID, req.At)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	warning := ""
	if wt := h.sessionWorktrees(parent); wt != nil {
		base := "HEAD"
		if parent.Branch != "" {
			base = parent.Branch
		}
		// Fork, not EnsureFrom: the child inherits the parent's uncommitted
		// work too, so the copied history and the files it describes agree.
		path, ferr := wt.Fork(r.Context(), parent.ID, child.ID, base)
		if path != "" {
			_ = h.sessions.SetWorktree(child.ID, path, sessions.Branch(child.ID))
			child, _ = h.sessions.Get(child.ID)
		}
		if ferr != nil {
			// The thread forked but part of its code state did not. Say so in
			// the response, not only in the server log: the caller is about to
			// read a checkout that disagrees with the transcript, and a silent
			// 200 is exactly how that goes unnoticed.
			log.From(r.Context()).Warn("session fork: inherit working changes",
				"parent", parent.ID, "child", child.ID, "err", ferr)
			warning = ferr.Error()
		}
	}
	writeJSON(w, forkResponse{Session: child, Warning: warning})
}

// getSession serves GET /api/sessions/{id}.
func (h *handler) getSession(w http.ResponseWriter, r *http.Request) {
	sess, err := h.sessions.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	if sess.Operation != nil && sess.Operation.Status == core.StateRunning && !h.hasActiveAsk(sess.ID) {
		sess, err = h.recoverSessionOperation(r.Context(), sess)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	// The thread's own transcript is the payload here; the conversations
	// beside it have their own read surface (/side) and would otherwise be
	// shipped twice on every open.
	sess.SideChats = nil
	sess.SideTurns = nil
	h.projectSessionDeliveries(r.Context(), sess)
	writeJSON(w, sess)
}

func (h *handler) recoverSessionOperation(ctx context.Context, sess *sessions.Session) (*sessions.Session, error) {
	var status, planStatus string
	if h.db != nil {
		err := h.db.QueryRowContext(ctx, `SELECT CASE WHEN a.status='open' AND a.lease_until<? THEN 'interrupted' ELSE a.status END,
 COALESCE(p.status,'') FROM ask_rounds a LEFT JOIN conversation_plan_runs p ON p.session_id=a.session_id AND p.round_id=a.round_id
 WHERE a.session_id=? AND a.round_id=?`, time.Now().Unix(), sess.ID, sess.Operation.ID).Scan(&status, &planStatus)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	// Dispatch can close while its plan is still executing. The controller
	// stores its final outcome before updating the session file.
	if planStatus != "" {
		op := *sess.Operation
		switch planStatus {
		case "done", "waiting_input":
			op.Status = core.StateDone
		case "failed":
			op.Status = "error"
		case "cancelled":
			op.Status = core.StateCancelled
		default:
			return sess, nil
		}
		if _, err := h.sessions.FinishRunningOperation(sess.ID, op); err != nil {
			return nil, err
		}
		return h.sessions.Get(sess.ID)
	}
	if status == "open" {
		return sess, nil
	}
	orphan := *sess.Operation
	if status == "stopped" {
		orphan.Status, orphan.Error = core.StateCancelled, ""
		orphan.Activities = activity.Settle(orphan.Activities, "cancelled")
	} else {
		orphan.Status, orphan.Error = core.StateFailed, "interrupted"
		orphan.Activities = activity.Settle(orphan.Activities, "unknown")
	}
	if orphan.Text != "" || orphan.Thought != "" || len(orphan.Activities) > 0 {
		if _, err := h.sessions.AppendTurn(sess.ID, sessions.Turn{
			Role: "assistant", Kind: "answer", Text: orphan.Text, Thought: orphan.Thought,
			Activities: orphan.Activities, Tokens: orphan.Tokens, OperationID: orphan.ID,
			IdempotencyKey: "ask:" + orphan.ID + ":reply", Warning: orphan.Error,
		}); err != nil {
			return nil, err
		}
	}
	if _, err := h.sessions.FinishRunningOperation(sess.ID, orphan); err != nil {
		return nil, err
	}
	return h.sessions.Get(sess.ID)
}

// deleteSession serves DELETE /api/sessions/{id} — stops any run the thread
// owns, then removes the worktree (and its branch) plus the stored thread.
func (h *handler) deleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := h.sessions.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	// Stop every run the thread owns, then seal the id so a request that
	// arrives during the cleanup is refused: the row is about to disappear,
	// and a run admitted now would stream with no Stop button left anywhere.
	// The seal is lifted only if the delete fails.
	if eng := h.currentEngine(); eng != nil {
		if err := eng.Conversations(h.sessions).DeleteSession(r.Context(), id); err != nil {
			writeErr(w, 500, err)
			return
		}
	}
	h.stopSessionAsks(id, time.Now().Add(sessionAskStopBudget))
	defer h.finishSessionDelete(id)
	// The thread is going away: its waiting notes and any parked carry have no
	// turn left to open, so release them with it instead of leaking a map entry
	// per deleted thread.
	h.dropSteer(id)
	if wt := h.sessionWorktrees(sess); wt != nil {
		_ = wt.Remove(r.Context(), id)
	}
	h.removeSessionUploads(id)
	if err := h.sessions.Delete(id); err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	writeJSON(w, map[string]string{"id": id, "status": "deleted"})
}

type patchSessionRequest struct {
	Title   *string `json:"title,omitempty"`
	Project *string `json:"project,omitempty"`
	Pinned  *bool   `json:"pinned,omitempty"`
	// Team replaces the thread's agent roster. A pointer to a slice so
	// "absent" (leave the roster alone) and "empty" (clear it — no
	// restriction) stay distinguishable; the console sends [] to clear.
	Team *[]string `json:"team,omitempty"`
	// PermissionMode replaces the thread's permission policy (auto, manual,
	// edits, plan, bypass). A pointer so "absent" (leave it alone) and ""
	// (back to auto) stay distinguishable.
	PermissionMode *string `json:"permission_mode,omitempty"`
}

// patchSession serves PATCH /api/sessions/{id} — updates title, project
// association, the pinned flag, or the agent roster.
func (h *handler) patchSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	var req patchSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	_, err := h.sessions.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	// Validate every field before writing any of them. The body is one
	// document, so "400" has to mean "nothing changed" — the old shape applied
	// each field as it was decoded, and a bad permission_mode at the end left
	// the title it arrived with already saved. A rejected request that still
	// moves data is worse than no update at all: the caller retries a state it
	// cannot observe.
	team := []string(nil)
	if req.Team != nil {
		clean, err := cleanTeam(*req.Team)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		team = clean
	}
	mode := ""
	if req.PermissionMode != nil {
		// NormalizeMode maps "" to auto, so an explicit clear works; anything
		// else the caller sent must be a real policy, not a typo.
		if *req.PermissionMode != "" && !defense.ValidMode(*req.PermissionMode) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown permission mode %q", *req.PermissionMode))
			return
		}
		mode = defense.NormalizeMode(*req.PermissionMode)
		if mode == defense.ModeAuto {
			// The store keeps "" for "no policy chosen" (see SetPermissionMode);
			// writing the literal "auto" would make the thread look explicitly
			// pinned to a mode the user never picked.
			mode = ""
		}
	}
	sess, err := h.sessions.Update(id, func(sess *sessions.Session) error {
		if req.Title != nil {
			sess.Title = strings.TrimSpace(*req.Title)
		}
		if req.Project != nil {
			sess.Project = strings.TrimSpace(*req.Project)
		}
		if req.Pinned != nil {
			sess.Pinned = *req.Pinned
		}
		if req.Team != nil {
			// The cleaned slice is already a copy; the decoded body it came
			// from must not be able to rewrite a saved thread's roster.
			sess.Team = append([]string(nil), team...)
		}
		if req.PermissionMode != nil {
			sess.PermissionMode = mode
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, sessions.ErrNotFound) {
			writeErr(w, http.StatusNotFound, errors.New("no such session"))
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, sess)
}

// bulkDeleteSessionRequest is the body of POST /api/sessions/bulk-delete.
type bulkDeleteSessionRequest struct {
	IDs []string `json:"ids"`
}

// bulkDeleteSession serves POST /api/sessions/bulk-delete — one round trip
// for the "select N threads, delete" rail flow. Each id is independent:
// worktree+branch cleanup and the stored thread removal are best-effort per
// id, and the reply reports the outcome per id so the console can keep the
// failures selected instead of pretending they are gone.
func (h *handler) bulkDeleteSession(w http.ResponseWriter, r *http.Request) {
	if h.sessions == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("sessions store not configured"))
		return
	}
	var req bulkDeleteSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 512 {
		writeErr(w, http.StatusBadRequest, errors.New("ids must contain 1-512 session ids"))
		return
	}
	type failure struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	deleted := make([]string, 0, len(req.IDs))
	var failed []failure
	seen := map[string]bool{}
	// One deadline for the whole batch: the wait protects the worktree
	// cleanup, and a row of wedged runs must not turn a delete into minutes of
	// held HTTP. Later ids inherit whatever time is left.
	stopDeadline := time.Now().Add(sessionAskStopBudget)
	for _, raw := range req.IDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		sess, err := h.sessions.Get(id)
		if err != nil {
			failed = append(failed, failure{ID: id, Error: err.Error()})
			continue
		}
		// Same rule as the single delete: drain the runs, seal the id so
		// nothing new starts under a row this batch is about to remove, then
		// release the notes — the run's own exit is what parks them.
		if eng := h.currentEngine(); eng != nil {
			if err := eng.Conversations(h.sessions).DeleteSession(r.Context(), id); err != nil {
				failed = append(failed, failure{ID: id, Error: err.Error()})
				continue
			}
		}
		h.stopSessionAsks(id, stopDeadline)
		h.dropSteer(id)
		if wt := h.sessionWorktrees(sess); wt != nil {
			_ = wt.Remove(r.Context(), id)
		}
		h.removeSessionUploads(id)
		if err := h.sessions.Delete(id); err != nil {
			// The row survived, so the thread has to stay usable.
			h.finishSessionDelete(id)
			failed = append(failed, failure{ID: id, Error: err.Error()})
			continue
		}
		h.finishSessionDelete(id)
		deleted = append(deleted, id)
	}
	if failed == nil {
		failed = []failure{}
	}
	writeJSON(w, map[string]any{"deleted": deleted, "failed": failed})
}

// ---- Worktree diff & merge ----

// sessionDiff serves GET /api/sessions/{id}/diff — the session's worktree
// changes (porcelain status per file) plus a capped unified patch and the
// merge-preview stat roll-up (files/+/-, untracked, sensitive & binary flags),
// so the web can show "what did this session do" before deciding to merge.
func (h *handler) sessionDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := h.sessions.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	wt := h.sessionWorktrees(sess)
	if wt == nil {
		writeErr(w, http.StatusBadRequest, errors.New("session has no git worktree"))
		return
	}
	changes, err := wt.Status(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	patch, err := wt.Diff(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if changes == nil {
		changes = []sessions.Change{}
	}
	// Stat is best-effort alongside the patch it summarizes — a stat failure
	// should not blind the whole diff view.
	stat, _ := wt.Stat(r.Context(), id)
	writeJSON(w, map[string]any{
		"id":      id,
		"branch":  sessions.Branch(id),
		"changes": changes,
		"patch":   patch,
		"stat":    stat,
	})
}

// sessionRevert serves POST /api/sessions/{id}/revert — undoes a recorded
// session merge, the web equivalent of `panda session revert`. A dirty
// checkout answers 409 (the rollback would entangle uncommitted work); a
// session with no recorded merge answers 400.
func (h *handler) sessionRevert(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, serr := h.sessions.Get(id)
	if serr != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	wt := h.sessionWorktrees(sess)
	if wt == nil {
		writeErr(w, http.StatusBadRequest, errors.New("session has no git worktree"))
		return
	}
	subject, err := wt.Revert(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, sessions.ErrRevertDirty), errors.Is(err, sessions.ErrInvalidMergeRecord),
			errors.Is(err, sessions.ErrMergeInProgress), errors.Is(err, sessions.ErrRevertConflict),
			errors.Is(err, sessions.ErrRevertInProgress):
			writeErr(w, http.StatusConflict, err)
		case errors.Is(err, sessions.ErrNotFound):
			writeErr(w, http.StatusNotFound, err)
		case errors.Is(err, sessions.ErrNothingToRevert):
			writeErr(w, http.StatusBadRequest, err)
		default:
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, map[string]any{"id": id, "reverted": true, "subject": subject})
}

// sessionMergeRequest is the body of POST /api/sessions/{id}/merge.
type sessionMergeRequest struct {
	Message string `json:"message"`
}

// sessionMerge serves POST /api/sessions/{id}/merge — commits any uncommitted
// session work on its branch, then merges the branch into the repository's
// current HEAD. Conflicts abort cleanly and surface as 409.
func (h *handler) sessionMerge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, serr := h.sessions.Get(id)
	if serr != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	wt := h.sessionWorktrees(sess)
	if wt == nil {
		writeErr(w, http.StatusBadRequest, errors.New("session has no git worktree"))
		return
	}
	var req sessionMergeRequest
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req) // empty body = default message
	}
	subject, err := wt.Merge(r.Context(), id, req.Message)
	if err != nil {
		if errors.Is(err, sessions.ErrMergeConflict) || errors.Is(err, sessions.ErrMergeInProgress) || errors.Is(err, sessions.ErrRevertInProgress) {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "merged": true, "subject": subject})
}

// ---- Active session asks & cancellation ----

type sessionOperation struct {
	generation  uint64
	operationID string
	cancel      context.CancelFunc
	// done closes when the ask's own goroutine has returned — after its final
	// session write and after it stopped touching the worktree. Deletion waits
	// on it before removing the directory, so a stopped run cannot write into
	// a path that no longer exists and leave debris behind.
	done chan struct{}
}

func (h *handler) registerSessionAsk(id string, cancel context.CancelFunc) (sessionOperation, error) {
	return h.claimSessionAsk(id, cancel, false)
}

var errSessionAskActive = errors.New("session already has an active turn")

func (h *handler) claimSessionAsk(id string, cancel context.CancelFunc, idleOnly bool) (sessionOperation, error) {
	operationID, err := util.UUIDv7()
	if err != nil {
		return sessionOperation{}, err
	}
	h.askMu.Lock()
	if h.deleting[strings.TrimSuffix(id, sideOperationSuffix)] {
		h.askMu.Unlock()
		return sessionOperation{}, errSessionDeleting
	}
	old, exists := h.activeAsks[id]
	if idleOnly && (len(h.askLive[id]) != 0 || exists) {
		h.askMu.Unlock()
		return sessionOperation{}, errSessionAskActive
	}
	if h.activeAsks == nil {
		h.activeAsks = make(map[string]sessionOperation)
	}
	h.askGeneration++
	op := sessionOperation{generation: h.askGeneration, operationID: operationID, cancel: cancel, done: make(chan struct{})}
	h.activeAsks[id] = op
	if h.askLive == nil {
		h.askLive = make(map[string]map[uint64]sessionOperation)
	}
	live := h.askLive[id]
	if live == nil {
		live = make(map[uint64]sessionOperation)
		h.askLive[id] = live
	}
	live[op.generation] = op
	h.askMu.Unlock()
	if exists && old.cancel != nil {
		old.cancel()
	}
	return op, nil
}

func (h *handler) unregisterSessionAsk(id string, op sessionOperation) {
	h.askMu.Lock()
	current, ok := h.activeAsks[id]
	if ok && current.generation == op.generation && current.operationID == op.operationID {
		delete(h.activeAsks, id)
	}
	// The live set is keyed by generation, not by slot: a superseded run
	// unregisters itself here after its replacement has already taken the
	// slot, and this is the only place that notices it is gone.
	if live, ok := h.askLive[id]; ok {
		delete(live, op.generation)
		if len(live) == 0 {
			delete(h.askLive, id)
		}
	}
	h.askMu.Unlock()
	// Closing here rather than in the handler keeps "the slot is free" and
	// "the goroutine is gone" the same fact for anyone waiting on done. Each
	// operation is unregistered by its own goroutine exactly once.
	if op.done != nil {
		close(op.done)
	}
}

func (h *handler) cancelSessionAsk(id, operationID string) bool {
	h.askMu.Lock()
	op, ok := h.activeAsks[id]
	cancel := op.cancel
	if ok && operationID != "" && op.operationID == operationID && cancel != nil {
		// Keep the generation live until its finalizer files the partial turn.
		// Otherwise a refresh in that window would recover it as an orphan.
		op.cancel = nil
		h.activeAsks[id] = op
	} else {
		ok = false
	}
	h.askMu.Unlock()
	if ok {
		cancel()
		return true
	}
	return false
}

// sessionAskStopBudget bounds how long a delete waits for the runs it
// cancelled to return. A provider call that ignores its context must not make
// the thread undeletable, so the wait is a courtesy to the filesystem, not a
// precondition for the delete.
const sessionAskStopBudget = 3 * time.Second

// errSessionDeleting refuses a turn for a thread whose delete has already
// sealed it. The row is about to disappear, so there is nothing for the turn to
// attach to and no console left that could stop it.
var errSessionDeleting = errors.New("session is being deleted")

// stopSessionAsks ends every ask a session owns and closes the door behind
// them. It repeats cancel-and-wait until the session has no live ask left,
// then marks the id as being deleted in the same critical section that saw the
// last slot empty. "Live" means every generation still owned by a goroutine,
// not just the one the slot currently points at: a replacement that cancelled
// its predecessor and finished first must not let the delete remove a worktree
// the predecessor is still using. Registration takes that lock too, so a
// request arriving while the caller removes the row is refused rather than
// starting a run nobody can stop — a single scan of the map could always be
// overtaken by a new ask during the drain.
//
// The deadline bounds the whole drain: a run that ignores its context must not
// make the thread undeletable, so on timeout the id is sealed anyway and the
// caller proceeds with the cleanup.
func (h *handler) stopSessionAsks(id string, deadline time.Time) int {
	cancelled := 0
	for {
		h.askMu.Lock()
		ops := h.takeLiveAsksLocked(id)
		if len(ops) == 0 {
			h.sealSessionDeleteLocked(id)
			h.askMu.Unlock()
			return cancelled
		}
		h.askMu.Unlock()
		for _, op := range ops {
			if op.cancel != nil {
				op.cancel()
			}
		}
		cancelled += len(ops)
		awaitSessionAsks(ops, deadline)
		if !time.Now().Before(deadline) {
			// Out of time. Sealing alone is not enough: a run that registered
			// while this one was unwinding is still live, and deleting the row
			// under it leaves a model call nobody can stop. Take whatever is
			// registered now in the same critical section that closes
			// registration, then cancel it without waiting — the wait is what
			// ran out.
			h.askMu.Lock()
			late := h.takeLiveAsksLocked(id)
			h.sealSessionDeleteLocked(id)
			h.askMu.Unlock()
			for _, op := range late {
				if op.cancel != nil {
					op.cancel()
				}
			}
			return cancelled + len(late)
		}
	}
}

// takeLiveAsksLocked removes and returns every generation still owned by a
// running goroutine for the session's two slots. activeAsks only remembers the
// newest generation: a replacement cancels its predecessor but does not wait
// for it, so once the replacement has finished, a scan of the slots alone sees
// nothing while the cancelled run is still writing to the worktree. The live
// set is the drain's view of that. Callers hold askMu.
func (h *handler) takeLiveAsksLocked(id string) []sessionOperation {
	ops := make([]sessionOperation, 0, 2)
	for _, key := range []string{id, id + sideOperationSuffix} {
		live := h.askLive[key]
		for gen, op := range live {
			if cur, ok := h.activeAsks[key]; ok && cur.generation == gen {
				delete(h.activeAsks, key)
			}
			ops = append(ops, op)
			delete(live, gen)
		}
		if len(live) == 0 {
			delete(h.askLive, key)
		}
	}
	return ops
}

// sealSessionDeleteLocked marks the id as going away. Callers hold askMu: the
// mark and the "no live ask" observation have to be one step, or a request can
// register between them.
func (h *handler) sealSessionDeleteLocked(id string) {
	if h.deleting == nil {
		h.deleting = make(map[string]bool)
	}
	h.deleting[id] = true
}

// finishSessionDelete reopens the id. A successful delete leaves nothing to
// reopen (ids are never reused), but a delete that failed has to leave the
// thread usable instead of permanently refusing every turn.
func (h *handler) finishSessionDelete(id string) {
	h.askMu.Lock()
	delete(h.deleting, id)
	h.askMu.Unlock()
}

// awaitSessionAsks waits for cancelled asks to return before their workspace
// is removed. The deadline is what keeps a wedged provider call — one that
// ignores its cancelled context — from blocking a delete forever: on timeout
// the cleanup proceeds exactly as it did before, and the worst case is the
// debris the delete path already pruned. A batch delete passes one deadline
// for the whole request, so a row of stuck threads cannot add up to minutes.
func awaitSessionAsks(ops []sessionOperation, deadline time.Time) {
	remaining := time.Until(deadline)
	if len(ops) == 0 || remaining <= 0 {
		return
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	for _, op := range ops {
		if op.done == nil {
			continue
		}
		select {
		case <-op.done:
		case <-timer.C:
			return
		}
	}
}

// clarifyWaiter parks one running ask on the browser's answer. The session id
// rides along so an operation id from another thread cannot answer this one.
type clarifyWaiter struct {
	sessionID string
	ch        chan []entry.ClarifyAnswer
}

// setClarifyWaiter registers the channel a question event will be answered on.
func (h *handler) setClarifyWaiter(sessionID, operationID string, ch chan []entry.ClarifyAnswer) {
	h.clarifyMu.Lock()
	defer h.clarifyMu.Unlock()
	if h.clarifyWaiters == nil {
		h.clarifyWaiters = make(map[string]clarifyWaiter)
	}
	h.clarifyWaiters[operationID] = clarifyWaiter{sessionID: sessionID, ch: ch}
}

func (h *handler) clearClarifyWaiter(operationID string) {
	h.clarifyMu.Lock()
	delete(h.clarifyWaiters, operationID)
	h.clarifyMu.Unlock()
}

// answerClarify delivers one answer set to the parked ask. The waiter is
// consumed on delivery: a second POST for the same operation is a conflict,
// not a second answer.
func (h *handler) answerClarify(sessionID, operationID string, answers []entry.ClarifyAnswer) bool {
	h.clarifyMu.Lock()
	w, ok := h.clarifyWaiters[operationID]
	if !ok || w.sessionID != sessionID {
		h.clarifyMu.Unlock()
		return false
	}
	delete(h.clarifyWaiters, operationID)
	h.clarifyMu.Unlock()
	select {
	case w.ch <- answers:
		return true
	default:
		return false
	}
}

// sessionClarify serves POST /api/sessions/{id}/clarify — the browser's answer
// to a pre-execution question the running SSE turn is parked on. The same
// AskTurnsScoped call resumes with the answers; this is not a new turn.
func (h *handler) sessionClarify(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		OperationID string                `json:"operation_id"`
		Answers     []entry.ClarifyAnswer `json:"answers"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	req.OperationID = strings.TrimSpace(req.OperationID)
	if req.OperationID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("operation_id is required"))
		return
	}
	if !h.answerClarify(id, req.OperationID, req.Answers) {
		writeErr(w, http.StatusConflict, errors.New("no pending question for this operation"))
		return
	}
	writeJSON(w, map[string]any{"id": id, "operation_id": req.OperationID, "answered": true})
}

// sessionCancel serves POST /api/sessions/{id}/cancel and /stop.
func (h *handler) sessionCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		OperationID string `json:"operation_id"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	if strings.TrimSpace(req.OperationID) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("operation_id is required"))
		return
	}
	cancelled := false
	if eng := h.currentEngine(); eng != nil {
		var err error
		cancelled, err = eng.Conversations(h.sessions).StopOperation(r.Context(), id, req.OperationID)
		if err != nil {
			writeConversationError(w, err)
			return
		}
	}
	if !cancelled {
		cancelled = h.cancelSessionAsk(id, req.OperationID)
	}
	if !cancelled {
		// The side ask lives under its own slot; the pane's Stop names the same
		// operation id it was handed on the stream.
		cancelled = h.cancelSessionAsk(id+sideOperationSuffix, req.OperationID)
	}
	if !cancelled {
		// A stored side operation whose ask died with a previous panel process
		// has no live cancel to call. Stop still ends it on the record, so a
		// reopened pane does not sit on a spinner that can never finish. The
		// operation id names the chat it belongs to, so the write lands on the
		// conversation that is actually stuck.
		if sess, err := h.sessions.Get(id); err == nil {
			if sess.Operation != nil && sess.Operation.ID == req.OperationID && sess.Operation.Status == core.StateRunning && !h.hasActiveAsk(id) {
				orphan := *sess.Operation
				alreadyFiled := false
				for _, turn := range sess.Turns {
					if turn.Role == "assistant" && turn.OperationID == orphan.ID {
						alreadyFiled = true
						break
					}
				}
				orphan.Activities = activity.Settle(orphan.Activities, "cancelled")
				if !alreadyFiled && (orphan.Text != "" || orphan.Thought != "" || len(orphan.Activities) > 0) {
					_, err := h.sessions.AppendTurn(id, sessions.Turn{
						Activities: orphan.Activities, Tokens: orphan.Tokens,
						Role: "assistant", Kind: "answer", Text: orphan.Text, Thought: orphan.Thought,
						OperationID: orphan.ID, IdempotencyKey: "ask:" + orphan.ID + ":reply",
					})
					if err != nil {
						writeErr(w, http.StatusInternalServerError, err)
						return
					}
				}
				orphan.Status, orphan.Error = core.StateCancelled, "cancelled"
				cancelled, _ = h.sessions.SetOperation(id, orphan)
			}
			for _, chat := range sess.SideChats {
				if chat.Operation == nil || chat.Operation.ID != req.OperationID ||
					chat.Operation.Status != core.StateRunning || h.hasActiveAsk(id+sideOperationSuffix) {
					continue
				}
				orphan := *chat.Operation
				orphan.Status, orphan.Error = core.StateCancelled, "cancelled"
				orphan.Activities = activity.Settle(orphan.Activities, "cancelled")
				if ok, _ := h.finishRecoveredSide(id, orphan); ok {
					cancelled = true
				}
				break
			}
		}
	}
	writeJSON(w, map[string]any{"id": id, "operation_id": req.OperationID, "cancelled": cancelled})
}

// hasActiveAsk reports whether an ask currently holds one operation slot.
func (h *handler) hasActiveAsk(key string) bool {
	h.askMu.Lock()
	defer h.askMu.Unlock()
	_, ok := h.activeAsks[key]
	return ok
}

// sideChatRow is one conversation in the pane's history list: what the header
// shows, without the transcript.
type sideChatRow struct {
	ID        string `json:"id"`
	Title     string `json:"title,omitempty"`
	Turns     int    `json:"turns"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
	Running   bool   `json:"running,omitempty"`
}

// sidePayload is what every /side response carries: the list the pane's header
// renders, and the transcript it is showing. `chat` names the conversation the
// turns belong to — a GET for one chat does not move the stored pointer, so
// the pane must be told which one it got.
type sidePayload struct {
	Chats     []sideChatRow       `json:"chats"`
	Active    string              `json:"active,omitempty"`
	Chat      string              `json:"chat,omitempty"`
	Turns     []sessions.SideTurn `json:"turns"`
	Operation *sessions.Operation `json:"operation"`
}

// sessionSide serves the conversations beside a thread.
//
// GET returns every chat in the list plus the transcript of one of them —
// `?chat=` picks it, and the active chat is the default. This is the reconnect
// surface: a pane that reloads, reopens on another device, or comes back after
// a background answer reads the conversation from here instead of starting
// over, and a running operation tells it to keep polling until the answer
// lands.
//
// DELETE discards one chat (`?chat=`, default the active one) — the pane's
// trash. The other conversations are untouched.
func (h *handler) sessionSide(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := h.sessions.Get(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	if r.Method == http.MethodDelete {
		chatID := r.URL.Query().Get("chat")
		if chatID == "" {
			if chat := sess.ActiveSideChat(); chat != nil {
				chatID = chat.ID
			}
		}
		if chatID == "" {
			h.writeSide(w, sess, "")
			return
		}
		if chat := sess.SideChatByID(chatID); chat != nil && chat.Operation != nil &&
			chat.Operation.Status == core.StateRunning {
			// Stop owns the live ask; the delete owns the record. Cancelling
			// first keeps the late finalizer from appending into a transcript
			// the user just discarded (FinishSideOperation would drop it
			// anyway, but the goroutine should stop too).
			h.cancelSessionAsk(id+sideOperationSuffix, chat.Operation.ID)
		}
		cleared, err := h.sessions.DeleteSideChat(id, chatID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("delete side conversation failed"))
			return
		}
		h.writeSide(w, cleared, "")
		return
	}
	h.writeSide(w, sess, r.URL.Query().Get("chat"))
}

// finishRecoveredSide serializes orphan recovery across concurrent readers.
// A terminal operation has already filed its evidence and must not append it
// again when another reader is holding an older snapshot.
func (h *handler) finishRecoveredSide(id string, op sessions.Operation) (bool, error) {
	h.askMu.Lock()
	defer h.askMu.Unlock()
	current, err := h.sessions.Get(id)
	if err != nil {
		return false, err
	}
	eligible := false
	for _, chat := range current.SideChats {
		if chat.Operation != nil && chat.Operation.ID == op.ID && chat.Operation.Status == core.StateRunning {
			eligible = true
			break
		}
	}
	if !eligible {
		return false, nil
	}
	if op.Text == "" && op.Thought == "" && len(op.Activities) == 0 {
		return h.sessions.SetSideOperation(id, op)
	}
	return h.sessions.FinishSideOperation(id, op.ID, sessions.SideTurn{
		Role: "assistant", Text: op.Text, Thought: op.Thought, Activities: op.Activities,
		Tokens: op.Tokens, TaskID: op.TaskID, Error: op.Error,
	}, op)
}

// writeSide settles all orphaned Side chats while returning the pane state.
func (h *handler) writeSide(w http.ResponseWriter, sess *sessions.Session, want string) {
	live := h.hasActiveAsk(sess.ID + sideOperationSuffix)
	for i := range sess.SideChats {
		op := sess.SideChats[i].Operation
		if live || op == nil || op.Status != core.StateRunning {
			continue
		}
		updated := *op
		updated.Status = core.StateFailed
		updated.Error = "interrupted"
		updated.Activities = activity.Settle(updated.Activities, "unknown")
		if ok, _ := h.finishRecoveredSide(sess.ID, updated); ok {
			if reloaded, err := h.sessions.Get(sess.ID); err == nil {
				if chat := reloaded.SideChatByID(sess.SideChats[i].ID); chat != nil {
					sess.SideChats[i] = *chat
				}
			}
		}
	}

	chats := make([]sideChatRow, 0, len(sess.SideChats))
	for _, c := range sess.SideChats {
		// A chat with no turns is a draft the writer never sent; it has no
		// title to show and nothing to open, so it does not earn a row.
		if len(c.Turns) == 0 {
			continue
		}
		chats = append(chats, sideChatRow{
			ID: c.ID, Title: c.Title, Turns: len(c.Turns), UpdatedAt: c.UpdatedAt,
			Running: c.Operation != nil && c.Operation.Status == core.StateRunning,
		})
	}
	// Newest first: the list is a history, and the conversation just used is
	// the one being reopened.
	sort.SliceStable(chats, func(i, j int) bool { return chats[i].UpdatedAt > chats[j].UpdatedAt })

	chat := sess.SideChatByID(want)
	if chat == nil {
		chat = sess.ActiveSideChat()
	}
	out := sidePayload{Chats: chats, Active: sess.SideActive, Turns: []sessions.SideTurn{}}
	if chat != nil {
		out.Chat = chat.ID
		out.Turns = legacyFreeSideTurns(chat.Turns)
		out.Operation = chat.Operation
	}
	writeJSON(w, out)
}

// sessionSideNew starts another conversation beside the thread. The pane's `+`
// is this call: the previous chats stay in the list, nothing is discarded.
func (h *handler) sessionSideNew(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := h.sessions.NewSideChat(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("create side conversation failed"))
		return
	}
	h.writeSide(w, sess, sess.SideActive)
}

// sessionSideSelect moves the pane to another stored conversation and returns
// its transcript.
func (h *handler) sessionSideSelect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ChatID string `json:"chat_id"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
			return
		}
	}
	req.ChatID = strings.TrimSpace(req.ChatID)
	if req.ChatID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("chat_id is required"))
		return
	}
	sess, err := h.sessions.SelectSideChat(id, req.ChatID)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such side conversation"))
		return
	}
	h.writeSide(w, sess, req.ChatID)
}

// legacyFreeSideTurns rewrites answers that were stored as raw tool-call
// markup before the recovery path existed (GLM's <tool_call> template, DSML).
// A side conversation is a transcript, not a log: the pane re-renders every
// stored turn on open, so an old row would keep showing protocol text the
// model never meant as prose — and there is no way to re-run it. The calls
// become tool chips, which is what the reader can still use; the prose around
// them (usually none) stays.
func legacyFreeSideTurns(turns []sessions.SideTurn) []sessions.SideTurn {
	var out []sessions.SideTurn
	for i, t := range turns {
		if t.Role != "assistant" || t.Text == "" {
			continue
		}
		names, prose, ok := entry.ParseTextualToolCalls(t.Text)
		if !ok {
			continue
		}
		if out == nil {
			out = append([]sessions.SideTurn(nil), turns...)
		}
		row := out[i]
		row.Text = prose
		for _, name := range names {
			seen := false
			for _, have := range row.Tools {
				if have == name {
					seen = true
					break
				}
			}
			if !seen {
				row.Tools = append(row.Tools, name)
			}
		}
		out[i] = row
	}
	if out == nil {
		return turns
	}
	return out
}

// ---- Session approval state ----

// getSessionApproval serves GET /api/sessions/{id}/approval — the effective
// tier-2 approval policy as this session sees it: the resolved mode, the
// default remember scope, and any remembered decision (and which scope it
// lives in). The console renders it next to the authorize toggle so a chat
// can see what its next irreversible action will do before it asks.
func (h *handler) getSessionApproval(w http.ResponseWriter, r *http.Request) {
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("ask engine not configured"))
		return
	}
	sess, err := h.sessions.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	writeJSON(w, eng.ApprovalState(sess.ID, sess.Project))
}

// clearSessionApproval serves DELETE /api/sessions/{id}/approval — forgets
// this session's remembered approval answers (its session bucket plus the
// project row's stored decision, so "forget" really forgets). It is how a
// remembered deny gets lifted without restarting the panel.
func (h *handler) clearSessionApproval(w http.ResponseWriter, r *http.Request) {
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("ask engine not configured"))
		return
	}
	sess, err := h.sessions.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	if err := eng.ClearApproval(sess.ID, sess.Project); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("clear approval failed"))
		return
	}
	writeJSON(w, eng.ApprovalState(sess.ID, sess.Project))
}

// ---- Streaming session ask ----

// sideOperationSuffix keys the side channel apart from the thread it sits
// beside, for two things that are per-id: the active-ask slot (one per key, and
// registering cancels the previous holder) and the remembered-approval bucket.
// The TUI spells the same suffix on its side session, so one conversation has
// one name on both surfaces.
const sideOperationSuffix = ":side"

// sessionAskRequest is the body of POST /api/sessions/{id}/ask.
type sessionAskRequest struct {
	Prompt    string `json:"prompt"`
	Authorize bool   `json:"authorize"`
	// Mode selects the prompt's planning lens without changing permissions.
	Mode string `json:"mode,omitempty"`
	// PlanVersion is the proposal version a plan revision was written against.
	// Absent (0) is a fresh plan request; a revision that names a version the
	// store has already replaced is refused instead of retiring the newer text.
	PlanVersion int64  `json:"plan_version,omitempty"`
	ReplyTo     string `json:"reply_to,omitempty"`
	// Node is the composer's environment pick: the preferred executor node
	// (id or name) for any task this ask spawns. Empty lets the scheduler
	// route by capability, which is also the right behavior for plans.
	Node string `json:"node"`
	// Agents is the thread's roster as the composer currently shows it. Null
	// (absent) means "use the roster stored on the session"; an explicit
	// empty list means "no restriction" — the same distinction PATCH makes,
	// so a pick made a moment before sending does not need a second request.
	Agents         []string `json:"agents"`
	FallbackAgents []string `json:"fallback_agents"`
	// PermissionMode overrides the session's stored permission policy for
	// this turn only. Absent means "use the thread's policy" — the console
	// normally PATCHes the session when the user flips the switch, so a
	// resumed thread on another device keeps the same answer.
	PermissionMode string `json:"permission_mode"`
	// ResumeQueued marks the console's automatic continuation of notes a
	// finished turn never read. The prompt may repeat their text for display,
	// but the parked notes are the authority: the server drains them as this
	// turn's input so the words reach the model exactly once.
	ResumeQueued bool `json:"resume_queued"`
	// Side marks a side-channel ask: a separate conversation beside the
	// thread, asked from the console's dock. It gets the thread's full tool
	// face (dispatch included) and its own transcript on the session; the
	// thread's turns are replayed as reference and nothing this ask produces
	// is appended to them. The question and answer are filed in the side chat,
	// so the ask can outlive the pane that started it.
	Side bool `json:"side"`
	// SideChat names the conversation beside the thread this question belongs
	// to. Empty means the active one, which is what a pane that never switched
	// sends.
	SideChat string `json:"side_chat"`
	// SideNew starts a fresh conversation for this question instead of
	// appending to an existing one — the pane's `+` followed by a send. The
	// previous chats stay in the list.
	SideNew bool `json:"side_new"`
	// SideTurns is deprecated and ignored: the server owns the side
	// conversation (Session.SideChats), so a side question outlives the pane
	// and a second device sees the same history. The field stays on the wire
	// so an older console does not fail to decode its own request.
	SideTurns []entry.Turn `json:"side_turns"`
	// Locale is the console's own UI language. Server-written prose for this
	// round (the closing summary) is read back in that console, so it must not
	// borrow the engine's locale — only the CLI sets that, and a console that
	// never did used to get English round results in a Chinese thread. Absent
	// falls back to the persisted ui.locale, then the engine.
	Locale string `json:"locale"`
}

// statusEventOf is the JSON one progress event becomes on the SSE stream.
// Text is the English fallback wording; the browser prefers the structured
// fields (kind + the retry numbers) so it can phrase the status in its own
// locale — a retry milestone scraped from English prose is what "一直加载"
// used to look like.
func statusEventOf(p askengine.Progress) map[string]any {
	ev := map[string]any{"text": askengine.StatusText(p), "kind": string(p.Kind)}
	if p.Name != "" {
		ev["name"] = p.Name
	}
	if p.Model != "" {
		ev["model"] = p.Model
	}
	if p.Detail != "" {
		ev["detail"] = p.Detail
	}
	if p.Round > 0 {
		ev["round"] = p.Round
	}
	if p.Budget > 0 {
		ev["budget"] = p.Budget
	}
	switch p.Kind {
	case askengine.ProgressModel:
		ev["name"], ev["round"] = p.Name, p.Round
	case askengine.ProgressRetry:
		ev["attempt"] = p.Attempt
		ev["max"] = p.MaxAttempt
		ev["delay_ms"] = p.Delay.Milliseconds()
		if p.Status > 0 {
			ev["http_status"] = p.Status
		}
		if p.Reason != "" {
			ev["reason"] = p.Reason
		}
	case askengine.ProgressTool:
		// A tool call's subject (workspace_search's pattern, workspace_read's
		// path) lets the console show what was checked instead of only which
		// tool ran. Detail is already bounded by the engine.
		ev["name"] = p.Name
	case askengine.ProgressSpawn:
		// The fan-out milestone carries its subject and mode descriptor so
		// the console can phrase "spawning sub-agent X (isolated)…" in the
		// browser's own language instead of echoing the English fallback.
		ev["name"] = p.Name
	case askengine.ProgressOffline:
		// An outage milestone: the console needs the phase ("waiting" or
		// "resumed") and how long it lasted to say it in its own language —
		// the wire text is only the fallback.
		ev["name"] = p.Name
		ev["detail"] = p.Detail
		ev["waited_ms"] = p.Delay.Milliseconds()
	case askengine.ProgressUsage:
		ev["input_tokens"] = p.InputTokens
		ev["output_tokens"] = p.OutputTokens
		ev["estimated"] = p.Estimated
	}
	return ev
}

// sessionAsk serves POST /api/sessions/{id}/ask as a Server-Sent Events
// stream: the conversation runs with the session's full history, and the
// session's git worktree is the execution directory for any classified task.
// Events: "reasoning" (chain-of-thought chunk), "delta" (answer text chunk),
// "status" (one-line progress), "task" (the id of a task row this turn
// dispatched, sent the moment the row exists — the turn keeps running while
// the task executes, so this is what lets the console show live progress),
// "result" (the final askResult), "error".
//
// Reasoning travels on its own event so the console can show it apart from the
// answer. Provider-supplied reasoning is persisted separately for display and
// reconnect, never mixed into answer text or replayed to the model.
func (h *handler) sessionAsk(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errNoFlusher)
		return
	}
	var req sessionAskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	sessID := r.PathValue("id")
	if req.Mode != "" && req.Mode != "plan" {
		writeErr(w, http.StatusBadRequest, errors.New("unknown request mode"))
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	// An empty prompt is a client bug unless a parked note is about to become
	// one. Checking it here keeps the 400 ahead of the engine/session checks
	// (the same order the endpoint always had) while still leaving the carry
	// untouched until everything else has passed.
	if req.Prompt == "" && !req.ResumeQueued && !h.hasCarry(sessID) {
		writeErr(w, http.StatusBadRequest, errors.New("prompt must not be empty"))
		return
	}
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("ask engine not configured (configure the model in Settings)"))
		return
	}
	sess, err := h.sessions.Get(sessID)
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	// A side ask is a parallel conversation with its own stored transcript:
	// it shares the thread's history snapshot, work dir and permission
	// policy, and nothing else.
	side := req.Side
	if req.ResumeQueued && side {
		writeErr(w, http.StatusBadRequest, errors.New("queued notes belong to the main conversation"))
		return
	}
	// Who may take this turn's work. The composer sends what is on screen;
	// a client that knows nothing about rosters (or a resumed thread) gets
	// the session's own team, so the pick survives a reload and a second
	// device instead of being a per-request decoration.
	team := sess.Team
	if req.Agents != nil {
		if team, err = cleanTeam(req.Agents); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}

	backups, err := turnBackups(team, sess.Team, req.FallbackAgents)
	if err != nil || (len(backups) > 0 && req.ResumeQueued) {
		writeErr(w, http.StatusBadRequest, errors.New("invalid fallback roster for this turn"))
		return
	}

	// The conversation's permission policy: an explicit per-turn value wins
	// over the thread's stored mode, and an unknown value is a client bug
	// worth refusing rather than silently downgrading to auto — "the mode I
	// picked was ignored" is exactly the failure this feature exists to
	// prevent.
	permission := sess.PermissionMode
	if req.PermissionMode != "" {
		if !defense.ValidMode(req.PermissionMode) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown permission mode %q", req.PermissionMode))
			return
		}
		permission = req.PermissionMode
	}

	// A queued continuation is not an answer to a Plan or Goal question.
	input := new(askengine.AskInput)
	if req.ResumeQueued && req.ReplyTo != "" {
		writeErr(w, http.StatusBadRequest, errors.New("a queued continuation cannot answer a clarification"))
		return
	}
	if !req.ResumeQueued {
		input, err = eng.ReserveAskInput(r.Context(), req.Prompt, askengine.AskScope{
			SessionID: sessID, Mode: req.Mode, ReplyTo: req.ReplyTo, Side: side,
		})
		if err != nil {
			if errors.Is(err, conversation.ErrConflict) {
				writeErr(w, http.StatusConflict, err)
			} else {
				writeErr(w, http.StatusInternalServerError, err)
			}
			return
		}
		defer input.Close()
	}

	// The model run belongs to the panel lifetime. A continuation reserves the
	// empty main slot before it can claim notes from a previous or live queue.
	baseCtx := h.serviceCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	execCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	opKey := sess.ID
	if side {
		opKey += sideOperationSuffix
	}
	var op sessionOperation
	if req.ResumeQueued {
		op, err = h.claimSessionAsk(opKey, cancel, true)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, errSessionAskActive) || errors.Is(err, errSessionDeleting) {
				code = http.StatusConflict
			}
			writeErr(w, code, err)
			return
		}
		defer h.unregisterSessionAsk(opKey, op)
		req.Prompt = ""
	}

	// Only now take the notes a finished turn parked: every check above can
	// still refuse the request, and a refusal must not swallow text the user
	// typed. An empty carry cannot lose anything here — it only leaves the
	// prompt empty, which the check below rejects. A side ask never drains
	// them: those words belong to the thread's next turn, and a question asked
	// beside the thread must not eat what the thread was about to say.
	var noteClaim *pendingNoteClaim
	if !side {
		noteClaim = h.claimPendingNotes(sessID, req.ResumeQueued)
		defer h.settlePendingNotes(noteClaim, false)
		// A continuation also drains the live queue. The turn that owned a
		// note parks its leftovers on the handler's way out, so a note
		// accepted in the window between the last round and that exit has no
		// consumer left — waiting for a round that will never come is the
		// silent drop this whole path exists to remove. A normal ask leaves
		// the queue alone: its own round loop reads those notes at the next
		// boundary and acknowledges each one, which is the contract the
		// console's "delivered at round N" line depends on.
		var carried []pendingNote
		if noteClaim != nil {
			carried = noteClaim.notes
		}
		if len(carried) > 0 {
			switch {
			case req.ResumeQueued, req.Prompt == "":
				req.Prompt = carryText(carried)
			default:
				req.Prompt = carryText(carried) + "\n\n" + req.Prompt
			}
		}
	}
	if req.Prompt == "" {
		// A continuation request with nothing parked has nothing to resume;
		// falling through to the display prompt would execute it as a new
		// message.
		if req.ResumeQueued {
			writeErr(w, http.StatusConflict, errors.New("nothing queued to resume"))
			return
		}
		writeErr(w, http.StatusBadRequest, errors.New("prompt must not be empty"))
		return
	}

	// A side ask owns a server-side transcript from here on. The question is
	// filed before the model runs — a crash or a closed tab must not lose it —
	// and the replay the model sees is the conversation as it stood before this
	// question. The pane no longer sends its own copy: the session file is the
	// truth, so the conversation survives a reload, a second device and a panel
	// restart, and the answer keeps arriving after the pane is gone.
	var sideReplay []entry.Turn
	sideChatID := ""
	if side {
		// Which conversation beside the thread this question belongs to. A
		// pane that pressed `+` asks for a fresh one; a pane that names no
		// chat (an older console, or a thread whose list is empty) means the
		// active one, and only a thread with none at all mints a new one.
		// Either way the id is resolved before the question is filed, so the
		// answer can never land in a different transcript than the question.
		chat := sess.SideChatByID(req.SideChat)
		if chat == nil && req.SideChat == "" {
			chat = sess.ActiveSideChat()
		}
		if req.SideNew || chat == nil {
			updated, err := h.sessions.NewSideChat(sess.ID)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, errors.New("create side conversation failed"))
				return
			}
			sess = updated
			chat = sess.ActiveSideChat()
		}
		if chat == nil {
			writeErr(w, http.StatusInternalServerError, errors.New("no side conversation"))
			return
		}
		sideChatID = chat.ID
		budget := sessions.ReplayBudget(eng.ContextWindow()) / 2
		if budget < 4000 {
			budget = 4000
		}
		stored := sessions.TrimSideTurns(chat.Turns, budget)
		sideReplay = make([]entry.Turn, 0, len(stored))
		for _, t := range stored {
			sideReplay = append(sideReplay, entry.Turn{Role: t.Role, Content: t.Text})
		}
		if _, err := h.sessions.AppendSideTurnTo(sess.ID, sideChatID, sessions.SideTurn{Role: "user", Text: req.Prompt}); err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("save side turn failed"))
			return
		}
	}

	// A plan revision names the proposal it was written against, and that
	// proposal must still be revisable. Refuse anything else before the stream
	// starts: after these headers are flushed a conflict can only be painted as
	// a failed turn, and the newer proposal would already be the thing on
	// screen. Comparing the version alone was not enough — confirming does not
	// bump it, so a tab could revise a plan the user had already approved and
	// the engine would re-enter planning for it. The store re-checks the same
	// facts in the statement that retires the text; this one exists so the
	// answer is a clean 409 instead of an error event mid-turn.
	if req.PlanVersion > 0 {
		state, stateErr := eng.Conversations(h.sessions).State(r.Context(), sess.ID)
		if stateErr != nil {
			writeErr(w, http.StatusInternalServerError, stateErr)
			return
		}
		if state.ProposalVersion != req.PlanVersion ||
			state.ConfirmedVersion >= req.PlanVersion ||
			strings.TrimSpace(state.Proposal) == "" {
			writeErr(w, http.StatusConflict, conversation.ErrConflict)
			return
		}
	}

	// The round is read back in this console, so it records the console's
	// language, with the saved locale and engine locale as fallbacks.
	roundLocale := i18n.Parse(req.Locale)
	if roundLocale == "" {
		roundLocale = h.locale()
	}
	if roundLocale == "" {
		roundLocale = eng.Locale()
	}
	if req.ResumeQueued {
		if err := h.store.BeginIdleAskRound(execCtx, op.operationID, sess.ID, string(roundLocale)); err != nil {
			if errors.Is(err, core.ErrConflict) {
				writeErr(w, http.StatusConflict, err)
			} else {
				log.From(r.Context()).Warn("create automatic continuation round", "session", sess.ID, "err", err)
				writeErr(w, http.StatusInternalServerError, errors.New("create round failed"))
			}
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	// Flush headers immediately so the browser and reverse proxies establish the
	// live SSE stream right away rather than buffering until the first delta.
	flusher.Flush()

	var mu sync.Mutex
	send := func(event string, v any) bool {
		data, err := json.Marshal(v)
		if err != nil {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if _, err := w.Write([]byte("event: " + event + "\ndata: " + string(security.RedactJSON(data)) + "\n\n")); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	sendKeepAlive := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if _, err := w.Write([]byte(": keep-alive\n\n")); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// SSE keep-alive heartbeat comment every 5s keeps reverse proxies,
	// browsers, and OS power management from dropping an idle connection
	// while the model is thinking or waiting for sub-tasks.
	heartbeat := time.NewTicker(5 * time.Second)
	defer heartbeat.Stop()
	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)

	guard.Go(nil, "panel: sse keepalive", nil, func() {
		for {
			select {
			case <-heartbeat.C:
				if !sendKeepAlive() {
					return
				}
			case <-r.Context().Done():
				return
			case <-heartbeatDone:
				return
			}
		}
	})

	var progress askProgress
	// The answer's evidence trail: a side turn keeps the tool calls behind it,
	// so a reloaded pane shows what was checked, not only what was said. It is
	// display-only and never replayed to the model.
	var sideTrace []string
	var persistDisplay func(*activity.Record, string) bool
	cb := askengine.StreamCallbacks{
		OnActivity: func(record activity.Record) {
			if persistDisplay != nil && !persistDisplay(&record, "") {
				return
			}
			progress.activity(record)
			send("activity", record)
		},
		OnReasoning: func(text string) {
			if persistDisplay != nil && !persistDisplay(nil, text) {
				return
			}
			progress.delta(text, true)
			send("reasoning", map[string]string{"text": text})
		},
		OnDelta: func(text string) {
			// The streamed prose is the only copy of a reply that a cancelled
			// turn will ever have: once execCtx dies the model is never asked
			// again, so a turn that stops mid-answer used to persist the error
			// line alone and lose everything the user had already read. Keep
			// it here and file it with the stopped turn below.
			progress.delta(text, false)
			send("delta", map[string]string{"text": text})
		},
		// OnProgress (not OnStatus) so the structured event survives: the
		// browser re-localizes retry milestones from the fields instead of
		// scraping the English fallback sentence. Usage reports ride the same
		// callback but their own event: they are a counter update, not a
		// phase, and a status handler that overwrote the one-line note with
		// "usage" would erase what the turn is doing.
		OnProgress: func(p askengine.Progress) {
			if side && p.Kind == askengine.ProgressTool {
				label := p.Name
				if p.Detail != "" {
					label += " " + p.Detail
				}
				if len(sideTrace) < 50 && (len(sideTrace) == 0 || sideTrace[len(sideTrace)-1] != label) {
					sideTrace = append(sideTrace, label)
				}
			}
			if p.Kind == askengine.ProgressUsage {
				progress.usage(p.InputTokens+p.OutputTokens, p.Estimated)
				send("usage", map[string]any{
					"input": p.InputTokens, "output": p.OutputTokens, "estimated": p.Estimated,
				})
				return
			}
			ev := statusEventOf(p)
			progress.status(ev)
			send("status", ev)
		},
		// The task row exists now — name it on the wire immediately. This turn
		// does not finish until the task settles (askengine follows the row to
		// its outcome), so without this frame the console has no handle on the
		// work for the whole execution and can only show a spinner and one
		// line of status. With it the thread renders the employee's live
		// progress row from the moment the job is dispatched.
		OnTaskRow: func(taskID string) {
			progress.task(taskID)
			send("task", map[string]string{"task_id": taskID})
		},
	}
	// Only the main ask owns the thread's queue. A side ask has its own
	// transcript and must not consume or acknowledge the main ask's notes.
	//
	// Notes a round hands over are remembered here: the round loop drains them
	// before it calls the model, so a turn that then dies (provider outage, a
	// model error, a stop) has taken the words out of the queue without ever
	// showing an answer for them. The turn's exit puts those notes back in the
	// carry instead of letting the drain eat them.
	var consumedSteer []pendingNote
	if !side {
		cb.GetSteer = func() string {
			text, key := h.drainSteer(sess.ID)
			if text != "" {
				consumedSteer = append(consumedSteer, pendingNote{key: key, text: text, at: time.Now().Unix()})
			}
			return text
		}
		// The proof the note actually reached the model: a queued channel write
		// alone cannot distinguish "delivered next round" from "the turn ended
		// first". The console upgrades its "queued" note on this event.
		cb.OnSteerConsumed = func(text string, round int) {
			send("steer", map[string]any{"text": text, "round": round})
		}
	}

	// Every panel session is a workspace conversation: repo sessions run in
	// their worktree, non-repo ones in the shared work path. Pinning a
	// non-empty workDir for both keeps the memory wall (docs/memory-lifecycle.md) intact —
	// personal memory never enters a session prompt.
	workDir := eng.SessionWorkDir(sess)
	if !req.ResumeQueued {
		op, err = h.registerSessionAsk(opKey, cancel)
		if err != nil {
			message := "create operation failed"
			if errors.Is(err, errSessionDeleting) {
				message = errSessionDeleting.Error()
			}
			send("error", map[string]string{"message": message})
			return
		}
		defer h.unregisterSessionAsk(opKey, op)
		beginRound := h.store.BeginAskRound
		if side {
			beginRound = h.store.BeginSideAskRound
		}
		if err := beginRound(execCtx, op.operationID, sess.ID, string(roundLocale)); err != nil {
			send("error", map[string]string{"message": "create round failed"})
			return
		}
	}
	askStarted := time.Now()
	// Persist the dispatch boundary before the entry model can submit work.
	// A unique operation, rather than session ID, separates overlapping asks.
	roundID := op.operationID
	roundCtx, stopRound := context.WithCancel(execCtx)
	roundStatus := "interrupted"
	guard.Go(nil, "panel: ask round lease", nil, func() {
		tick := time.NewTicker(core.AskRoundLease / 3)
		defer tick.Stop()
		for {
			select {
			case <-roundCtx.Done():
				return
			case <-tick.C:
				_ = h.store.TouchAskRound(roundCtx, roundID)
			}
		}
	})
	defer func() {
		stopRound()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()
		_ = h.store.CloseAskRound(closeCtx, roundID, roundStatus)
	}()
	// The steer queue lives exactly as long as the turn that drains it. Notes
	// still in it when the turn ends are not dropped: a note typed into the
	// last round has no later boundary to land on, and throwing it away made
	// the composer's "queued" a promise nothing kept. They are parked in the
	// carry and announced on the stream, so the console opens the next turn
	// with them — and a console that never hears the frame (tab closed
	// mid-answer) leaves them for whatever prompt comes next. A side ask owns
	// no queue: its bytes never reach the thread.
	if !side {
		defer h.parkLeftovers(sess.ID, func(text string, count int) {
			send("queued_turn", map[string]any{"text": text, "count": count})
		})
	}
	if side {
		if err := h.sessions.StartSideOperationFor(sess.ID, sideChatID, sessions.Operation{
			ID: op.operationID, Status: core.StateRunning, StartedAt: askStarted,
		}); err != nil {
			send("error", map[string]string{"message": "save side operation failed"})
			return
		}
	} else {
		if err := h.sessions.StartOperation(sess.ID, sessions.Operation{
			ID: op.operationID, Status: core.StateRunning, StartedAt: askStarted,
		}); err != nil {
			send("error", map[string]string{"message": "save operation failed"})
			return
		}
	}

	persistDisplay = func(record *activity.Record, thought string) bool {
		if err := h.sessions.AppendDisplay(sess.ID, op.operationID, record, thought); err != nil {
			progress.status(map[string]any{"kind": "error", "text": "Could not persist execution evidence: " + err.Error()})
			send("error", map[string]string{"message": "Could not persist execution evidence"})
			cancel()
			return false
		}
		return true
	}
	finalOperation := sessions.Operation{ID: op.operationID, Status: core.StateFailed, Error: "ask interrupted before model execution"}
	// A round that consumed a note owes an answer for it. When the turn ends
	// failed or stopped, the note goes back to the carry so the next turn
	// opens with it — the alternative is the drain silently eating what the
	// composer promised would run. Registered after finalOperation so the
	// status it reads is the one the turn actually ended with.
	if !side {
		defer func() {
			if len(consumedSteer) == 0 {
				return
			}
			switch finalOperation.Status {
			case core.StateFailed, core.StateCancelled:
				// A turn that dispatched work has answered the note: the model
				// read it and acted on it, and the task's own failure is not the
				// directive going unread. Carrying it again would repeat the
				// instruction at the top of the next turn.
				if finalOperation.TaskID == "" {
					h.carryNotes(sess.ID, consumedSteer)
				}
			}
		}()
	}
	defer func() {
		saved := progress.snapshot(finalOperation)
		activityStatus := "unknown"
		if saved.Status == core.StateCancelled {
			activityStatus = "cancelled"
		}
		saved.Activities = activity.Settle(saved.Activities, activityStatus)
		if !side {
			_, _ = h.sessions.SetOperation(sess.ID, saved)
		} else {
			_, _ = h.sessions.SetSideOperation(sess.ID, saved)
		}
	}()
	if !side {
		if _, err := h.sessions.AppendTurn(sess.ID, sessions.Turn{OperationID: roundID, Role: "user", Text: req.Prompt}); err != nil {
			send("error", map[string]string{"message": "save turn failed"})
			return
		}
		h.settlePendingNotes(noteClaim, true)
	}
	// Announce the operation only after the user's turn is durable. The console
	// treats this frame as "the message was accepted" — it is what dismisses a
	// completed goal — so sending it first made a failed turn write look like a
	// delivered message: the goal disappeared with no bubble to replace it.
	operationEvent := map[string]string{"operation_id": op.operationID}
	if sideChatID != "" {
		operationEvent["side_chat"] = sideChatID
	}
	if !send("operation", operationEvent) {
		// The operation remains detached from the failed response writer and
		// continues to persist its final task/session result.
	}

	// Persist a bounded-cadence display checkpoint while the HTTP stream is
	// detached. Refresh observes real progress and the same operation identity.
	progressSessionID := sess.ID
	checkpointDone, checkpointStopped := make(chan struct{}), make(chan struct{})
	guard.Go(nil, "panel: ask progress", nil, func() {
		defer close(checkpointStopped)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-checkpointDone:
				return
			case <-tick.C:
				if !side {
					_, _ = h.sessions.SetOperation(progressSessionID, progress.snapshot(sessions.Operation{
						ID: op.operationID, Status: core.StateRunning,
					}))
				} else {
					_, _ = h.sessions.SetSideOperation(progressSessionID, progress.snapshot(sessions.Operation{
						ID: op.operationID, Status: core.StateRunning, StartedAt: askStarted,
					}))
				}
			}
		}
	})
	var stopCheckpointOnce sync.Once
	stopCheckpoint := func() { stopCheckpointOnce.Do(func() { close(checkpointDone); <-checkpointStopped }) }
	defer stopCheckpoint()

	// History is the thread as it stands, auto-compacted when it overflows
	// the replay budget (the compacted prefix survives as sess.Summary and
	// replays as a leading context note). The user turn is persisted first
	// (a failed ask still leaves the question in the thread, like codex/claude
	// code) but excluded from the replay: AskTurns carries the prompt itself,
	// so replaying the persisted copy too would send two consecutive user
	// messages — a 400 from strict providers.
	var history []entry.Turn
	budget := sessions.ReplayBudget(eng.ContextWindow())
	// Compaction rewrites the stored thread, so a side ask leaves it alone: its
	// replay is a snapshot, and a snapshot must not change what it copies. A
	// thread long enough to need compaction still replays its budget-bounded
	// tail below.
	if !side {
		if evicted, _ := sessions.SplitForBudget(sess.ReplayTurns(), budget); len(evicted) > 0 {
			cb.OnProgress(askengine.Progress{Kind: askengine.ProgressTool, Name: "conversation_compact"})
		}
		compactCtx, compactCancel := context.WithTimeout(execCtx, 30*time.Second)
		defer compactCancel()
		if updated, err := h.sessions.CompactHistory(compactCtx, sess.ID, budget,
			func(ctx context.Context, evicted []sessions.Turn) (string, error) {
				turns := make([]entry.Turn, 0, len(evicted))
				for _, t := range evicted {
					turns = append(turns, entry.Turn{Role: t.Role, Content: eng.HistoryText(ctx, sess.ID, t)})
				}
				return eng.SummarizeTurns(ctx, turns)
			}); err == nil {
			sess = updated
		}
	}
	if sess.Summary != "" {
		history = append(history, entry.Turn{Role: "user", Content: sessions.SummaryMarker + "\n" + sess.Summary})
	}
	// The replay stays budget-bounded even when compaction could not run
	// (summarize failed or thread fits): the stored thread keeps every turn,
	// only the model's view is trimmed to the tail that fits.
	_, kept := sessions.SplitForBudget(sess.ReplayTurns(), budget)
	for _, t := range kept {
		if t.OperationID == roundID && t.Role == "user" {
			continue
		}
		history = append(history, entry.Turn{Role: t.Role, Content: eng.HistoryText(execCtx, sess.ID, t)})
	}

	// Pre-execution questions (entry clarify + the large-task plan card) park
	// this turn on the browser: the question rides the same SSE stream, the
	// answer comes back through POST /api/sessions/{id}/clarify, and the same
	// AskTurnsScoped call continues with it. A closed stream, a cancelled
	// operation or the request context ending releases the wait; the engine
	// then treats the turn as interrupted instead of holding a goroutine.
	cb.OnQuestion = func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
		ch := make(chan []entry.ClarifyAnswer, 1)
		h.setClarifyWaiter(sess.ID, op.operationID, ch)
		defer h.clearClarifyWaiter(op.operationID)
		if !send("question", map[string]any{
			"operation_id":  op.operationID,
			"clarification": spec,
		}) {
			return nil, false
		}
		select {
		case answers := <-ch:
			return answers, true
		case <-execCtx.Done():
			return nil, false
		case <-r.Context().Done():
			return nil, false
		}
	}

	// Duration includes accepted setup/compaction as well as inference: that
	// wait is visible to the user and must not vanish after a reload.
	// A side ask binds remembered approvals to its own bucket: a "session"
	// grant given beside the thread must not silently answer for the thread.
	approvalSession := sess.ID
	if side {
		approvalSession = sess.ID + sideOperationSuffix
	}
	eng.Conversations(h.sessions)
	out, err := eng.AskTurnsScoped(execCtx, history, req.Prompt, askengine.AskScope{
		Mode:           req.Mode,
		PlanVersion:    req.PlanVersion,
		ReplyTo:        req.ReplyTo,
		InputReply:     input,
		PersonalMemory: true,
		RoundID:        roundID,
		Project:        sess.Project,
		WorkDir:        workDir,
		SessionID:      approvalSession,
		Node:           req.Node,
		Agents:         team,
		FallbackAgents: backups,
		PermissionMode: permission,
		Side:           side,
		SideTurns:      sideReplay,
	}, req.Authorize, cb)
	roundStatus = "closed"
	if execCtx.Err() != nil {
		roundStatus = "stopped"
	}
	askDuration := time.Since(askStarted).Milliseconds()
	stopCheckpoint()
	terminalActivityStatus := "unknown"
	if execCtx.Err() != nil {
		terminalActivityStatus = "cancelled"
	}
	progress.settle(terminalActivityStatus)
	finalProgress := progress.snapshot(sessions.Operation{})
	if out != nil && finalProgress.Thought == "" {
		finalProgress.Thought = out.Thought
		progress.delta(out.Thought, true)
	}
	if err != nil {
		msg := err.Error()
		status := core.StateFailed
		if errors.Is(err, context.Canceled) || execCtx.Err() != nil {
			msg = i18n.T(h.locale(), "web.session.cancelled")
			status = core.StateCancelled
		}
		// A model-config failure (dead/absent key, bad endpoint, retired
		// model id) is the one error class with a dedicated fix surface:
		// tag it so the console renders a jump-to-settings affordance on
		// the bubble, including on the persisted turn a reload replays.
		code := ""
		if entry.IsModelConfigError(err) {
			code = "model_config"
		}
		// A classified model failure carries its kind + provider detail so
		// the console can render the troubleshooting <details> under the
		// bubble — and so a thread reloaded from disk can too, via the
		// persisted turn.
		var ce *entry.ClassifyError
		var errKind, errDetail string
		var errStatus int
		if errors.As(err, &ce) {
			errKind, errDetail, errStatus = ce.Kind, ce.Detail, ce.Status
		}
		errPayload := map[string]any{"message": msg, "code": code}
		if errKind != "" {
			errPayload["kind"] = errKind
		}
		if errStatus > 0 {
			errPayload["http_status"] = errStatus
		}
		if errDetail != "" {
			errPayload["detail"] = errDetail
		}
		// A side operation settles together with its answer in
		// FinishSideOperation below, so a reader never sees "done" before the
		// turn is on disk. The main thread keeps its own two-step order.
		finalOperation = sessions.Operation{ID: op.operationID, Status: status, Error: msg}
		send("error", errPayload)
		// The failed turn carries its duration too: "it died after 40 seconds"
		// is the first thing you want to know about a timeout.
		//
		// A stopped turn keeps the prose it already showed: the reply is not
		// coming back — cancellation ends the ask — so filing only the error
		// line would erase from the thread everything the user just read. The
		// partial answer is filed as the turn's text and the stop note rides
		// along, rather than the other way round.
		text := "⚠ " + msg
		kind := "error"
		if status != core.StateCancelled && finalProgress.Text != "" {
			text = strings.TrimRight(finalProgress.Text, " \t\r\n") + "\n\n" + text
		}
		if status == core.StateCancelled {
			kind = "answer"
			text = strings.TrimRight(finalProgress.Text, " \t\r\n")
			if text == "" {
				text = msg
			}
		}
		if side {
			_, _ = h.sessions.FinishSideOperation(sess.ID, op.operationID, sessions.SideTurn{
				Activities: finalProgress.Activities, Thought: finalProgress.Thought,
				Role: "assistant", Text: text, Tools: sideTrace, Tokens: out.Tokens(),
				DurationMS: askDuration, Error: msg,
			}, progress.snapshot(finalOperation))
		} else {
			_, _ = h.sessions.AppendTurn(sess.ID, sessions.Turn{
				Activities:     finalProgress.Activities,
				IdempotencyKey: "ask:" + roundID + ":reply", OperationID: roundID, Thought: finalProgress.Thought, Role: "assistant", Text: text, Kind: kind, Code: code,
				ErrKind: errKind, ErrDetail: errDetail,
				DurationMS: askDuration,
				// A stopped turn still consumed tokens up to the cut, and the
				// reloaded thread should show what it cost.
				Tokens: out.Tokens(),
			})
		}
		return
	}

	res := planResultOf(out)
	operationStatus := core.StateDone
	if out.Kind == "task" && out.TaskState != "" {
		operationStatus = out.TaskState
	}
	// A side operation settles together with its answer in
	// FinishSideOperation below: a poller that sees "done" can read the turn in
	// the same breath.
	if side {
		operationStatus = core.StateDone
	}
	finalOperation = sessions.Operation{ID: op.operationID, Status: operationStatus, TaskID: out.TaskID, Error: out.Stderr}
	saveFailure := func() {
		msg := i18n.T(h.locale(), "web.session.saveFailed")
		finalOperation.Status, finalOperation.Error = core.StateFailed, msg
		send("error", map[string]string{"message": msg, "code": "persistence"})
	}

	// Queue redesign: bind a spawned task back to this session so the board
	// card can jump into it and the session streams the task's progress. A
	// side ask dispatches real work too, so it binds the same way.
	if out.Kind == "task" && out.TaskID != "" {
		// Bookkeeping only; the result already streamed to the client.
		_ = h.store.SetSessionID(context.WithoutCancel(r.Context()), out.TaskID, sess.ID)
	}

	// A round can dispatch a batch: the model emits several `task_submit`
	// calls and the engine enqueues every one, but the Result only carries the
	// last receipt. Filing one turn from that receipt left the thread showing
	// a single card while the task board showed all three rows — "two agents
	// running" above a board of three. One turn per dispatch puts the
	// transcript back in step with the board, and gives each card its own
	// link. The model's own answer, when it wrote one, keeps the single-turn
	// path: prose plus a batch of receipts has no place in one bubble.
	if !side && out.Kind == "task" && len(out.Dispatched) > 1 && out.Answer == "" {
		var turns []sessions.Turn
		for i, d := range out.Dispatched {
			batch := sessions.Turn{
				IdempotencyKey: "ask:" + roundID + ":dispatch:" + d.TaskID,
				OperationID:    roundID,
				Role:           "assistant",
				Kind:           "task",
				Text:           i18n.Tf(h.locale(), "web.session.dispatched", "title", d.TaskTitle, "id", d.TaskID),
				Ref:            d.TaskID,
			}
			// The clock belongs to the ask, not to each row: only the last
			// receipt carries it, so the thread does not print the same
			// duration three times.
			if i == len(out.Dispatched)-1 {
				batch.Thought = finalProgress.Thought
				batch.Activities = finalProgress.Activities
				batch.DurationMS = askDuration
				batch.Model = out.EntryModel
			}
			turns = append(turns, batch)
		}
		if _, err := h.sessions.AppendTurns(sess.ID, turns...); err != nil {
			saveFailure()
			return
		}
		send("result", res)
		return
	}

	turn := sessions.Turn{
		Activities:     finalProgress.Activities,
		IdempotencyKey: "ask:" + roundID + ":reply",
		OperationID:    roundID,
		Thought:        finalProgress.Thought,
		Role:           "assistant",
		Kind:           out.Kind,
		DurationMS:     askDuration,
		// The model that answered, filed with the turn: the console prints it
		// beside the reply's copy button, and `out` only exists for the live
		// stream — a reloaded thread reads this instead.
		Model:        out.EntryModel,
		Tokens:       out.Tokens(),
		Intelligence: out.Intelligence,
		// An interrupted tool loop tells the user the real model error is in
		// the warning. Persist it so a reloaded thread still has the promise's
		// other half; replay ignores this field (sessionTurnEntries).
		Warning: out.Warning,
	}
	switch out.Kind {
	case "task":
		// Queue mode: the turn records the dispatch (the finalizer folds the
		// outcome as its own turn once the task lands in a terminal state).
		// A bare task id used to be the text — unreadable in the thread and
		// meaningless noise when the next ask replays the history to the
		// model.
		turn.Text = i18n.Tf(h.locale(), "web.session.dispatched", "title", out.TaskTitle, "id", out.TaskID)
		if side {
			// A side turn has no per-task cards; a batch reads as one list of
			// receipts, each naming its own id.
			if len(out.Dispatched) > 1 && out.Answer == "" {
				lines := make([]string, 0, len(out.Dispatched))
				for _, d := range out.Dispatched {
					lines = append(lines, i18n.Tf(h.locale(), "web.session.dispatched", "title", d.TaskTitle, "id", d.TaskID))
				}
				turn.Text = strings.Join(lines, "\n")
			}
		}
		if out.TaskID == "" {
			// Submission failed before a row existed — the id/title are
			// empty and the bare template above hides the actual reason.
			// Surface the failure instead.
			turn.Kind = "error"
			turn.Text = "⚠ " + out.Stderr
			if turn.Text == "⚠ " {
				turn.Text = "⚠ " + i18n.T(h.locale(), "web.session.submitFailed")
			}
		}
		if out.Answer != "" {
			turn.Text = out.Answer
		}
		turn.Ref = out.TaskID
	case "plan":
		// The receipt is the orchestration half of the report: what was
		// started, how many stages it was cut into, and the id the plan board
		// answers to. Each stage's own answer arrives as its employee finishes
		// (the session finalizer, one compact turn per stage).
		turn.Text = i18n.Tf(h.locale(), "web.session.planStarted",
			"goal", out.PlanGoal,
			"count", strconv.Itoa(len(out.PlanStages)),
			"id", out.PlanID,
		)
		if out.Answer != "" {
			turn.Text = out.Answer
		}
		turn.Ref = out.PlanID
	default:
		turn.Text = out.Answer
	}
	if side {
		errText := ""
		if turn.Kind == "error" {
			errText = strings.TrimPrefix(turn.Text, "⚠ ")
		}
		ok, err := h.sessions.FinishSideOperation(sess.ID, op.operationID, sessions.SideTurn{
			Activities: finalProgress.Activities, Thought: finalProgress.Thought,
			Role: "assistant", Text: turn.Text, Tools: sideTrace, TaskID: out.TaskID,
			Tokens: turn.Tokens, DurationMS: turn.DurationMS, Error: errText,
		}, progress.snapshot(sessions.Operation{
			// The side operation tracks the ask, not the work it dispatched: the
			// answer is filed, so the ask is done even if the task is still
			// queued or running.
			ID: op.operationID, Status: core.StateDone, TaskID: out.TaskID, Error: out.Stderr,
		}))
		if err != nil || !ok {
			saveFailure()
			return
		}
	} else {
		if _, err := h.sessions.AppendTurn(sess.ID, turn); err != nil {
			saveFailure()
			return
		}
	}
	send("result", res)
}

// ---- Session uploads ----

// Upload caps. One file is capped per part, and a session's uploads directory
// is capped in total — the oldest files are dropped to make room, so a
// thread's attachments cannot grow without bound.
const (
	maxUploadFileBytes  = 25 << 20  // 25 MiB per file
	maxUploadTotalBytes = 128 << 20 // 128 MiB per session
	// maxUploadBodyBytes bounds one multipart request: several files, each of
	// which the handler caps at maxUploadFileBytes, plus envelope overhead and
	// slack for the other form fields.
	maxUploadBodyBytes = 4*maxUploadFileBytes + (1 << 20)
)

// sessionUploadDir returns the directory a session's uploads live in.
// With a worktree it is <worktree>/.openpanda/uploads
// — inside the worktree, so it rides the session's own lifecycle: deleting a
// thread deletes its uploads with it, which is the per-session cleanup.
// Without a worktree (a work path that is not a repository) it falls back to
// a per-session directory under the work path, which the panel deletes with
// the thread instead.
func sessionUploadDir(sess *sessions.Session, workPath string) (string, error) {
	if sess.Worktree != "" {
		return filepath.Abs(filepath.Join(sess.Worktree, ".openpanda", "uploads"))
	}
	if workPath == "" {
		return "", errors.New("session has no worktree and no work path")
	}
	return filepath.Abs(filepath.Join(workPath, ".openpanda", "uploads", sess.ID))
}

// removeSessionUploads deletes a session's fallback uploads directory — the
// non-repo case, where uploads would otherwise outlive the thread. The
// worktree case is handled by removing the worktree itself.
func (h *handler) removeSessionUploads(id string) {
	// Validate again at the filesystem boundary, including callers that do
	// not load a session first. An id must name exactly one child directory.
	if !sessions.ValidID(id) {
		return
	}
	var workPath string
	h.readCfg(func(c *config.Config) { workPath = c.Storage.WorkPath })
	if workPath == "" {
		return
	}
	_ = os.RemoveAll(filepath.Join(workPath, ".openpanda", "uploads", id))
}

// uploadedFile is the wire form of one uploaded file in the response to
// POST /api/sessions/{id}/upload.
type uploadedFile struct {
	Name string `json:"name"`
	Path string `json:"path"` // absolute — what /api/fs/read accepts
	// Mention is what the composer inserts: a path the fs endpoints resolve —
	// session-cwd relative when the file sits inside it (the same shape the
	// @file completion types), absolute otherwise.
	Size    int64  `json:"size"`
	Mention string `json:"mention"`
}

// uploadSessionFile serves POST /api/sessions/{id}/upload — multipart bodies
// ("file" parts) saved into the session's uploads directory, then referenced
// from the composer as @path the same way browsed files are.
func (h *handler) uploadSessionFile(w http.ResponseWriter, r *http.Request) {
	sess, err := h.sessions.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, errors.New("no such session"))
		return
	}
	var workPath string
	h.readCfg(func(c *config.Config) { workPath = c.Storage.WorkPath })
	dir, err := sessionUploadDir(sess, workPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("multipart body required"))
		return
	}

	cwd := h.sessionCwd(sess.ID)
	if cwd == "" {
		cwd = workPath
	}

	// Parse the whole batch outside the visible uploads before publishing
	// anything. A later bad part must not leave earlier files behind.
	staging, err := os.MkdirTemp(dir, ".batch-")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("save failed"))
		return
	}
	defer os.RemoveAll(staging)
	var out []uploadedFile
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var over *http.MaxBytesError
			if errors.As(err, &over) {
				writeErr(w, http.StatusRequestEntityTooLarge, fmt.Errorf("upload exceeds %d MiB per request", over.Limit>>20))
			} else {
				writeErr(w, http.StatusBadRequest, errors.New("bad multipart body"))
			}
			return
		}
		if part.FormName() != "file" {
			part.Close()
			continue
		}
		name := filepath.Base(part.FileName())
		if name == "" || name == "." || name == string(filepath.Separator) {
			part.Close()
			continue
		}
		// A mention is one whitespace-delimited token, so the on-disk name
		// must be too — and a leading dot would hide it from the fs listing.
		name = strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' {
				return '_'
			}
			return r
		}, name)
		name = strings.TrimPrefix(name, ".")
		if name == "" {
			part.Close()
			continue
		}
		dst, err := os.OpenFile(filepath.Join(staging, strconv.Itoa(len(out))), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("save failed"))
			return
		}
		n, copyErr := io.Copy(dst, io.LimitReader(part, maxUploadFileBytes+1))
		closeErr := dst.Close()
		if copyErr != nil || closeErr != nil || n > maxUploadFileBytes {
			var over *http.MaxBytesError
			switch {
			case n > maxUploadFileBytes:
				writeErr(w, http.StatusRequestEntityTooLarge,
					fmt.Errorf("file exceeds %d MiB", maxUploadFileBytes>>20))
			case errors.As(copyErr, &over):
				// The request as a whole went past the body cap (several files
				// in one call). Saying "save failed" pointed at the disk for a
				// limit the client can see and stay under.
				writeErr(w, http.StatusRequestEntityTooLarge,
					fmt.Errorf("upload exceeds %d MiB per request", over.Limit>>20))
			default:
				writeErr(w, http.StatusInternalServerError, errors.New("save failed"))
			}
			return
		}
		out = append(out, uploadedFile{Name: name, Size: n})
	}
	if len(out) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("no file parts"))
		return
	}
	if err := h.publishSessionUploads(r.Context(), dir, staging, cwd, out); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("save failed"))
		return
	}
	writeJSON(w, map[string]any{"files": out})
}

// Serialize publishing and pruning within the panel. Body reads and staging
// still run concurrently. Exclusive reservations protect names across panels.
var sessionUploadPublishMu sync.Mutex

func (h *handler) publishSessionUploads(ctx context.Context, dir, staging, cwd string, files []uploadedFile) (err error) {
	sessionUploadPublishMu.Lock()
	defer sessionUploadPublishMu.Unlock()
	defer func() {
		if err != nil {
			for _, file := range files {
				if file.Path != "" {
					_ = os.Remove(file.Path)
				}
			}
		}
	}()
	stamp := time.Now().UnixMilli()
	for i := range files {
		file := &files[i]
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := fmt.Sprintf("%d-%s", stamp, file.Name)
			stamp++
			path := filepath.Join(dir, name)
			reservation, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			if err != nil {
				return err
			}
			file.Name, file.Path = name, path
			if err := reservation.Close(); err != nil {
				return err
			}
			break
		}
		if err := os.Rename(filepath.Join(staging, strconv.Itoa(i)), file.Path); err != nil {
			return err
		}
		file.Mention = uploadMention(cwd, file.Path)
	}
	h.trimSessionUploads(dir, files)
	return nil
}

// uploadMention renders the path the composer inserts for an uploaded file:
// relative to the session's cwd when the file sits inside it, absolute otherwise.
// Both resolve through /api/fs/read, and a relative mention stays short.
func uploadMention(cwd, abs string) string {
	if cwd == "" {
		return abs
	}
	rabs, err := filepath.Abs(cwd)
	if err != nil {
		return abs
	}
	if real, err := filepath.EvalSymlinks(rabs); err == nil {
		rabs = real
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	rel, err := filepath.Rel(rabs, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return abs
	}
	return filepath.ToSlash(rel)
}

// resolveLegacyUpload keeps uploads already saved as node-relative mentions
// readable. Limit the translation to this session's exact old upload path.
func (h *handler) resolveLegacyUpload(id, cwd, reqPath string) string {
	id = strings.TrimSpace(id)
	if cwd == "" || h.sessions == nil || !sessions.ValidID(id) || !filepath.IsLocal(reqPath) {
		return reqPath
	}
	parent := filepath.Dir(reqPath)
	slashParent := "/" + filepath.ToSlash(parent)
	if !strings.HasSuffix(slashParent, "/.openpanda/uploads") &&
		!strings.HasSuffix(slashParent, "/.openpanda/uploads/"+id) {
		return reqPath
	}
	sess, err := h.sessions.Get(id)
	if err != nil {
		return reqPath
	}
	var workPath string
	h.readCfg(func(c *config.Config) { workPath = c.Storage.WorkPath })
	dir, err := sessionUploadDir(sess, workPath)
	if err != nil || filepath.Clean(uploadMention(workPath, dir)) != parent {
		return reqPath
	}
	return filepath.Join(dir, filepath.Base(reqPath))
}

// trimSessionUploads keeps a session's uploads under its total budget by
// dropping the oldest prior uploads first. Files about to be returned to
// this request are kept even if they were staged before another batch finished.
func (h *handler) trimSessionUploads(dir string, justPublished []uploadedFile) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type up struct {
		name string
		size int64
		mod  time.Time
	}
	var files []up
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, up{e.Name(), info.Size(), info.ModTime()})
			total += info.Size()
		}
	}
	if total <= maxUploadTotalBytes {
		return
	}
	keep := make(map[string]bool, len(justPublished))
	for _, file := range justPublished {
		keep[file.Name] = true
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, f := range files {
		if total <= maxUploadTotalBytes {
			return
		}
		if keep[f.name] {
			continue
		}
		if os.Remove(filepath.Join(dir, f.name)) == nil {
			total -= f.size
		}
	}
}

// Additional staff must already be authorized in this conversation. A stale
// client can never restore a removed employee by listing it as a backup.
func turnBackups(primary, authorized, requested []string) ([]string, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	names, err := cleanTeam(requested)
	if err != nil {
		return nil, err
	}
	if len(primary) == 0 || len(names)+len(primary) > sessions.MaxTeam {
		return nil, errors.New("invalid backup team size")
	}
	for _, name := range names {
		if !slices.Contains(authorized, name) || slices.Contains(primary, name) {
			return nil, errors.New("invalid backup employee")
		}
	}
	return names, nil
}
