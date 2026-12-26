// SPDX-License-Identifier: AGPL-3.0-or-later

// Package panel serves the legacy PWA control panel (kept frozen as an optional
// webui/ sidecar; the kernel daemon no longer mounts it): the static web app
// under webui/web/pwa plus the JSON API that backs it — task queue, task detail,
// and the human approval of reviewed tasks (docs/design/execution-and-defense.md).
package panel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/artifact"
	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/channel"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/devserver"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	projectstore "github.com/Xustalis/OpenPanda/internal/projects"
	"github.com/Xustalis/OpenPanda/internal/reminders"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/taskflow"
	"github.com/Xustalis/OpenPanda/internal/taskhub"
	"github.com/Xustalis/OpenPanda/internal/todos"
	"github.com/Xustalis/OpenPanda/internal/updater"
	"github.com/Xustalis/OpenPanda/internal/util"
	"github.com/Xustalis/OpenPanda/webui/push"
)

// Deps wires the panel to its collaborators. Store is required; everything
// else degrades gracefully — Engine nil means /api/ask answers-only mode,
// Projects nil disables the project endpoints, DB nil disables /api/nodes,
// Sessions nil disables the chat-session endpoints, Worktrees nil means
// sessions run without git isolation. EngineHolder, when set, supersedes
// Engine: the handler resolves the engine through it on every request, and
// the model-settings save path can hot-load an engine at runtime (the
// zero-config start → first saved model transition) instead of demanding a
// process restart.
type Deps struct {
	Store *core.TaskStore
	// Artifacts is the node-local artifact pool for the task-output
	// endpoints (download/list/file preview under /api/tasks/{id}/artifact);
	// nil leaves the routes registered but answering 503.
	Artifacts    *artifact.Store
	Engine       *askengine.Engine
	EngineHolder *EngineHolder
	// EngineFn resolves the engine live on every request — for embedders that
	// can build an engine after the panel is already serving (a REPL whose
	// first model arrives via the TUI wizard). EngineHolder still wins when
	// set; Engine is the last static fallback.
	EngineFn     func() *askengine.Engine
	DB           *sql.DB
	TaskFlow     *taskflow.Service
	Projects     *memory.Projects
	ProjectStore *projectstore.Store // nil falls back to memory-only projects
	Push         *push.Service
	Sessions     *sessions.Store
	Worktrees    *sessions.Worktrees
	SkillStore   *skills.Store    // nil disables the skill approval endpoints
	Reminders    *reminders.Store // nil disables the reminder endpoints
	// Todos is the user's own to-do board (internal/todos). nil disables
	// /api/todos — the console hides the page rather than 503ing it.
	Todos *todos.Store
	Cfg   *config.Config
	// CfgMu, when set, is the lock the handler borrows for cfg access while no
	// engine exists — the REPL passes its own fallback mutex so a /web panel
	// embedded in an engineless session still serializes with the front end.
	CfgMu      *sync.RWMutex
	ConfigPath string // where PUT /api/settings/model persists ("" = memory only)
	// OnChannelReviewReady, when set, receives a callback that forwards
	// tasks entering review to the panel's live mobile IM channel gateway.
	OnChannelReviewReady func(func(core.Task))
	// OnChannelProactiveReady, when set, receives a callback that mirrors
	// eligible proactive partner turns to paired IM channels.
	OnChannelProactiveReady func(func(context.Context, *sessions.Session, sessions.Turn, bool) int)
	// OnMeshSync, when set, kicks an immediate cross-subnet memory & Vault pull
	// across connected P2P mesh peers when triggered from /api/assistant/brain/sync-now.
	OnMeshSync func(context.Context) int
	// OnPeerNoteSend, when set, broadcasts a single-hop PeerNote to trust:mesh
	// peers via Core.BroadcastPeerNote.
	OnPeerNoteSend func(context.Context, bus.PeerNote, string) (int, error)
	// OnPeerGroupSend, when set, sends one direct group event to a trust:mesh
	// member via Core.BroadcastPeerGroupEvent.
	OnPeerGroupSend func(context.Context, bus.PeerGroupEvent, string) (int, error)
	CardPath        string // where the card API reads/edits capabilities.yaml ("" = engine's card)
	StaticDir       string
	Token           string
	// RequireDeviceAuth, when true, enforces the per-device session gate on
	// non-loopback /api/* requests after the Bearer check. The web entry points
	// set it when the panel listens on a non-loopback address; loopback-only
	// binds keep the historical behaviour (loopback requests need no device
	// token). Tests that exercise httptest's non-loopback default RemoteAddr
	// leave it false unless they are testing the gate itself.
	RequireDeviceAuth bool
	Updater           *updater.Manager // nil disables the self-update endpoints
	// Sidecar marks the standalone panda-webui process. A self-merge
	// approval swaps os.Executable(), and the sidecar's executable is the
	// console binary — not the panda install target. The daemon and
	// `panda web` (both running the panda binary) leave this false.
	Sidecar bool
	// Preview is the artifact preview origin (see preview.go). nil disables the
	// preview endpoints, which then answer 503 like any other unconfigured
	// dependency.
	Preview *Preview
	// Dev runs project-declared development servers and exposes them through a
	// reverse proxy (internal/devserver). nil disables /api/dev.
	Dev *devserver.Manager
}

// New builds the panel HTTP handler: the static web app under StaticDir plus
// the JSON API that backs it — task queue, task detail, ask (unified entry,
// plain and streaming), chat sessions with worktree isolation, model settings,
// projects, nodes, cancel/logs, the human approval of reviewed tasks (design
// docs/design/execution-and-defense.md Layer 4), and an SSE change feed. Push, when non-nil, additionally
// serves the Web Push subscription endpoints. Token is the Bearer credential
// guarding every /api/* route; the static files under / are served
// unauthenticated (they carry no secrets, the API does). An empty token fails
// closed: /api/* rejects every request until a token is configured.
func New(d Deps) http.Handler {
	h := &handler{
		store:        d.Store,
		artifacts:    d.Artifacts,
		engine:       d.Engine,
		engines:      d.EngineHolder,
		engineFn:     d.EngineFn,
		db:           d.DB,
		taskFlow:     d.TaskFlow,
		projects:     d.Projects,
		projectStore: d.ProjectStore,
		push:         d.Push,
		sessions:     d.Sessions,
		worktrees:    d.Worktrees,
		skillStore:   d.SkillStore,
		reminders:    d.Reminders,
		todos:        d.Todos,
		cfg:          d.Cfg,
		cfgMu: func() *sync.RWMutex {
			if d.CfgMu != nil {
				return d.CfgMu
			}
			return &sync.RWMutex{}
		}(),
		configPath:         d.ConfigPath,
		cardFilePath:       d.CardPath,
		updater:            d.Updater,
		sidecar:            d.Sidecar,
		requireDeviceAuth:  d.RequireDeviceAuth,
		preview:            d.Preview,
		dev:                d.Dev,
		onMeshSync:         d.OnMeshSync,
		onPeerNoteSend:     d.OnPeerNoteSend,
		onPeerGroupSend:    d.OnPeerGroupSend,
		brainAuth:          core.NewBrainHTTPAuthVerifier(),
		browseToken:        NewToken(),
		activeAsks:         make(map[string]sessionOperation),
		approvalOperations: make(map[string]approvalOperation),
		serviceCtx:         context.Background(),
	}
	if h.taskFlow == nil && d.DB != nil && d.Cfg != nil {
		h.taskFlow = taskflow.New(d.DB, d.Cfg.Storage.DBPath)
	}
	// Session summary finalizer: finished tasks fold
	// their result into the linked chat as an assistant turn. Runs for the
	// process lifetime; no-op without the sessions store. It runs on the
	// handler's service context — the same one detached asks use — so the
	// sweeps and the work they summarize share a lifetime, and it retires
	// itself once the store is gone instead of logging every tick.
	h.startSessionFinalizer(h.serviceCtx)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /api/healthz", h.healthz)
	mux.HandleFunc("GET /api/tasks", h.listTasks)
	mux.HandleFunc("POST /api/tasks", h.createTask)
	mux.HandleFunc("DELETE /api/tasks", h.clearTasks)
	mux.HandleFunc("GET /api/tasks/{id}", h.getTask)
	mux.HandleFunc("PATCH /api/tasks/{id}", h.patchTask)
	mux.HandleFunc("DELETE /api/tasks/{id}", h.deleteTask)
	mux.HandleFunc("POST /api/tasks/reorder", h.reorderTasks)
	mux.HandleFunc("POST /api/tasks/{id}/approve", h.approveTask)
	mux.HandleFunc("POST /api/tasks/{id}/reject", h.rejectTask)
	mux.HandleFunc("POST /api/tasks/{id}/continue", h.continueTask)
	mux.HandleFunc("POST /api/tasks/{id}/retry", h.retryTask)
	mux.HandleFunc("POST /api/tasks/{id}/rejudge", h.rejudgeTask)
	mux.HandleFunc("POST /api/tasks/{id}/cancel", h.cancelTask)
	mux.HandleFunc("POST /api/tasks/{id}/revert", h.revertTask)
	mux.HandleFunc("GET /api/tasks/{id}/health", h.taskHealth)
	mux.HandleFunc("GET /api/tasks/{id}/checkpoint", h.taskCheckpoint)
	mux.HandleFunc("POST /api/tasks/{id}/handoff", h.taskHandoff)
	mux.HandleFunc("POST /api/tasks/{id}/messages", h.sendTaskMessage)
	mux.HandleFunc("GET /api/tasks/{id}/messages", h.listTaskMessages)
	mux.HandleFunc("GET /api/tasks/{id}/operations/{operation}", h.getApprovalOperation)
	mux.HandleFunc("GET /api/tasks/{id}/logs", h.taskLogs)
	// Task output artifacts: the download/list/preview trio — a screenshot a
	// computer-use task produced becomes visible here instead of staying a
	// bare hash on the task row.
	mux.HandleFunc("GET /api/tasks/{id}/artifact", h.getTaskArtifact)
	mux.HandleFunc("GET /api/tasks/{id}/artifact/files", h.listTaskArtifact)
	mux.HandleFunc("GET /api/tasks/{id}/artifact/file", h.getTaskArtifactFile)
	// The preview origin (preview.go): a second listener renders the artifact
	// as a page, and these two say where and pull the bytes here first.
	mux.HandleFunc("GET /api/tasks/{id}/artifact/preview", h.previewTaskArtifact)
	mux.HandleFunc("POST /api/tasks/{id}/artifact/fetch", h.fetchTaskArtifact)
	// The plan plane: read-only views over the tasks that already carry a
	// plan_id. Starting a plan stays on /api/ask, which classifies and returns
	// the id; these two are how the console follows one afterwards.
	mux.HandleFunc("GET /api/plans", h.listPlans)
	mux.HandleFunc("GET /api/plans/{id}", h.getPlan)
	mux.HandleFunc("POST /api/ask", h.ask)
	mux.HandleFunc("POST /api/hardware/ask", h.askHardware)
	mux.HandleFunc("GET /api/agents", h.listAgents)
	mux.HandleFunc("POST /api/agents/{name}/test", h.testAgent)
	mux.HandleFunc("POST /api/agents/{name}/install", h.installAgent)
	mux.HandleFunc("GET /api/projects", h.listProjects)
	mux.HandleFunc("POST /api/projects", h.createProject)
	mux.HandleFunc("GET /api/projects/{name}", h.getProject)
	mux.HandleFunc("PATCH /api/projects/{name}", h.patchProject)
	mux.HandleFunc("DELETE /api/projects/{name}", h.deleteProject)
	mux.HandleFunc("POST /api/projects/{name}/enter", h.enterProject)
	mux.HandleFunc("POST /api/projects/exit", h.exitProject)
	mux.HandleFunc("DELETE /api/projects/{name}/approval", h.clearProjectApproval)
	mux.HandleFunc("GET /api/projects/{name}/memory", h.getProjectMemory)
	mux.HandleFunc("PUT /api/projects/{name}/memory", h.putProjectMemory)
	mux.HandleFunc("GET /api/nodes", h.listNodes)
	mux.HandleFunc("POST /api/nodes/add", h.addNode)
	mux.HandleFunc("POST /api/nodes/{id}/trust", h.setNodeTrust)
	mux.HandleFunc("DELETE /api/nodes/{id}", h.removeNode)
	// The configured dial list (network.peers), as distinct from the node
	// directory above: the add-device card edits this list directly.
	mux.HandleFunc("GET /api/peers", h.listPeers)
	mux.HandleFunc("DELETE /api/peers", h.removePeer)
	// Bluetooth-style pairing — the web twin of `panda pair` /
	// `panda pair <device>` / `panda pair confirm` (see pair.go).
	mux.HandleFunc("GET /api/pair", h.listPair)
	mux.HandleFunc("POST /api/pair/initiate", h.initiatePair)
	mux.HandleFunc("POST /api/pair/answer", h.answerPair)
	// Active /24 sweep behind the panel's "rescan" button: the fallback for
	// LANs whose AP filters the discovery broadcast (see lanscan.go).
	mux.HandleFunc("POST /api/pair/scan", h.scanPair)
	mux.HandleFunc("GET /api/self", h.getSelf)
	// Self-evolution (docs/design/self-evolution.md): patch-set queue + diff preview for the
	// merge-review gate. Read-only — the approve/reject actions ride the
	// existing task review endpoints since a proposal IS a review task.
	mux.HandleFunc("GET /api/selfevo", h.getSelfEvo)
	mux.HandleFunc("GET /api/selfevo/{id}", h.getSelfEvoSet)
	mux.HandleFunc("GET /api/selfevo/{id}/file", h.getSelfEvoFile)
	mux.HandleFunc("GET /api/stats", h.getStats)
	mux.HandleFunc("GET /api/events", h.events)
	mux.HandleFunc("GET /api/settings/model", h.getModelSettings)
	mux.HandleFunc("PUT /api/settings/model", h.putModelSettings)
	mux.HandleFunc("POST /api/settings/model/test", h.testModelSettings)
	// The multi-model registry (`/model` in the TUI): list, add from the
	// provider catalogue, edit one row in place, switch, remove, remote
	// fetch, connectivity test.
	mux.HandleFunc("GET /api/models", h.listModels)
	mux.HandleFunc("POST /api/models", h.addModel)
	mux.HandleFunc("PUT /api/models/{alias}", h.updateModel)
	mux.HandleFunc("POST /api/models/{alias}/use", h.useModel)
	mux.HandleFunc("DELETE /api/models/{alias}", h.removeModel)
	// The batch form of that delete: one card is one account, and clearing it
	// is one write, not one per model.
	mux.HandleFunc("POST /api/models/remove", h.removeModels)
	mux.HandleFunc("POST /api/models/fetch", h.fetchModels)
	mux.HandleFunc("POST /api/models/test", h.testModel)
	// "What can this machine already serve" — the four local collectors
	// (Codex, Claude Code, OpenCode, loopback inference) and the batch write
	// that turns ticked candidates into rows.
	mux.HandleFunc("GET /api/models/discover", h.discoverModels)
	mux.HandleFunc("GET /api/models/ccswitch", h.ccswitchModels)
	mux.HandleFunc("POST /api/models/import", h.importModels)
	// Dictation: the composer records in the browser and this relays the clip
	// to an OpenAI-compatible /audio/transcriptions endpoint (see voice.go).
	mux.HandleFunc("POST /api/voice/transcribe", h.transcribeAudio)
	// `/doctor`, `/context`, `/cost` and `/read` parity endpoints.
	mux.HandleFunc("GET /api/onboarding", h.getOnboarding)
	mux.HandleFunc("GET /api/onboarding/context", h.getOnboardingContext)
	mux.HandleFunc("POST /api/onboarding", h.postOnboarding)
	mux.HandleFunc("POST /api/onboarding/interview", h.postOnboardingInterview)
	mux.HandleFunc("POST /api/onboarding/interview/stream", h.postOnboardingInterviewStream)
	mux.HandleFunc("GET /api/doctor", h.getDoctor)
	mux.HandleFunc("POST /api/doctor/fix", h.fixDoctor)
	mux.HandleFunc("GET /api/context", h.getContext)
	mux.HandleFunc("GET /api/cost", h.getCost)
	mux.HandleFunc("GET /api/fs/read", h.readFile)
	mux.HandleFunc("GET /api/fs/file", h.viewFile)
	mux.HandleFunc("GET /api/fs/image", h.getImage)
	mux.HandleFunc("GET /api/fs/files", h.listFiles)
	mux.HandleFunc("POST /api/fs/reveal", h.revealPath)
	// The directory picker's two write-side helpers: a star that outlives the
	// card (node-wide, see projects.Favorites) and a folder created while the
	// card is open.
	mux.HandleFunc("GET /api/prefs", h.getPrefs)
	mux.HandleFunc("POST /api/prefs/favorite", h.postFavorite)
	mux.HandleFunc("POST /api/fs/mkdir", h.mkdir)
	// The console's browser pane: one page fetched server-side and framed under
	// a sandbox, so the pane can show a URL a browser would refuse to frame.
	// Two faces of one fetcher: the Bearer route for anything that can send a
	// header (curl, a test), and the token-in-path route an iframe needs —
	// same origin, so the console's own `frame-src 'self'` already admits it.
	mux.HandleFunc("GET /api/browse", h.browsePage)
	mux.HandleFunc("GET /api/browse/origin", h.browseOrigin)
	// Project dev servers: the live-preview counterpart to the artifact
	// preview origin. A project opts in with .panda/dev.json.
	mux.HandleFunc("GET /api/dev/{project}", h.devStatus)
	mux.HandleFunc("POST /api/dev/{project}/start", h.startDev)
	mux.HandleFunc("POST /api/dev/{project}/stop", h.stopDev)
	mux.HandleFunc("GET /browse/{token}", h.browseFramed)
	mux.HandleFunc("GET /api/version", h.getVersion)
	mux.HandleFunc("GET /api/metrics", h.listMetrics)
	mux.HandleFunc("GET /api/audit", h.verifyAudit)
	mux.HandleFunc("GET /api/audit/entries", h.auditEntries)
	if d.Updater != nil {
		mux.HandleFunc("GET /api/update", h.getUpdate)
		mux.HandleFunc("POST /api/update/check", h.checkUpdate)
		mux.HandleFunc("POST /api/update/download", h.downloadUpdate)
		mux.HandleFunc("POST /api/update/apply", h.applyUpdate)
		mux.HandleFunc("POST /api/update/cancel", h.cancelUpdate)
	}
	if d.SkillStore != nil {
		mux.HandleFunc("GET /api/skills", h.listSkills)
		mux.HandleFunc("GET /api/skills/read", h.readSkill)
		mux.HandleFunc("POST /api/skills/approve", h.skillAction(true))
		mux.HandleFunc("POST /api/skills/reject", h.skillAction(false))
		mux.HandleFunc("POST /api/skills/reset", h.resetSkill)
		mux.HandleFunc("GET /api/skills/hub", h.listHubSkills)
		mux.HandleFunc("POST /api/skills/hub/install", h.installHubSkill)
		mux.HandleFunc("POST /api/skills/hub/install-recommended", h.installRecommendedSkills)
		mux.HandleFunc("POST /api/skills/import", h.importSkill)
		mux.HandleFunc("POST /api/skills/discover", h.discoverSkill)
	}
	if d.Reminders != nil {
		mux.HandleFunc("GET /api/reminders", h.listReminders)
		mux.HandleFunc("POST /api/reminders", h.createReminder)
		mux.HandleFunc("DELETE /api/reminders/{id}", h.deleteReminder)
	}
	// 待办: the user's own board, beside the task queue. /start is the one
	// crossing into the task plane — it enqueues a task and links the rows.
	if d.DB != nil {
		mux.HandleFunc("GET /api/work/overview", h.workOverview)
		mux.HandleFunc("GET /api/work/tasks", h.listWork)
		mux.HandleFunc("POST /api/work/tasks", h.createWork)
		mux.HandleFunc("GET /api/work/tasks/{key}", h.getWork)
		mux.HandleFunc("PATCH /api/work/tasks/{key}", h.patchWork)
		mux.HandleFunc("POST /api/work/tasks/{key}/run", h.runWork)
		mux.HandleFunc("GET /api/work/tasks/{key}/history", h.workHistory)
	}
	if h.taskFlow != nil {
		mux.HandleFunc("POST /api/work/tasks/{key}/draft", h.firstWorkDraft)
		mux.HandleFunc("GET /api/work/connections/{id}/spaces/{space}/members", h.connectionMembers)
		mux.HandleFunc("POST /api/work/connections/{id}/spaces/{space}/tasks", h.createRemoteWork)
		mux.HandleFunc("GET /api/work/runs", h.workRuns)
		mux.HandleFunc("GET /api/work/connections/{id}/spaces/{space}/bindings", h.workBindings)
		mux.HandleFunc("PUT /api/work/connections/{id}/spaces/{space}/bindings", h.workBindings)
		mux.HandleFunc("GET /api/work/runs/{id}", h.workRunResult)
		mux.HandleFunc("GET /api/work/runs/{id}/{format}", h.workRunResult)
		mux.HandleFunc("POST /api/work/runs/{id}/pause", h.pauseWorkRun)
		mux.HandleFunc("GET /api/work/tasks/{key}/research", h.workResearch)
		mux.HandleFunc("POST /api/work/actions/{id}/decisions", h.workActionDecision)
		mux.HandleFunc("POST /api/work/deliveries/{id}/decisions", h.workDeliveryDecision)
		mux.HandleFunc("GET /api/work/connections/{id}/spaces/{space}/policy", h.workPolicy)
		mux.HandleFunc("PUT /api/work/connections/{id}/spaces/{space}/policy", h.workPolicy)
		mux.HandleFunc("POST /api/work/connections/{id}/spaces/{space}/policy-preset", h.applyWorkPolicyPreset)
		mux.HandleFunc("GET /api/work/connections", h.listConnections)
		mux.HandleFunc("POST /api/work/connections", h.connectTasks)
		mux.HandleFunc("GET /api/work/connections/{id}", h.getConnection)
		mux.HandleFunc("POST /api/work/connections/{id}/exchange", h.exchangeTasks)
		mux.HandleFunc("POST /api/work/connections/{id}/sync", h.syncTasks)
		mux.HandleFunc("POST /api/work/connections/{id}/disconnect", h.disconnectTasks)
	}
	if d.Todos != nil {
		mux.HandleFunc("GET /api/todos", h.listTodos)
		mux.HandleFunc("POST /api/todos", h.createTodo)
		mux.HandleFunc("POST /api/todos/reorder", h.reorderTodos)
		mux.HandleFunc("PATCH /api/todos/{id}", h.patchTodo)
		mux.HandleFunc("DELETE /api/todos/{id}", h.deleteTodo)
		mux.HandleFunc("POST /api/todos/{id}/start", h.startTodo)
	}
	if d.Cfg != nil {
		mux.HandleFunc("GET /api/memory", h.getMemory)
		mux.HandleFunc("GET /api/memory/graph", h.getMemoryGraph)
		mux.HandleFunc("PUT /api/memory/{file}", h.putMemory)
		mux.HandleFunc("PUT /api/memory/topics/{name}", h.putMemoryTopic)
		mux.HandleFunc("DELETE /api/memory/topics/{name}", h.deleteMemoryTopic)
		mux.HandleFunc("DELETE /api/memory/daily/{name}", h.deleteMemoryDaily)
		mux.HandleFunc("POST /api/memory/daily/prune", h.pruneMemoryDaily)
		mux.HandleFunc("GET /api/settings/app", h.getAppSettings)
		mux.HandleFunc("GET /api/settings/execution", h.getExecutionSettings)
		mux.HandleFunc("PUT /api/settings/execution", h.putExecutionSettings)
		mux.HandleFunc("PUT /api/settings/app", h.putAppSettings)
		mux.HandleFunc("PATCH /api/settings/app", h.putAppSettings)
	}
	mux.HandleFunc("GET /api/settings/mcp", h.getMCPSettings)
	mux.HandleFunc("PUT /api/settings/mcp", h.putMCPSettings)
	// Capability card (stage 6): the console's /card — structured mutations
	// shared with the CLI/REPL (cardmut), plus the raw YAML editor. Every
	// write hot-reloads the live engine's card.
	mux.HandleFunc("GET /api/card", h.getCard)
	mux.HandleFunc("PUT /api/card", h.putCardRaw)
	mux.HandleFunc("POST /api/card/native", h.addNative)
	mux.HandleFunc("DELETE /api/card/native/{id}", h.removeNative)
	mux.HandleFunc("POST /api/card/agents/{name}", h.addAgent)
	mux.HandleFunc("PATCH /api/card/agents/{name}", h.patchAgent)
	mux.HandleFunc("DELETE /api/card/agents/{name}", h.removeAgent)
	mux.HandleFunc("POST /api/card/manual", h.addManual)
	mux.HandleFunc("DELETE /api/card/manual/{id}", h.removeManual)
	mux.HandleFunc("POST /api/dialog/choose-directory", h.chooseDirectoryDialog)
	mux.HandleFunc("GET /api/fs/directories", h.listDirectories)
	if d.Sessions != nil {
		mux.HandleFunc("GET /api/sessions", h.listSessions)
		mux.HandleFunc("POST /api/sessions", h.createSession)
		mux.HandleFunc("POST /api/sessions/bulk-delete", h.bulkDeleteSession)
		mux.HandleFunc("GET /api/sessions/{id}", h.getSession)
		mux.HandleFunc("GET /api/sessions/{id}/summary-audit", h.sessionSummaryAudit)
		mux.HandleFunc("POST /api/sessions/{id}/summary-repair", h.sessionSummaryAudit)
		mux.HandleFunc("PATCH /api/sessions/{id}", h.patchSession)
		mux.HandleFunc("DELETE /api/sessions/{id}", h.deleteSession)
		mux.HandleFunc("POST /api/sessions/{id}/fork", h.forkSession)
		mux.HandleFunc("POST /api/sessions/{id}/ask", h.sessionAsk)
		mux.HandleFunc("GET /api/sessions/{id}/control", h.conversationState)
		mux.HandleFunc("POST /api/sessions/{id}/control", h.conversationControl)
		// The side conversations are server-owned so a question outlives the
		// pane: GET returns the list plus one transcript (the reconnect
		// surface), DELETE drops one chat, `new` starts another and `select`
		// moves the pane to one it already holds.
		mux.HandleFunc("GET /api/sessions/{id}/side", h.sessionSide)
		mux.HandleFunc("DELETE /api/sessions/{id}/side", h.sessionSide)
		mux.HandleFunc("POST /api/sessions/{id}/side/new", h.sessionSideNew)
		mux.HandleFunc("POST /api/sessions/{id}/side/select", h.sessionSideSelect)
		// Type into the thread while the agent works — the queue/inject pair
		// the composer promises (see session_msg.go). The notes routes are the
		// same contract's read/edit/drop/promote half: a queued note the user
		// can no longer see is a note they cannot correct.
		mux.HandleFunc("POST /api/sessions/{id}/messages", h.sendSessionMessage)
		mux.HandleFunc("GET /api/sessions/{id}/notes", h.listSessionNotes)
		mux.HandleFunc("PATCH /api/sessions/{id}/notes/{key}", h.editSessionNote)
		mux.HandleFunc("DELETE /api/sessions/{id}/notes/{key}", h.deleteSessionNote)
		mux.HandleFunc("POST /api/sessions/{id}/notes/{key}/promote", h.promoteSessionNote)
		mux.HandleFunc("GET /api/sessions/{id}/approval", h.getSessionApproval)
		mux.HandleFunc("DELETE /api/sessions/{id}/approval", h.clearSessionApproval)
		mux.HandleFunc("POST /api/sessions/{id}/cancel", h.sessionCancel)
		mux.HandleFunc("POST /api/sessions/{id}/stop", h.sessionCancel)
		mux.HandleFunc("GET /api/sessions/{id}/rounds/{round}", h.sessionRound)
		mux.HandleFunc("POST /api/sessions/{id}/rounds/{round}/stop", h.stopSessionRound)
		mux.HandleFunc("POST /api/sessions/{id}/clarify", h.sessionClarify)
		// Uploads do not need the Worktrees object — without a repository they
		// fall back to a per-session directory under the work path — so the
		// route is registered wherever sessions are, not only when isolation
		// is available.
		mux.HandleFunc("POST /api/sessions/{id}/upload", h.uploadSessionFile)
		// Worktree routes are registered whenever sessions exist: the
		// repository is resolved per session (its project's work dir may be
		// one even when the node's storage.work_path is not), and a session
		// with no worktree answers a clear 400.
		mux.HandleFunc("GET /api/sessions/{id}/diff", h.sessionDiff)
		mux.HandleFunc("POST /api/sessions/{id}/merge", h.sessionMerge)
		mux.HandleFunc("POST /api/sessions/{id}/revert", h.sessionRevert)
	}
	if d.Push != nil {
		mux.HandleFunc("GET /api/push/key", h.pushKey)
		mux.HandleFunc("POST /api/push/subscribe", h.pushSubscribe)
		mux.HandleFunc("POST /api/push/unsubscribe", h.pushUnsubscribe)
	}
	// Capability discovery is always available. The console asks this before
	// requesting a VAPID key, so a node with push disabled does not produce a
	// browser-level 404 on every reminder-pane open.
	mux.HandleFunc("GET /api/push/status", h.pushStatus)
	mux.HandleFunc("GET /api/channels", h.getChannels)
	mux.HandleFunc("PUT /api/channels/config", h.saveChannelsConfig)
	mux.HandleFunc("POST /api/channels/pair", h.createChannelPairCode)
	mux.HandleFunc("DELETE /api/channels/bindings/{id}", h.revokeChannelBinding)
	mux.HandleFunc("POST /api/channels/qr/start", h.startChannelQR)
	mux.HandleFunc("GET /api/channels/qr/poll", h.pollChannelQR)
	mux.HandleFunc("POST /api/channels/telegram/connect", h.connectTelegramQuick)
	mux.HandleFunc("POST /api/channels/qq/connect", h.connectQQQuick)
	mux.HandleFunc("POST /api/channels/disconnect", h.disconnectChannel)
	mux.HandleFunc("GET /api/subplans/pending", h.listPendingSubPlans)
	mux.HandleFunc("POST /api/subplans/{id}/reject", h.rejectSubPlan)
	mux.HandleFunc("GET /api/collider/proposals", h.listColliderProposals)
	mux.HandleFunc("POST /api/collider/proposals/{id}/accept", h.resolveColliderProposal(memory.ColliderStatusAccepted))
	mux.HandleFunc("POST /api/collider/proposals/{id}/dismiss", h.resolveColliderProposal(memory.ColliderStatusDismissed))
	mux.HandleFunc("GET /api/assistant/pulse", h.assistantPulse)
	mux.HandleFunc("GET /api/assistant/commitments", h.assistantListCommitments)
	mux.HandleFunc("POST /api/assistant/commitments", h.assistantCreateCommitment)
	mux.HandleFunc("POST /api/assistant/commitments/{id}/action", h.assistantCommitmentAction)
	mux.HandleFunc("POST /api/assistant/capture", h.assistantCapture)
	mux.HandleFunc("POST /api/assistant/intents", h.assistantCreateIntent)
	mux.HandleFunc("POST /api/assistant/intents/{id}", h.assistantUpdateIntent)
	mux.HandleFunc("GET /api/assistant/grants", h.assistantListGrants)
	mux.HandleFunc("POST /api/assistant/grants", h.assistantCreateGrant)
	mux.HandleFunc("DELETE /api/assistant/grants/{id}", h.assistantRevokeGrant)
	mux.HandleFunc("GET /api/assistant/memory/search", h.assistantMemorySearch)
	mux.HandleFunc("GET /api/assistant/memory/facts", h.assistantListFacts)
	mux.HandleFunc("POST /api/assistant/memory/facts", h.assistantCreateFact)
	mux.HandleFunc("PUT /api/assistant/memory/facts/{id}", h.assistantUpdateFact)
	mux.HandleFunc("DELETE /api/assistant/memory/facts/{id}", h.assistantDeleteFact)
	mux.HandleFunc("DELETE /api/assistant/memory/episodes/{id}", h.assistantDeleteEpisode)
	mux.HandleFunc("GET /api/assistant/memory/narrative", h.assistantGetNarrative)
	mux.HandleFunc("PUT /api/assistant/memory/narrative", h.assistantSaveNarrative)
	mux.HandleFunc("POST /api/assistant/memory/narrative/synthesize", h.assistantSynthesizeNarrative)
	mux.HandleFunc("GET /api/assistant/autonomy", h.assistantGetAutonomy)
	mux.HandleFunc("PUT /api/assistant/autonomy", h.assistantSaveAutonomy)
	mux.HandleFunc("POST /api/assistant/autonomy/interpret", h.assistantInterpretAutonomy)
	mux.HandleFunc("GET /api/assistant/model-pools", h.assistantGetModelPools)
	mux.HandleFunc("PUT /api/assistant/model-pools", h.assistantSaveModelPools)
	mux.HandleFunc("GET /api/node/profile", h.nodeGetProfile)
	mux.HandleFunc("PUT /api/node/profile", h.nodeSaveProfile)
	mux.HandleFunc("POST /api/node/profile/generate-bio", h.nodeGenerateBio)
	mux.HandleFunc("POST /api/sessions/partner", h.sessionPartner)
	mux.HandleFunc("POST /api/sessions/{id}/read", h.sessionMarkRead)
	mux.HandleFunc("GET /api/assistant/calendar", h.assistantGetCalendar)
	mux.HandleFunc("POST /api/assistant/calendar/parse", h.assistantParseCalendar)
	mux.HandleFunc("POST /api/assistant/calendar/parse-image", h.assistantParseCalendarImage)
	mux.HandleFunc("POST /api/assistant/bundles/{id}/mutate", h.assistantMutateBundle)
	mux.HandleFunc("POST /api/assistant/bundles/undo", h.assistantUndoBundle)
	mux.HandleFunc("GET /api/assistant/journal", h.assistantGetJournal)
	mux.HandleFunc("PUT /api/assistant/journal", h.assistantUpdateJournal)
	mux.HandleFunc("DELETE /api/assistant/journal", h.assistantDeleteJournal)
	mux.HandleFunc("POST /api/assistant/journal/promote", h.assistantPromoteJournalEntry)
	mux.HandleFunc("POST /api/assistant/journal/revoke", h.assistantRevokeJournalPromotion)
	mux.HandleFunc("GET /api/assistant/peers/circle", h.assistantGetPeerCircle)
	mux.HandleFunc("POST /api/assistant/peers/note", h.assistantSendPeerNote)
	mux.HandleFunc("POST /api/assistant/peers/group", h.assistantCreatePeerGroup)
	mux.HandleFunc("POST /api/assistant/peers/group/message", h.assistantSendPeerGroupMessage)
	mux.HandleFunc("GET /api/assistant/persuade/pending", h.assistantPendingPreviews)
	mux.HandleFunc("POST /api/assistant/persuade/propose", h.assistantPersuadePropose)
	mux.HandleFunc("POST /api/assistant/persuade/confirm", h.assistantPersuadeConfirm)
	mux.HandleFunc("POST /api/assistant/persuade/reject", h.assistantPersuadeReject)
	mux.HandleFunc("POST /api/assistant/proactive/pause", h.assistantSetPaused)
	mux.HandleFunc("POST /api/assistant/proactive/correct", h.assistantCorrect)
	mux.HandleFunc("GET /api/assistant/proactive/diagnostics", h.assistantProactiveDiagnostics)
	mux.HandleFunc("POST /api/assistant/proactive/reach-now", h.assistantProactiveReachNow)
	mux.HandleFunc("POST /api/assistant/partner/snooze", h.sessionSnoozePartner)
	mux.HandleFunc("GET /api/assistant/cards/{id}/preview", h.assistantPreviewCard)
	mux.HandleFunc("POST /api/assistant/cards/{id}/edit", h.assistantEditCardDraft)
	mux.HandleFunc("POST /api/assistant/cards/{id}/snooze", h.assistantSnoozeCard)
	mux.HandleFunc("POST /api/assistant/cards/{id}/accept", h.assistantResolveCard("accepted"))
	mux.HandleFunc("POST /api/assistant/cards/{id}/dismiss", h.assistantResolveCard("dismissed"))
	mux.HandleFunc("POST /api/assistant/tensions/{key}/resolve", h.assistantResolveTension)
	mux.HandleFunc("GET /api/assistant/routing-insights", h.assistantRoutingInsights)
	mux.HandleFunc("POST /api/assistant/decision/outcome", h.assistantDecisionOutcome)
	mux.HandleFunc("GET /api/assistant/brain", h.assistantBrainStatus)
	mux.HandleFunc("POST /api/assistant/brain/sync", h.assistantBrainSync)
	mux.HandleFunc("POST /api/assistant/brain/replicate/pull", h.assistantBrainReplicatePull)
	mux.HandleFunc("POST /api/assistant/brain/replicate/outbox", h.assistantBrainReplicateOutbox)
	mux.HandleFunc("POST /api/assistant/brain/sync-now", h.assistantBrainSyncNow)
	mux.HandleFunc("GET /api/assistant/brain/orphans", h.assistantBrainOrphans)
	mux.HandleFunc("GET /api/assistant/vault", h.assistantVault)
	mux.HandleFunc("PUT /api/assistant/vault-doc", h.assistantSaveVaultDoc)
	mux.HandleFunc("POST /api/assistant/vault/{name}", h.assistantSaveVaultProfile)
	mux.HandleFunc("POST /api/assistant/vault/sync", h.assistantVaultSync)
	mux.HandleFunc("GET /api/assistant/mind", h.assistantMind)
	mux.HandleFunc("POST /api/assistant/fractal/compact", h.assistantFractalCompact)
	mux.HandleFunc("GET /api/assistant/preferences/conflicts", h.assistantPrefConflicts)
	mux.HandleFunc("POST /api/assistant/preferences/conflicts/{id}/resolve", h.assistantResolvePrefConflict)
	mux.HandleFunc("POST /api/assistant/ideas/rate", h.assistantRateIdea)
	mux.HandleFunc("GET /api/assistant/eval/blind", h.assistantBlindEvalSummary)
	mux.HandleFunc("POST /api/assistant/eval/blind", h.assistantRecordBlindEval)
	mux.HandleFunc("GET /api/assistant/eval/adoption", h.assistantAdoptionSummary)
	mux.HandleFunc("GET /api/assistant/relationships", h.assistantProtectedRelationships)
	mux.HandleFunc("POST /api/assistant/relationships/{id}/confirm", h.assistantConfirmProtectedRelationship)
	mux.HandleFunc("POST /api/assistant/innerlife/toggle", h.assistantToggleInnerLife)
	mux.HandleFunc("GET /api/assistant/personality", h.assistantGetPersonality)
	mux.HandleFunc("POST /api/assistant/personality", h.assistantSetPersonality)
	mux.HandleFunc("POST /api/assistant/sensory/scan", h.assistantSensoryScan)
	h.reloadChannelGateway()
	if d.OnChannelReviewReady != nil {
		d.OnChannelReviewReady(h.pushChannelApproval)
	}
	if d.OnChannelProactiveReady != nil {
		d.OnChannelProactiveReady(h.BroadcastProactiveTurn)
	}
	mux.Handle("/", staticHandler(d.StaticDir))
	h.registerPrivacyRoutes(mux)
	var api http.Handler = maxRequestBody(mux)
	if h.requireDeviceAuth {
		api = h.deviceAuthHandler(api)
	}
	return h.securityHeaders(authMiddlewareWithBrain(d.Token, h.sharedSecret, h.brainAuth, api))
}

// maxAPIBodyBytes bounds any mutating API request body. Every JSON decoder
// in the handlers reads to EOF, so without a cap an authenticated client —
// or anything past the Bearer check — could stream unbounded memory into
// the process. 16 MiB covers the largest legitimate JSON payload (a memory
// file edit or a long task intent) with room to spare; SSE and reads are GETs
// and pass through untouched. Uploads carry files, not JSON, and get their own
// ceiling from bodyLimitFor.
const maxAPIBodyBytes = 16 << 20

// bodyLimitFor sizes the read cap for one request. A multipart upload is
// measured in files, and its handler already caps each part; giving it the
// JSON limit put the middleware's 16 MiB below the handler's own 25 MiB per
// file, so a 16–25 MiB upload died inside io.Copy and surfaced as "save
// failed" — an error that points at the disk and not at the limit that fired.
func bodyLimitFor(path string) int64 {
	if path == "/api/voice/transcribe" ||
		(strings.HasPrefix(path, "/api/sessions/") && strings.HasSuffix(path, "/upload")) {
		return maxUploadBodyBytes
	}
	return maxAPIBodyBytes
}

// readBodyTimeout bounds how long a request body may take to arrive. The size
// cap alone bounds bytes, not time: a client dribbling a body keeps the
// connection and its goroutine alive for as long as it likes.
const readBodyTimeout = 60 * time.Second

// maxRequestBody wraps mutating /api/* requests with a MaxBytesReader so a
// decode hits a hard bound instead of growing the heap without limit, and with a
// read deadline so the body cannot arrive arbitrarily slowly.
func maxRequestBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Body != nil &&
			(r.Method == http.MethodPost || r.Method == http.MethodPut ||
				r.Method == http.MethodPatch || r.Method == http.MethodDelete) {
			r.Body = http.MaxBytesReader(w, r.Body, bodyLimitFor(r.URL.Path))
			// The deadline is scoped to requests that carry a body: SSE is a
			// GET and never lands here, which is why it is set per request
			// rather than as a server-wide ReadTimeout (that one would kill
			// every long-lived event stream at the deadline). It is cleared
			// afterwards so a keep-alive connection's next request starts
			// from a fresh clock.
			rc := http.NewResponseController(w)
			if err := rc.SetReadDeadline(time.Now().Add(readBodyTimeout)); err == nil {
				defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders adds defense-in-depth response headers to every request
// served by the panel. Even though the panel defaults to loopback binding,
// these headers protect against MIME sniffing, clickjacking, and referrer
// leakage if the panel is ever exposed behind a reverse proxy.
func (h *handler) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// The app is fully self-hosted: module scripts and the service worker
		// come from same origin, styles are inline attributes ('unsafe-inline'
		// scoped to style-src only), blob: covers the session-export download.
		// No objects, no foreign origins anywhere — a same-origin default with
		// script-src pinned to 'self' is a strict CSP, not a placeholder.
		//
		// Artifact previews are a second origin on purpose (preview.go). The
		// console may frame exactly that origin AND show an image from it —
		// the media branch of the artifact drawer uses <img>, so admitting the
		// origin to frame-src alone leaves every screenshot unrenderable. The
		// origin is resolved per request: under a wildcard bind the listener's
		// own address is unroutable and the host this request arrived on is
		// what the browser can reach.
		imgSrc := "'self' data: blob:"
		// 'self' is the console's own browser pane (/api/browse). Without it,
		// configuring an artifact pool would silently make the dock's browser
		// tab unframeable — the CSP frame-src directive replaces default-src,
		// it does not add to it.
		frameOrigins := []string{"'self'"}
		// Validate request host before interpolating into CSP directives so a
		// crafted Host header cannot inject extra directives.
		if h.preview != nil {
			if origin := h.preview.OriginFor(r.Host); origin != "" {
				if uHost, _, _ := net.SplitHostPort(trimOriginScheme(origin)); isSafeCSPHost(uHost) {
					imgSrc += " " + origin
					frameOrigins = append(frameOrigins, origin)
				}
			}
		}
		// Project dev servers listen on ephemeral ports, one per running
		// project. Keep the validated-host port wildcard required by
		// TestConsoleCSPAdmitsDevPorts (starting a dev server does not reload
		// the console document); only emit origins whose host passes validation.
		if h.dev != nil {
			for _, origin := range h.dev.Origins(r.Host) {
				if uHost, _, _ := net.SplitHostPort(trimOriginScheme(origin)); isSafeCSPHost(uHost) {
					frameOrigins = append(frameOrigins, origin)
				}
			}
			if host, _, err := net.SplitHostPort(r.Host); err == nil && isSafeCSPHost(host) {
				frameOrigins = append(frameOrigins, "http://"+net.JoinHostPort(host, "*"))
			}
		}
		frameSrc := "; frame-src " + strings.Join(frameOrigins, " ")
		csp := "default-src 'self'; script-src 'self'; " +
			"style-src 'self' 'unsafe-inline'; " +
			"img-src " + imgSrc + "; connect-src 'self'; " +
			"font-src 'self' data:; manifest-src 'self'; " +
			"worker-src 'self'; object-src 'none'; " +
			"base-uri 'self'; form-action 'self'; " +
			"frame-ancestors 'none'" + frameSrc
		w.Header().Set("Content-Security-Policy", csp)
		next.ServeHTTP(w, r)
	})
}

func trimOriginScheme(origin string) string {
	if s, ok := strings.CutPrefix(origin, "https://"); ok {
		return s
	}
	return strings.TrimPrefix(origin, "http://")
}

// isSafeCSPHost reports whether host is safe to place in a CSP source
// expression (an IP literal or an ASCII hostname label set — never whitespace,
// semicolons, quotes, or scheme/path delimiters).
func isSafeCSPHost(host string) bool {
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func isBrainSyncRoute(path string) bool {
	return path == "/api/assistant/brain" || strings.HasPrefix(path, "/api/assistant/brain/")
}

// authMiddlewareWithBrain guards /api/* with a constant-time Bearer comparison.
// An empty token fails closed (every /api/* request is rejected) so the panel
// can never run open by accident; callers (cmd/panda, webui/cmd/panel)
// additionally generate an ephemeral token when none is configured, so the panel
// always runs with a credential. Static assets under / are always served. Failed
// attempts are rate-limited per client IP (L1), but a
// correct token always passes and resets that budget — the lockout throttles
// brute force, it must never lock out a client holding valid credentials
// (a reconnecting SSE stream with a stale token otherwise locks an IP out
// with the panel left unusable).
func authMiddlewareWithBrain(token string, sharedSecretFn func() string, brainAuth *core.BrainHTTPAuthVerifier, next http.Handler) http.Handler {
	limiter := &authLimiter{failures: map[string]*authFailure{}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.URL.Path == "/api/healthz" {
				next.ServeHTTP(w, r)
				return
			}
			ip := clientIP(r)
			// A correct token clears the failure budget and passes without
			// consulting the limiter — checked first, before any lockout.
			if token != "" {
				// Authorization header only. A ?token= query credential would
				// end up in browser history, devtools network panes and any
				// upstream proxy's access log, so it is refused — the bundled
				// console sends the header everywhere including the SSE
				// stream (fetch-based, not EventSource).
				authHeader := r.Header.Get("Authorization")
				got, hasBearer := strings.CutPrefix(authHeader, "Bearer ")
				if hasBearer {
					// Hash both sides so the comparison is constant-time regardless
					// of length — ConstantTimeCompare otherwise early-returns on a
					// length mismatch, leaking the token length.
					gotSum := sha256.Sum256([]byte(got))
					wantSum := sha256.Sum256([]byte(token))
					if subtle.ConstantTimeCompare(gotSum[:], wantSum[:]) == 1 {
						limiter.reset(ip)
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			// Scoped cross-subnet brain sync HMAC authentication using
			// network.shared_secret: strictly limited to /api/assistant/brain*.
			if isBrainSyncRoute(r.URL.Path) && brainAuth != nil && sharedSecretFn != nil && r.Header.Get(core.BrainAuthHeader) != "" {
				if secret := strings.TrimSpace(sharedSecretFn()); secret != "" {
					var body []byte
					okBody := true
					if r.Body != nil {
						if r.ContentLength > maxAPIBodyBytes {
							// Leave r.Body untouched when declared oversized.
							okBody = false
						} else {
							rc := http.NewResponseController(w)
							if derr := rc.SetReadDeadline(time.Now().Add(readBodyTimeout)); derr == nil {
								defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
							}
							b, rerr := io.ReadAll(io.LimitReader(r.Body, maxAPIBodyBytes+1))
							if rerr == nil && int64(len(b)) <= maxAPIBodyBytes {
								_ = r.Body.Close()
								body = b
								r.Body = io.NopCloser(bytes.NewReader(body))
							} else {
								// Preserve the already-read prefix and underlying stream without closing it.
								r.Body = &replayedReadCloser{Reader: io.MultiReader(bytes.NewReader(b), r.Body), Closer: r.Body}
								okBody = false
							}
						}
					}
					if okBody && brainAuth.Verify(r, body, secret) {
						limiter.reset(ip)
						r = r.WithContext(context.WithValue(r.Context(), brainMeshAuthCtxKey{}, true))
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			if limiter.locked(ip) {
				writeErr(w, http.StatusTooManyRequests, errors.New("too many failed attempts"))
				return
			}
			limiter.fail(ip)
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type replayedReadCloser struct {
	io.Reader
	io.Closer
}

// maxAuthFailures is the number of failed Bearer attempts one client IP may
// make within authFailWindow before it is locked out with 429 (L1). Without a
// limit the constant-time comparison would still permit full-speed brute force.
const maxAuthFailures = 5

// authFailWindow is a var so tests can shrink it.
// authFailureMapMax bounds the limiter's distinct tracked IPs: a sprayed
// brute-force run from fresh addresses must not grow the map without end.
const authFailureMapMax = 4096

var authFailWindow = time.Minute

// authLimiter tracks failed Bearer attempts per client IP in a fixed window.
// A locked-out IP is rejected until the window resets, but the token check
// above runs FIRST: a correct token always passes and resets the budget, so
// a client holding valid credentials can never lock itself out (an
// EventSource reconnecting with a stale token merely fails again).
type authLimiter struct {
	mu       sync.Mutex
	failures map[string]*authFailure
}

type authFailure struct {
	count int
	reset time.Time
}

// locked reports whether ip has exhausted its failure budget for the current
// window. An expired entry is dropped on sight so reads never leak the dead
// weight a spraying peer set leaves behind.
func (l *authLimiter) locked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.failures[ip]
	if f == nil {
		return false
	}
	if !time.Now().Before(f.reset) {
		delete(l.failures, ip)
		return false
	}
	return f.count >= maxAuthFailures
}

// fail records one failed attempt for ip, starting a fresh window when the
// previous one expired.
func (l *authLimiter) fail(ip string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.failures[ip]
	if f == nil || now.After(f.reset) {
		if f == nil && len(l.failures) >= authFailureMapMax {
			l.gcLocked(now)
		}
		f = &authFailure{reset: now.Add(authFailWindow)}
		l.failures[ip] = f
	}
	f.count++
}

// gcLocked reclaims the failures map under pressure: expired windows go
// first, and if a spraying peer set still fills the cap the table resets —
// a wiped budget costs some locked-out IPs an early retry, which is what
// the bound is for.
func (l *authLimiter) gcLocked(now time.Time) {
	for ip, f := range l.failures {
		if !now.Before(f.reset) {
			delete(l.failures, ip)
		}
	}
	if len(l.failures) >= authFailureMapMax {
		clear(l.failures)
	}
}

// reset clears the failure budget for ip after a successful authentication.
func (l *authLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, ip)
}

// clientIP extracts the IP part of the request's RemoteAddr.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type handler struct {
	autonomyMu sync.Mutex // serialize schedule and model pool read-modify-write
	store      *core.TaskStore
	// artifacts is the node-local artifact pool backing the task-output
	// endpoints; nil → they answer 503 (a store-less embedder, e.g. a test
	// that never produced an artifact).
	artifacts *artifact.Store
	engine    *askengine.Engine        // static engine; last fallback
	engines   *EngineHolder            // reloadable engine source; nil = static
	engineFn  func() *askengine.Engine // live resolver; preferred over engine
	db        *sql.DB
	taskFlow  *taskflow.Service
	projects  *memory.Projects
	// projectStore is the project metadata table (work dir, description, the
	// active pointer). nil on a database from before the projects migration, which
	// degrades the console to the memory-only project view instead of erroring.
	projectStore *projectstore.Store
	push         *push.Service
	sessions     *sessions.Store
	worktrees    *sessions.Worktrees
	skillStore   *skills.Store
	reminders    *reminders.Store
	// todos is the user's own to-do board (internal/todos) — notes that only
	// become tasks when their owner starts them. nil disables the endpoints.
	todos      *todos.Store
	cfg        *config.Config
	configPath string

	channelMu   sync.Mutex
	channelGW   *channel.Gateway
	channelStop context.CancelFunc
	qrSessions  map[string]*channelQRSession
	// cardFilePath is where the card API edits capabilities.yaml; empty
	// means "ask the live engine which card it was built from".
	cardFilePath string
	updater      *updater.Manager
	// sidecar is true in the standalone panda-webui process; a self-merge
	// approval there would overwrite the console binary.
	sidecar           bool
	requireDeviceAuth bool
	// preview is the artifact preview origin; nil leaves the preview endpoints
	// answering 503.
	preview *Preview
	// dev is the project dev-server manager; nil leaves /api/dev answering 503.
	dev             *devserver.Manager
	onMeshSync      func(context.Context) int
	onPeerNoteSend  func(context.Context, bus.PeerNote, string) (int, error)
	onPeerGroupSend func(context.Context, bus.PeerGroupEvent, string) (int, error)
	persuadeMu      sync.Mutex
	persuaderInst   *proactive.Persuader
	imageRecognizer proactive.ImageScheduleRecognizer
	brainAuth       *core.BrainHTTPAuthVerifier
	// browseToken is the capability in the browser pane's frame URL. An iframe
	// cannot send the Bearer header, so the pane's document has to carry its
	// credential in the path — and it must not be the console's own token: a
	// frame's URL is visible to the framed page (location.href) and to every
	// devtools pane. Scoped to one verb: fetch a page, with the address gate.
	browseToken string

	// cfgMu guards h.cfg only when no engine exists to borrow a lock from —
	// degraded static mode still serves concurrent HTTP handlers. When the
	// embedder passes its own fallback lock (Deps.CfgMu), that one wins so
	// panel writes serialize with the front end's cfg access too.
	cfgMu         *sync.RWMutex
	askMu         sync.Mutex
	askGeneration uint64
	activeAsks    map[string]sessionOperation
	// askLive holds every generation whose goroutine is still running, keyed by
	// slot and generation. activeAsks keeps only the newest one, but a
	// replacement cancels its predecessor without waiting for it: that
	// predecessor is still writing to the worktree, so a delete has to drain it
	// too. Entries leave when the owning goroutine unregisters.
	askLive map[string]map[uint64]sessionOperation
	// deleting holds the ids whose delete has sealed the session: the row is
	// being removed, so a turn must not start. Guarded by askMu, and set in the
	// same critical section that observes the last live ask gone — that is what
	// stops a request from registering between the drain and the row removal.
	deleting map[string]bool

	// steerMu guards steers: one bounded queue per session holding what the
	// user typed while that session's turn streams. It is the console's twin of
	// the TUI's askStream.steer channel — the only delivery path for a plain
	// answer turn, which has no task row to land a durable note on.
	steerMu sync.Mutex
	steers  map[string][]pendingNote
	// carry holds the notes a turn ended without any round reading: a note
	// typed into the last round has no later boundary to land on, and dropping
	// it with the queue made the composer's "queued" a lie. They are parked
	// here and become the next turn's opening input — the resumed ask drains
	// them (the console auto-starts it), and a prompt the user sends first
	// absorbs them rather than leaving them stranded.
	carry map[string][]pendingNote
	// steerClaims live only between taking pending notes and persisting their
	// user turn. Deletion invalidates them; failed starts restore their notes.
	steerClaims map[*pendingNoteClaim]struct{}
	// memSeq stamps the in-memory notes' keys. Guarded by steerMu; monotonic
	// per process so a key handed to the browser never names a later note.
	memSeq int

	// clarifyMu guards clarifyWaiters: one parked pre-execution question per
	// running operation. The SSE handler blocks on the channel the browser
	// answers through POST /api/sessions/{id}/clarify.
	clarifyMu      sync.Mutex
	clarifyWaiters map[string]clarifyWaiter

	approvalMu         sync.Mutex
	approvalOperations map[string]approvalOperation
	serviceCtx         context.Context

	// pair tracks console-initiated pairing sessions — the live conn and
	// the state the polling UI reads. Inbound requests need no field: the
	// pair_sessions table is the shared surface (see pair.go).
	pair pairTracker

	// agentList shares the expensive local CLI probes across panel views.
	agentList agentListCache
}

// taskChildJSON is the compact sub-agent reference embedded in a parent's
// taskJSON — id/state/title plus the parallel mode is all the detail view
// needs to render the tree and follow each child.
type taskChildJSON struct {
	ID    string `json:"id"`
	State string `json:"state"`
	Title string `json:"title,omitempty"`
	// Isolate/ScopePaths mirror the child's parallel-mode declaration.
	Isolate    bool     `json:"isolate,omitempty"`
	ScopePaths []string `json:"scope_paths,omitempty"`
}

// taskJSON is the wire form of a task row, with stable snake_case names so the
// PWA does not depend on Go field casing. All visibility-extension fields are
// optional (omitempty): old clients never see them, new clients paint richer
// views when they are present.
type taskJSON struct {
	OperationID   string          `json:"operation_id,omitempty"`
	DispatchOrder int64           `json:"dispatch_order,omitempty"`
	DispatchOpen  bool            `json:"dispatch_open,omitempty"`
	Executing     bool            `json:"executing,omitempty"`
	WorkSource    *taskhub.Source `json:"work_source,omitempty"`
	ID            string          `json:"id"`
	ParentID      string          `json:"parent_id"`
	// SpawnDepth is the task's generation inside a delegation tree (0 root,
	// 1 child, 2 grandchild); omitted for standalone rows so the kanban only
	// badges cards that belong to a sub-agent fan-out.
	SpawnDepth int    `json:"spawn_depth,omitempty"`
	Project    string `json:"project"`
	Title      string `json:"title"`
	State      string `json:"state"`
	Owner      string `json:"owner"`
	AttemptID  string `json:"attempt_id"`
	Intent     string `json:"intent,omitempty"`
	Spec       string `json:"spec,omitempty"`
	Result     string `json:"result,omitempty"`
	// DeliveryExcerpt is a bounded slice of the current attempt's report for
	// session lists. Unlike Result, it is small enough for the change feed.
	DeliveryExcerpt string `json:"delivery_excerpt,omitempty"`
	// FilesChanged is the run's own report of what it touched: a snapshot
	// diff of its working directory, so it works in a plain folder where
	// there is no worktree to diff. Lifted out of Result because brief reads
	// blank that column (it carries the run's stdout) while the session card
	// still needs this list — for a project that is not a git repository it
	// is the only change signal that exists.
	FilesChanged []string `json:"files_changed,omitempty"`
	// FilesStat annotates those paths with what the run could establish
	// without version control: a created file carries its line count, so the
	// card can print `+N -0` where a worktree diff would have. Edits and
	// deletions carry the kind only — their "before" content is gone.
	FilesStat    []fileStatJSON `json:"files_stat,omitempty"`
	Verification string         `json:"verification,omitempty"`
	Risk         string         `json:"risk,omitempty"`
	// Agent is the adapter that ran (or is running) this task, bare of its
	// file extension ("claude_code", not "claude_code.py"). It is the same
	// affinity key the agent handle is pinned to, and it is what lets the
	// console name the employee on a light row that carries no traces — the
	// session's task list, which is polled every change frame and must stay
	// one row wide rather than dragging a task's whole event timeline.
	Agent string `json:"agent,omitempty"`
	// CallName is the current attempt's recorded adapter or native ability.
	// It is included on session task lists without transferring the trace.
	CallName  string `json:"call_name,omitempty"`
	BlockedBy string `json:"blocked_by,omitempty"`
	// Requires is the capability set the task was routed with, including the
	// `agent:<name>` pin when the submitter named one. The transcript's
	// dispatch card reads it to name the employee the job was given to: a
	// task that never started has no exec_agent_start on its trace, so the
	// trace alone left exactly the failed rows — the ones a reader most needs
	// to identify — without a face or a name, next to siblings that had both.
	Requires []string `json:"requires,omitempty"`
	// Queue redesign fields: the board sorts by priority, then seq (drag
	// order, 0 = not dragged), and jumps into session_id when set.
	Priority     string   `json:"priority"`
	Seq          int64    `json:"seq"`
	SessionID    string   `json:"session_id,omitempty"`
	ResourceKeys []string `json:"resource_keys,omitempty"`
	Scheduled    bool     `json:"scheduled"`
	// WorkDir is the submitter's pin (a session worktree); ExecWorkDir is
	// where the run actually happened — the board shows the latter so a
	// finished row can be located on the machine that ran it.
	WorkDir     string `json:"work_dir,omitempty"`
	ExecWorkDir string `json:"exec_work_dir,omitempty"`
	// ApprovalDisposition says what approving a reviewed task would do —
	// accept_work / resume_execution / needs_changed_input — so the board can
	// label the pending decision instead of a bare "awaiting approval".
	ApprovalDisposition string `json:"approval_disposition,omitempty"`
	// ReviewCause classifies the newest review event's reason for the surfaces
	// that have to explain a park. The disposition says consent cannot help;
	// it does not say why, and `needs_changed_input` reads as "the prompt is
	// wrong" even when the agent's own model configuration is what the
	// endpoint refused. `model_config` is that class (classified server-side
	// from the same signature the retry loop uses, so the two cannot drift).
	// Empty for every other park — callers fall back to the disposition.
	ReviewCause string `json:"review_cause,omitempty"`
	// Failed executions offer an explicit retry independently of approving
	// completed work. These fields also explain legacy needs_changed_input rows.
	ReviewReason   string `json:"review_reason,omitempty"`
	RetryAvailable bool   `json:"retry_available,omitempty"`
	InstallAgent   string `json:"install_agent,omitempty"`
	NeedsFollowup  bool   `json:"needs_followup,omitempty"`
	// NeedsRejudge marks the one park an approval cannot resolve: a task with
	// MAX objectives whose stored result carries no acceptance evidence, so
	// every approve would be refused by the evidence gate. The card offers a
	// re-review (ask the reviewing model again about the stored work) instead
	// of a button that can only fail.
	NeedsRejudge bool `json:"needs_rejudge,omitempty"`
	// Question/QuestionSpec surface a parked clarification without making the
	// client parse the whole result JSON (which also carries the run's
	// stdout): Question is the plain text, QuestionSpec the ClarifySpec JSON
	// when the agent offered bounded choices. Filled only for review rows.
	Question     string `json:"question,omitempty"`
	QuestionSpec string `json:"question_spec,omitempty"`
	// OriginNode is chain[0] — the device that FIRST created this task: self
	// for locally submitted rows (and for sub-agents, which inherit the
	// parent's chain), the delegator's id for rows that arrived over the
	// wire. This is the board's device filter dimension; OwnerNode alone
	// cannot serve because it rotates to the executing node on claim. Empty
	// on legacy rows that predate the chain column.
	OriginNode string `json:"origin_node,omitempty"`
	// OriginLocal reports whether OriginNode names this console's own runtime
	// node (SameRuntimeIdentity, so an instance-id drift still reads as
	// self). Rows with no chain fall back to !Remote — everything before the
	// column existed was created locally or arrived without a chain.
	OriginLocal bool `json:"origin_local,omitempty"`
	// ScopePaths/Isolate mirror the parallel-mode declaration on the row:
	// scope_paths names the project-relative lanes this task claims inside
	// the shared tree, isolate means it runs in a private copy whose changes
	// merge back on completion. Both empty = the default whole-tree claim.
	ScopePaths []string `json:"scope_paths,omitempty"`
	Isolate    bool     `json:"isolate,omitempty"`
	// Children lists the spawned sub-agents (PANDA_DELEGATE children,
	// `task add --parent-id` rows) so the detail view can render the tree
	// the parent is orchestrating. Filled by getTask only — listTasks
	// skips it to avoid an N+1 on the board.
	Children []taskChildJSON `json:"children,omitempty"`
	// ContextTokens is the newest request-scoped context sample the agent
	// reported (agent_context event): prompt tokens of its latest model
	// call. ContextModel is the model id that served it, when the adapter
	// knows one, and ContextWindow the window the catalogue resolves for
	// that id (0 = unknown). The console's context gauge reads these
	// instead of the entry model's turn: the agent is the one whose window
	// the reader cares about. All zero/empty for a row that never ran an
	// adapter or whose CLI does not report per-request usage.
	ContextTokens int64       `json:"context_tokens,omitempty"`
	ContextModel  string      `json:"context_model,omitempty"`
	ContextWindow int         `json:"context_window,omitempty"`
	CreatedAt     string      `json:"created_at"`
	UpdatedAt     string      `json:"updated_at"`
	Events        []eventJSON `json:"events,omitempty"`

	// — Decision-orbit visibility (docs/design/routing-and-scheduling.md). traces are the subset of Events
	// that belong to the 8-track set, decoded so the client avoids a second
	// JSON.parse per row. delegation_chain and plan_meta aggregate data
	// already on the task row so the orbit can render without a follow-up
	// round-trip.
	Traces          []traceEventJSON    `json:"traces,omitempty"`
	DelegationChain []delegationHopJSON `json:"delegation_chain,omitempty"`
	PlanMeta        *planMetaJSON       `json:"plan_meta,omitempty"`
	// — Structured extras. supervision = the latest supervision_round's
	// counters so the orbit paints round N/Budget badges; tier2_ops = every
	// parked or executed irreversible operation summary (K5 visibility).
	Supervision *supervisionJSON `json:"supervision,omitempty"`
	Tier2Ops    []tier2OpJSON    `json:"tier2_ops,omitempty"`
	// LastEvent is the task's newest task_events row (list endpoint only,
	// clipped): the kanban card's live line reads it so a mid-flight task
	// shows real activity on first paint instead of a generic "running".
	LastEvent *traceEventJSON `json:"last_event,omitempty"`
}

type eventJSON struct {
	// ID is the row's task_events id. It is the cursor an incremental read
	// resumes from, and what lets the console merge a new batch into a
	// timeline it is already showing without re-sending the history.
	ID   int64  `json:"id,omitempty"`
	TS   int64  `json:"ts"`
	Type string `json:"type"`
	Data string `json:"data"`
}

// traceEventJSON is a task_events row restricted to the 8 visible-track set.
// Data is pre-decoded so the browser reads structured objects; on malformed
// JSON we keep the raw string via the fallback_raw field so users still see
// the data instead of a silent swallow.
type traceEventJSON struct {
	ID      int64  `json:"id"`
	TS      int64  `json:"ts"`
	Type    string `json:"type"`
	Data    any    `json:"data,omitempty"`
	DataRaw string `json:"data_raw,omitempty"`
}

// planMetaJSON surfaces enough data for the orbit to show the "Plan (3 stages)"
// header and the stage-level letters (dev✓ trn⚠ rpt·). The fields are parsed
// from the task row's PlanID / StageID / Needs / Inputs / OutputArtifact so
// the wire does not duplicate the plan engine's internal state.
type planMetaJSON struct {
	PlanID         string   `json:"plan_id,omitempty"`
	StageID        string   `json:"stage_id,omitempty"`
	StageCount     int      `json:"stage_count,omitempty"`
	StageLabels    []string `json:"stage_labels,omitempty"`
	Needs          string   `json:"needs,omitempty"`
	OutputArtifact string   `json:"output_artifact,omitempty"`
}

// delegationHopJSON is one leg of a task's travel — the UI draws these as an
// ordered flow ("macbook-m1 → orangepi3b → win-desktop") with chip glyphs and
// hop numbers. hop=1 is the originator → first executor leg. Accepted=true
// means the peer node's handleTaskAccept wrote this event back via the
// authenticated bus; the absence of an accept leg (only outbound) means the
// hop was attempted but the peer never acknowledged.
type delegationHopJSON struct {
	Hop      int    `json:"hop"`
	FromNode string `json:"from_node"`
	ToNode   string `json:"to_node"`
	Via      string `json:"via,omitempty"` // "direct" | "retarget"
	Accepted bool   `json:"accepted"`
	TS       int64  `json:"ts"`
}

// supervisionJSON rolls up the latest supervision_round event so the orbit's
// progress badge can say "Round 1 / 5" without re-scanning traces on the
// client. latest_verdict is absent until at least one round has completed.
type supervisionJSON struct {
	Round         int    `json:"round"`
	Budget        int    `json:"budget"`
	LatestVerdict string `json:"latest_verdict,omitempty"`
}

// tier2OpJSON is a single irreversible operation surfaced by the defense
// layer's tier2_triggered event. The UI renders these in the review dock so
// users see exactly what they're signing off on before clicking Approve.
type tier2OpJSON struct {
	Op     string `json:"op"`
	Target string `json:"target,omitempty"`
	Risk   string `json:"risk"` // "high" | "medium" | "low"
}

// resultFilesChanged pulls files_changed out of a stored run result. The
// column is JSON written by the runner; anything else (an empty row, a
// hand-written result) simply has no list, and a malformed one must not cost
// the caller the rest of the task.
func resultFilesChanged(result string) []string {
	if result == "" {
		return nil
	}
	var parsed struct {
		FilesChanged []string `json:"files_changed"`
	}
	if json.Unmarshal([]byte(result), &parsed) != nil {
		return nil
	}
	return parsed.FilesChanged
}

// fileStatJSON is one changed path with what the run could establish about it.
type fileStatJSON struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"` // added | removed | modified
	Lines int    `json:"lines,omitempty"`
}

// resultFilesStat pulls files_stat out of a stored run result, with the same
// tolerance as resultFilesChanged: an older row simply has none.
func resultFilesStat(result string) []fileStatJSON {
	if result == "" {
		return nil
	}
	var parsed struct {
		FilesStat []fileStatJSON `json:"files_stat"`
	}
	if json.Unmarshal([]byte(result), &parsed) != nil {
		return nil
	}
	return parsed.FilesStat
}

func (h *handler) toTaskJSON(t core.Task) taskJSON {
	out := taskJSON{
		ID:           t.TaskID,
		ParentID:     t.ParentID,
		SpawnDepth:   t.SpawnDepth,
		Project:      t.Project,
		Title:        t.Title,
		State:        t.State,
		Owner:        t.OwnerNode,
		AttemptID:    t.AttemptID,
		BlockedBy:    dependencyBlocker(t),
		Intent:       t.Intent,
		Spec:         t.SpecJSON,
		Result:       t.ResultJSON,
		FilesChanged: resultFilesChanged(t.ResultJSON),
		FilesStat:    resultFilesStat(t.ResultJSON),
		Verification: t.Verification,
		Risk:         t.Risk,
		Agent:        strings.TrimSuffix(t.AgentSessionAdapter, ".py"),
		Requires:     t.Requires,
		Priority:     priorityLabel(t.Priority),
		Seq:          t.Seq,
		SessionID:    t.SessionID,
		ResourceKeys: t.ResourceKeys,
		Scheduled:    t.Scheduled,
		WorkDir:      t.WorkDir,
		ExecWorkDir:  t.ExecWorkDir,
		ScopePaths:   t.ScopePaths,
		Isolate:      t.Isolate,
		CreatedAt:    ts(t.CreatedAt),
		UpdatedAt:    ts(t.UpdatedAt),
	}
	// Origin attribution for the board's device filter: chain[0] is the
	// creating device, and SameRuntimeIdentity keeps a re-registered identity
	// of this machine reading as local rather than as a foreign peer. A row
	// without a chain predates the column — the persisted remote flag is the
	// only provenance signal left.
	if len(t.Chain) > 0 {
		out.OriginNode = t.Chain[0]
		if self := localNodeID(h.cfg); self != "" {
			out.OriginLocal = scheduler.SameRuntimeIdentity(t.Chain[0], self)
		}
	} else {
		out.OriginLocal = !t.Remote
	}
	if t.State == core.StateReview {
		out.ApprovalDisposition = string(t.ApprovalDisposition)
		out.NeedsFollowup = t.NeedsFollowup()
		if spec, q := parkedQuestionFromResult(t.ResultJSON); q != "" || spec != nil {
			out.Question = q
			if spec != nil {
				if b, err := json.Marshal(spec); err == nil {
					out.QuestionSpec = string(b)
				}
			}
		}
	}
	if t.PlanID != "" || t.StageID != "" || t.OutputArtifact != "" {
		// StageCount/StageLabels are intentionally NOT derived here: Needs is
		// this stage's dependency list, not the plan's stage list, so
		// len(Needs) would label the last stage of a 3-stage plan "2 stages".
		// getTask fills them from the canonical stage rows via enrichPlanMeta.
		out.PlanMeta = &planMetaJSON{
			PlanID:         t.PlanID,
			StageID:        t.StageID,
			Needs:          firstNeed(t.Needs),
			OutputArtifact: t.OutputArtifact,
		}
	}
	return out
}

// enrichPlanMeta fills StageCount/StageLabels from the plan engine's canonical
// stage rows. The detail endpoint pays one indexed query (idx_tasks_plan) to
// get the badge right; listTasks skips this to avoid N+1 on the queue board,
// where plan_meta has no consumer today. On a delegated executor node the
// store holds only the local stage row, so the count degrades to 1 — the
// orchestrator's view is the complete one, and that is where users watch.
func (h *handler) enrichPlanMeta(ctx context.Context, out *taskJSON, t core.Task) {
	if out.PlanMeta == nil || t.PlanID == "" {
		return
	}
	stages, err := h.store.PlanStages(ctx, t.PlanID)
	if err != nil || len(stages) == 0 {
		return // visibility hint only: never fail the endpoint over it
	}
	labels := make([]string, 0, len(stages))
	for _, st := range stages {
		labels = append(labels, st.StageID)
	}
	out.PlanMeta.StageCount = len(stages)
	out.PlanMeta.StageLabels = labels
}

// firstNeed collapses the Needs list (possibly several keys) to a single
// display string for the orbit's "need this" rail. Empty string when nothing
// was declared.
func firstNeed(needs []string) string {
	if len(needs) == 0 {
		return ""
	}
	return needs[0]
}

// priorityLabel maps the stored numeric priority to its wire label; unknown
// values report normal rather than breaking the board.
func priorityLabel(p int) string {
	switch p {
	case core.PriorityHigh:
		return "high"
	case core.PriorityLow:
		return "low"
	default:
		return "normal"
	}
}

// parsePriority is priorityLabel's inverse; ok=false on unknown labels.
func parsePriority(label string) (int, bool) {
	switch label {
	case "high":
		return core.PriorityHigh, true
	case "normal":
		return core.PriorityNormal, true
	case "low":
		return core.PriorityLow, true
	}
	return 0, false
}

// queueBoardCap bounds the tasks one board poll reads — several times any
// realistic working set so a long history never slows the refresh.
const queueBoardCap = 500

// listTasks serves the queue, optionally filtered by state and project. The
// read is capped at queueBoardCap; when the cap is hit the response carries
// X-Tasks-Truncated plus the true count in X-Tasks-Total, so a client can say
// "500 of 12k" instead of silently showing a shortened board. The body stays
// a bare array for backward compatibility.
func (h *handler) listTasks(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	project := r.URL.Query().Get("project")
	session := r.URL.Query().Get("session")

	// Two reads behind one route: the board asks "what is in state X", the
	// chat's orchestration card asks "what did this thread start". The session
	// read is its own query rather than a post-filter, because the board read
	// is capped (queueBoardCap) and filtering after the cap would hide a
	// thread's older tasks behind other threads' newer ones.
	var (
		tasks []core.Task
		err   error
	)
	if session != "" {
		tasks, err = h.store.ListBySession(r.Context(), session)
	} else {
		tasks, err = h.store.ListRecentByState(r.Context(), state, queueBoardCap)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("list tasks failed"))
		return
	}
	if session == "" && len(tasks) == queueBoardCap {
		w.Header().Set("X-Tasks-Truncated", "1")
		if n, cerr := h.store.CountByState(r.Context(), state); cerr == nil {
			w.Header().Set("X-Tasks-Total", strconv.Itoa(n))
		}
	}
	var filtered []core.Task
	for _, t := range tasks {
		if project == "" || t.Project == project {
			filtered = append(filtered, t)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].UpdatedAt > filtered[j].UpdatedAt })

	out := make([]taskJSON, 0, len(filtered))
	for _, t := range filtered {
		out = append(out, h.toTaskJSON(t))
	}
	if r.URL.Query().Get("brief") == "1" {
		// The chat's own read of a thread's tasks: it renders state, the
		// running adapter, the plan stage and the newest event line, and the
		// poll runs once per change frame. Keep the complete result on the
		// single-task endpoint, with only a small excerpt for settled reports.
		for i := range out {
			if session != "" {
				out[i].DeliveryExcerpt = sessionDeliveryExcerpt(out[i].State, out[i].Result)
			}
			out[i].Spec = ""
			out[i].Result = ""
			out[i].Intent = ""
		}
	}
	h.attachLastEvents(r.Context(), out)
	if session != "" {
		h.attachSessionTaskActivity(r.Context(), session, out)
	}
	// The console's context gauge reads the agent's own request footprint,
	// not the entry model's turn: one batched read for the whole list.
	h.attachAgentContext(r.Context(), out)
	// The board explains a park with the same words the chat card uses, so the
	// cause rides the list too — one query for every parked row, not one per
	// row on the page that polls fastest.
	h.attachReviewCauses(r.Context(), out)
	h.attachWorkSources(r.Context(), out)
	writeJSON(w, out)
}

// attachReviewCauses stamps every parked row with the classification of its
// newest review event, mirroring attachLastEvents: the board's disposition
// label has to agree with the chat card's, and a per-row read would put one
// query per parked row on the page that polls fastest. Rows outside review
// are skipped before the query — a task that is not parked has no park to
// explain.
func (h *handler) attachReviewCauses(ctx context.Context, tasks []taskJSON) {
	if h.db == nil {
		return
	}
	parked := make([]taskJSON, 0, len(tasks))
	for _, t := range tasks {
		if t.State == core.StateReview {
			parked = append(parked, t)
		}
	}
	if len(parked) == 0 {
		return
	}
	causes := make(map[string]core.ReviewFailure, len(parked))
	const batch = 400
	for start := 0; start < len(parked); start += batch {
		h.reviewCausesBatch(ctx, parked[start:min(start+batch, len(parked))], causes)
	}
	for i := range tasks {
		if cause, ok := causes[tasks[i].ID]; ok {
			tasks[i].ReviewCause = cause.Cause
			tasks[i].ReviewReason = cause.Reason
			tasks[i].RetryAvailable = cause.RetryAvailable
			if cause.InstallAttempt == tasks[i].AttemptID {
				tasks[i].InstallAgent = cause.InstallAgent
			}
		}
		tasks[i].NeedsRejudge = needsObjectiveRejudge(tasks[i])
	}
}

// reviewCausesBatch fills `causes` with one batch's park classifications. The
// raw data_json is read here, not the clipped projection lastEventsBatch keeps:
// the signature sits at the end of a provider payload, which is exactly what
// the clip would cut off.
func (h *handler) reviewCausesBatch(ctx context.Context, tasks []taskJSON, causes map[string]core.ReviewFailure) {
	marks := make([]string, len(tasks))
	args := make([]any, len(tasks))
	dispositions := make(map[string]core.ApprovalDisposition, len(tasks))
	for i, t := range tasks {
		marks[i] = "?"
		args[i] = t.ID
		dispositions[t.ID] = core.ApprovalDisposition(t.ApprovalDisposition)
	}
	rows, err := h.db.QueryContext(ctx,
		`SELECT task_id, COALESCE(data_json, ''),
		   COALESCE((SELECT type FROM task_events recent WHERE recent.task_id=task_events.task_id
		     AND type IN ('result','retry','submit') ORDER BY id DESC LIMIT 1), ''),
		   COALESCE((SELECT data_json FROM task_events recent WHERE recent.task_id=task_events.task_id
		     AND type IN ('result','retry','submit') ORDER BY id DESC LIMIT 1), '')
		   FROM task_events
		  WHERE id IN (SELECT MAX(id) FROM task_events
		                WHERE task_id IN (`+strings.Join(marks, ",")+`)
		                  AND type = ?
		                GROUP BY task_id)`, append(args, core.EvReview)...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var taskID, dataRaw, outcomeType, outcomeRaw string
		if err := rows.Scan(&taskID, &dataRaw, &outcomeType, &outcomeRaw); err != nil {
			return
		}
		causes[taskID] = core.ReviewFailureFromEvents(dispositions[taskID], dataRaw, outcomeType, outcomeRaw)
	}
}

// attachLastEvents stamps every listed task with its newest task_events row
// (clipped) so the board's live line can say what a mid-flight task is doing
// on first paint — before the SSE trace stream's first frame lands. Any
// failure degrades to no stamp rather than failing the list.
//
// The ids are spelled out rather than left to a whole-table GROUP BY: this
// runs once per change frame for every open board, so the old form made each
// poll cost O(all events on the node) instead of O(the events of the rows on
// screen).
func (h *handler) attachLastEvents(ctx context.Context, tasks []taskJSON) {
	if h.db == nil || len(tasks) == 0 {
		return
	}
	last := make(map[string]traceEventJSON, len(tasks))
	// 400 placeholders per query: comfortably inside SQLite's bound-variable
	// limit even on builds old enough to still carry the 999 ceiling.
	const batch = 400
	for start := 0; start < len(tasks); start += batch {
		h.lastEventsBatch(ctx, tasks[start:min(start+batch, len(tasks))], last)
	}
	for i := range tasks {
		if te, ok := last[tasks[i].ID]; ok {
			te := te
			tasks[i].LastEvent = &te
		}
	}
}

// lastEventsBatch fills `last` with one batch's newest event per task.
func (h *handler) lastEventsBatch(ctx context.Context, tasks []taskJSON, last map[string]traceEventJSON) {
	marks := make([]string, len(tasks))
	args := make([]any, len(tasks))
	for i, t := range tasks {
		marks[i] = "?"
		args[i] = t.ID
	}
	rows, err := h.db.QueryContext(ctx,
		`SELECT task_id, id, ts, type, COALESCE(data_json, '{}')
		   FROM task_events
		  WHERE id IN (SELECT MAX(id) FROM task_events
		                WHERE task_id IN (`+strings.Join(marks, ",")+`)
		                  AND type <> ?
		                GROUP BY task_id)`, append(args, core.EvAgentContext)...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var (
			taskID  string
			dataRaw string
			te      traceEventJSON
		)
		if err := rows.Scan(&taskID, &te.ID, &te.TS, &te.Type, &dataRaw); err != nil {
			return
		}
		if dataRaw != "" && dataRaw != "{}" {
			var decoded any
			if err := json.Unmarshal([]byte(dataRaw), &decoded); err == nil {
				te.Data = clipTraceData(decoded)
			} else {
				te.DataRaw = dataRaw
			}
		}
		last[taskID] = te
	}
}

// newestEvent reads one task's newest event row, optionally restricted to a
// single type. It is the indexed counterpart of attachLastEvents' batched
// query: the brief projection asks about one row, and the whole-board GROUP BY
// would cost more than the payload it saves.
func (h *handler) newestEvent(ctx context.Context, taskID, typ string) *traceEventJSON {
	if h.db == nil {
		return nil
	}
	query := `SELECT id, ts, type, COALESCE(data_json, '{}')
	            FROM task_events
	           WHERE task_id = ?`
	args := []any{taskID}
	if typ != "" {
		query += ` AND type = ?`
		args = append(args, typ)
	} else {
		// A context sample is display metadata, not a status line: it must
		// never answer "what is this task doing right now" (see
		// EvAgentContext).
		query += ` AND type <> ?`
		args = append(args, core.EvAgentContext)
	}
	query += ` ORDER BY id DESC LIMIT 1`

	var (
		dataRaw string
		te      traceEventJSON
	)
	if err := h.db.QueryRowContext(ctx, query, args...).
		Scan(&te.ID, &te.TS, &te.Type, &dataRaw); err != nil {
		// No events yet, or a row we cannot read: the brief carries no stamp
		// rather than failing. It is a visibility hint, not the task.
		return nil
	}
	if dataRaw != "" && dataRaw != "{}" {
		var decoded any
		if err := json.Unmarshal([]byte(dataRaw), &decoded); err == nil {
			te.Data = clipTraceData(decoded)
		} else {
			te.DataRaw = dataRaw
		}
	}
	return &te
}

// reviewCause classifies the newest review event's reason for the surfaces
// that explain a park. It reads the raw data_json rather than newestEvent's
// clipped projection: the signature sits at the end of a provider payload
// ("...is not supported when using Codex with a ChatGPT account"), and the
// clip is exactly what would cut it off. Unknown or unreadable rows answer ""
// — the caller falls back to the disposition's own wording.
func (h *handler) reviewCause(ctx context.Context, taskID string) string {
	if h.db == nil {
		return ""
	}
	var dataRaw string
	if err := h.db.QueryRowContext(ctx,
		`SELECT COALESCE(data_json, '') FROM task_events
		  WHERE task_id = ? AND type = ? ORDER BY id DESC LIMIT 1`,
		taskID, core.EvReview).Scan(&dataRaw); err != nil || dataRaw == "" {
		return ""
	}
	return classifyReviewCause(dataRaw)
}

// classifyReviewCause maps a review event's data_json to the cause vocabulary
// the task JSON carries. One function for the single-row and batched reads so
// the chat card and the board cannot disagree about the same park.
func classifyReviewCause(dataRaw string) string {
	var payload struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(dataRaw), &payload) != nil {
		return ""
	}
	return core.ReviewFailureCause(payload.Reason)
}

// visibleTraceTypes is the track set the decision-orbit component paints.
// Subset of traceEventTypes in events.go (same package — keep both in sync
// when adding orbit trace types). core.EvUserMsg belongs here: the whole point
// of the strip is "what is happening to this task right now", and a queued or
// injected user note that never shows up reads as dropped input.
var visibleTraceTypes = map[string]bool{
	"reasoning":                 true,
	"classify_result":           true,
	"route_decision":            true,
	"delegation_hop":            true,
	"exec_agent_start":          true,
	"adapter_execution_profile": true,
	"harness_attempt_result":    true,
	"agent_switch":              true,
	"agent_fallback":            true,
	"skill_load":                true,
	"prompt_context":            true,
	"supervision_round":         true,
	"tier2_triggered":           true,
	"plan_stage_changed":        true,
	"plan_intervention":         true,
	"plan_adjustment_read":      true,
	"artifact_transfer":         true,
	"agent_usage":               true,
	"judge_start":               true,
	"supervise":                 true,
	"context_overflow":          true,
	"clarification":             true,
	"verdict":                   true,
	"model_injection":           true,
	core.EvUserMsg:              true,
	core.EvUserMsgConsumed:      true,
}

// afterCursor reads the ?after=<eventID> cursor an incremental read carries.
// Absent, empty or malformed means "from the beginning": a bad cursor must
// never hide rows, so it degrades to the full read.
func afterCursor(r *http.Request) int64 {
	n, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// getTask serves one task's full row plus its event timeline; ?brief=1 serves
// the light projection a chat bubble re-reads on every change frame (row,
// newest event line, and the exec_agent_start that names the employee).
func (h *handler) getTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, err := h.store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, errors.New("no such task"))
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("load task failed"))
		return
	}
	out := h.toTaskJSON(t)
	sourceRows := []taskJSON{out}
	h.attachWorkSources(r.Context(), sourceRows)
	out = sourceRows[0]
	// A parked row's cause lives on its newest review event, not on the row.
	// Filled here rather than per-surface: the chat card, the board and the
	// detail banner all explain the same park and must agree on what the fix
	// is. Review rows are rare, so the extra row read costs nothing on the
	// list path (which never calls this).
	if t.State == core.StateReview {
		if failure, err := h.store.ReviewFailure(r.Context(), id); err == nil {
			out.ReviewCause = failure.Cause
			out.ReviewReason = failure.Reason
			out.RetryAvailable = failure.RetryAvailable
			if failure.InstallAttempt == t.AttemptID {
				out.InstallAgent = failure.InstallAgent
			}
		}
		out.NeedsRejudge = needsObjectiveRejudge(out)
	}
	h.enrichPlanMeta(r.Context(), &out, t)
	// ?after=<eventID> is the poll loop's cursor: the row and its rollups stay
	// complete, but only the timeline past that id goes on the wire. A page
	// following a long run re-read it every second otherwise.
	after := afterCursor(r)
	// ?brief=1 is the chat bubble's read. Every task bubble in a thread
	// re-reads its row on every change frame, and the full projection drags
	// the task's whole event timeline — up to maxAgentTranscriptEvents rows
	// per request — which is traffic heavy enough to starve the event stream
	// it depends on. A bubble renders the state, the plan stage, the running
	// adapter and the newest event line, so that is all this returns.
	if r.URL.Query().Get("brief") == "1" {
		out.LastEvent = h.newestEvent(r.Context(), id, "")
		if sample, ok := h.newestAgentContext(r.Context(), id); ok {
			out.ContextTokens = sample.tokens
			out.ContextModel = sample.model
			out.ContextWindow = contextWindowForModel(sample.model)
			if out.Agent == "" && sample.adapter != "" {
				out.Agent = strings.TrimSuffix(sample.adapter, ".py")
			}
		}
		// The cast line names the employee from the exec_agent_start trace.
		// One row, not the timeline — but only when the adapter column cannot
		// answer: that column stays empty for an agent that never mints a
		// session handle, and it is free, while this lookup scans the task's
		// events backwards.
		if ev := h.newestEvent(r.Context(), id, "adapter_execution_profile"); ev != nil && ev.Data != nil {
			if data, ok := ev.Data.(map[string]any); ok && data["attempt_id"] == t.AttemptID {
				out.Traces = []traceEventJSON{*ev}
			}
		}
		if len(out.Traces) == 0 && out.Agent == "" {
			if ev := h.newestEvent(r.Context(), id, core.EvExecAgentStart); ev != nil {
				out.Traces = []traceEventJSON{*ev}
			}
		}
		writeJSON(w, out)
		return
	}
	// Sub-agent tree: the detail view shows the children a parent is
	// orchestrating (states live) instead of leaving them to the board.
	if kids, err := h.store.Children(r.Context(), id); err == nil {
		for _, k := range kids {
			out.Children = append(out.Children, taskChildJSON{
				ID: k.TaskID, State: k.State, Title: k.Title,
				Isolate: k.Isolate, ScopePaths: k.ScopePaths,
			})
		}
	}
	if events, err := h.store.Events(r.Context(), id); err == nil {
		var hops []delegationHopJSON
		hopsSeen := make(map[string]bool) // key = from_node + "|" + to_node
		var latestSupervision *supervisionJSON
		var tierOps []tier2OpJSON
		for _, e := range events {
			// The rollups below still read the whole timeline — that is what
			// keeps an incremental poll from degrading the orbit or the
			// delegation trail to the newest few rows.
			// A context sample is gauge metadata, not timeline material: one
			// row per model request would drown the detail view, and the
			// gauge reads the newest one directly.
			if e.ID > after && e.Type != core.EvAgentContext {
				out.Events = append(out.Events, eventJSON{ID: e.ID, TS: e.TS, Type: e.Type, Data: e.DataJSON})
			}
			if visibleTraceTypes[e.Type] {
				te := traceEventJSON{ID: e.ID, TS: e.TS, Type: e.Type}
				if e.DataJSON != "" {
					var decoded any
					if err := json.Unmarshal([]byte(e.DataJSON), &decoded); err == nil {
						te.Data = decoded
					} else {
						te.DataRaw = e.DataJSON
					}
				}
				out.Traces = append(out.Traces, te)
				// — Structured aggregation: each visible track contributes data
				//    to one or more rollup fields. Never fail the endpoint over
				//    bad JSON — these are visibility hints only.
				switch e.Type {
				case "route_decision":
					var payload struct {
						Self  string   `json:"self_id"`
						Chain []string `json:"chain"`
					}
					if json.Unmarshal([]byte(e.DataJSON), &payload) == nil {
						// Route chain represents the visited path BEFORE this
						// decision — render each adjacent pair as a synthetic
						// hop so the delegation trail doesn't have gaps where
						// the route phase skipped the delegation bus.
						prev := payload.Self
						for i, n := range payload.Chain {
							if n == "" || n == prev {
								continue
							}
							key := prev + "|" + n
							if hopsSeen[key] {
								prev = n
								continue
							}
							hopsSeen[key] = true
							hops = append(hops, delegationHopJSON{
								Hop:      len(hops) + 1,
								FromNode: prev,
								ToNode:   n,
								Via:      "route",
								Accepted: true,
								TS:       e.TS,
							})
							_ = i
							prev = n
						}
					}
				case "delegation_hop":
					var payload struct {
						From string `json:"from_node"`
						To   string `json:"to_node"`
						Via  string `json:"via"`
					}
					// Back-compat with legacy rows that still use short names
					// (pre-0.0.7-beta trace shape). Accept both forms.
					if json.Unmarshal([]byte(e.DataJSON), &payload) != nil || (payload.From == "" && payload.To == "") {
						var legacy struct {
							From string `json:"from"`
							To   string `json:"to"`
							Via  string `json:"via"`
						}
						if json.Unmarshal([]byte(e.DataJSON), &legacy) == nil {
							payload.From = legacy.From
							payload.To = legacy.To
							payload.Via = legacy.Via
						}
					}
					if payload.From != "" || payload.To != "" {
						key := payload.From + "|" + payload.To
						if !hopsSeen[key] {
							hopsSeen[key] = true
							via := payload.Via
							if via == "" {
								via = "direct"
							}
							// handleTaskAccept writes on the TO node: it is
							// the acknowledgement leg. All other write sites
							// are outbound dispatches → accepted=false until the
							// accept event rounds the bus back.
							accepted := false
							hops = append(hops, delegationHopJSON{
								Hop:      len(hops) + 1,
								FromNode: payload.From,
								ToNode:   payload.To,
								Via:      via,
								Accepted: accepted,
								TS:       e.TS,
							})
						}
					}
				case "supervision_round":
					var payload struct {
						Round   int    `json:"round"`
						Budget  int    `json:"budget"`
						Verdict string `json:"verdict"`
						Status  string `json:"verdict_status"`
					}
					if json.Unmarshal([]byte(e.DataJSON), &payload) == nil {
						verdict := payload.Verdict
						if verdict == "" {
							verdict = payload.Status
						}
						latestSupervision = &supervisionJSON{
							Round:         payload.Round,
							Budget:        payload.Budget,
							LatestVerdict: verdict,
						}
					}
				case "tier2_triggered":
					var payload struct {
						Operations []struct {
							Op     string `json:"op"`
							Target string `json:"target"`
							Risk   string `json:"risk"`
						} `json:"operations"`
					}
					if json.Unmarshal([]byte(e.DataJSON), &payload) == nil {
						for _, op := range payload.Operations {
							tierOps = append(tierOps, tier2OpJSON{
								Op:     op.Op,
								Target: op.Target,
								Risk:   op.Risk,
							})
						}
					}
				}
			}
		}
		// The detail view's orbit live-pill reads last_event so a mid-flight
		// task says what it is doing on first paint — same stamp listTasks
		// attaches for the board.
		if n := len(events); n > 0 {
			e := events[n-1]
			te := traceEventJSON{ID: e.ID, TS: e.TS, Type: e.Type}
			if e.DataJSON != "" && e.DataJSON != "{}" {
				var decoded any
				if err := json.Unmarshal([]byte(e.DataJSON), &decoded); err == nil {
					te.Data = clipTraceData(decoded)
				} else {
					te.DataRaw = e.DataJSON
				}
			}
			out.LastEvent = &te
		}
		if len(hops) > 0 {
			out.DelegationChain = hops
		}
		if latestSupervision != nil {
			out.Supervision = latestSupervision
		}
		if len(tierOps) > 0 {
			out.Tier2Ops = tierOps
		}
	}
	writeJSON(w, out)
}

// approvalOperation is the in-memory live handle for a durable approval
// operation. The status itself is also appended to task_events, so reconnecting
// clients can observe it even after this live cancellation handle is gone.
type approvalOperation struct {
	ID     string `json:"operation_id"`
	TaskID string `json:"task_id"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// answer is the reply to a parked clarification question, composed from
	// the request's structured answers (or its free text) before the detached
	// operation starts. Empty for a plain tier-2/accept approval.
	answer string
	cancel context.CancelFunc
	kind   approvalOperationKind
}

// approveTask accepts completed reviewed work or starts a detached execution
// for a task that parked before execution. Detached execution returns 202 as
// soon as its durable operation-start event has committed. An optional
// {scope} body ("session"|"project"|"once") remembers the approve decision —
// the same choice the CLI approval card offers — so the next tier-2 gate in
// that scope answers without another prompt.
func (h *handler) approveTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Scope string `json:"scope"`
		// Answer is a free-text reply to a parked question; Answers is the
		// structured form the choice card sends. Answers wins when both are
		// present — it is composed against the parked spec server-side.
		Answer  string                `json:"answer"`
		Answers []entry.ClarifyAnswer `json:"answers"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body) // a bare POST approves once
	}
	disposition, err := h.store.ApprovalDisposition(r.Context(), id)
	if err != nil {
		if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrIllegal) {
			writeErr(w, http.StatusConflict, errors.New("task is not awaiting approval"))
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("approve failed"))
		return
	}
	answer := strings.TrimSpace(body.Answer)
	if disposition == core.ApprovalResumeExecution {
		spec, question := h.parkedQuestion(r.Context(), id)
		if len(body.Answers) > 0 && spec != nil {
			answer = entry.ClarifyAnswerText(spec, body.Answers)
		}
		if question != "" && answer == "" {
			// Resuming with no answer re-runs the agent into the same
			// question. Refuse instead of burning a round; the console's card
			// sends one of the two fields.
			writeErr(w, http.StatusBadRequest, errors.New("this task is waiting on an answer"))
			return
		}
	}
	if disposition == core.ApprovalNeedsChangedInput {
		writeErr(w, http.StatusConflict, core.ErrApprovalNeedsChangedInput)
		return
	}
	if disposition == core.ApprovalAcceptWork {
		cur, err := h.store.Get(r.Context(), id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errors.New("approve failed"))
			return
		}
		if err := cur.ObjectiveApprovalError(); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		if cur.NeedsFollowup() {
			writeErr(w, http.StatusConflict, core.ErrApprovalNeedsFollowup)
			return
		}
	}
	// A self-merge approval runs the merge pipeline, whose final step swaps
	// os.Executable(). In the sidecar that file is panda-webui, not the panda
	// install target — refuse before remembering the approval so the operator
	// can settle the review from the daemon (`panda approve`).
	if disposition == core.ApprovalSelfMerge && h.sidecar {
		writeErr(w, http.StatusConflict, errors.New("self-merge proposals must be approved with `panda approve` — the web sidecar cannot swap its own binary"))
		return
	}
	if !h.rememberTaskApproval(w, r, id, body.Scope, projectstore.DecisionApprove) {
		return
	}
	if disposition == core.ApprovalAcceptWork {
		// Prefer the engine when one is configured: its ResumeApproved also
		// mirrors the accept to the sibling copy parked on the other node
		// (the same path cancelTask takes for its forward); the engine-less
		// panel degrades to the local row update, and the peer's own human
		// can still approve locally.
		if eng := h.currentEngine(); eng != nil {
			out := eng.ResumeApproved(r.Context(), id, "", askengine.StreamCallbacks{})
			if out == nil {
				writeErr(w, http.StatusInternalServerError, errors.New("approve failed"))
				return
			}
			if out.TaskState != core.StateDone {
				// The accept path refused the work, and its reason is the only
				// thing that tells the operator what to do next (re-review a
				// verdict that never arrived, fix a MAX criterion that the judge
				// marked unmet). A generic "approve failed" left them with a
				// button that never works and no explanation.
				reason := strings.TrimSpace(security.Redact(out.Stderr))
				if reason == "" {
					reason = "the task is still parked for review"
				}
				writeErr(w, http.StatusConflict, errors.New(reason))
				return
			}
			writeJSON(w, map[string]string{"id": id, "status": out.TaskState})
			return
		}
		if err := h.store.Approve(r.Context(), id); err != nil {
			if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrIllegal) {
				writeErr(w, http.StatusConflict, errors.New("task is not awaiting approval"))
				return
			}
			writeErr(w, http.StatusInternalServerError, errors.New("approve failed"))
			return
		}
		writeJSON(w, map[string]string{"id": id, "status": string(core.StateDone)})
		return
	}
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("task execution engine is unavailable"))
		return
	}
	h.startTaskOperation(w, r, eng, id, answer, operationApprove)
}

// approvalOperationKind names what a detached approval operation does. Every
// kind shares the duplicate/cancel guard and the durable operation event; only
// the engine call differs.
type approvalOperationKind string

const (
	// operationApprove resumes execution or accepts completed work.
	operationApprove approvalOperationKind = ""
	// operationRetry re-runs a failed execution after an explicit operator ask.
	operationRetry approvalOperationKind = "retry"
	// operationRejudge re-runs only the reviewing model over stored work.
	operationRejudge approvalOperationKind = "rejudge"
)

// startTaskOperation detaches execution from the HTTP request for consent
// resumes, explicit retries and re-reviews. All three share the duplicate and
// cancellation guard.
func (h *handler) startTaskOperation(w http.ResponseWriter, r *http.Request, eng *askengine.Engine, id, answer string, kind approvalOperationKind) {
	operationID, err := util.UUIDv7()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("create approval operation failed"))
		return
	}
	baseCtx := h.serviceCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if kind == operationRetry && r.URL.Query().Has("installed_agent") {
		baseCtx = core.WithInstallResume(baseCtx, r.URL.Query().Get("attempt_id"), r.URL.Query().Get("installed_agent"))
	}
	execCtx, cancel := context.WithCancel(baseCtx)
	op := approvalOperation{ID: operationID, TaskID: id, Status: core.StateRunning, cancel: cancel, answer: answer, kind: kind}
	h.approvalMu.Lock()
	if current, exists := h.approvalOperations[id]; exists && current.Status == core.StateRunning {
		h.approvalMu.Unlock()
		cancel()
		writeErr(w, http.StatusConflict, errors.New("approval execution already running"))
		return
	}
	h.approvalOperations[id] = op
	h.approvalMu.Unlock()
	if err := h.store.RecordEvent(context.WithoutCancel(execCtx), id, "approval_operation", map[string]string{
		"operation_id": operationID, "status": core.StateRunning,
	}); err != nil {
		h.approvalMu.Lock()
		delete(h.approvalOperations, id)
		h.approvalMu.Unlock()
		cancel()
		writeErr(w, http.StatusInternalServerError, errors.New("persist approval operation failed"))
		return
	}
	guard.Go(nil, "panel: approval operation "+op.TaskID, nil, func() {
		h.runApprovalOperation(execCtx, eng, op)
	})
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, op)
}

func (h *handler) runApprovalOperation(ctx context.Context, eng *askengine.Engine, op approvalOperation) {
	defer op.cancel()
	var out *askengine.Result
	switch op.kind {
	case operationRetry:
		out = eng.RetryReviewed(ctx, op.TaskID)
	case operationRejudge:
		out = eng.RejudgeReviewed(ctx, op.TaskID)
	default:
		out = eng.ResumeApproved(ctx, op.TaskID, "", askengine.StreamCallbacks{}, op.answer)
	}
	status, message := approvalResultState(out)
	h.finishApprovalOperation(ctx, op, status, message)
}

// parkedQuestion reads a reviewed task's parked question: the plain text and,
// when the agent offered bounded choices, the parsed ClarifySpec. Both empty
// when the row is not parked on a question.
func (h *handler) parkedQuestion(ctx context.Context, id string) (*entry.ClarifySpec, string) {
	if h.store == nil {
		return nil, ""
	}
	task, err := h.store.Get(ctx, id)
	if err != nil || task.ResultJSON == "" {
		return nil, ""
	}
	return parkedQuestionFromResult(task.ResultJSON)
}

// parkedQuestionFromResult parses the row's stored result for a parked
// question. It is pure so the wire-shape contract (question + the serialized
// spec) is testable without a store.
func parkedQuestionFromResult(resultJSON string) (*entry.ClarifySpec, string) {
	if resultJSON == "" {
		return nil, ""
	}
	var payload struct {
		Question     string `json:"question"`
		QuestionSpec string `json:"question_spec"`
	}
	if json.Unmarshal([]byte(resultJSON), &payload) != nil {
		return nil, ""
	}
	var spec *entry.ClarifySpec
	if strings.TrimSpace(payload.QuestionSpec) != "" {
		var s entry.ClarifySpec
		if json.Unmarshal([]byte(payload.QuestionSpec), &s) == nil {
			spec = &s
		}
	}
	return spec, strings.TrimSpace(payload.Question)
}

// continueTask requeues a follow-up-parked task — the supervised "more work
// remains" review an approve would accept as half-done and a reject would
// throw away. An optional {note} travels as the operator directive that
// leads the continued round's intent.
func (h *handler) continueTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Note string `json:"note"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	// Gate before touching the engine: only a review row whose parked result
	// carries needs_followup may continue — anything else is a conflict,
	// reported honestly instead of a silent requeue.
	cur, err := h.store.Get(r.Context(), id)
	if err != nil || !cur.NeedsFollowup() {
		writeErr(w, http.StatusConflict, errors.New("task is not parked for follow-up"))
		return
	}
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("task execution engine is unavailable"))
		return
	}
	// Continue is a requeue, not an execution: it only marks the row and
	// returns, so no detached operation is needed — the queue scheduler does
	// the running and the task row tracks its own progress.
	out := eng.ContinueReviewed(r.Context(), id, strings.TrimSpace(body.Note), askengine.StreamCallbacks{})
	if out == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("continue failed"))
		return
	}
	if !out.OK {
		switch out.TaskState {
		case core.StateReview, core.StateQueued, core.StateRunning, core.StateDispatched:
			// Still parked or already requeued by a concurrent continue —
			// either way the caller's intent conflicts with current state.
			writeErr(w, http.StatusConflict, errors.New(out.Stderr))
		default:
			writeErr(w, http.StatusInternalServerError, errors.New(out.Stderr))
		}
		return
	}
	writeJSON(w, map[string]string{
		"id": out.TaskID, "state": out.TaskState, "warning": out.Warning,
	})
}

// finishApprovalOperation records a detached operation's terminal status and
// updates the in-memory handle the /operations poll reads.
func (h *handler) finishApprovalOperation(ctx context.Context, op approvalOperation, status, message string) {
	completed := approvalOperation{ID: op.ID, TaskID: op.TaskID, Status: status, Error: message}
	_ = h.store.RecordEvent(context.WithoutCancel(ctx), op.TaskID, "approval_operation", map[string]string{
		"operation_id": op.ID, "status": status, "error": message,
	})
	h.approvalMu.Lock()
	if current, ok := h.approvalOperations[op.TaskID]; ok && current.ID == op.ID {
		h.approvalOperations[op.TaskID] = completed
	}
	h.approvalMu.Unlock()
}

func approvalResultState(out *askengine.Result) (string, string) {
	if out == nil {
		return core.StateFailed, "approve failed"
	}
	status := out.TaskState
	if status == "" {
		status = core.StateFailed
	}
	return status, out.Stderr
}

func (h *handler) getApprovalOperation(w http.ResponseWriter, r *http.Request) {
	taskID, operationID := r.PathValue("id"), r.PathValue("operation")
	h.approvalMu.Lock()
	op, ok := h.approvalOperations[taskID]
	h.approvalMu.Unlock()
	if ok && op.ID == operationID {
		writeJSON(w, op)
		return
	}
	for _, event := range mustTaskEvents(h.store, r.Context(), taskID) {
		if event.Type != "approval_operation" {
			continue
		}
		var durable approvalOperation
		if json.Unmarshal([]byte(event.DataJSON), &durable) == nil && durable.ID == operationID {
			durable.TaskID = taskID
			writeJSON(w, durable)
			return
		}
	}
	writeErr(w, http.StatusNotFound, errors.New("no such approval operation"))
}

func mustTaskEvents(store *core.TaskStore, ctx context.Context, taskID string) []core.Event {
	events, err := store.Events(ctx, taskID)
	if err != nil {
		return nil
	}
	return events
}

// writeApprovalResult separates approval conflicts from execution outcomes. A
// valid approval can still finish failed/cancelled or return to review; those
// are successful API operations with a typed terminal/current task state, not
// competing approval writes.
func writeApprovalResult(w http.ResponseWriter, id string, out *askengine.Result) {
	if out == nil {
		writeErr(w, http.StatusInternalServerError, errors.New("approve failed"))
		return
	}
	if out.OK && out.TaskState == core.StateDone {
		writeJSON(w, map[string]string{"id": id, "status": string(out.TaskState)})
		return
	}
	message := out.Stderr
	if message == "" {
		message = "approved task did not complete"
	}
	switch out.TaskState {
	case core.StateReview:
		// Approval was valid, but execution or supervision returned the task for
		// another human decision. Keep that state visible instead of describing
		// the approval itself as a conflict.
		writeJSON(w, map[string]string{"id": id, "status": string(out.TaskState), "error": message})
	case core.StateFailed, core.StateCancelled, core.StateExpired:
		writeJSON(w, map[string]any{
			"id": id, "status": out.TaskState, "error": message,
			"exit_code": out.ExitCode,
		})
	default:
		writeErr(w, http.StatusConflict, errors.New(message))
	}
}

// rememberTaskApproval stores a task approval's answer under the chosen
// remember scope, keyed by the task's own session and project so the remember
// lands exactly where the next sibling gate will look. "" and "once" store
// nothing; a project-scope answer without a project degrades to the session
// bucket; an absent engine leaves the approval itself to proceed — there is
// simply nothing to remember into.
func (h *handler) rememberTaskApproval(w http.ResponseWriter, r *http.Request, id, scope, decision string) bool {
	if scope == "" || scope == projectstore.ScopeOnce {
		return true
	}
	if err := projectstore.ValidateApprovalScope(scope); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("scope must be once, session or project"))
		return false
	}
	eng := h.currentEngine()
	if eng == nil {
		return true
	}
	var project, sessionID string
	if t, err := h.store.Get(r.Context(), id); err == nil {
		project, sessionID = t.Project, t.SessionID
	}
	if scope == projectstore.ScopeProject && project == "" {
		scope = projectstore.ScopeSession
	}
	if err := eng.RememberApproval(sessionID, project, scope, decision); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("remember approval failed"))
		return false
	}
	return true
}

// rejectTask rejects a reviewed task (review -> failed). The reason is
// optional and may arrive as a JSON body {reason} (the web form) or the
// legacy ?reason= query parameter (curl one-liners). An optional {scope}
// remembers the denial — a standing "no" for later tier-2 gates in that
// scope, the counterpart of the approve card's remember.
func (h *handler) rejectTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	reason := r.URL.Query().Get("reason")
	var body struct {
		Reason string `json:"reason"`
		Scope  string `json:"scope"`
	}
	var err error
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body) // empty/invalid body falls back to the query param
		if body.Reason != "" {
			reason = body.Reason
		}
	}
	// Go through the ask engine when one is configured so the rejection also
	// travels to the remote executor holding the delegated review copy (the
	// same path cancelTask uses); an engine-less panel degrades to the local
	// row update.
	if eng := h.currentEngine(); eng != nil {
		err = eng.RejectTask(r.Context(), id, reason)
	} else {
		err = h.store.Reject(r.Context(), id, reason)
	}
	if err != nil {
		if errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrIllegal) {
			writeErr(w, http.StatusConflict, errors.New("task is not awaiting approval"))
			return
		}
		writeErr(w, http.StatusInternalServerError, errors.New("reject failed"))
		return
	}
	if !h.rememberTaskApproval(w, r, id, body.Scope, projectstore.DecisionDeny) {
		return
	}
	writeJSON(w, map[string]string{"id": id, "status": "rejected"})
}

// pushKey serves the VAPID applicationServerKey the browser subscribes with.
func (h *handler) pushKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"key": h.push.PublicKey()})
}

func (h *handler) pushStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]bool{"enabled": h.push != nil})
}

// pushSubscribe stores a browser PushSubscription.
func (h *handler) pushSubscribe(w http.ResponseWriter, r *http.Request) {
	var sub push.Subscription
	if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.push.Subscribe(r.Context(), sub); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]string{"status": "subscribed"})
}

// pushUnsubscribe removes a browser PushSubscription by endpoint.
func (h *handler) pushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := h.push.Unsubscribe(r.Context(), req.Endpoint); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]string{"status": "unsubscribed"})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	http.Error(w, err.Error(), code)
}

func ts(unix int64) string {
	if unix == 0 {
		return ""
	}
	return time.Unix(unix, 0).Format(time.RFC3339)
}
