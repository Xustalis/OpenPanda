// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// eventsPollInterval is how often the SSE feed re-checks the task/node
// fingerprint. One second keeps the web queue feeling live without loading
// the store.
const eventsPollInterval = time.Second

// fingerprintScanTimeout bounds one shared fingerprint scan. The scan answers
// for every stream in its window, so it is detached from the requesting
// client's context (see cachedTaskFingerprint) and needs a bound of its own.
const fingerprintScanTimeout = 5 * time.Second

// maxEventStreams bounds concurrent SSE connections. Each one costs a goroutine
// and two tickers for as long as the client stays connected, and the client —
// a browser tab or a CLI — holds the same token, so without a ceiling a single
// authenticated caller can hold the process open indefinitely.
const maxEventStreams = 64

// openEventStreams counts the live connections checked against that ceiling.
var openEventStreams atomic.Int64

// traceEventTypes is the live-narrative visibility set pushed over SSE as
// event: trace when the caller opts in with ?trace=1. The first eight are the
// decision-orbit tracks (core/trace.go); the rest are the agent-activity
// stream — tool calls, thinking, progress, usage — so the queue's live line
// and the orbit pill can say what the task is *doing*, not only which stage
// it reached. Consumers that only read orbit types ignore the rest.
var traceEventTypes = map[string]bool{
	"reasoning":                 true,
	"classify_result":           true,
	"route_decision":            true,
	"delegation_hop":            true,
	"exec_agent_start":          true,
	"adapter_execution_profile": true,
	"harness_attempt_result":    true,
	"agent_switch":              true,
	"skill_load":                true,
	"prompt_context":            true,
	"supervision_round":         true,
	"tier2_triggered":           true,
	"plan_stage_changed":        true,
	"plan_intervention":         true,
	"plan_adjustment_read":      true,
	"artifact_transfer":         true,
	"agent_event":               true,
	"progress":                  true,
	"agent_usage":               true,
	"agent_fallback":            true,
	"judge_start":               true,
	"supervise":                 true,
	"result":                    true,
	"context_overflow":          true,
	"clarification":             true,
	"verdict":                   true,
	"model_injection":           true,
	// User messages, both halves: the post and the round that folded it. The
	// live stream is where "queued" becomes "read" without a page reload, so a
	// console that never subscribed here could only poll for it.
	"user_msg":          true,
	"user_msg_consumed": true,
}

// traceDataClip bounds any string inside a pushed trace's data object. Tool
// outputs and thinking blocks can run to tens of KB; the live stream only
// needs enough to name the step — the full row stays fetchable via the
// task's events list.
const traceDataClip = 700

// clipTraceData returns v with over-long strings truncated. Structure is
// preserved — small fields (names, ids, flags, short args) arrive intact so
// consumers can still switch on them.
func clipTraceData(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = clipTraceData(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = clipTraceData(val)
		}
		return out
	case string:
		if len(x) > traceDataClip {
			return x[:traceDataClip] + "…"
		}
		return x
	default:
		return v
	}
}

// events serves GET /api/events — a Server-Sent Events stream. Whenever the
// fingerprint of the task set (id:state:updated) or the node set changes, a
// "change" event is pushed so the client can re-fetch /api/tasks and
// /api/nodes. A comment heartbeat every ~15s keeps proxies from idling the
// connection out. This is deliberately a change signal, not a data payload:
// the client keeps using the regular JSON endpoints, so SSE adds no second
// serialization of task rows to maintain.
//
// When `?trace=1` is present the stream also emits `event: trace` events as
// new decision-orbit rows land in task_events. Each is a JSON body:
//
//	{"id": 123, "task_id": "t_42", "ts": 1787000000,
//	 "type": "route_decision", "data": {...}}
//
// The numeric `id` is monotonic per connection so clients can tolerate
// reconnects and replay any gaps by fetching the task's full event list once.
func (h *handler) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errNoFlusher)
		return
	}
	if n := openEventStreams.Add(1); n > maxEventStreams {
		openEventStreams.Add(-1)
		writeErr(w, http.StatusTooManyRequests,
			fmt.Errorf("too many event streams (limit %d)", maxEventStreams))
		return
	}
	defer openEventStreams.Add(-1)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Tell reverse proxies to pass frames through as they are written. nginx
	// buffers proxied responses by default, which turns this into a stream
	// that arrives in clumps when its buffer fills — the console looks frozen
	// and a manual reload (a plain fetch) is the only thing that updates it.
	// The ask stream sets the same header; this one was the odd feed out.
	w.Header().Set("X-Accel-Buffering", "no")

	wantTraces := r.URL.Query().Get("trace") == "1"

	// Announce the initial state so a fresh client fetches once immediately.
	w.Write([]byte("event: change\ndata: init\n\n"))
	flusher.Flush()

	var lastTask, lastNode, lastRem, lastSess, lastTodo, lastPair, lastAsst string
	// trace watermark: the highest task_events.id we have already delivered.
	// The stream is a post-connect delta by design — the orbit hydrates from
	// GET /api/tasks/{id} and the board reads each task's last_event stamp,
	// so starting at the current max keeps a connect from replaying (and now
	// with the agent-activity stream in the set, flooding) the whole history.
	// An event landing between this read and the first tick still ships:
	// pushNewTraces takes everything past the watermark.
	var lastTraceID int64
	if wantTraces && h.db != nil {
		_ = h.db.QueryRowContext(r.Context(),
			`SELECT COALESCE(MAX(id), 0) FROM task_events`).Scan(&lastTraceID)
	}
	first := true
	var lastConversationID int64
	if h.db != nil {
		_ = h.db.QueryRowContext(r.Context(), "SELECT COALESCE(MAX(id),0) FROM conversation_events").Scan(&lastConversationID)
	}
	ticker := time.NewTicker(eventsPollInterval)
	defer ticker.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": heartbeat\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			lastConversationID = h.pushConversationEvents(r.Context(), w, flusher, lastConversationID)
			taskFP, err := h.cachedTaskFingerprint(r)
			if err != nil {
				return // store failure: drop the stream; the client reconnects
			}
			nodeFP := h.cachedNodeFingerprint()
			remFP := h.cachedReminderFingerprint()
			sessFP := h.cachedSessionFingerprint()
			todoFP := h.cachedTodoFingerprint()
			pairFP := h.cachedPairFingerprint()
			asstFP := h.cachedAssistantFingerprint()
			fpChanged := first || taskFP != lastTask || nodeFP != lastNode || remFP != lastRem ||
				sessFP != lastSess || todoFP != lastTodo || pairFP != lastPair || asstFP != lastAsst
			if fpChanged {
				first = false
				lastTask, lastNode, lastRem, lastSess, lastTodo, lastPair, lastAsst = taskFP, nodeFP, remFP, sessFP, todoFP, pairFP, asstFP
				kinds := []string{"tasks"}
				if nodeFP != "" {
					kinds = append(kinds, "nodes")
				}
				if remFP != "" {
					kinds = append(kinds, "reminders")
				}
				if sessFP != "" {
					kinds = append(kinds, "sessions")
				}
				if todoFP != "" {
					kinds = append(kinds, "todos")
				}
				if pairFP != "" {
					kinds = append(kinds, "pairs")
				}
				if asstFP != "" {
					kinds = append(kinds, "assistant")
				}
				// Fixed-slot fingerprint field — task/node/reminder/session/todo/
				// pair/assistant — so a missing middle fingerprint never shifts
				// earlier slots. Older clients read the prefix and ignore the tail.
				data := taskFP + "/" + nodeFP + "/" + remFP + "/" + sessFP + "/" + todoFP + "/" + pairFP + "/" + asstFP
				if _, err := w.Write([]byte("event: change\ndata: " + strings.Join(kinds, ",") + " " + data + "\n\n")); err != nil {
					return
				}
				flusher.Flush()
			}

			if wantTraces && h.db != nil {
				lastTraceID = h.pushNewTraces(r.Context(), w, flusher, lastTraceID)
			}
		}
	}
}

// traceBatchSize is how many rows one read of the trace feed requests, and
// traceCatchupBudget is how long a single tick may spend draining a backlog.
// Together they mean a burst is caught up within a tick or two instead of
// outrunning the stream for good.
const (
	traceBatchSize     = 500
	traceCatchupBudget = 250 * time.Millisecond
)

// pushNewTraces delivers every trace-class row from task_events with id >
// watermark as one SSE `event: trace` frame per row, and returns the new
// watermark. It drains in batches while rows keep coming: a single fixed batch
// per tick is a ceiling, not a bound, and an agent (or several in parallel)
// writing faster than that pushed the watermark further behind every second
// for the whole run — the console's live line drifted instead of skipping.
//
// On a read error the previous watermark comes back so the next tick retries;
// a visibility glitch never kills the stream.
func (h *handler) pushNewTraces(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, watermark int64) int64 {
	deadline := time.Now().Add(traceCatchupBudget)
	for {
		next, full := h.pushTraceBatch(ctx, w, watermark)
		if next != watermark {
			watermark = next
			flusher.Flush()
		}
		if !full || time.Now().After(deadline) {
			return watermark
		}
	}
}

// pushTraceBatch delivers one batch past the watermark and reports whether the
// batch came back full, which means there is probably more waiting.
func (h *handler) pushTraceBatch(ctx context.Context, w http.ResponseWriter, watermark int64) (int64, bool) {
	rows, err := h.db.QueryContext(ctx,
		`SELECT id, task_id, ts, type, COALESCE(data_json, '{}')
		   FROM task_events
		  WHERE id > ?
		  ORDER BY id ASC
		  LIMIT ?`, watermark, traceBatchSize)
	if err != nil {
		return watermark, false
	}
	defer rows.Close()
	pushed := watermark
	count := 0
	failed := false
	for rows.Next() {
		count++
		var (
			id       int64
			taskID   string
			ts       int64
			typ      string
			dataJSON string
		)
		if err := rows.Scan(&id, &taskID, &ts, &typ, &dataJSON); err != nil {
			failed = true
			break
		}
		if !traceEventTypes[typ] {
			// Advance watermark even for non-trace rows so we don't re-scan the
			// same prefix every tick.
			pushed = id
			continue
		}
		body := map[string]any{
			"id":      id,
			"task_id": taskID,
			"ts":      ts,
			"type":    typ,
		}
		// data is already JSON; embed it as a decoded object so the browser
		// reads {data:{...}}, not {data:"{...}"}.
		var raw any
		if err := json.Unmarshal(security.RedactJSON([]byte(dataJSON)), &raw); err == nil {
			body["data"] = clipTraceData(raw)
		} else {
			body["data"] = security.Redact(dataJSON)
		}
		buf, err := json.Marshal(body)
		if err != nil {
			failed = true
			break
		}
		if _, err := w.Write([]byte("event: trace\ndata: " + string(buf) + "\n\n")); err != nil {
			failed = true
			break
		}
		pushed = id
	}
	if rows.Err() != nil || failed {
		// Keep what actually went out; the client dedups by trace id, and
		// re-sending the whole batch would only stall the next tick too.
		return pushed, false
	}
	return pushed, count == traceBatchSize
}

var errNoFlusher = &staticError{msg: "streaming unsupported"}

type staticError struct{ msg string }

func (e *staticError) Error() string { return e.msg }

// taskFingerprint digests the visible task set (id:state:updated per task)
// into a hex string; a changed task or a new/deleted task changes it.
func (h *handler) taskFingerprint(r *http.Request) (string, error) {
	return h.cachedTaskFingerprint(r)
}

// cachedTaskFingerprint runs the task-set scan behind the shared cache so the
// full-table read happens at most once per poll interval across every
// connected client (see sharedFingerprints).
func (h *handler) cachedTaskFingerprint(r *http.Request) (string, error) {
	return sharedFingerprints.get("tasks", func() (string, error) {
		// The scan runs once per window on behalf of every connected client, so
		// it must not ride the first caller's request context: that tab closing
		// mid-scan cancelled the query, and every waiter in the same window got
		// the error and had its stream dropped. Detach from the request and
		// keep a bound of our own — a genuinely stuck store still fails the
		// window rather than pinning a stale fingerprint.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), fingerprintScanTimeout)
		defer cancel()
		// Stamps only — the full task rows carry spec/result payloads the
		// digest never reads; this scan ran once per second per connection
		// before the shared cache, and the heavy projection made each window
		// cost O(total task bytes) instead of O(task count).
		tasks, err := h.store.TaskStamps(ctx)
		if err != nil {
			return "", err
		}
		sum := sha256.New()
		var buf [8]byte
		for _, t := range tasks {
			sum.Write([]byte(t.ID))
			sum.Write([]byte{':'})
			sum.Write([]byte(t.State))
			sum.Write([]byte{':'})
			binary.BigEndian.PutUint64(buf[:], uint64(t.UpdatedAt))
			sum.Write(buf[:])
			sum.Write([]byte{';'})
		}
		return hex.EncodeToString(sum.Sum(nil))[:16], nil
	})
}

// nodeFingerprint digests the node directory into a hex string; a node coming
// or going (LastSeen flips its status) changes it. Empty when the panel has
// no DB handle.
func (h *handler) nodeFingerprint() string {
	return h.cachedNodeFingerprint()
}

// cachedNodeFingerprint runs the node-directory scan behind the shared cache.
func (h *handler) cachedNodeFingerprint() string {
	if h.db == nil {
		return ""
	}
	fp, _ := sharedFingerprints.get("nodes", func() (string, error) {
		// Stamps only: Query pulls every JSON column the card holds just to
		// be hashed into three fields here — the digest changed on data it
		// never even looked at.
		nodes, err := ledger.NodeStamps(h.db)
		if err != nil {
			return "", err
		}
		sum := sha256.New()
		var buf [8]byte
		for _, n := range nodes {
			sum.Write([]byte(n.ID))
			sum.Write([]byte{':'})
			sum.Write([]byte(n.Status))
			sum.Write([]byte{':'})
			// LastSeen quantized to the minute: raw last_seen changes every
			// heartbeat (15s), which made the fingerprint flip on every beat
			// and pushed a spurious "nodes changed" event to every connected
			// console — a self-sustaining refetch storm on an idle fleet.
			// Minute granularity keeps the last-seen column honest while
			// real liveness signals (status flips) still emit immediately.
			binary.BigEndian.PutUint64(buf[:], uint64(n.LastSeen/60))
			sum.Write(buf[:])
			sum.Write([]byte{';'})
		}
		return hex.EncodeToString(sum.Sum(nil))[:16], nil
	})
	return fp
}

// cachedPairFingerprint digests the pairing table so a console anywhere in the
// app — not just the one with the pairing card open — hears that somebody is
// standing at the other machine waiting for an answer. Before this, an inbound
// request was only visible to a viewer who happened to open 工作空间 → 连接设备,
// and the request's four-minute window routinely expired unseen.
func (h *handler) cachedPairFingerprint() string {
	if h.db == nil {
		return ""
	}
	fp, _ := sharedFingerprints.get("pairs", func() (string, error) {
		return core.PairFingerprint(h.db), nil
	})
	return fp
}

// cachedAssistantFingerprint digests the v0.2.0 Living Partner & proactive
// tables (proactive_cards, calendar_events, peer_notes, peer_group_events,
// collider_proposals, node_profile, peer_consents) so #/inbox, #/circle,
// notif-dialog, and SidebarPartner live-update over SSE without manual reload.
func (h *handler) cachedAssistantFingerprint() string {
	if h.db == nil {
		return ""
	}
	fp, _ := sharedFingerprints.get("assistant", func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), fingerprintScanTimeout)
		defer cancel()
		queries := []string{
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM proactive_cards`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM calendar_events`,
			`SELECT COUNT(*), COALESCE(MAX(received_at), 0) FROM peer_notes`,
			`SELECT COUNT(*), COALESCE(MAX(received_at), 0) FROM peer_group_events`,
			`SELECT COUNT(*), COALESCE(MAX(created_at), 0) FROM collider_proposals`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM node_profile`,
			`SELECT COUNT(*), COALESCE(MAX(expires_at), 0) FROM peer_consents`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM commitment_ledger`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM intents`,
			`SELECT COUNT(*), COALESCE(MAX(CASE WHEN resolved_at > created_at THEN resolved_at ELSE created_at END), 0) FROM preference_conflicts`,
			`SELECT COUNT(*), COALESCE(MAX(CASE WHEN fired_at > created_at THEN fired_at ELSE created_at END), 0) FROM reminders`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM todos`,
			`SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM memory_entries`,
		}
		sum := sha256.New()
		var buf [8]byte
		for _, q := range queries {
			var cnt, stamp int64
			if err := h.db.QueryRowContext(ctx, q).Scan(&cnt, &stamp); err == nil {
				binary.BigEndian.PutUint64(buf[:], uint64(cnt))
				sum.Write(buf[:])
				binary.BigEndian.PutUint64(buf[:], uint64(stamp))
				sum.Write(buf[:])
			}
			sum.Write([]byte{';'})
		}
		return hex.EncodeToString(sum.Sum(nil))[:16], nil
	})
	return fp
}

// cachedReminderFingerprint routes the reminder digest (defined in
// reminders.go) through the same shared cache as the task and node scans.
func (h *handler) cachedReminderFingerprint() string {
	if h.reminders == nil {
		return ""
	}
	fp, _ := sharedFingerprints.get("reminders", func() (string, error) {
		return h.reminderFingerprint(), nil
	})
	return fp
}

// cachedSessionFingerprint digests the session files' stamps (id:size:mtime,
// never the JSON bodies) so a thread created, titled, pinned, written to, or
// deleted anywhere — another tab, a paired device, the CLI — pushes a
// 'sessions' change to every console. Empty when the panel has no session
// store. Fingerprint errors deliberately produce an empty digest rather than
// killing the stream: a transient readdir failure is not a change event.
func (h *handler) cachedSessionFingerprint() string {
	if h.sessions == nil {
		return ""
	}
	fp, _ := sharedFingerprints.get("sessions", func() (string, error) {
		stamps, err := h.sessions.Stamps()
		if err != nil {
			return "", err
		}
		sum := sha256.New()
		var buf [8]byte
		for _, s := range stamps {
			sum.Write([]byte(s.ID))
			sum.Write([]byte{':'})
			binary.BigEndian.PutUint64(buf[:], uint64(s.Size))
			sum.Write(buf[:])
			sum.Write([]byte{':'})
			binary.BigEndian.PutUint64(buf[:], uint64(s.ModUnixNano))
			sum.Write(buf[:])
			sum.Write([]byte{';'})
		}
		return hex.EncodeToString(sum.Sum(nil))[:16], nil
	})
	return fp
}

// sharedFingerprints memoizes the SSE change-detection digests for every
// connection. Each SSE stream polls once per eventsPollInterval; without this
// cache, N connections meant N full scans per second, so scan load grew with
// the audience. With a TTL equal to the poll interval, the store is scanned
// once per window no matter how many clients watch — and because the cache
// lifetime equals the poll cadence, change detection latency is unchanged.
var sharedFingerprints = newFingerprintCache(eventsPollInterval)

// fingerprintCache is a TTL cache with single-flight dedup: concurrent callers
// asking for the same expired key coalesce into one load instead of stampeding
// the store. Failed loads are not cached, so a transient error does not pin a
// stale value for the whole TTL window.
type fingerprintCache struct {
	mu   sync.Mutex
	ttl  time.Duration
	now  func() time.Time // injectable for tests
	ents map[string]*fpEntry
}

type fpEntry struct {
	val   string
	err   error
	stamp time.Time
	// done closes once val and err are populated; waiters blocked on a load in
	// flight read them only after it closes.
	done chan struct{}
}

func newFingerprintCache(ttl time.Duration) *fingerprintCache {
	return &fingerprintCache{ttl: ttl, now: time.Now, ents: map[string]*fpEntry{}}
}

// get returns the cached value for key, or runs load exactly once for the
// current window — concurrent callers block on the same load.
func (c *fingerprintCache) get(key string, load func() (string, error)) (string, error) {
	c.mu.Lock()
	now := c.now()
	if e := c.ents[key]; e != nil && now.Sub(e.stamp) < c.ttl {
		c.mu.Unlock()
		<-e.done
		// The same outcome the loader got, error included: a waiter that
		// returned a bare empty value made the events loop treat a failed scan
		// as a change signal, and let every stream but the loader's survive a
		// persistent store failure on a false fingerprint.
		return e.val, e.err
	}
	e := &fpEntry{stamp: now, done: make(chan struct{})}
	c.ents[key] = e
	c.mu.Unlock()

	val, err := load()
	if err != nil {
		// Drop the in-flight entry so the next caller retries immediately;
		// waiters observing this entry see the same error, so their streams
		// drop and the clients reconnect instead of carrying a fake signal.
		c.mu.Lock()
		if c.ents[key] == e {
			delete(c.ents, key)
		}
		c.mu.Unlock()
		e.err = err
		close(e.done)
		return "", err
	}
	e.val = val
	close(e.done)
	return val, nil
}
