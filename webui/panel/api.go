// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/hwinfo"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/nodeidentity"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/version"
)

// askRequest is the body of POST /api/ask.
type askRequest struct {
	Prompt    string `json:"prompt"`
	Authorize bool   `json:"authorize"`
}

// askResult is the wire form of askengine.Result: an answer carries text; a
// task carries its id/state plus execution output.
type askResult struct {
	Kind      string `json:"kind"` // "answer" | "task" | "plan"
	Answer    string `json:"answer,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	TaskState string `json:"task_state,omitempty"`
	OK        bool   `json:"ok,omitempty"`
	Stdout    string `json:"stdout,omitempty"`
	Stderr    string `json:"stderr,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
	// Execution attribution: which agent harness ran the task, on which node,
	// with which model (and whether panda injected it), plus the entry model
	// that served the ask's own classify/answer calls. The console renders
	// them as subdued context so who did the work is never implicit.
	Agent      string `json:"agent,omitempty"`
	Model      string `json:"model,omitempty"`
	Injected   bool   `json:"injected,omitempty"`
	Executor   string `json:"executor,omitempty"`
	WorkDir    string `json:"work_dir,omitempty"`
	EntryModel string `json:"entry_model,omitempty"`
	// Report is the LLM-generated summary of the task outcome. It is filled
	// by SummarizeResult after every inline task so the web UI shows a
	// human-readable summary instead of raw stdout/stderr.
	Report  string `json:"report,omitempty"`
	Thought string `json:"thought,omitempty"`
	// Tokens is the ask's billed total (input + output) across the entry
	// model's calls. The live figures stream on `usage` events; this is what
	// a reloaded thread and the result card show.
	Tokens int64 `json:"tokens,omitempty"`
	// Plan fields (kind == "plan"): a multi-stage pipeline has no single task id
	// and no result yet — its stages are queued and run on other machines — so the
	// client follows it by plan id and shows the stage ids it was decomposed into.
	PlanID     string   `json:"plan_id,omitempty"`
	PlanGoal   string   `json:"plan_goal,omitempty"`
	PlanStages []string `json:"plan_stages,omitempty"`
	// Approval flow: needs_approval + approval describe a parked tier-2 task
	// awaiting a foreground decision; denied marks a standing remembered "no"
	// that answered before the task existed; consent_scope names the remembered
	// scope (session|project) that supplied consent without prompting.
	NeedsApproval bool             `json:"needs_approval,omitempty"`
	Approval      *approvalPayload `json:"approval,omitempty"`
	Denied        bool             `json:"denied,omitempty"`
	ConsentScope  string           `json:"consent_scope,omitempty"`
	// Clarification: the entry model asked before acting and the console's ask
	// path cannot answer inline (yet). The rendered questions are also in
	// Answer; the structured set lets a card render the options.
	NeedsClarification bool               `json:"needs_clarification,omitempty"`
	Clarification      *entry.ClarifySpec `json:"clarification,omitempty"`
	// Warning is a non-fatal advisory the surface should show alongside the
	// result — currently the "queued work with no consumer to drain this
	// store" notice, which distinguishes parked work from dispatched work.
	Warning string `json:"warning,omitempty"`
}

// approvalPayload is the wire form of an engine ApprovalRequest: what the
// parked task is, and the remember scope the console's card should preselect.
type approvalPayload struct {
	TaskID  string `json:"task_id"`
	Title   string `json:"title"`
	Reason  string `json:"reason,omitempty"`
	Project string `json:"project,omitempty"`
	Scope   string `json:"scope"`
}

// planResultOf maps one ask outcome into the panel wire form, so the ask and
// session-ask handlers cannot drift on which fields a plan carries.
func planResultOf(out *askengine.Result) askResult {
	res := askResult{
		Kind:               out.Kind,
		Answer:             out.Answer,
		Thought:            out.Thought,
		TaskID:             out.TaskID,
		TaskState:          out.TaskState,
		OK:                 out.OK,
		Stdout:             out.Stdout,
		Stderr:             out.Stderr,
		ExitCode:           out.ExitCode,
		Agent:              out.Agent,
		Model:              out.Model,
		Injected:           out.Injected,
		Executor:           out.Executor,
		WorkDir:            out.WorkDir,
		EntryModel:         out.EntryModel,
		Report:             out.Report,
		Tokens:             out.Tokens(),
		PlanID:             out.PlanID,
		PlanGoal:           out.PlanGoal,
		Denied:             out.Denied,
		ConsentScope:       out.ConsentSource,
		Warning:            out.Warning,
		NeedsClarification: out.NeedsClarification,
		Clarification:      out.Clarification,
	}
	if out.NeedsApproval && out.Approval != nil {
		res.NeedsApproval = true
		res.Approval = &approvalPayload{
			TaskID:  out.Approval.TaskID,
			Title:   out.Approval.Title,
			Reason:  out.Approval.Reason,
			Project: out.Approval.Project,
			Scope:   out.Approval.Scope,
		}
	}
	for _, t := range out.PlanStages {
		res.PlanStages = append(res.PlanStages, t.StageID)
	}
	return res
}

// askHardware is an internal gateway entry protected by the panel's normal
// Bearer authentication. Only this route adds request-local plan consent;
// the public device gateway rebuilds its payload from its owner policy.
func (h *handler) askHardware(w http.ResponseWriter, r *http.Request) {
	h.ask(w, r.WithContext(askengine.WithHardwarePlanConsent(r.Context())))
}

// ask serves POST /api/ask — the unified entry: one prompt in, answer or task
// out, exactly the pipeline `panda ask` runs (shared askengine). This is the
// panel's task-creation path: the web equivalent of typing at the CLI. Input
// is validated before the engine check so malformed requests get 400s even
// from an answers-only panel.
func (h *handler) ask(w http.ResponseWriter, r *http.Request) {
	var req askRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Prompt == "" {
		writeErr(w, http.StatusBadRequest, errors.New("prompt must not be empty"))
		return
	}
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("ask engine not configured (set model.base_url to enable /api/ask)"))
		return
	}

	out, err := eng.AskTurnsScoped(r.Context(), nil, req.Prompt, askengine.AskScope{PersonalMemory: true, AmbientProject: true}, req.Authorize, askengine.StreamCallbacks{})
	if err != nil {
		// A missing model or API key is a configuration gap, not a server
		// fault: 503 keeps it in the same family as "engine not configured"
		// so clients treat it as "finish setup and retry" rather than a crash.
		if errors.Is(err, entry.ErrNoKey) || errors.Is(err, entry.ErrNoModel) {
			writeErr(w, http.StatusServiceUnavailable, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, planResultOf(out))
}

// cancelTask serves POST /api/tasks/{id}/cancel — cancels a task and its
// subtree, the web equivalent of `panda cancel`. It goes through the ask
// engine when one is configured so the cancel also travels to a remote
// executor; without an engine (a model-less panel) it degrades to the local
// row update, and a delegated task is left to its lease.
func (h *handler) cancelTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var (
		ids []string
		err error
	)
	if eng := h.currentEngine(); eng != nil {
		ids, err = eng.CancelTask(r.Context(), id)
	} else {
		ids, err = h.store.CancelCascade(r.Context(), id)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, errors.New("no such task"))
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("cancel failed"))
		return
	}
	writeJSON(w, map[string]any{"id": id, "cancelled": len(ids)})
}

// taskLogs serves GET /api/tasks/{id}/logs — the event timeline only, the web
// equivalent of `panda logs`; ?after=<eventID> returns only the
// rows past that cursor, which is how an open chain follows a long run without
// re-reading the whole history on every poll.
func (h *handler) taskLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	if tail > 500 {
		tail = 500
	}
	var events []core.Event
	var err error
	if tail > 0 && afterCursor(r) == 0 {
		events, err = h.store.RecentEvents(r.Context(), id, tail)
	} else {
		events, err = h.store.EventsSince(r.Context(), id, afterCursor(r))
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("load events failed"))
		return
	}
	out := make([]eventJSON, 0, len(events))
	for _, e := range events {
		out = append(out, eventJSON{ID: e.ID, TS: e.TS, Type: e.Type, Data: e.DataJSON})
	}
	writeJSON(w, map[string]any{"id": id, "events": out})
}

// listNodes serves GET /api/nodes — the local capability directory (every node
// this one knows about: itself via the daemon's heartbeat, plus remote peers).
// Each row carries the full card breakdown (hardware capacity, resource
// profile, native ids, per-agent capabilities) so the console can expand a
// node's detail without a second round-trip (C3).
func (h *handler) listNodes(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("node directory not configured"))
		return
	}
	nodes, err := ledger.Query(h.db, "", "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("query nodes failed"))
		return
	}
	// Our own row's link metrics are the only edge table this node actually
	// measures: peer-to-peer RTT/transport toward every remote row comes
	// from them (Track 3). Find the self row first so the join below works
	// regardless of query order.
	localID := ""
	if h.cfg != nil {
		localID = localNodeID(h.cfg)
	}
	var selfRTT map[string]int64
	var selfKind map[string]string
	for _, n := range nodes {
		if n.ID == localID {
			selfRTT, selfKind = n.LinkMetrics, n.LinkKinds
		}
	}
	out := make([]nodeRow, 0, len(nodes))
	for _, n := range nodes {
		row := toNodeRow(n)
		if n.ID == localID {
			row.IsLocal = true
			row.Ver = version.Version
			// This console's own machine facts are known exactly, even when
			// the row predates the columns (a database upgraded mid-flight
			// re-registers on the next beat, but the map should not show its
			// own device as unknown in the meantime).
			row.OS = runtime.GOOS
			row.FormFactor = hwinfo.FormFactor()
			held, err := nodeidentity.Held(h.cfg.Node.Kind, h.cfg.Node.EffectiveIdentity())
			row.Running = err == nil && held && n.Status == "online"
		} else {
			row.RTTMs = selfRTT[n.ID]
			row.Transport = selfKind[n.ID]
		}
		out = append(out, row)
	}
	writeJSON(w, out)
}

// removeNode serves DELETE /api/nodes/{id} — drops a stale row from the
// capability directory (a renamed machine, a peer whose identity changed,
// a decommissioned node). Two refusals, both about making the operation
// honest rather than magic: the local node's row (this machine's own
// heartbeat re-inserts it on the next beat — removing it here is a no-op
// wearing a success message), and an online node (its next hello
// re-registers it; a row backed by a live peer is not stale).
func (h *handler) removeNode(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("node directory not configured"))
		return
	}
	id := r.PathValue("id")
	if h.cfg != nil && id == localNodeID(h.cfg) {
		writeErr(w, http.StatusBadRequest, errors.New("this is the local node's row — this machine's own heartbeat re-registers it"))
		return
	}
	nodes, err := ledger.Query(h.db, "", "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("query nodes failed"))
		return
	}
	for _, n := range nodes {
		if n.ID != id {
			continue
		}
		if n.Status == "online" {
			writeErr(w, http.StatusConflict, errors.New("node is online — its next hello re-registers it; stop the node first"))
			return
		}
		if _, err := ledger.Remove(h.db, id); err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("remove failed"))
			return
		}
		writeJSON(w, map[string]any{"id": id, "removed": true})
		return
	}
	writeErr(w, http.StatusNotFound, errors.New("no such node"))
}

// getProjectMemory serves GET /api/projects/{name}/memory — one project's
// MEMORY.md content (the read half of PUT /api/projects/{name}/memory),
// loaded through the Projects store so name validation and the configured
// cap apply. A project without a memory file reads as empty, not an error.
func (h *handler) getProjectMemory(w http.ResponseWriter, r *http.Request) {
	if h.projects == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("projects not configured"))
		return
	}
	name := r.PathValue("name")
	if err := memory.ValidateName(name); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid project name"))
		return
	}
	mf, err := h.projects.Load(name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("load project memory failed"))
		return
	}
	writeJSON(w, map[string]any{
		"project": name,
		"content": string(mf.Bytes()),
		"limit":   h.projects.Limit(),
		"version": memory.Version(mf.Bytes()),
	})
}

// listProjects serves GET /api/projects — every project with its metadata, and
// which one is current.
//
// This used to return bare names from the memory layer, because that was all a
// project was. Now a project has a work directory, a description and an
// entered/not-entered state, and the console needs all three to be more than a
// list of labels. `projects` keeps its name-only shape for a client that only
// wants names.
func (h *handler) listProjects(w http.ResponseWriter, r *http.Request) {
	if h.projectStore == nil {
		// No metadata table: fall back to the memory-layer names so an
		// un-migrated database still lists something rather than failing.
		if h.projects == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("projects not configured"))
			return
		}
		names, err := h.projects.List()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("list projects failed"))
			return
		}
		if names == nil {
			names = []string{}
		}
		writeJSON(w, map[string]any{"projects": names, "detail": []projectView{}, "active": ""})
		return
	}
	views, active, err := h.projectViews(r.Context(), h.projectStore)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("list projects failed"))
		return
	}
	names := make([]string, 0, len(views))
	for _, v := range views {
		names = append(names, v.Name)
	}
	writeJSON(w, map[string]any{"projects": names, "detail": views, "active": active})
}

// createProjectRequest is the body of POST /api/projects. WorkDir and Description
// are optional; enter defaults to true, matching `panda project new`, because
// creating a project you are not in is almost never what was meant.
type createProjectRequest struct {
	Name        string `json:"name"`
	WorkDir     string `json:"work_dir,omitempty"`
	Description string `json:"description,omitempty"`
	Enter       *bool  `json:"enter,omitempty"`
}

// createProject serves POST /api/projects — creates a project by seeding its
// memory file (the memory layer's notion of "a project exists").
func (h *handler) createProject(w http.ResponseWriter, r *http.Request) {
	if h.projects == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("projects not configured"))
		return
	}
	var req createProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if err := memory.ValidateName(req.Name); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid project name"))
		return
	}
	// Idempotent create: saving the empty seed marks the project as existing
	// (List lists directories); re-creating an existing project is a no-op.
	if err := h.seedProjectMemory(req.Name); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("create project failed"))
		return
	}
	if h.projectStore == nil {
		writeJSON(w, map[string]string{"name": req.Name, "status": "created"})
		return
	}
	if err := projectstore.ValidateName(req.Name); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid project name"))
		return
	}
	p, err := h.projectStore.Create(req.Name, req.WorkDir, req.Description)
	if err != nil {
		// A refused work dir must not fall through to the re-create path below:
		// that path answers success for a name that already exists and a bare
		// 500 for a new one, so the same rule reported two different things —
		// and the success case hid the rejection entirely.
		if errors.Is(err, projectstore.ErrWorkDirTooBroad) {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// Already in the table (the memory seed above is idempotent, so this is a
		// re-create): return the existing row rather than an error.
		if p, err = h.projectStore.Get(req.Name); err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("create project failed"))
			return
		}
	}
	enter := req.Enter == nil || *req.Enter
	if enter {
		if err := h.projectStore.SetActive(p.Name); err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("enter project failed"))
			return
		}
		h.bindEngineProject(h.projectStore, p.Name)
	}
	entries, chars := h.projectMemorySize(p.Name)
	writeJSON(w, projectView{Project: p, Active: enter, Entries: entries, Chars: chars})
}

// registerPrivacyRoutes adds the egress-privacy and device-session routes to a
// panel mux.
//
// NOT WIRED: New() does not call this yet, and deviceAuthHandler is not in the
// auth chain, so neither the routes nor the device gate are served. Enabling
// them is a deliberate decision, not an oversight: the gate keys on the
// request's RemoteAddr, and 128 existing panel tests build requests through
// httptest.NewRequest, whose default RemoteAddr is a non-loopback address, so
// wiring it as-is refuses all of them. Until that contract is settled —
// per-request enforcement with a test migration, or enforcement tied to the
// panel's bind address — nothing here changes production behaviour.
//
//lint:ignore U1000 deliberately not wired; see the note below and the gate decision in plan 6
func (h *handler) registerPrivacyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/privacy/egress", h.privacySummary)
	mux.HandleFunc("POST /api/privacy/pause", h.privacySetPause)
	mux.HandleFunc("POST /api/privacy/tier", h.privacySetTier)
	mux.HandleFunc("GET /api/devices", h.listDevices)
	mux.HandleFunc("POST /api/devices/pair", h.createDevicePair)
	mux.HandleFunc("POST /api/devices/pair/claim", h.claimDevicePair)
	mux.HandleFunc("POST /api/devices/{id}/revoke", h.revokeDevice)
}

// deviceAuthHandler is the auth middleware hook: it wraps the panel's existing
// auth chain with the per-device session gate, so a non-loopback console
// connection must carry a live device token before the panel token is even
// consulted. Loopback requests pass through unchanged.
//
//lint:ignore U1000 deliberately not wired; see the note above
func (h *handler) deviceAuthHandler(next http.Handler) http.Handler {
	return h.deviceSessionGate(next)
}
