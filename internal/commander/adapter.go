// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/executil"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/pyexec"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// timeoutKey is the context key carrying a per-task agent timeout override.
// When set, runAdapterProcess uses it instead of the global adapterTimeoutS,
// so task kinds with different runtime characteristics (training vs QA) can
// each get their own budget without changing the process-global default.
type timeoutKey struct{}

// WithAgentTimeout attaches a per-task agent execution timeout to the context;
// runAdapterProcess honours it over the global SetAgentTimeout value.
func WithAgentTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, timeoutKey{}, d)
}

// progressKey is the context key carrying the live progress sink from the
// orchestration layer (core's execute → RecordEvent) down to the adapter
// process reader, without widening every execution-path signature.
type progressKey struct{}

// resumeKey carries the agent session id a follow-up round continues: the
// supervision loop threads the previous run's session id here so the adapter
// resumes the agent's own conversation instead of cold-starting.
type resumeKey struct{}

// resumeRef pairs the session handle with the adapter that minted it, so the
// request builder can drop the resume hint when the run lands on a different
// adapter (empty Adapter = unknown producer, offer allowed).
type resumeRef struct {
	ID      string
	Adapter string
}

// WithResume attaches an agent session id to the execution context;
// runAdapterProcess copies it into AdapterRequest.Resume. Empty is a no-op.
// adapter names the producer's adapter file ("opencode.py"): a session handle
// is only meaningful to the adapter that minted it, so a supervision round
// whose plan (or fallback chain) lands on a different adapter must not be
// offered the foreign handle — opencode answering "Expected a string
// starting with ses" to a claude UUID, then cold-starting and re-burning the
// whole run on every retry, is exactly the failure this prevents. An empty
// adapter means the producer is unknown (a legacy row); the offer stands.
func WithResume(ctx context.Context, sessionID, adapter string) context.Context {
	if sessionID == "" {
		return ctx
	}
	return context.WithValue(ctx, resumeKey{}, resumeRef{ID: sessionID, Adapter: adapter})
}

// ResumeID reads the session id WithResume attached — "" when none. The
// adapter runner and tests use it to observe what the supervision loop
// threaded through.
func ResumeID(ctx context.Context) string {
	if v, ok := ctx.Value(resumeKey{}).(resumeRef); ok {
		return v.ID
	}
	return ""
}

// ResumeAdapter reads the adapter that minted the attached handle — "" when
// none, or when the producer is unknown (a legacy row). Tests use it to pin
// that the handle travels with its mint tag, which is what lets
// buildAdapterRequest decide per attempt instead of per round.
func ResumeAdapter(ctx context.Context) string {
	if v, ok := ctx.Value(resumeKey{}).(resumeRef); ok {
		return v.Adapter
	}
	return ""
}

// toolsPolicyKey carries the router's agent tools policy (minimal |
// extended) down to the adapter request without widening the runAdapter
// test seam's signature.
type toolsPolicyKey struct{}

// WithToolsPolicy attaches the normalized tools policy to an execution
// context. The orchestration layer sets it on the execution context to
// request a narrower tool face for a task. The Router enforces the operator's
// global policy as a ceiling before dispatching to any adapter.
func WithToolsPolicy(ctx context.Context, policy string) context.Context {
	if policy == "" {
		return ctx
	}
	return context.WithValue(ctx, toolsPolicyKey{}, policy)
}

// remoteTaskKey marks an execution whose prompt was authored on another node.
// Remote intent is untrusted text: a mesh member (or anything that ever
// rides a relay) controls the words an agent subprocess acts on, so without
// the origin's consent the run must not get a writable, shell-capable tool
// face — the same reasoning that keeps tier-2 behind Authorize applies to a
// prompt that IS the command.
type remoteTaskKey struct{}

// WithRemoteTask marks the execution context as carrying a remote-origin
// task. Execute uses it to hold agent plans to the restricted tool face
// whenever the task arrived unconsented.
func WithRemoteTask(ctx context.Context) context.Context {
	return context.WithValue(ctx, remoteTaskKey{}, true)
}

// RemoteTask reports whether the execution context carries a remote-origin
// task (set by the orchestration layer before Execute).
func RemoteTask(ctx context.Context) bool {
	v, _ := ctx.Value(remoteTaskKey{}).(bool)
	return v
}

// modelCredsKey marks an execution context whose task arrived over a trust
// zone that withholds this node's model credentials. Remote intent is
// untrusted text, and a remote task's instructions run inside an agent
// subprocess whose env this node populates — an injected API key (or a
// forwarded adapter credential) would be one `printenv` away from leaving
// the node, and nothing in the irreversible-approval model gates a
// read-only exfil command. Set by the orchestration layer before Execute,
// consulted everywhere adapter env is built — the injection decision, the
// forwarded credential vars, and the auth-failure injection retry all honor
// it, because suppressing the first path while leaving the retry intact
// would hand the key out on the second try instead.
type modelCredsKey struct{}

// WithModelCredsWithheld marks the execution context as carrying a task
// whose trust-zone admission tier withholds this node's model credentials
// (trust.AcceptPolicy.ModelCreds == withhold).
func WithModelCredsWithheld(ctx context.Context) context.Context {
	return context.WithValue(ctx, modelCredsKey{}, true)
}

// ModelCredsWithheld reports whether the execution context withholds this
// node's model credentials from the adapter subprocess env.
func ModelCredsWithheld(ctx context.Context) bool {
	v, _ := ctx.Value(modelCredsKey{}).(bool)
	return v
}

// restrictedKey asks the adapter for its narrowest read-only tool face. It is
// set on the run context, not the request the caller writes, so the runAdapter
// test seam's signature stays unchanged.
type restrictedKey struct{}

// WithRestricted asks the adapter subprocess to run with only read-capable
// tools. Adapters without a restricted mode must never receive it — the
// execAgent loop filters on AdapterSupportsRestricted before spawning.
func WithRestricted(ctx context.Context) context.Context {
	return context.WithValue(ctx, restrictedKey{}, true)
}

// Restricted reports whether the context asks for a read-only agent run.
func Restricted(ctx context.Context) bool {
	v, _ := ctx.Value(restrictedKey{}).(bool)
	return v
}

// authorizedKey carries the operator's tier-2 consent into the adapter
// request. It is set on the run context, not the request the caller writes,
// so the runAdapter test seam's signature stays unchanged.
type authorizedKey struct{}

// WithAuthorized tells the adapter that a human consented to this run's
// irreversible operations. An adapter that gates its own tool calls (claude
// --permission-prompts none auto-denies anything its permission mode does not
// allow) lifts that posture only when this is set — otherwise an approval
// from OpenPanda can never reach the CLI, and the task parks in review again
// with the same question (issue #165).
func WithAuthorized(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorizedKey{}, true)
}

// Authorized reports whether a human consented to this run's operations.
func Authorized(ctx context.Context) bool {
	v, _ := ctx.Value(authorizedKey{}).(bool)
	return v
}

// AdapterSupportsRestricted reports whether the named adapter can honor a
// read-only run. The answer comes from the agent registry's capability
// declaration (Capabilities.SupportsRestricted), not a local table, so the
// allowlist cannot drift from the manifest that describes the adapter.
// Unknown adapters get false — a miss means refuse.
func AdapterSupportsRestricted(adapter string) bool {
	k, ok := agents.ByAdapter(adapter)
	return ok && k.Capabilities.SupportsRestricted
}

// maxTurnsKey carries a per-task agent turn cap (spec.max_turns) down to the
// adapter request without widening the runAdapter seam's signature.
type maxTurnsKey struct{}

// WithMaxTurns attaches a per-task agent turn cap to the execution context;
// runAdapterProcess copies it into AdapterRequest.MaxTurns. Non-positive is a
// no-op — the adapter then falls back to its own default.
func WithMaxTurns(ctx context.Context, n int) context.Context {
	if n <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxTurnsKey{}, n)
}

// agentCmdKey carries the card-declared argv template for the generic adapter
// (ledger.Agent.Command) down to the request without widening the runAdapter
// seam's signature.
type agentCmdKey struct{}

// WithAgentCommand attaches a command template to the execution context;
// runAdapterProcess copies it into AdapterRequest.Cmd for adapters that read
// it (generic.py). Empty is a no-op.
func WithAgentCommand(ctx context.Context, cmd string) context.Context {
	if cmd == "" {
		return ctx
	}
	return context.WithValue(ctx, agentCmdKey{}, cmd)
}

// agentNameKey carries the card's agent name (the map key in
// card.Agents, e.g. "claude_code") down to runAdapterDefault, so
// registry lookups can key on the agent rather than the adapter script —
// essential for generic.py, where the script name alone cannot identify
// which CLI the card wired.
type agentNameKey struct{}

// WithAgentName attaches the card agent name to the execution context;
// runAdapterDefault reads it for name-aware registry lookups. Empty is a
// no-op.
func WithAgentName(ctx context.Context, name string) context.Context {
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, agentNameKey{}, name)
}

// AgentName reads the card agent name WithAgentName attached — "" when none.
func AgentName(ctx context.Context) string {
	if v, ok := ctx.Value(agentNameKey{}).(string); ok {
		return v
	}
	return ""
}

// taskIDKey carries the OpenPanda task ID down to the adapter subprocess.
type taskIDKey struct{}

// WithTaskID attaches an OpenPanda task ID to the execution context;
// runAdapterProcess injects PANDA_TASK_ID into the spawned process environment
// and sets task_id in the adapter request JSON.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	if taskID == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIDKey{}, taskID)
}

// TaskID reads the task ID WithTaskID attached — "" when none.
func TaskID(ctx context.Context) string {
	if v, ok := ctx.Value(taskIDKey{}).(string); ok {
		return v
	}
	return ""
}

type projectNameKey struct{}

// WithProjectName binds the logical OpenPanda project name onto ctx so
// BriefCompiler resolves project:<name> memory even when execution runs inside
// an isolated worktree whose directory basename is a task ID.
func WithProjectName(ctx context.Context, project string) context.Context {
	if ctx == nil || strings.TrimSpace(project) == "" {
		return ctx
	}
	return context.WithValue(ctx, projectNameKey{}, strings.TrimSpace(project))
}

// ProjectName reads the logical project name attached by WithProjectName.
func ProjectName(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(projectNameKey{}).(string); ok {
		return v
	}
	return ""
}

type taskIntentKey struct{}

// WithTaskIntent carries the raw task title+intent onto ctx so BriefCompiler
// retrieves memory against the real goal instead of static execution headers
// and workspace maps.
func WithTaskIntent(ctx context.Context, intent string) context.Context {
	if ctx == nil || strings.TrimSpace(intent) == "" {
		return ctx
	}
	return context.WithValue(ctx, taskIntentKey{}, strings.TrimSpace(intent))
}

// TaskIntent reads the raw task intent attached by WithTaskIntent.
func TaskIntent(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(taskIntentKey{}).(string); ok {
		return v
	}
	return ""
}

// resultSchemaKey carries the JSON Schema a run's result validates against.
type resultSchemaKey struct{}

// WithResultSchema attaches the JSON Schema for the run's structured
// output; adapters whose CLI lacks the flag ignore it and the marker
// protocol remains the fallback. Empty is a no-op.
func WithResultSchema(ctx context.Context, schema string) context.Context {
	if schema == "" {
		return ctx
	}
	return context.WithValue(ctx, resultSchemaKey{}, schema)
}

// mcpConfigKey carries the ready-made {"mcpServers":{…}} document an
// MCPConfigFlag-capable adapter passes to its CLI.
type mcpConfigKey struct{}

// WithMCPConfig attaches the passthrough MCP config document. Empty is a
// no-op.
func WithMCPConfig(ctx context.Context, doc string) context.Context {
	if doc == "" {
		return ctx
	}
	return context.WithValue(ctx, mcpConfigKey{}, doc)
}

// complexityKey carries the task's 0–1 complexity score down to the adapter
// request without widening the runAdapter seam's signature.
type complexityKey struct{}

// WithComplexity attaches the entry classifier's complexity score to the
// execution context; runAdapterProcess copies it into
// AdapterRequest.Complexity. Adapters that pick among several models
// (opencode's free/paid roster) read it to prefer their free tier on simple
// tasks. Non-positive is a no-op — 0 means the task was never scored.
func WithComplexity(ctx context.Context, c float64) context.Context {
	if c <= 0 {
		return ctx
	}
	return context.WithValue(ctx, complexityKey{}, c)
}

// sessionKey requests the adapter's interactive session mode.
type sessionKey struct{}

// A single-agent route may rescue inline. A multi-agent route schedules
// provider retries itself so all native candidates get their turn first.
type injectionRescueKey struct{}

func withInjectionRescue(ctx context.Context, allowed bool) context.Context {
	return context.WithValue(ctx, injectionRescueKey{}, allowed)
}

func injectionRescueAllowed(ctx context.Context) bool {
	allowed, ok := ctx.Value(injectionRescueKey{}).(bool)
	return !ok || allowed
}

// WithSessionMode asks the adapter to keep the agent process alive across
// turns. Only set for adapters whose registry entry declares
// Capabilities.SupportsSession.
func WithSessionMode(ctx context.Context) context.Context {
	return context.WithValue(ctx, sessionKey{}, true)
}

// SessionMode reports whether the context asks for session execution.
func SessionMode(ctx context.Context) bool {
	v, _ := ctx.Value(sessionKey{}).(bool)
	return v
}

// ProgressFunc receives one adapter progress note (a short human-readable
// line, e.g. "Bash: du -ah | sort -rh") as the agent works. The kind
// parameter tags typed events: "" for ordinary tool notes, "subagent" when
// the agent spawns a sub-agent (Claude's Task tool), etc. The orchestration
// layer records the kind so the task timeline shows the delegation chain.
type ProgressFunc func(note, kind string)

// AgentEvent is one structured activity block the adapter streamed back —
// a text/thinking/tool_use/tool_result block from the harness's event
// feed. Parent carries the enclosing tool_use id when the block ran inside
// a sub-agent (e.g. a Claude Task call), which is what lets the display
// layer nest the delegation tree.
type AgentEvent struct {
	HarnessAttemptID string `json:"-"`
	// Ev is the block kind: "text" | "thinking" | "tool_use" |
	// "tool_result" | adapter-specific extensions.
	Ev string `json:"ev"`
	// ID is the block's own id (tool_use blocks), Parent the enclosing
	// tool_use id for sub-agent content.
	ID     string `json:"id,omitempty"`
	Parent string `json:"parent,omitempty"`
	// Name is the tool name for tool_use; ToolUseID the call a tool_result
	// answers.
	Name      string `json:"name,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	// Text/Thinking/Content carry the block's body (bounded by the adapter
	// and hard-capped again here); Input is the tool_use argument object.
	Text     string          `json:"text,omitempty"`
	Thinking string          `json:"thinking,omitempty"`
	Content  string          `json:"content,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	IsError  bool            `json:"is_error,omitempty"`
	// ContextTokens is the request-scoped context footprint an adapter
	// reports on its "context" event: the prompt tokens of the newest model
	// call (uncached input plus cache reads and writes). The result
	// envelope's own usage is cumulative for the run, so it cannot answer
	// "how full is the agent's window" — this is the only per-request
	// number the CLIs report. Model is the id that served the request, when
	// the adapter knows it. Both are display metadata for the console's
	// context gauge; 0/"" when the run never reported them.
	ContextTokens int    `json:"context_tokens,omitempty"`
	Model         string `json:"model,omitempty"`
	Phase         string `json:"phase,omitempty"`
	// Adapter names the adapter file that produced the event — stamped by
	// the process wrapper, never parsed off the wire, so control-plane
	// consumers (session-checkpoint persistence) can attribute a minted
	// handle to the adapter that must later resume it.
	Adapter string `json:"adapter,omitempty"`
}

// AgentEventFunc receives one structured agent-activity event. It is the
// transcript channel — every block the harness emitted — where ProgressFunc
// is the compact status line.
type AgentEventFunc func(AgentEvent)

// WithProgress attaches a compact progress-note sink to an execution
// context: the agent's one-line status notes ("Bash: ls -la", "subagent:
// Explore") the orchestration layer records on the task timeline. Nil =
// notes are parsed out of diagnostics and dropped.
func WithProgress(ctx context.Context, fn ProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressKey{}, fn)
}

// agentEventsKey carries the structured transcript sink without widening
// the runAdapter seam's signature.
type agentEventsKey struct{}

// WithAgentEvents attaches a structured-event sink to an execution context.
// Adapters emit {"type":"event",…} NDJSON on stderr alongside the progress
// notes; runAdapterProcess parses and forwards them here. Nil/absent = the
// events are parsed out of diagnostics and dropped.
func WithAgentEvents(ctx context.Context, fn AgentEventFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, agentEventsKey{}, fn)
}

// AgentEvents reads the structured-event sink WithAgentEvents attached —
// nil when none.
func AgentEvents(ctx context.Context) AgentEventFunc {
	if v, ok := ctx.Value(agentEventsKey{}).(AgentEventFunc); ok {
		return v
	}
	return nil
}

// toolCounter tracks tool calls that have started but whose result has not
// arrived yet. An agent inside a tool call is opaque by design — a build, a
// test suite, a package install or a long shell command can legitimately
// produce no output for far longer than the silence limit — so the silence
// watchdogs treat "a tool is in flight" as activity to wait on, bounded by
// the hard timeout, rather than as a wedge to kill. The counter is shared
// between the stderr parser (which sees the events) and the watchdog (which
// reads it).
type toolCounter struct{ inFlight atomic.Int64 }

func (c *toolCounter) started() {
	if c != nil {
		c.inFlight.Add(1)
	}
}

// finished decrements without going negative: adapters may emit a tool_result
// without a matching tool_use (a resumed session, a dropped event), and a
// stuck negative counter would re-enable the silence kill on the next call.
func (c *toolCounter) finished() {
	if c == nil {
		return
	}
	for {
		n := c.inFlight.Load()
		if n <= 0 {
			return
		}
		if c.inFlight.CompareAndSwap(n, n-1) {
			return
		}
	}
}

func (c *toolCounter) active() bool {
	return c != nil && c.inFlight.Load() > 0
}

func (c *toolCounter) reset() {
	if c != nil {
		c.inFlight.Store(0)
	}
}

// progressWriter splits an adapter's stderr stream: {"type":"progress",…}
// lines go to the compact-note sink (if any), {"type":"event",…} lines go
// to the structured transcript sink; everything else is retained for
// failure diagnosis exactly like the old raw Capture. Writes are called
// from the cmd's scanner goroutine (cmd.Run's copier), so the sinks must be
// safe for concurrent use — RecordEvent is.
type progressWriter struct {
	capture    executil.Capture
	sink       ProgressFunc
	evSink     AgentEventFunc
	tools      *toolCounter // nil when the caller does not need tool tracking
	onActivity func()       // set before Start; read-only afterwards
	onDelivery func()       // receipt from the one-shot adapter
	// onOutput fires only when the CLI itself speaks — a non-protocol stderr
	// line or a real agent event. The adapter's own spawn bookkeeping and
	// silence heartbeats prove the process is alive (onActivity) but not that
	// a model has produced anything yet, which is what the startup grace
	// window is measuring.
	onOutput func() // set before Start; read-only afterwards
	// adapterName is the adapter file this process runs — stamped onto
	// session events so the persisting consumer attributes the minted
	// handle to the adapter that must resume it.
	adapterName string
	// mu guards partial and capture: a session-mode caller snapshots
	// diagnostics mid-stream (await) while the copier goroutine is still
	// writing, and bytes.Buffer is not concurrent-safe.
	mu sync.Mutex
	// partial holds the bytes of the current line that have no terminating
	// '\n' yet. The pipe copier may split one stderr line across several
	// Write calls; buffering here keeps a split line from being misread as a
	// complete line (which would drop a progress note or corrupt diagnostics).
	partial []byte
	// lastSession is the agent-session handle the adapter announced in a
	// {"type":"event","ev":"session","id":…} line. It is latched here —
	// independent of the transcript sink — so a run killed before its result
	// envelope could be emitted (silence watchdog, tool-call fuse, hard
	// limit) still returns the resumable checkpoint instead of losing it.
	lastSession string
	// Monotonic count survives turn boundaries: any real tool call makes a
	// silent fresh-prompt replay unsafe, even after a process crash.
	toolCalls atomic.Int64
}

// maxProgressLine bounds partial: an event line carries bounded-but-real
// payload (the adapter clamps text fields at ~16KB), so anything past this
// is noise spilled to diagnostics, keeping partial from growing without
// limit against pathological stderr (D13).
const maxProgressLine = 24 * 1024

func (w *progressWriter) Write(p []byte) (int, error) {
	if w.onActivity != nil && len(p) > 0 {
		w.onActivity()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		w.line(w.partial[:i])
		w.partial = w.partial[i+1:]
	}
	if len(w.partial) > maxProgressLine {
		w.capture.Write(w.partial)
		w.partial = nil
	}
	return len(p), nil
}

// activityWriter wraps an executil.Capture and triggers onActivity on every write.
type activityWriter struct {
	capture    executil.Capture
	onActivity func()
}

func (a *activityWriter) Write(p []byte) (int, error) {
	if a.onActivity != nil && len(p) > 0 {
		a.onActivity()
	}
	return a.capture.Write(p)
}

func (a *activityWriter) Bytes() []byte  { return a.capture.Bytes() }
func (a *activityWriter) String() string { return a.capture.String() }

// line handles one complete, '\n'-terminated stderr line (a line is buffered
// in partial by Write until its newline arrives).
func (w *progressWriter) line(b []byte) {
	var probe struct {
		Type  string `json:"type"`
		Note  string `json:"note"`
		Kind  string `json:"kind"`
		Stage string `json:"stage"`
	}
	if err := json.Unmarshal(b, &probe); err == nil {
		switch probe.Type {
		case "prompt_delivered":
			// Earlier harness builds acknowledged JSON parsing. They still
			// get the result/work fallback, but that frame cannot stamp a note.
			if probe.Stage == "agent" && w.onDelivery != nil {
				w.onDelivery()
			}
			return
		case "progress":
			note := strings.TrimSpace(probe.Note)
			if note == "" {
				// A well-formed progress envelope with an empty note carries
				// no information; drop it rather than parking a blank event
				// on the task timeline.
				return
			}
			if len([]rune(note)) > 300 {
				note = string([]rune(note)[:300]) + "\u2026"
			}
			if w.sink != nil {
				// The note lands in the task event stream and logs: scrub
				// anything secret-shaped the adapter echoed into it.
				w.sink(security.Redact(note), probe.Kind)
			}
			return
		case "event":
			w.event(b)
			return
		}
	}
	w.capture.Write(b)
	w.capture.Write([]byte("\n"))
	// Raw stderr is the CLI's own voice: output has begun, so the startup
	// grace window closes and the ordinary silence limit applies.
	if w.onOutput != nil {
		w.onOutput()
	}
}

// maxAgentEventText is the Go-side hard cap per text-bearing event field.
// The adapter clamps tighter (≈16KB) but the boundary re-checks: a buggy or
// non-conforming adapter cannot overflow a task event row.
const maxAgentEventText = 32 * 1024

// maxAgentEventInput bounds a tool_use input blob stored on the event.
const maxAgentEventInput = 8 * 1024

// event parses one {"type":"event",…} line and forwards it to the
// structured sink, after redaction and the hard bounds. Malformed events
// are dropped, not diagnosed: the CLI's own transcript stays authoritative.
func (w *progressWriter) event(b []byte) {
	var ev struct {
		Ev        string          `json:"ev"`
		Phase     string          `json:"phase"`
		ID        string          `json:"id"`
		Parent    string          `json:"parent"`
		Name      string          `json:"name"`
		ToolUseID string          `json:"tool_use_id"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Content   string          `json:"content"`
		Input     json.RawMessage `json:"input"`
		IsError   bool            `json:"is_error"`
		// ContextTokens/Model ride the adapter's "context" event (one usage
		// sample per model request) and are display metadata only.
		ContextTokens int    `json:"context_tokens"`
		Model         string `json:"model"`
	}
	if err := json.Unmarshal(b, &ev); err != nil || ev.Ev == "" {
		return
	}
	// Tool tracking drives the silence watchdogs: a real tool call is opaque
	// work whose silence must not be mistaken for a wedge. The adapter's
	// {"phase":"spawn"} bookkeeping also travels as a tool_use event, but it
	// announces the task hand-off, not a tool that will ever return — counting
	// it would suppress the silence kill for the whole run.
	if ev.Phase != "spawn" {
		switch ev.Ev {
		case "tool_use":
			w.toolCalls.Add(1)
			w.tools.started()
		case "tool_result":
			w.tools.finished()
		}
	}
	// "session" is the adapter announcing the conversation id it minted (or
	// is resuming under). Latch it regardless of whether a transcript sink
	// is attached: the kill paths below read it to turn a dead run into a
	// resumable checkpoint. It is control-plane metadata, not agent output —
	// the sink copy is stamped Adapter so consumers persist it as a
	// checkpoint rather than rendering it as transcript chatter.
	if ev.Ev == "session" {
		if ev.ID != "" {
			w.lastSession = ev.ID
			// Surface the checkpoint to the structured sink too: the run
			// loop persists it the moment it is minted, so a mid-round kill
			// still leaves a resumable session on the task row instead of
			// losing the whole interrupted exploration. Redaction is a
			// no-op on an opaque session id, but the event is control-plane
			// metadata that never carries secrets regardless.
			if w.evSink != nil {
				w.evSink(AgentEvent{Ev: "session", ID: ev.ID, Adapter: w.adapterName})
			}
		}
		return
	}
	// The adapter's spawn-time bookkeeping ({"phase":"spawn"}) says the task
	// was submitted, not that the CLI produced anything — the startup grace
	// window stays open. Every other event is real agent activity.
	if w.onOutput != nil && ev.Phase != "spawn" {
		w.onOutput()
	}
	if w.evSink == nil {
		return
	}
	clamp := func(s string) string {
		if len(s) <= maxAgentEventText {
			return s
		}
		if r := []rune(s); len(r) > maxAgentEventText {
			return string(r[:maxAgentEventText]) + "…"
		}
		return s
	}
	out := AgentEvent{
		Ev:            ev.Ev,
		ID:            ev.ID,
		Parent:        ev.Parent,
		Name:          ev.Name,
		ToolUseID:     ev.ToolUseID,
		Text:          security.Redact(clamp(ev.Text)),
		Thinking:      security.Redact(clamp(ev.Thinking)),
		Content:       security.Redact(clamp(ev.Content)),
		IsError:       ev.IsError,
		ContextTokens: ev.ContextTokens,
		Model:         security.Redact(clamp(ev.Model)),
		Phase:         ev.Phase,
		Adapter:       w.adapterName,
	}
	if len(ev.Input) > 0 {
		if len(ev.Input) > maxAgentEventInput {
			// An oversized input degrades to a quoted string of its head:
			// valid JSON either way, and rune-truncation keeps the cut from
			// splitting a multi-byte UTF-8 sequence mid-rune.
			r := []rune(string(ev.Input))
			if len(r) > maxAgentEventInput {
				r = r[:maxAgentEventInput]
			}
			out.Input = json.RawMessage(strconv.Quote(string(r) + "…"))
		} else {
			out.Input = ev.Input
		}
	}
	w.evSink(out)
}

// session returns the session handle the adapter announced in a "session"
// event ("" when none arrived). Read after the process exits; Write's copier
// goroutines have drained by then, and the mutex still guards the read for
// the watchdog paths that race the final lines.
func (w *progressWriter) session() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastSession
}

// String returns the non-progress stderr retained for diagnostics, flushing
// any unterminated trailing bytes (not a complete line, so never progress)
// into the capture first. Call only after the copier has stopped — the
// mid-stream variant is diag.
func (w *progressWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) > 0 {
		w.capture.Write(w.partial)
		w.partial = nil
	}
	return w.capture.String()
}

// diag snapshots the diagnostic buffer WITHOUT consuming an in-flight
// partial line: a session-mode reader (await) samples diagnostics while the
// copier is still writing, and flushing partial here would split a line that
// completes on the next Write.
func (w *progressWriter) diag() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.capture.String()
}

func (w *progressWriter) setSink(fn ProgressFunc) {
	w.mu.Lock()
	w.sink = fn
	w.mu.Unlock()
}

func (w *progressWriter) getSink() ProgressFunc {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sink
}

func (w *progressWriter) resetDiag() {
	w.mu.Lock()
	w.capture.Reset()
	w.partial = nil
	w.mu.Unlock()
}

// adapterDir is where adapter scripts live; a var so tests can point it at a
// temp dir. Relative values are resolved against the daemon cwd (repo root)
// and then beside the running binary (bin/panda → ../adapters) — the sandbox
// sets the adapter's cwd to the TASK work dir, so a bare relative script path
// would make python look for adapters/ inside the task dir and die with exit 2.
var adapterDir = "adapters"

// adapterDirEnv lets integration environments point a packaged panda binary
// at scenario adapters without copying them into the installation directory.
// Production keeps the bundled adapters/ default; tests and multi-node labs
// can set OPENPANDA_ADAPTER_DIR to an absolute, controlled directory.
const adapterDirEnv = "OPENPANDA_ADAPTER_DIR"

// AdapterDir returns the directory the current process resolves adapter
// scripts from. The self-updater uses it to install updated adapter scripts
// beside the running binary without re-deriving the resolution rules.
func AdapterDir() string { return resolveAdapterDir() }

// resolveAdapterDir absolutizes a relative adapterDir by probing, in order:
// the process cwd, each ancestor of the cwd (repo-subdir runs), and the
// directories beside the running binary (packaged installs). If nothing
// matches, the cwd-absolute path stands so the spawn error names a stable
// path instead of one re-resolved against the sandbox's task cwd.
func resolveAdapterDir() string {
	if override := strings.TrimSpace(os.Getenv(adapterDirEnv)); override != "" {
		if filepath.IsAbs(override) {
			return filepath.Clean(override)
		}
		// Resolve once against the process cwd before the sandbox changes the
		// adapter subprocess cwd to the task work directory.
		if abs, err := filepath.Abs(override); err == nil {
			return abs
		}
		return override
	}
	if filepath.IsAbs(adapterDir) {
		return adapterDir
	}
	if abs, err := filepath.Abs(adapterDir); err == nil {
		if st, err := os.Stat(abs); err == nil && st.IsDir() && devAdaptersAllowed(abs) {
			return abs
		}
		// Walk up from the cwd: `panda` started anywhere inside a repo checkout
		// (e.g. webui/) still finds the repo's adapters/ — but only for a
		// checkout that contains the binary being run, or when the developer
		// opted in. Otherwise a user who cd's into an untrusted repository and
		// runs their installed panda would execute that repository's adapter
		// scripts, which is arbitrary code execution outside every tier gate.
		for dir := filepath.Dir(abs); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			cand := filepath.Join(dir, "adapters")
			if st, err := os.Stat(cand); err == nil && st.IsDir() && devAdaptersAllowed(cand) {
				return cand
			}
		}
	}
	if exe, err := os.Executable(); err == nil {
		cands := adapterCandidateDirs(exe)
		for _, cand := range cands {
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				return cand
			}
		}
		// Nothing installed and nothing trusted in the cwd. Name the install
		// location the spawn will be looking for, NOT the cwd: returning the
		// cwd here is how an untrusted checkout's adapters/ would get executed
		// after every trusted lookup failed.
		if len(cands) > 0 {
			return cands[0]
		}
	}
	// No executable location known at all (an embedded/test harness): keep the
	// cwd-absolute path so the spawn error names a stable location instead of
	// one re-resolved against the sandbox's task directory.
	if abs, err := filepath.Abs(adapterDir); err == nil {
		return abs
	}
	return adapterDir
}

// devAdaptersEnv opts a binary into cwd-relative adapter resolution that is
// not backed by its own install tree — how `go run ./cmd/panda` (whose
// executable lives in a temp build dir) finds the checkout's adapters.
const devAdaptersEnv = "OPENPANDA_DEV_ADAPTERS"

// devAdaptersAllowed reports whether a cwd/ancestor adapters directory may be
// trusted. A checkout that contains the running binary (bin/panda → repo/
// adapters) answers yes by layout; any other cwd requires the explicit dev
// opt-in. See resolveAdapterDir for why this gate exists.
func devAdaptersAllowed(cand string) bool {
	if os.Getenv(devAdaptersEnv) == "1" {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	for _, trusted := range adapterCandidateDirs(exe) {
		if samePath(trusted, cand) {
			return true
		}
	}
	return false
}

// samePath compares two paths after absolutizing and resolving symlinks, so
// an install whose binary is reached through a link still matches its real
// adapter directory.
func samePath(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		return false
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	if r, err := filepath.EvalSymlinks(aa); err == nil {
		aa = r
	}
	if r, err := filepath.EvalSymlinks(bb); err == nil {
		bb = r
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

// adapterCandidateDirs lists the adapters/ directories to probe for a given
// executable path, in priority order. A packaged install (one-click script,
// Homebrew) symlinks the real binary onto PATH (e.g. ~/.local/bin/panda →
// ~/.local/share/openpanda/bin/panda), so we follow the link and look beside
// the real binary first — alongside the repo-layout “../adapters“ fallback —
// or the spawned adapter would name a missing path and die. The symlink's own
// directory is probed only after the real install: an old ~/.local/adapters
// left by a previous layout otherwise shadows the adapters shipped with the
// binary that is actually running.
func adapterCandidateDirs(exe string) []string {
	if exe == "" {
		return nil
	}
	real := exe
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		real = r
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, base := range []string{real, exe} {
		add(filepath.Join(filepath.Dir(base), "adapters"))
		add(filepath.Join(filepath.Dir(base), "..", "adapters"))
		add(filepath.Join(filepath.Dir(base), "..", "share", "openpanda", "adapters"))
	}
	return out
}

// adapterPath joins an adapter name under adapterDir, rejecting any name that
// could escape it via a path separator or a ".." element (P2-5). Adapter names
// are flat filenames, so anything path-like is a traversal attempt. A colon is
// rejected too — on Windows "C:" / "file:stream" name a drive or an alternate
// data stream, and no legitimate adapter name needs one.
func adapterPath(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) {
		return "", fmt.Errorf("invalid adapter name %q", name)
	}
	return filepath.Join(resolveAdapterDir(), name), nil
}

// ErrAdapterUnavailable prefixes every failure that means "this node cannot
// spawn this agent at all" — the script is not where the install layout says it
// should be, the interpreter is missing, or the path names something that is
// not a file. It exists as a message prefix rather than only an error value
// because the diagnosis has to survive the trip through AgentResult.Result →
// Result.Stderr → bus.TaskResultPayload.Stderr, where no error chain is left to
// unwrap. AdapterUnavailable is the matcher for that trip.
var ErrAdapterUnavailable = errors.New("adapter unavailable")

// adapterScript resolves an adapter name to the script this process will
// actually spawn and checks that the file is there. The spawn site used to
// leave that question to the interpreter, so a missing script arrived as
//
//	python3: can't open file '/…/adapters/claude_code.py': [Errno 2] …
//
// which reads like a Python problem, says nothing about which directory was
// searched, and — because it looks like an ordinary failed attempt — spends the
// whole retry budget before parking an impossible task in human review. Naming
// the path (and the directory it was expected in) at the boundary gives the
// user the one fact they need and hands the retry loop a deterministic verdict.
func adapterScript(name string) (string, error) {
	path, err := adapterPath(name)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: %q is not at %s (adapter dir %s — reinstall the adapters or set %s)",
			ErrAdapterUnavailable, name, path, filepath.Dir(path), adapterDirEnv)
	case info.IsDir():
		return "", fmt.Errorf("%w: %q resolves to a directory, not a script (%s)",
			ErrAdapterUnavailable, name, path)
	}
	return path, nil
}

// AdapterUnavailable reports whether a failure text means the agent could never
// have started on this node, so retrying cannot change the outcome and a human
// review of the *work* would be reviewing nothing.
//
// The patterns cover the two ways that happens in practice: adapterScript's own
// verdict (which carries the sentinel), the interpreter-missing result the spawn
// site returns with exit 127, and the interpreter's report when the script path
// does not resolve — the last for rows recorded before adapterScript existed,
// including the ones already sitting in a database's task_events.
func AdapterUnavailable(text string) bool {
	if strings.Contains(text, ErrAdapterUnavailable.Error()) {
		return true
	}
	msg := strings.ToLower(text)
	if strings.Contains(msg, "no python 3 interpreter") {
		return true
	}
	// "python3: can't open file '/…/x.py': [Errno 2] No such file or directory".
	// Both halves are required: an agent may well report its own ENOENT on a
	// file it was asked to read, and that is a real task failure.
	return strings.Contains(msg, "can't open file") && strings.Contains(msg, ".py")
}

// AdapterOutputContractFailure reports whether a failure text means the CLI
// ran and streamed, but its transcript could not be reduced to an answer — the
// adapter's parser and the CLI's wire schema disagree, or the "endpoint" it
// dialled was not an API at all.
//
// It is a deterministic verdict about *this build talking to this endpoint*:
// the identical bytes will arrive again, so the orchestrator's bounded retry
// buys three identical failures (pi's three attempts, ~7s each, all with
// "unrecognized event schema"). The row stops here and the reason is the
// operator's next step, which is the same shape as AdapterUnavailable: a fix
// to the environment, not a re-run.
func AdapterOutputContractFailure(text string) bool {
	return strings.Contains(strings.ToLower(text),
		"streamed events but no assistant text")
}

// AdapterRequest is written to the adapter's stdin.
type AdapterRequest struct {
	Model    string `json:"model,omitempty"`
	Prompt   string `json:"prompt"`
	TimeoutS int    `json:"timeout_s"`
	CWD      string `json:"cwd,omitempty"`
	// Resume carries the agent session id a previous run returned, so a
	// follow-up round (the supervision loop's "continue" verdict) resumes the
	// agent's own conversation instead of cold-starting on the bare follow-up
	// text. Adapters without session support ignore it.
	Resume string `json:"resume,omitempty"`
	// ToolsPolicy grades the tool face the adapter runs with: minimal (or
	// empty) keeps the adapter's safe whitelist; extended lifts it so the
	// agent's native skills, sub-agent tooling and project MCP servers are
	// reachable. Set by the Router from routing.tools_policy.
	ToolsPolicy string `json:"tools_policy,omitempty"`
	// Restricted asks for the adapter's read-only mode and OUTRANKS
	// ToolsPolicy: an unconsented remote task on an operator who chose
	// extended still gets no shell. Only adapters whose registry entry
	// declares Capabilities.SupportsRestricted ever see it set.
	Restricted bool `json:"restricted,omitempty"`
	// Authorized carries the operator's tier-2 consent (a foreground
	// approval, --authorize, or a bypass session) to the adapter. Adapters
	// that gate their own tool calls use it to lift that posture for this
	// run; adapters without such a gate ignore it. Never set together with
	// Restricted — consent is what removes the read-only face.
	Authorized bool `json:"authorized,omitempty"`
	// TaskID carries the OpenPanda task ID that this process executes for.
	// Used for causal subagent tree linkage and subtask dispatch.
	TaskID string `json:"task_id,omitempty"`
	// Cmd is the argv template a generic adapter expands ({prompt}
	// placeholder). It comes from the card's agents.<name>.command field, so
	// a node can wire a new CLI without shipping a bespoke adapter script.
	Cmd string `json:"cmd,omitempty"`
	// MaxTurns is a per-task agent turn cap from the task spec
	// (spec.max_turns). Adapters without a turn-limit flag ignore it; those
	// that have one apply it instead of their own default.
	MaxTurns int `json:"max_turns,omitempty"`
	// SystemPrompt is appended to the agent's own system prompt
	// (--append-system-prompt on claude): the static protocol riders ride
	// there so the user prompt carries only the task and the stable prefix
	// caches across rounds. Ignored by adapters without the flag.
	SystemPrompt string `json:"system_prompt,omitempty"`
	// ResultSchema is a JSON Schema the run's final reply validates against
	// (claude --json-schema): status/question/delegate_requests arrive
	// parsed instead of as text markers. Empty = no structured contract.
	ResultSchema string `json:"result_schema,omitempty"`
	// MCPConfig is a ready-made {"mcpServers":{…}} document for CLIs that
	// take an MCP config flag (claude --mcp-config): the passthrough servers
	// ride the request instead of a .mcp.json written into the work dir.
	MCPConfig string `json:"mcp_config,omitempty"`
	// MaxBudgetUSD caps the run's spend inside the harness where the CLI
	// supports it (claude --max-budget-usd). 0 = unset.
	MaxBudgetUSD float64 `json:"max_budget_usd,omitempty"`
	// Effort names the CLI's reasoning-effort level (claude --effort).
	Effort string `json:"effort,omitempty"`
	// Complexity is the task's 0–1 difficulty score from the entry
	// classifier (docs/design/execution-and-defense.md). Adapters that pick among several served models
	// (opencode) read it to prefer their free tier on simple tasks.
	// 0 = unset — unclassified work gets the adapter's default ordering.
	Complexity float64 `json:"complexity,omitempty"`
	// Session asks the adapter to keep the agent process alive across
	// turns: the request is followed by line-framed {"type":"user","text"}
	// turn inputs and each turn produces one result envelope (Phase 6).
	Session bool `json:"session,omitempty"`
	// PromptReceipt opts into a control frame when the prompt reaches the
	// child agent. Older adapters may return only a result.
	PromptReceipt bool `json:"prompt_receipt,omitempty"`
}

// UsageDetail is the structured token breakdown an adapter reports alongside
// the flat Tokens total: the total feeds the existing pipeline unchanged,
// the breakdown feeds observability (agent_usage task events) so input,
// output and cache traffic can be told apart.
type UsageDetail struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// modelEnv builds the model provider env injected into the adapter process
// when the injection policy says so (see Router.InjectionDecision). Secrets
// are passed only via env and never echoed to logs. Empty base_url/model
// fall back to the same defaults the entry model applies, so the adapter and
// entry never diverge.
func modelEnv(model config.ModelConfig) []string {
	return modelEnvForAdapter(model, "claude_code", "claude_code.py")
}

// modelEnvForAdapter maps PANDA's provider config onto the adapter's env
// contract declared in the agent registry (credential manifest); adapters
// without a declared mapping — or a config the mapping cannot carry — get no
// override. The registry record is resolved by agent name + adapter (see
// agents.Lookup), so a custom CLI on generic.py never receives another
// agent's env mapping. The DeepSeek flash guard applies here too
// (effectiveModelName): deepseek-v4-pro is never injected on any path.
func modelEnvForAdapter(model config.ModelConfig, name, adapter string) []string {
	if !supportsModelInjection(name, adapter, model) {
		return nil
	}
	k, _ := agents.Lookup(name, adapter)
	if k.ModelEnv == nil {
		return nil
	}
	var env []string
	if k.ModelEnv.BaseURL != "" {
		env = append(env, k.ModelEnv.BaseURL+"="+effectiveBaseURLFor(name, adapter, model))
	}
	if k.ModelEnv.APIKey != "" {
		env = append(env, k.ModelEnv.APIKey+"="+model.APIKey)
	}
	if k.ModelEnv.Model != "" {
		env = append(env, k.ModelEnv.Model+"="+effectiveModelNameFor(name, adapter, model))
	}
	env = append(env, "OPENPANDA_INJECTED_MODEL=1",
		// The dialect the endpoint actually speaks rides alongside the
		// endpoint vars so adapters for multi-protocol CLIs (pi, which declares
		// a dialect per provider) know which wire format to hand the CLI. It is
		// the resolved surface, not the stored api_type: an aggregator serves a
		// routed family on a different wire than its row's default, and
		// reporting the stored value made the adapter write the wrong SDK
		// provider for exactly those models.
		"OPENPANDA_MODEL_API_TYPE="+injectedDialect(name, adapter, model))
	if adapter == "claude_code.py" {
		// Native tier aliases can otherwise redirect an injected run to models
		// from another provider even after settings sources are disabled.
		env = append(env, "ANTHROPIC_AUTH_TOKEN=", "ANTHROPIC_DEFAULT_OPUS_MODEL=",
			"ANTHROPIC_DEFAULT_SONNET_MODEL=", "ANTHROPIC_DEFAULT_HAIKU_MODEL=",
			"CLAUDE_CODE_SUBAGENT_MODEL=")
	}
	return env
}

// adapterCredentialEnv preserves only credentials explicitly belonging to the
// selected agent, per its registry credential manifest. Sandbox.Apply
// clears the parent environment, so without this bridge native Claude/Codex
// credentials detected by InjectionDecision would disappear before the CLI
// starts. The manifest is resolved by agent name + adapter (agents.Lookup):
// a generic.py custom CLI has no manifest and gets no forwarded keys.
func adapterCredentialEnv(name, adapter string) []string {
	k, ok := agents.Lookup(name, adapter)
	if !ok {
		return nil
	}
	var out []string
	keys := append([]string(nil), k.CredentialEnvVars...)
	if k.Adapter == "codex.py" {
		keys = append(keys, "CODEX_MODEL", "OPENAI_BASE_URL", "OPENAI_MODEL")
		if os.Getenv("CODEX_HOME") != "" {
			if dir := codexConfigDir(""); dir != "" {
				out = append(out, "CODEX_HOME="+dir)
			}
		}
	}
	if adapter == "claude_code.py" {
		// The native endpoint and model aliases must travel with the native
		// credentials when the sandbox builds a minimal environment. These
		// are not evidence of credentials and must not enter the manifest.
		keys = append(keys, "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
			"CLAUDE_MODEL", "CLAUDE_MAX_TURNS",
			"ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL")
		if dir := claudeConfigDir(""); dir != "" {
			out = append(out, "CLAUDE_CONFIG_DIR="+dir)
		}
	}
	if adapter == "openclaw.py" {
		keys = append(keys, "OPENCLAW_MODEL", "OPENAI_BASE_URL")
	}
	if adapter == "antigravity.py" {
		keys = append(keys, "GEMINI_MODEL", "GOOGLE_GEMINI_BASE_URL")
	}
	if adapter == "grok_build.py" {
		keys = append(keys, "GROK_MODEL")
	}
	if adapter == "hermes.py" {
		keys = append(keys, "OPENAI_MODEL", "OPENAI_BASE_URL")
		if dir := os.Getenv("HERMES_HOME"); filepath.IsAbs(dir) {
			out = append(out, "HERMES_HOME="+dir)
		}
	}
	if adapter == "pi.py" {
		keys = append(keys, "PI_MODEL", "PI_PROVIDER", "PI_BASE_URL")
		if dir := os.Getenv("PI_CODING_AGENT_DIR"); filepath.IsAbs(dir) {
			out = append(out, "PI_CODING_AGENT_DIR="+dir)
		}
	}
	if adapter == "zcode.py" {
		keys = append(keys, "ZCODE_MODEL", "ZCODE_BASE_URL")
	}
	if adapter == "deepseek_harness.py" {
		if dir := nativeConfigDir("", "DSH_HOME", ".dsh"); dir != "" {
			out = append(out, "DSH_HOME="+dir)
		}
		keys = append(keys, "DEEPSEEK_BASE_URL")
		if home, err := homeDir(); err == nil {
			provider, _ := dshProfileModel(nativeConfigDir(home, "DSH_HOME", ".dsh"))
			switch provider {
			case "minimax-cn":
				keys = append(keys, "MINIMAX_CN_API_KEY")
			case "minimax":
				keys = append(keys, "MINIMAX_API_KEY")
			}
		}
	}
	if adapter == "opencode.py" {
		keys = append(keys, "OPENCODE_MODEL", "OPENPANDA_OPENCODE_AUTO_MODEL", "OPENPANDA_OPENCODE_ALLOW_PAID")
		if path := os.Getenv("OPENCODE_CONFIG"); filepath.IsAbs(path) {
			out = append(out, "OPENCODE_CONFIG="+path)
		}
	}
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			out = append(out, key+"="+value)
		}
	}
	return out
}

// Restricted Claude ignores user settings.json. Carry only its model connection
// into that child, without enabling user hooks, project settings or extra tools.
func restrictedClaudeModelEnv() []string {
	home, err := homeDir()
	if err != nil {
		return nil
	}
	dir := claudeConfigDir(home)
	if dir == "" {
		return nil
	}
	settings := readJSONFile(filepath.Join(dir, "settings.json"))
	var out []string
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL", "NO_PROXY", "no_proxy"} {
		value := jsonFieldString(settings, "env."+key)
		if key == "ANTHROPIC_MODEL" && value == "" {
			value = jsonFieldString(settings, "model")
		}
		if value != "" && !strings.ContainsRune(value, 0) {
			out = append(out, key+"="+value)
		}
	}
	return out
}

// mergeAdapterEnv builds a duplicate-free environment. Injected values replace
// native values for the same key, which is important for injection.model=always:
// child CLIs must see one deterministic provider credential, not two entries
// whose precedence depends on libc/runtime behavior.
func mergeAdapterEnv(native, injected []string) []string {
	values := make(map[string]string, len(native)+len(injected))
	order := make([]string, 0, len(native)+len(injected))
	add := func(entries []string) {
		for _, kv := range entries {
			key, _, ok := strings.Cut(kv, "=")
			if !ok || key == "" {
				continue
			}
			if _, exists := values[key]; !exists {
				order = append(order, key)
			}
			values[key] = kv[strings.IndexByte(kv, '=')+1:]
		}
	}
	add(native)
	add(injected)
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}

// adapterTimeoutS is the budget advertised to the adapter in its request.
// adapterHardTimeout is the enforced wall-clock limit (P1-18): TimeoutS used
// to be a polite JSON suggestion an adapter could ignore and run forever, so
// the Go side wraps the spawn in a hard context deadline slightly past the
// advertised budget. Combined with process-group cancellation (executil),
// hitting the deadline kills the adapter and every CLI it spawned.
// Both are vars: SetAgentTimeout retunes them from config at startup, and tests
// shrink them.
const defaultAdapterTimeoutS = 600

// hardTimeoutGrace is how far past the advertised budget the enforced deadline
// sits, giving a well-behaved adapter room to wind down and report. It is a
// var for the same reason the two budgets are: tests shrink it alongside
// adapterTimeoutS — the enforced limit is max(adapterHardTimeout,
// timeout_s+grace), so a grace left at its real 30s would dominate every
// shrunken test budget and keep the "hard" deadline far away.
var (
	hardTimeoutGrace   = 30 * time.Second
	adapterTimeoutS    = defaultAdapterTimeoutS
	adapterHardTimeout = defaultAdapterTimeoutS*time.Second + hardTimeoutGrace
	silenceTimeout     time.Duration
	// silenceHeartbeat is how long the adapter may emit nothing before the
	// watchdog posts a "still running, no output" progress note — and the
	// repeat cadence after that. It exists even when the silence kill is
	// disabled: a note every interval keeps a stalled run visibly alive (or
	// visibly stalled) instead of a frozen card. Var for tests.
	silenceHeartbeat = 45 * time.Second
	// adapterStartupGrace bounds the pre-first-output window separately from
	// silenceTimeout. A CLI's first model call can legitimately emit nothing
	// for a minute or two — deepseek-class adapters buffer until the first
	// token — and killing at the silence limit just respawns into the same
	// wait. Once any byte arrives the ordinary silence limit applies, so a
	// mid-run wedge is still caught on the tight bound; a process that never
	// produces anything is bounded by the hard timeout regardless.
	//
	// It must exceed the ordinary silence limit or it is dead code: the
	// watchdog only widens the bound (`startupGrace > limit`), and the default
	// silence_s is 240s. At 3 minutes the grace never applied, so a first call
	// that took 4m13s — measured on a real claude_code session-mode run — was
	// killed as a wedge 13 seconds before its first token, and the whole task
	// was replayed one-shot: 12m35s for a connectivity check that should have
	// taken three minutes. 8 minutes leaves headroom for a cold model behind a
	// queueing gateway while staying inside the 10-minute execution budget.
	adapterStartupGrace = 8 * time.Minute
)

const (
	// defaultAdapterToolCallCap bounds the tool calls one adapter run may
	// stream. Adapters that honour req.MaxTurns enforce their own turn limit
	// CLI-side; this Go-side fuse covers the ones that ignore it (opencode,
	// dsh-style harnesses), where a non-converging model otherwise grinds
	// until the wall-clock timeout. 400 is ≈2× the heaviest legitimate run
	// observed in telemetry (~180 calls for a full-repo audit); a typical
	// task stays under 100.
	defaultAdapterToolCallCap = 400
	// adapterToolCallsPerTurn translates an explicit spec max_turns into
	// tool-call slack: a turn can fan out several parallel tool calls, so
	// the fuse sits well above the declared turn count.
	adapterToolCallsPerTurn = 8
)

// adapterToolCallCap is the package-level fuse; a var so tests can retune it
// without waiting through 400 streamed events.
var adapterToolCallCap = defaultAdapterToolCallCap

// SetAgentTimeout retunes the agent-adapter execution budget. A deep-learning
// stage legitimately runs far longer than a code edit, so the limit has to be
// operator-tunable rather than a compile-time constant. Values under a minute
// are ignored as misconfiguration. Process-global: call it during startup,
// before any task executes.
func SetAgentTimeout(d time.Duration) {
	if d < time.Minute {
		return
	}
	adapterTimeoutS = int(d / time.Second)
	adapterHardTimeout = d + hardTimeoutGrace
}

// SetSilenceTimeout retunes the progress silence limit. 0 means disabled —
// the config layer maps an explicit silence_s: -1 to that; an unset key now
// arrives as DefaultSilenceS instead, since a wedged adapter emitting nothing
// for minutes is a corpse worth killing, not a worker worth waiting on.
func SetSilenceTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	silenceTimeout = d
}

// AgentHardTimeout reports the enforced wall-clock limit for one agent
// execution. A task's lease must exceed it, or the lease monitor force-fails
// work that is still legitimately running — see core.Core.SetTimeouts.
func AgentHardTimeout() time.Duration { return adapterHardTimeout }

// AgentTimeout reports the advertised per-execution budget (before the
// wind-down grace). The orchestration layer reads it to decide whether a
// task's own declared shape warrants a longer budget than the global one.
func AgentTimeout() time.Duration { return time.Duration(adapterTimeoutS) * time.Second }

// buildAdapterRequest maps the execution context onto the wire request:
// the prompt/timeout/cwd basics plus every opt-in field an adapter may
// understand (resume, tools policy, restricted, consent, turn cap, cmd
// template, system prompt, result schema, MCP config, effort). The Session
// flag is
// decided by the caller — it depends on the pool existing and the adapter
// declaring the capability, which are per-run facts, not request fields.
// A non-nil refusal result means the request must not be sent at all
// (restricted work at an adapter that cannot express a read-only face).
func buildAdapterRequest(ctx context.Context, name, prompt, cwd string) (AdapterRequest, int, *AgentResult) {
	timeout := adapterTimeoutS
	if d, ok := ctx.Value(timeoutKey{}).(time.Duration); ok && d > 0 {
		timeout = int(d / time.Second)
	}
	req := AdapterRequest{Prompt: promptForAdapter(ctx, name, prompt), TimeoutS: timeout, CWD: cwd}
	req.Model, _ = ctx.Value(selectedModelKey{}).(string)
	if ref, ok := ctx.Value(resumeKey{}).(resumeRef); ok && (ref.Adapter == "" || ref.Adapter == name) {
		req.Resume = ref.ID
	}
	if policy, ok := ctx.Value(toolsPolicyKey{}).(string); ok {
		req.ToolsPolicy = policy
	}
	if Restricted(ctx) {
		// Fail closed at the process boundary too, not just in execAgent's
		// candidate filter: a restricted request sent to an adapter that
		// cannot express a read-only face would silently run full-power.
		if !AdapterSupportsRestricted(name) {
			return req, timeout, &AgentResult{
				OK:       false,
				ExitCode: 1,
				Result:   "adapter " + name + " has no restricted mode; refusing unconsented remote task",
			}
		}
		req.Restricted = true
	}
	// Restricted wins if both are somehow set: the read-only face is the
	// narrower promise, and consent never widens a run that was pinned to it.
	if Authorized(ctx) && !req.Restricted {
		req.Authorized = true
	}
	if mt, ok := ctx.Value(maxTurnsKey{}).(int); ok && mt > 0 {
		req.MaxTurns = mt
	}
	if cmd, ok := ctx.Value(agentCmdKey{}).(string); ok {
		req.Cmd = cmd
	}
	if rs, ok := ctx.Value(resultSchemaKey{}).(string); ok {
		req.ResultSchema = rs
	}
	if mc, ok := ctx.Value(mcpConfigKey{}).(string); ok {
		req.MCPConfig = mc
	}
	if cx, ok := ctx.Value(complexityKey{}).(float64); ok && cx > 0 {
		req.Complexity = cx
	}
	if tid := TaskID(ctx); tid != "" {
		req.TaskID = tid
	}
	return req, timeout, nil
}

// adapterSupportsSession reports whether the resolved agent's adapter can
// hold one CLI process open across turns (registry SupportsSession). The
// name comes from Lookup so a generic.py entry never borrows another
// agent's declaration.
func adapterSupportsSession(agent, adapter string) bool {
	k, ok := agents.Lookup(agent, adapter)
	return ok && k.Capabilities.SupportsSession
}

// toolCallBudgetExhaustedMsg is returned whenever the Go-side tool-call fuse
// kills a runaway run (one-shot or pooled session).
const toolCallBudgetExhaustedMsg = "agent tool-call budget exhausted: the run kept calling tools past its fuse and was killed before it could loop indefinitely"

func toolCallBudget(req AdapterRequest) int {
	callBudget := adapterToolCallCap
	if req.MaxTurns > 0 && req.MaxTurns*adapterToolCallsPerTurn > callBudget {
		callBudget = req.MaxTurns * adapterToolCallsPerTurn
	}
	return callBudget
}

// wrapToolCallFuse wraps base so tool_use events are counted at the Go
// boundary even when base is nil. Once callBudget is exceeded, onTrip runs
// exactly once and subsequent events are suppressed.
func wrapToolCallFuse(base AgentEventFunc, callBudget int, onTrip func()) AgentEventFunc {
	var calls atomic.Int64
	var tripped atomic.Bool
	return func(ev AgentEvent) {
		if ev.Ev == "tool_use" && ev.Phase != "spawn" && callBudget > 0 && calls.Add(1) > int64(callBudget) {
			if tripped.CompareAndSwap(false, true) && onTrip != nil {
				onTrip()
			}
			return
		}
		if base != nil {
			base(ev)
		}
	}
}

// runAdapterProcess spawns adapters/<name> with a JSON request on stdin and
// reads a JSON result from stdout. env carries the model-provider override
// when the injection policy decided one is needed (empty otherwise — the
// agent then uses its own model); the subprocess is sandboxed to the task
// directory with a minimal environment (see security.Sandbox). stderr is
// split through progressWriter: NDJSON progress lines go to the context's
// sink, the rest is retained for failure diagnosis.
func runAdapterProcess(ctx context.Context, name string, prompt string, cwd string, env []string) (out AgentResult) {
	// adapter: "generic" (no .py) is the built-in template executor: same
	// contract as generic.py — argv expansion, exit-code mapping, sandbox —
	// implemented natively so a node without a Python interpreter can still
	// serve as an execution endpoint. Script adapters continue below.
	if name == agents.GenericNativeAdapter {
		return runGenericNative(ctx, AgentName(ctx), prompt, cwd, env)
	}
	silenceLimit := silenceTimeout

	req, timeout, refusal := buildAdapterRequest(ctx, name, prompt, cwd)
	if refusal != nil {
		return *refusal
	}
	req.PromptReceipt = true
	deliveryCtx := ctx
	deliver := sync.OnceFunc(func() { PromptDelivered(deliveryCtx) })
	// {env:NAME} placeholders in a generic template resolve inside the
	// adapter's own environment — which the sandbox filters down to the
	// allow-list plus whatever the caller injected, so a custom name like
	// MYTOOL_API_KEY would never resolve. Forward the names the template
	// actually references (operator-declared, never task-controlled) so the
	// script expands against the same daemon env the native generic path
	// reads directly.
	if req.Cmd != "" {
		forward := append([]string(nil), env...)
		for _, n := range templateEnvRefs(req.Cmd) {
			if v, ok := os.LookupEnv(n); ok {
				forward = append(forward, n+"="+v)
			}
		}
		env = forward
	}
	env = withNodeConfigEnv(ctx, env)
	env = childRPCEnv(ctx, env)
	// Session mode: when the orchestration layer asked for it
	// (WithSessionMode), the task carries a session pool and this agent's
	// registry entry declares the capability, the adapter process stays
	// alive across supervision rounds — a continue turn is one stdin line
	// instead of a spawn + session reload. Only a failure before work began
	// falls back to a plain spawn; interrupted work returns its checkpoint.
	if SessionMode(ctx) && adapterSupportsSession(AgentName(ctx), name) {
		if pool := sessionPoolOf(ctx); pool != nil {
			req.Session = true
			key := AgentName(ctx) + "|" + name
			if res, ok := pool.turn(ctx, key, name, req, cwd, env, deliver); ok {
				return res
			}
			req.Session = false
			if ctx.Err() != nil {
				// The caller aborted this turn (a user inject's round cancel,
				// a task cancel): a one-shot respawn would redo the very work
				// the abort discards — and would race the round loop's next
				// iteration. Report the abort and let the caller decide.
				return AgentResult{OK: false, Result: "run aborted", ExitCode: 1}
			}
		}
	}
	if tid := TaskID(ctx); tid != "" {
		// Copy before appending: the caller's slice may share a backing
		// array with headroom, and this frame's addition must not leak into
		// the caller's next reuse of it.
		env = append(append([]string(nil), env...), "PANDA_TASK_ID="+tid)
	}
	reqJSON, err := json.Marshal(req)
	if err != nil {
		return AgentResult{OK: false, Result: "bad adapter request", ExitCode: 1}
	}

	path, err := adapterScript(name)
	if err != nil {
		return AgentResult{OK: false, Result: security.Redact(err.Error()), ExitCode: 1}
	}
	// The enforced wall-clock limit is the advertised budget plus the wind-down
	// grace. A per-task override larger than the global default must push the
	// hard limit out with it — otherwise a training stage given two hours via
	// WithAgentTimeout would still be killed at the default deadline.
	hardLimit := adapterHardTimeout
	if perTask := time.Duration(timeout)*time.Second + hardTimeoutGrace; perTask > hardLimit {
		hardLimit = perTask
	}
	ctx, cancel := context.WithTimeout(ctx, hardLimit)
	defer cancel()

	var (
		actMu        sync.Mutex
		lastActivity = time.Now()
		sawOutput    bool
		stalled      bool
		startupStall bool
		stalledLimit time.Duration
		cappedCalls  bool
	)
	// touch records real output: the startup grace window is over and the
	// ordinary silence limit applies from here on.
	touch := func() {
		actMu.Lock()
		lastActivity = time.Now()
		sawOutput = true
		actMu.Unlock()
	}
	// alive records that the adapter process is still doing something without
	// claiming output. Its spawn bookkeeping and silence heartbeats arrive on
	// stderr before the CLI has said anything, and treating them as output
	// closed the startup grace window at process start — the window then never
	// applied no matter what silence_s was set to.
	alive := func() {
		actMu.Lock()
		lastActivity = time.Now()
		actMu.Unlock()
	}

	// The progress sink is resolved before the watchdog starts so the
	// goroutine can publish silence heartbeats into the same channel the
	// adapter's own notes use.
	progressSink, _ := ctx.Value(progressKey{}).(ProgressFunc)
	// tools is fed by the stderr parser and read by the watchdog below: a
	// run inside a tool call is silent by nature, not wedged.
	tools := &toolCounter{}

	// The watchdog runs even with no silence limit configured: the kill is
	// opt-in, but the heartbeat notes are not — a hung adapter produces zero
	// output for minutes, and without these notes the task card reads as dead
	// while the run is actually still alive (or silently broken).
	// silenceHeartbeat is snapshotted now, on the caller's goroutine: the
	// watchdog reading the package var from its own goroutine would race the
	// tests that retune it.
	{
		heartbeat := silenceHeartbeat
		startupGrace := adapterStartupGrace
		stopWatchdog := make(chan struct{})
		defer close(stopWatchdog)
		guard.Go(nil, "commander: silence watchdog", nil, func() {
			tick := heartbeat / 4
			if silenceLimit > 0 && silenceLimit/4 < tick {
				tick = silenceLimit / 4
			}
			if tick < 50*time.Millisecond {
				tick = 50 * time.Millisecond
			}
			nextNote := heartbeat
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-stopWatchdog:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					actMu.Lock()
					silentFor := time.Since(lastActivity)
					started := sawOutput
					actMu.Unlock()
					if silentFor < heartbeat {
						nextNote = heartbeat
					}
					// Before the first byte the CLI is inside its first model
					// call — a slow think, not a wedge — so the wider startup
					// grace applies. Anything after the first byte is held to
					// the ordinary silence limit.
					limit := silenceLimit
					if limit > 0 && !started && startupGrace > limit {
						limit = startupGrace
					}
					if limit > 0 && silentFor >= limit && !tools.active() {
						actMu.Lock()
						stalled = true
						startupStall = !started
						stalledLimit = limit
						actMu.Unlock()
						if progressSink != nil {
							progressSink(fmt.Sprintf("no output for %s — killing the run (limit %s)",
								silentFor.Truncate(time.Second), limit), "")
						}
						cancel()
						return
					}
					if progressSink != nil && silentFor >= nextNote {
						nextNote += heartbeat
						progressSink(fmt.Sprintf("no output for %s — agent still running", silentFor.Truncate(time.Second)), "")
					}
				}
			}
		})
	}

	cmd, ok := pyexec.Command(ctx, path)
	if !ok {
		// No interpreter on this host. Say so instead of exec'ing a name that
		// is not there: "python3: no such file or directory" reads like a
		// PANDA bug, and on Windows the bare name can resolve to a Store stub
		// that fails in a way nobody can act on. AgentViable checks the same
		// thing up front so a task normally never reaches here.
		return AgentResult{
			OK: false, ExitCode: 127,
			Result: "no Python 3 interpreter found for adapter " + name +
				" — install Python 3 or set " + pyexec.EnvOverride,
		}
	}
	cmd.Stdin = bytes.NewReader(reqJSON)
	var stdout activityWriter
	stdout.onActivity = touch
	var stderr progressWriter
	stderr.tools = tools
	stderr.onActivity = alive
	stderr.onOutput = touch
	var promptAccepted atomic.Bool
	resultReceived := false
	stderr.onDelivery = func() {
		promptAccepted.Store(true)
		deliver()
	}
	defer func() {
		out.promptAccepted = promptAccepted.Load()
		out.outcomeUnconfirmed = out.promptAccepted && !resultReceived
	}()
	stderr.sink = progressSink
	stderr.evSink = AgentEvents(ctx)
	stderr.adapterName = name
	// Tool-call fuse (P0): adapters that ignore req.MaxTurns have no other
	// turn bound — a model that never converges would otherwise loop tool
	// calls until the wall-clock timeout, spending tokens the whole time.
	// Count tool_use events at the Go boundary even without a transcript sink
	// and kill the run past the budget; an explicit spec max_turns widens the
	// fuse proportionally.
	stderr.evSink = wrapToolCallFuse(AgentEvents(ctx), toolCallBudget(req), func() {
		actMu.Lock()
		cappedCalls = true
		actMu.Unlock()
		cancel()
	})
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// Custom writers spawn copy goroutines Wait blocks on; a detached
	// grandchild inheriting the pipes would otherwise hold them open and
	// wedge Wait forever after the adapter itself exits (or is killed).
	// WaitDelay bounds that wait: the goroutines are abandoned, and since
	// executil kills the whole process group the pipes close anyway.
	cmd.WaitDelay = 5 * time.Second
	// ApplyPolicy installs the filtered env/cwd and — when the configured
	// sandbox mode is on — wraps the adapter in the OS confinement profile:
	// workdir+toolchain writable, this agent's credential dirs writable,
	// foreign credential dirs and OS secrets read-denied under strict. A
	// refusal (standard/strict, no backend) is reported as the run's failure
	// rather than run unconfined.
	if err := security.NewSandbox(cwd).ApplyPolicy(cmd,
		adapterSandboxPolicy(AgentName(ctx), name, cwd), env...); err != nil {
		return AgentResult{ExitCode: 127, Result: security.Redact(err.Error())}
	}

	emitExecutionProfile(ctx, adapterExecutionProfile(ctx, name, req, cmd.Env, "one_shot"))
	if err := beginPromptHandoff(ctx); err != nil {
		return AgentResult{ExitCode: 1, Result: err.Error()}
	}
	err = waitResult(cmd, cmd.Run())
	workObserved := stderr.toolCalls.Load() > 0
	if workObserved {
		// A legacy adapter can prove it read the prompt even if it exits
		// without a result envelope.
		deliver()
	}
	if err != nil {
		actMu.Lock()
		wasStalled := stalled
		wasStartup := startupStall
		wasLimit := stalledLimit
		wasCapped := cappedCalls
		actMu.Unlock()
		// The process died before its result envelope — any session it
		// announced mid-run is the only checkpoint left. Reporting it lets
		// the kill paths below (silence, fuse, hard limit) read as resumable
		// interruptions rather than dead ends.
		checkpoint := stderr.session()
		if wasStalled {
			if wasStartup {
				return AgentResult{OK: false, Result: fmt.Sprintf("adapter stalled: no output ever received for %v (startup grace)", wasLimit), ExitCode: 124, SessionID: checkpoint, WorkObserved: workObserved}
			}
			return AgentResult{OK: false, Result: fmt.Sprintf("adapter stalled: no progress or output received for %v (silence timeout)", wasLimit), ExitCode: 124, SessionID: checkpoint, WorkObserved: workObserved}
		}
		if wasCapped {
			return AgentResult{OK: false, Result: toolCallBudgetExhaustedMsg, ExitCode: 124, SessionID: checkpoint, WorkObserved: workObserved}
		}
		if ctx.Err() == context.DeadlineExceeded {
			return AgentResult{OK: false, Result: "adapter timed out (hard limit)", ExitCode: 124, SessionID: checkpoint, WorkObserved: workObserved}
		}
		code := 1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		msg := stderr.String()
		if msg == "" {
			msg = err.Error()
		}
		return AgentResult{OK: false, Result: security.Redact(msg), ExitCode: code, SessionID: checkpoint, WorkObserved: workObserved}
	}

	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return AgentResult{OK: false, Result: security.Redact(fmt.Sprintf("adapter output not JSON: %s", stdout.String())), ExitCode: 1, SessionID: stderr.session(), WorkObserved: workObserved}
	}
	resultReceived = true
	// A well-behaved adapter returns JSON; scrub anything secret-shaped it may
	// have echoed into the result before it enters the task/log pipeline.
	out.Result = security.Redact(out.Result)
	out.Stderr = security.Redact(stderr.String())
	if out.SessionID == "" {
		// The stream announced a session the final envelope forgot: keep
		// the announced handle so a follow-up round can still resume it.
		out.SessionID = stderr.session()
	}
	out.WorkObserved = workObserved
	// Existing adapter installations can still return their original
	// envelope. Success or observed work confirms delivery at completion
	// when the adapter has no receipt protocol.
	if out.OK || out.hasWorkEvidence() {
		deliver()
	}
	return out
}

// transientStatusRE matches a bare HTTP 5xx status token. Word boundaries
// keep the token from matching glued digits ("5000", "15020") — a real task
// failure that mentions a large number or a port must not read as provider 5xx.
var transientStatusRE = regexp.MustCompile(`\b(?:500|502|503|504)\b`)

// replayableFailure reports whether a failed run may be started over. Both
// retry ladders — the transport retry in execAgent and the credential-injection
// fallback in runAdapterDefault — re-run the whole task, so the decision may not
// rest on the failure text alone: an agent that quoted a provider 429 from a log
// line, a fetched page or its own error report after editing files was re-run,
// and its side effects were applied twice.
//
// The envelope is the evidence that this attempt did nothing. Tokens billed are
// the agent's own report of model work, and a result long enough to be task
// output is not a provider envelope. A CLI that reports neither still falls back
// on the text patterns below, unchanged — there is nothing better to key on.
func replayableFailure(ar AgentResult) bool {
	if ar.OK || ar.outcomeUnconfirmed || ar.hasWorkEvidence() || ar.SessionID != "" || ar.ExitCode == 124 {
		return false
	}
	return len(ar.Result) <= 4000
}

// transientAgentFailure reports whether an adapter failure looks like
// provider-side turbulence rather than the task itself failing: rate
// limits, overload, 5xx/api errors, dropped connections. The patterns are
// deliberately narrow — an agent that did real work and then failed
// ("command not found", a failed test, a refused permission) never matches,
// so a retry cannot silently duplicate side effects.
func transientAgentFailure(ar AgentResult) bool {
	if !replayableFailure(ar) {
		return false
	}
	msg := strings.ToLower(ar.Result)
	for _, pat := range []string{
		"rate limit", "rate_limit", "429", "overloaded",
		"api error", "bad gateway", "service unavailable",
		"connection reset", "connection refused", "unexpected eof",
		"timed out reading response",
	} {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	// Bare 5xx status mentions ("error 502", "HTTP 503").
	if transientStatusRE.MatchString(msg) {
		return true
	}
	return false
}

// contextOverflowPatterns are the provider-side ways of saying "the prompt
// plus history no longer fits the model's window". The upper layer retries
// once on a compressed prompt (a verbatim retry cannot fit), then parks for
// a human when even the shrunken run overflows.
var contextOverflowPatterns = []string{
	"context length", "context_length_exceeded", "maximum context",
	"context window", "prompt is too long", "too many tokens",
	"reduce the length", "context limit", "maximum number of tokens",
	"token count", "input too long", "request too large", "context size",
	"exceeds the model", "input_length",
}

// ContextOverflow reports whether a failure text looks like the agent's
// context window overflowing. Exported for the orchestration layer, which
// gives such failures one compressed retry and then parks them in review.
func ContextOverflow(text string) bool {
	if text == "" {
		return false
	}
	msg := strings.ToLower(text)
	for _, pat := range contextOverflowPatterns {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Session mode (Phase 6): one adapter process serves every supervision turn.
//
// One-shot execution spends a process spawn AND a session reload per round:
// the follow-up prompt arrives at a cold CLI that must rehydrate the whole
// conversation (--resume rereads the transcript from disk). A session-mode
// adapter instead keeps the CLI alive and serves one turn per stdin line —
// a continue verdict costs a write. The pool lives on the task's execution
// context; runAdapterProcess prefers a live session and silently degrades to
// the one-shot path whenever the session cannot start or dies mid-turn, so a
// CLI too old for --input-format stream-json never fails a task it could
// have run.
// ---------------------------------------------------------------------------

// sessionPoolKey carries the per-task AgentSessions pool on the execution
// context without widening the runAdapter seam's signature.
type sessionPoolKey struct{}

// AgentSessions holds the session-mode adapter processes one task opened —
// keyed by adapter so a plan whose fallback chain crosses adapters keeps one
// session per CLI. The pool's context is the task's execution context: a
// task abort cancels every live session without waiting on turn boundaries.
type AgentSessions struct {
	mu   sync.Mutex
	ctx  context.Context
	live map[string]*agentSession
	shut bool
}

// WithSessionPool attaches a session pool to the execution context and
// returns both; the caller defers pool.CloseAll() so no adapter process
// outlives the task.
func WithSessionPool(ctx context.Context) (context.Context, *AgentSessions) {
	p := &AgentSessions{ctx: ctx, live: map[string]*agentSession{}}
	return context.WithValue(ctx, sessionPoolKey{}, p), p
}

// sessionPoolOf reads the pool WithSessionPool attached — nil when the task
// runs without one (unsupervised, non-agent plan, …).
func sessionPoolOf(ctx context.Context) *AgentSessions {
	p, _ := ctx.Value(sessionPoolKey{}).(*AgentSessions)
	return p
}

// DropAgentSession evicts the live session-mode process an agent's pool
// may hold for (agent, adapter): the next turn then spawns a fresh
// conversation instead of reusing the evicted one's transcript. The
// context-overflow recovery uses this — a pooled session replays the very
// transcript that just overflowed. No-op without a pool or live session.
func DropAgentSession(ctx context.Context, agent, adapter string) {
	if p := sessionPoolOf(ctx); p != nil {
		p.drop(agent + "|" + adapter)
	}
}

// drop removes the keyed session and kills its process. The kill happens
// outside the lock so a slow teardown cannot stall another agent's turn.
func (p *AgentSessions) drop(key string) {
	p.mu.Lock()
	s := p.live[key]
	delete(p.live, key)
	p.mu.Unlock()
	if s != nil {
		s.stop()
	}
}

// discard removes only this generation of a keyed session.
func (p *AgentSessions) discard(key string, s *agentSession) {
	p.mu.Lock()
	if p.live[key] == s {
		delete(p.live, key)
	}
	p.mu.Unlock()
	s.stop()
}

// CloseAll stops and reaps every live session. Called when the task's
// supervision loop finishes — whatever the verdict.
func (p *AgentSessions) CloseAll() {
	p.mu.Lock()
	p.shut = true
	live := p.live
	p.live = nil
	p.mu.Unlock()
	for _, s := range live {
		s.kill()
	}
	for _, s := range live {
		<-s.exited
	}
}

// turn runs one prompt on the keyed session: spawning it when none exists,
// writing the follow-up message when one does, and reading the turn's
// result envelope either way. key is the agent identity (name+adapter) — a
// generic.py card row must never share a process with another agent that
// happens to reuse the script. The second return value is false when the
// session path could not produce a result (spawn failure, dead process,
// undecodable envelope) — the caller then falls back to a one-shot spawn,
// which is where the old-CLI degradation lives.
func (p *AgentSessions) turn(ctx context.Context, key, adapter string, req AdapterRequest, cwd string, env []string, deliver func()) (AgentResult, bool) {
	p.mu.Lock()
	if p.shut {
		p.mu.Unlock()
		return AgentResult{}, false
	}
	s := p.live[key]
	p.mu.Unlock()

	fresh := false
	if s == nil {
		ns, err := startAgentSession(p.ctx, ctx, adapter, req, cwd, env)
		if err != nil {
			return AgentResult{}, false
		}
		ns.turnMu.Lock()
		p.mu.Lock()
		if p.shut {
			p.mu.Unlock()
			ns.turnMu.Unlock()
			ns.stop()
			return AgentResult{}, false
		}
		if prev := p.live[key]; prev != nil {
			// A concurrent turn won the spawn race; a loser cannot just drop
			// its process — kill it and serve the prompt on the winner's.
			p.mu.Unlock()
			ns.turnMu.Unlock()
			ns.stop()
			s = prev
		} else {
			p.live[key] = ns
			p.mu.Unlock()
			s = ns
			fresh = true
		}
	}
	// Serialize turns per session: the stdout decoder is not concurrent-safe,
	// and a second send must not interleave between this turn's envelope.
	if !fresh {
		s.turnMu.Lock()
	}
	defer s.turnMu.Unlock()
	// The silence watchdog only guards an in-flight turn: between rounds a
	// session is meant to sit idle, and each turn's pre-first-byte window is
	// its first model call — the slow-think case the startup grace exists
	// for. Reset state, tool counter, diagnostics, and progress sink BEFORE
	// opening the turn window so the watchdog never sees stale data.
	turnSink, _ := ctx.Value(progressKey{}).(ProgressFunc)
	s.stderr.tools.reset()
	s.stderr.resetDiag()
	s.stderr.setSink(turnSink)
	s.turnSeen.Store(false)
	s.stalled.Store(false)
	s.startupStall.Store(false)
	s.stalledLimit.Store(0)
	s.lastAct.Store(time.Now().UnixNano())
	s.inTurn.Store(true)
	defer func() {
		s.inTurn.Store(false)
		s.stderr.setSink(nil)
	}()
	toolCallsBeforeTurn := s.stderr.toolCalls.Load()
	if err := beginPromptHandoff(ctx); err != nil {
		if fresh {
			p.discard(key, s)
		}
		return AgentResult{ExitCode: 1, Result: err.Error()}, true
	}
	// Install the per-turn tool-call fuse matching one-shot mode even when no
	// transcript sink is attached so a looping model in a pooled session
	// cannot spin until the hard timeout. Always detach the sink on exit so
	// late stray events between turns cannot invoke a finished turn's sink.
	var fuseTripped atomic.Bool
	var seenSessionMu sync.Mutex
	var seenSession string
	baseSink := AgentEvents(ctx)
	wrappedEvSink := wrapToolCallFuse(func(ev AgentEvent) {
		if ev.Ev == "session" && ev.ID != "" {
			seenSessionMu.Lock()
			dup := seenSession == ev.ID
			seenSession = ev.ID
			seenSessionMu.Unlock()
			if dup {
				return
			}
		}
		if baseSink != nil {
			baseSink(ev)
		}
	}, toolCallBudget(req), func() {
		fuseTripped.Store(true)
		s.cancel()
	})
	s.stderr.mu.Lock()
	s.stderr.evSink = wrappedEvSink
	s.stderr.mu.Unlock()
	defer func() {
		s.stderr.mu.Lock()
		s.stderr.evSink = nil
		s.stderr.mu.Unlock()
	}()
	var sendErr error
	if fresh {
		sendErr = s.send(req)
	} else {
		if s.isDead() {
			// A dead session's agent conversation still exists on the CLI's
			// side: respawning with --resume (req.Resume already carries the
			// id the last turn returned) continues it one-shot.
			sessionFallbackNote(ctx, "session process already exited")
			p.discard(key, s)
			return AgentResult{}, false
		}
		// A pooled CLI keeps its process, but its next turn belongs to the
		// current harness attempt. The fuse-wrapped sink is already bound
		// before sending the new prompt.
		sendErr = s.send(struct {
			Type          string `json:"type"`
			Text          string `json:"text"`
			PromptReceipt bool   `json:"prompt_receipt,omitempty"`
		}{"user", req.Prompt, req.PromptReceipt})
	}
	if sendErr != nil {
		sessionFallbackNote(ctx, "session stdin is closed")
		p.discard(key, s)
		return AgentResult{}, false
	}
	if !fresh {
		// Follow-up messages do not reconfigure a running CLI. Report the
		// original launch request, not this turn's possibly changed fields.
		profile := s.profile
		profile.Transport = "session_turn"
		emitExecutionProfile(ctx, profile)
	}
	// The per-turn hard limit mirrors the one-shot path: the advertised
	// budget plus wind-down grace, and never under the global default. The
	// adapter's own per-turn watchdog normally fires first; this bound
	// exists for the wedge case where it cannot.
	hard := adapterHardTimeout
	if pt := time.Duration(req.TimeoutS)*time.Second + hardTimeoutGrace; pt > hard {
		hard = pt
	}
	turnCtx, cancel := context.WithTimeout(ctx, hard)
	defer cancel()
	res := s.await(turnCtx, deliver)
	// Deliver the result envelope's session id before the deferred sink detach:
	// stderr is drained by a separate copier goroutine, so a fast result on
	// stdout can finish turn() before the matching stderr "session" event is
	// copied (dropping adapter_session_mint under scheduler load or -race).
	if res.SessionID != "" && baseSink != nil {
		seenSessionMu.Lock()
		dup := seenSession == res.SessionID
		seenSession = res.SessionID
		seenSessionMu.Unlock()
		if !dup {
			baseSink(AgentEvent{Ev: "session", ID: res.SessionID, Adapter: adapter})
		}
	}
	res.Injected = s.profile.ModelInjection
	toolCalls := s.stderr.toolCalls.Load()
	if res.OK || res.hasWorkEvidence() || toolCalls > toolCallsBeforeTurn {
		deliver()
	}
	res.WorkObserved = toolCalls > toolCallsBeforeTurn
	if fuseTripped.Load() {
		p.discard(key, s)
		stderrText := res.Stderr
		if stderrText == "" {
			stderrText = security.Redact(s.stderr.diag())
		}
		return AgentResult{
			OK:                 false,
			ExitCode:           124,
			Result:             toolCallBudgetExhaustedMsg,
			Stderr:             stderrText,
			Tokens:             res.Tokens,
			Cost:               res.Cost,
			Usage:              res.Usage,
			SessionID:          res.SessionID,
			Injected:           res.Injected,
			WorkObserved:       true,
			promptAccepted:     res.promptAccepted,
			outcomeUnconfirmed: res.outcomeUnconfirmed,
		}, true
	}
	if ctx.Err() != nil {
		// The caller aborted this turn while the CLI was mid-generation (a
		// user inject's round cancel, a task cancel). The session cannot be
		// reused: the aborted turn's result envelope would arrive ahead of
		// the next turn's and desync the read. Drop the process — the
		// conversation resumes from the last completed turn via --resume.
		// The per-turn hard limit does NOT land here (the parent is still
		// live); it keeps its existing envelope-returning behavior.
		p.discard(key, s)
		return AgentResult{}, false
	}
	if !res.OK && (s.isDead() || res.SessionDead) {
		// The envelope arrived but the process is gone and the turn failed:
		// one more shot via the plain spawn — which also covers the
		// "session flag rejected" case an adapter may report this way.
		// isDead() alone races: await() delivers the envelope before
		// cmd.Wait() settles the exit marker when the adapter kills the
		// CLI on its way out, so the adapter also reports the verdict
		// in-band via session_dead.
		p.discard(key, s)
		// A timeout, checkpoint, billed work or real tool call means this
		// is an interrupted execution, not a session compatibility probe.
		// Return all evidence to core's bounded recovery loop; discarding it
		// here silently replays side effects and doubles the time budget.
		if res.ExitCode == 124 || res.SessionID != "" || s.stderr.toolCalls.Load() > 0 || !replayableFailure(res) ||
			(adapter == "claude_code.py" && claudeProviderFailure(res)) {
			return res, true
		}
		sessionFallbackNote(ctx, res.Result)
		return AgentResult{}, false
	}
	return res, true
}

// sessionFallbackNote says, on the progress stream, why a session turn was
// abandoned and the run is about to be replayed one-shot.
//
// The fallback used to be silent. A claude_code run killed by the silence
// watchdog at 4m0s and replayed from scratch looked like one 12-minute task:
// the card showed "Claude: thinking…" and then a second adapter launch with
// no explanation, so the four minutes it threw away were invisible to both the
// operator and the next person reading the trace. The reason travels here
// because this is the only place that knows it.
func sessionFallbackNote(ctx context.Context, reason string) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "no result envelope"
	}
	if len(reason) > 300 {
		reason = reason[:300] + "…"
	}
	if sink, ok := ctx.Value(progressKey{}).(ProgressFunc); ok && sink != nil {
		sink("session turn gave up ("+reason+") — replaying one-shot", "")
	}
}

// agentSession is one live session-mode adapter process: the Python side
// reads turn messages from stdin and emits one result envelope per turn on
// stdout; stderr keeps the progress/event demux of a one-shot run.
type agentSession struct {
	profile AdapterExecutionProfile // immutable launch facts, retained across turns
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *os.File
	dec     *json.Decoder
	stderr  *progressWriter
	cancel  context.CancelFunc
	exited  chan struct{}
	dead    atomic.Bool
	lastAct atomic.Int64 // unixnano; the silence watchdog's clock
	// inTurn marks the send→await window: the silence kill applies only while
	// a turn is in flight — a session idling between rounds is resting, not
	// stalled. turnSeen records whether this turn has emitted any stderr
	// byte yet; a turn still inside its first model call gets the wider
	// startup grace instead of the tight silence limit.
	inTurn       atomic.Bool
	turnSeen     atomic.Bool
	stalled      atomic.Bool
	startupStall atomic.Bool
	stalledLimit atomic.Int64 // duration ns of the limit that triggered the silence kill
	// turnMu serializes send+await: a session serves one turn at a time and
	// the stdout decoder must never be driven by two readers at once.
	turnMu sync.Mutex
}

// startAgentSession spawns the adapter with stdin held open. The caller
// writes the request once it owns the session's first turn. spawnCtx bounds
// the process lifetime; turnCtx supplies the progress and event sinks.
func startAgentSession(spawnCtx, turnCtx context.Context, name string, req AdapterRequest, cwd string, env []string) (*agentSession, error) {
	path, err := adapterScript(name)
	if err != nil {
		return nil, err
	}
	if tid := TaskID(turnCtx); tid != "" {
		env = append(append([]string(nil), env...), "PANDA_TASK_ID="+tid)
	}
	sessCtx, cancel := context.WithCancel(spawnCtx)
	cmd, ok := pyexec.Command(sessCtx, path)
	if !ok {
		cancel()
		return nil, fmt.Errorf("no Python 3 interpreter for adapter %s", name)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	// Wait closes a StdoutPipe as soon as the process exits. Keep the read
	// end ourselves so await can still drain a receipt and result already
	// written by a fast-exiting adapter.
	stdout, childOutput, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, err
	}
	defer childOutput.Close()
	cmd.Stdout = childOutput
	stderr := &progressWriter{adapterName: name, tools: &toolCounter{}}
	if sink, ok := turnCtx.Value(progressKey{}).(ProgressFunc); ok {
		stderr.sink = sink
	}
	stderr.evSink = AgentEvents(turnCtx)
	s := &agentSession{
		cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, cancel: cancel,
		dec: json.NewDecoder(stdout),
	}
	s.lastAct.Store(time.Now().UnixNano())
	// onActivity must be bound before Start: the stderr copier goroutine
	// starts with the process, so an assignment afterwards would race its
	// Write reads.
	stderr.onActivity = func() {
		s.lastAct.Store(time.Now().UnixNano())
	}
	// turnSeen measures the turn's pre-first-output window, so it follows
	// real output only — the adapter's own protocol frames say the turn is
	// live, not that the CLI has answered yet.
	stderr.onOutput = func() {
		s.lastAct.Store(time.Now().UnixNano())
		s.turnSeen.Store(true)
	}
	cmd.Stderr = stderr
	// WaitDelay matches the one-shot path: a detached grandchild inheriting
	// stderr must not wedge Wait (and with it the dead marker) forever.
	cmd.WaitDelay = 5 * time.Second
	if err := security.NewSandbox(cwd).ApplyPolicy(cmd,
		adapterSandboxPolicy(AgentName(turnCtx), name, cwd), env...); err != nil {
		_ = stdin.Close()
		s.kill()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		s.kill()
		return nil, err
	}
	s.exited = make(chan struct{})
	s.profile = adapterExecutionProfile(turnCtx, name, req, cmd.Env, "session_start")
	emitExecutionProfile(turnCtx, s.profile)
	// Process exit → dead: the adapter exits when the CLI dies or stdin
	// closes, and a dead session never serves another turn.
	guard.Go(nil, "commander: session exit watcher", nil, func() {
		defer close(s.exited)
		_ = cmd.Wait()
		s.dead.Store(true)
	})
	// Silence watchdog: a session produces event/progress traffic while it
	// works; a wedge (CLI alive, nothing flowing) is indistinguishable from
	// a long quiet think without it. The goroutine runs even with no kill
	// limit configured so the heartbeat notes keep a silent session visible.
	// The tuning vars are read here, synchronously — inside the goroutine
	// they would race the test knobs that retune them.
	limit, heartbeat, startupGrace := silenceTimeout, silenceHeartbeat, adapterStartupGrace
	guard.Go(nil, "commander: session silence watch", nil, func() {
		s.watchSilence(sessCtx, limit, heartbeat, startupGrace)
	})
	return s, nil
}

// watchSilence kills the session when no stderr activity is observed for the
// configured silence limit, and posts heartbeat progress notes while the
// session stays silent — a stalled run must look stalled, not dead. The kill
// only applies while a turn is in flight: a session idle between rounds is
// resting, not stalled, and a turn that has emitted nothing yet is inside
// its first model call where the wider startup grace applies.
func (s *agentSession) watchSilence(ctx context.Context, limit, heartbeat, startupGrace time.Duration) {
	tick := heartbeat / 4
	if limit > 0 && limit/4 < tick {
		tick = limit / 4
	}
	if tick < 50*time.Millisecond {
		tick = 50 * time.Millisecond
	}
	nextNote := heartbeat
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.isDead() {
				return
			}
			if !s.inTurn.Load() {
				nextNote = heartbeat
				continue
			}
			last := time.Unix(0, s.lastAct.Load())
			silentFor := time.Since(last)
			if silentFor < heartbeat {
				nextNote = heartbeat
			}
			started := s.turnSeen.Load()
			lim := limit
			if lim > 0 && !started && startupGrace > lim {
				lim = startupGrace
			}
			if lim > 0 && silentFor >= lim && !s.stderr.tools.active() {
				s.stalled.Store(true)
				s.startupStall.Store(!started)
				s.stalledLimit.Store(int64(lim))
				if sink := s.stderr.getSink(); sink != nil {
					// Say the kill out loud: the envelope that follows only
					// says "adapter session ended", which reads as a crash.
					// This line is the difference between "the CLI broke" and
					// "we gave up on a slow first token after 4 minutes".
					sink(fmt.Sprintf("no output for %s — killing the session (limit %s)",
						silentFor.Truncate(time.Second), lim), "")
				}
				s.kill()
				return
			}
			if sink := s.stderr.getSink(); sink != nil && silentFor >= nextNote {
				nextNote += heartbeat
				sink(fmt.Sprintf("no output for %s — agent still running", silentFor.Truncate(time.Second)), "")
			}
		}
	}
}

// send writes the initial request or a follow-up turn message to the adapter's stdin.
func (s *agentSession) send(request any) error {
	msg, err := json.Marshal(request)
	if err != nil {
		return err
	}
	_, err = s.stdin.Write(append(msg, '\n'))
	return err
}

// await reads a turn's optional receipt and result from the same stream, so
// the receipt is handled before another turn can take ownership of the session.
// A decode failure or EOF marks the session dead.
func (s *agentSession) await(ctx context.Context, deliver func()) AgentResult {
	stop := context.AfterFunc(ctx, s.kill)
	defer stop()
	type turnFrame struct {
		Type  string `json:"type"`
		Stage string `json:"stage"`
		AgentResult
	}
	var frame turnFrame
	promptAccepted := false
	err := s.dec.Decode(&frame)
	for err == nil && frame.Type == "prompt_delivered" {
		if frame.Stage == "agent" {
			promptAccepted = true
			deliver()
		}
		frame = turnFrame{}
		err = s.dec.Decode(&frame)
	}
	if err != nil {
		s.dead.Store(true)
		if s.stalled.Load() {
			lim := time.Duration(s.stalledLimit.Load())
			msg := fmt.Sprintf("adapter stalled: no progress or output received for %v (silence timeout)", lim)
			if s.startupStall.Load() {
				msg = fmt.Sprintf("adapter stalled: no output ever received for %v (startup grace)", lim)
			}
			diag := security.Redact(s.stderr.diag())
			stderrText := ""
			if diag != "" {
				stderrText = security.Redact(msg) + "\n" + diag
			}
			return AgentResult{
				OK:                 false,
				ExitCode:           124,
				Result:             security.Redact(msg),
				Stderr:             stderrText,
				SessionID:          s.stderr.session(),
				promptAccepted:     promptAccepted,
				outcomeUnconfirmed: promptAccepted,
			}
		}
		code := 1
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = 124
		}
		detail := s.stderr.diag()
		if detail == "" {
			if ctx.Err() != nil {
				detail = ctx.Err().Error()
			} else {
				detail = err.Error()
			}
		}
		return AgentResult{
			OK: false, ExitCode: code,
			Result:             security.Redact("adapter session ended: " + detail),
			SessionID:          s.stderr.session(),
			promptAccepted:     promptAccepted,
			outcomeUnconfirmed: promptAccepted,
		}
	}
	res := frame.AgentResult
	res.promptAccepted = promptAccepted
	res.Result = security.Redact(res.Result)
	if res.SessionID == "" {
		res.SessionID = s.stderr.session()
	}
	// diag, not String: the copier may be mid-line — a flush here would
	// steal the partial buffer and split the line across an event boundary.
	res.Stderr = security.Redact(s.stderr.diag())
	return res
}

// isDead reports whether the adapter process already exited.
func (s *agentSession) isDead() bool { return s.dead.Load() }

// kill marks the session dead and cancels its process context, which kills
// the adapter process tree (executil process-group semantics).
func (s *agentSession) kill() {
	s.dead.Store(true)
	s.cancel()
	if s.stdout != nil {
		_ = s.stdout.Close()
	}
}

// stop gives the caller back the work directory only after the adapter
// process has exited and its standard streams have closed.
func (s *agentSession) stop() {
	s.kill()
	<-s.exited
}
