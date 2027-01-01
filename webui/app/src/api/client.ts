// SPDX-License-Identifier: AGPL-3.0-or-later

// Typed client for the panel JSON API. The Bearer token lives in
// localStorage (entered once at the token gate); a 401 clears it and fires
// `unauthorized` so the app shell can drop back to the gate.

// Explicit path and extension: this module is loaded by `node --test` too,
// which resolves neither a directory import nor an extensionless one.
import { locale } from '../i18n/index.ts'

const TOKEN_KEY = 'openpanda.token'

// Per-device session token minted by POST /api/devices/pair/claim on a
// LAN-exposed panel (RequireDeviceAuth). Separate from the shared panel
// Bearer token: both travel on every request; a loopback console ignores it.
const DEVICE_TOKEN_KEY = 'openpanda.device_token'

/** A provider's fetched catalogue: the ids it returned, plus the vendor each
 *  one is attributed to when the endpoint reports an `owned_by`. Kept as one
 *  value so a picker never shows an id list from one fetch next to a vendor
 *  map from another. The map is sparse — Anthropic- and Google-shaped
 *  catalogues carry no vendor at all. */
export interface ModelRoster {
  ids: string[]
  owners: Record<string, string>
}

export interface WorkInput {
  title: string
  description?: string
  status?: string
  priority?: 'high' | 'normal' | 'low'
  project?: string
  due_at?: number
  tags?: string[]
}
export interface WorkTask {
  connectionId: string
  accountId: string
  snapshot: {
    key: { instanceId: string; workspaceId: string; spaceId: string; taskId: string }
    title: string
    description: string
    status: string
    priority: number
    spaceName: string
    projectName: string
    projectId: string
    assigneeAccountIds: string[] | null
    sourceRef: { provider: string; id: string; url?: string }
    dueAt?: { kind: string; value: string; timezone?: string } | null
    taskRevision: string
    inputRevision: string
    permissions: { read: boolean; edit: boolean; execute: boolean }
  }
  local?: { id: number; task_id: string; priority: 'high' | 'normal' | 'low' }
}
export interface WorkHistory {
  requestId: string
  taskId: string
  planId: string
  stageId: string
  state: string
  executionState: string
  createdAt: number
}
export function workTaskKey(task: WorkTask): string {
  const k = task.snapshot.key
  return [k.instanceId, k.workspaceId, k.spaceId, k.taskId].join('/')
}

export interface WorkConnection {
  connectionId: string
  authEpoch: string
  rootUrl: string
  accountId: string
  state: string
  lastError: string
  syncedAt: number
  scopes: string[]
  capabilities?: { capabilities: string[] }
  spaces: { spaceId: string; workspaceId: string; name: string; scopes: string[] }[]
}
export interface WorkAuthorization {
  userCode: string
  verificationUri: string
  verificationUriComplete: string
  expiresAt: number
  interval: number
}

export interface WorkProjectBinding {
  remoteProjectId: string
  localProject: string
}
export interface RemoteWorkInput {
  title: string; description: string; priority: number; projectId: string
}
export interface WorkPolicy {
  research: boolean; execute: boolean; finalAction: boolean
  mode: 'before_submit' | 'after_execution' | 'auto' | ''
  expiresAt: number; maxConcurrent: number; dailyTokens: number; preparationTokens: number
  taskIds: string[] | null; projectId: string; capabilities: string[] | null
  publication?: { directory: string; directoryIdentity?: string; filename: string; fullGoal: boolean }
}
export interface WorkOverviewCounts {
  needsAttention: number; inProgress: number; todo: number; completed: number; syncIssues: number; pendingReviews: number
}
export interface WorkAttentionItem {
  kind: 'delivery_acceptance' | 'submit_approval' | 'run_failed' | 'sync_error' | 'policy_expiring' | string
  connectionId?: string; spaceId?: string; taskKey?: string; requestId?: string; title: string; detail?: string; updatedAt?: number
}
export interface WorkTaskSignal {
  bucket: 'attention' | 'in_progress' | 'todo' | 'done' | string
  runState?: string; requestId?: string; hasDraft?: boolean; hasResearch?: boolean; needsDecision?: boolean; syncPending?: boolean
  eligibilityReason?: string; error?: string; updatedAt?: number
}
export interface WorkSpaceStatus {
  connectionId: string; workspaceId: string; spaceId: string; spaceName: string
  configured: boolean; research: boolean; execute: boolean; finalAction: boolean
  expired: boolean; expiringSoon: boolean; expiresAt?: number; canAssist: boolean
}
export interface WorkOverview {
  counts: WorkOverviewCounts
  attention: WorkAttentionItem[]
  signals: Record<string, WorkTaskSignal>
  spaces: WorkSpaceStatus[]
}
export interface WorkRunSummary {
  requestId: string; connectionId: string; taskKey: string; title: string
  state: string; error: string; mode: string; updatedAt: number
}
export interface WorkRun {
  requestId: string; connectionId: string; taskKey: string; title: string
  state: string; error: string; mode: string; prepared: string
  deliveries: {
    delivery: {
      deliveryId: string; revision: number; summary: string
      scope: { fullGoal: boolean; objectives: string[] }
      steps: { title: string; outcome: string }[]
      verification: { status: string; summary: string; method: string }[]
      remaining: string[]
    }
    files: string[]; failure: string; syncState: string; attemptId: string
  }[]
  actions: {
    actionId: string; fingerprint: string; state: string; deliveryId: string; deliveryRevision: number
    intent: { accountId: string; deviceId: string; directory: string; filename: string; content: string; sha256: string; expiresAt: number; inputRevision: string; attemptId: string }
    receipt?: { filename: string; sha256: string; method: string; size: number }
  }[]
  sync: { eventId: string; kind: string; state: string; error: string; attempts: number; nextAt: number }[]
}
export interface WorkResearch {
  brief: string; state: string; inputRevision: string; modelVersion: string
  reservedTokens: number; createdAt: number; expiresAt: number
}

export class ApiError extends Error {
  readonly status: number
  /** Machine-readable refusal code (X-OpenPanda-Error), when the server sent one. */
  readonly code?: string
  /** True when a 401 came from the per-device LAN gate rather than a bad panel token. */
  readonly deviceAuthRequired: boolean
  constructor(status: number, message: string, code?: string, deviceAuthRequired = false) {
    super(message)
    this.status = status
    this.deviceAuthRequired = deviceAuthRequired
    this.code = code
  }
}

// HTTP header values are restricted to ISO-8859-1 (a ByteString). A token
// carrying any higher code point — a Chinese character pasted out of a chat
// message, a full-width space — makes every fetch() throw before the request
// leaves the browser ("Failed to read the 'headers' property … non
// ISO-8859-1 code point"). Because the token is persisted, one bad paste
// breaks the whole console across reloads with no way back to the token gate.
// Reject it at both ends: never store one, and drop one already in storage.
export function isHeaderSafeToken(token: string): boolean {
  return /^[\x20-\x7e]*$/.test(token)
}

export function getToken(): string {
  try {
    return localStorage.getItem(TOKEN_KEY) ?? ''
  } catch {
    return ''
  }
}

export function setToken(token: string): void {
  if (!isHeaderSafeToken(token)) {
    // A connect link can carry anything after `?token=`, including a value
    // this browser could never put in a header. Refusing that token must not
    // take the working sign-in down with it: drop the new one, keep the one
    // already stored. `currentToken` still evicts a bad token found *in
    // storage* — that is the only case where clearing is the fix.
    return
  }
  try {
    localStorage.setItem(TOKEN_KEY, token)
  } catch {
    // storage unavailable — token lasts only for this session
  }
  sessionToken = token
}

export function clearToken(): void {
  sessionToken = ''
  try {
    localStorage.removeItem(TOKEN_KEY)
  } catch {
    // ignore
  }
}

export function getDeviceToken(): string {
  try {
    return localStorage.getItem(DEVICE_TOKEN_KEY) ?? ''
  } catch {
    return ''
  }
}

export function setDeviceToken(token: string): void {
  if (!isHeaderSafeToken(token)) return
  try {
    localStorage.setItem(DEVICE_TOKEN_KEY, token)
  } catch {
    // storage unavailable — the token lasts only for this page session
  }
  sessionDeviceToken = token
}

export function clearDeviceToken(): void {
  sessionDeviceToken = ''
  try {
    localStorage.removeItem(DEVICE_TOKEN_KEY)
  } catch {
    // ignore
  }
}

let sessionDeviceToken = ''

/** Device session token for a LAN-exposed panel, sent as X-Device-Token. */
export function currentDeviceToken(): string {
  const token = getDeviceToken() || sessionDeviceToken
  if (token && !isHeaderSafeToken(token)) {
    clearDeviceToken()
    return ''
  }
  return token
}

// Session fallback when localStorage is unavailable (private mode).
let sessionToken = ''

/** The token for the current session — localStorage or the session fallback.
 *  Sent in the `Authorization: Bearer <token>` header by fetches and SSE. */
export function currentToken(): string {
  const token = getToken() || sessionToken
  if (token && !isHeaderSafeToken(token)) {
    // A token the browser cannot put in a header is worse than no token:
    // every request throws, and the token gate never shows. Clear it so the
    // next render falls back to the login screen.
    clearToken()
    return ''
  }
  return token
}

// Auto-login: `panda web` / `/web` open the browser at /?token=… so no
// manual paste is needed. Consume it once — store the token, then strip it
// from the address bar so it does not linger in history or get re-shared
// accidentally when copying the URL. The guard keeps this module importable
// outside a browser (the node-based unit tests).
if (typeof location !== 'undefined') {
  const urlToken = new URLSearchParams(location.search).get('token')
  if (urlToken) {
    setToken(urlToken)
    try {
      history.replaceState(null, '', location.pathname + location.hash)
    } catch {
      // history unavailable (some embedded contexts) — the token is stored,
      // the URL cleanup is best-effort.
    }
  }
}

/** A 401 from the per-device LAN gate carries X-OpenPanda-Device-Auth:
 *  required and must NOT evict the panel token: the console keeps the panel
 *  credential and asks for a device pairing instead. */
function unauthorizedFailure(res: Response, text: string): { clear: boolean; err: ApiError } {
  const deviceAuth = res.status === 401 && res.headers.get('X-OpenPanda-Device-Auth') === 'required'
  return {
    clear: res.status === 401 && !deviceAuth,
    err: new ApiError(res.status, text || res.statusText, res.headers.get('X-OpenPanda-Error') || undefined, deviceAuth),
  }
}

const unauthorizedListeners = new Set<() => void>()

function isAbortOrTimeout(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false
  const name = (err as { name?: unknown }).name
  return name === 'AbortError' || name === 'TimeoutError'
}

function combineSignals(timeoutMs: number, caller?: AbortSignal): AbortSignal | undefined {
  if (timeoutMs <= 0) return caller
  const timeout = AbortSignal.timeout(timeoutMs)
  if (!caller) return timeout
  if (typeof AbortSignal.any === 'function') return AbortSignal.any([caller, timeout])
  return caller.aborted ? caller : timeout
}

/** Multipart variant of request(): the browser sets the boundary, so no
 *  Content-Type is set by hand. No retry — a streamed body cannot be re-read. */
async function upload<T>(
  method: string,
  path: string,
  body: FormData,
  opts?: { timeoutMs?: number; signal?: AbortSignal },
): Promise<T> {
  const headers: Record<string, string> = {}
  const token = currentToken()
  if (token) headers.Authorization = `Bearer ${token}`
  const devToken = currentDeviceToken()
  if (devToken) headers['X-Device-Token'] = devToken

  const res = await fetch(path, {
    method,
    headers,
    body,
    signal: combineSignals(opts?.timeoutMs ?? 120_000, opts?.signal),
  })
  if (!res.ok) {
    const failure = unauthorizedFailure(res, await res.text().catch(() => ''))
    if (failure.clear) {
      clearToken()
      unauthorizedListeners.forEach((fn) => fn())
    }
    throw failure.err
  }
  return (await res.json()) as T
}

export interface SessionUploadedFile {
  name: string
  /** Absolute — what /api/fs/read accepts. */
  path: string
  /** What the composer inserts: a work-path relative (or absolute) path the
   *  fs endpoints resolve, computed by the server. */
  mention: string
  size: number
}

export interface SessionUploadResult {
  files: SessionUploadedFile[]
}

export function onUnauthorized(fn: () => void): () => void {
  unauthorizedListeners.add(fn)
  return () => unauthorizedListeners.delete(fn)
}

async function request<T>(
  method: string,
  path: string,
  body?: unknown,
  opts?: { timeoutMs?: number; headers?: Record<string, string>; signal?: AbortSignal },
): Promise<T> {
  const headers: Record<string, string> = { ...opts?.headers }
  const token = currentToken()
  if (token) headers.Authorization = `Bearer ${token}`
  const devToken = currentDeviceToken()
  if (devToken) headers['X-Device-Token'] = devToken
  if (body !== undefined) headers['Content-Type'] = 'application/json'

  const isGet = method.toUpperCase() === 'GET'
  const maxAttempts = isGet ? 3 : 1
  // 0 (or a negative) means "no deadline": a modal OS window is open on the
  // other end and the answer arrives when the user makes up their mind.
  const timeoutMs = opts?.timeoutMs ?? 60_000
  let lastErr: unknown

  for (let attempt = 1; attempt <= maxAttempts; attempt++) {
    try {
      const res = await fetch(path, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: combineSignals(timeoutMs, opts?.signal),
      })
      if (!res.ok) {
        const failure = unauthorizedFailure(res, await res.text().catch(() => ''))
        if (failure.clear) {
          clearToken()
          unauthorizedListeners.forEach((fn) => fn())
        }
        throw failure.err
      }
      return (await res.json()) as T
    } catch (err) {
      lastErr = err
      // Fail fast on client errors (4xx), timeouts, caller aborts, or non-retryable requests
      if ((err instanceof ApiError && err.status < 500) || isAbortOrTimeout(err) || opts?.signal?.aborted) {
        throw err
      }
      if (attempt < maxAttempts) {
        await new Promise((resolve) => setTimeout(resolve, attempt * 200))
        continue
      }
    }
  }
  throw lastErr
}

// requestText is request's text-body twin — patch previews and other raw
// payloads that are not JSON.
async function requestText(method: string, path: string): Promise<string> {
  const headers: Record<string, string> = {}
  const token = currentToken()
  if (token) headers.Authorization = `Bearer ${token}`
  const devToken = currentDeviceToken()
  if (devToken) headers['X-Device-Token'] = devToken
  const res = await fetch(path, { method, headers, signal: AbortSignal.timeout(60_000) })
  if (!res.ok) {
    const failure = unauthorizedFailure(res, await res.text().catch(() => ''))
    if (failure.clear) {
      clearToken()
      unauthorizedListeners.forEach((fn) => fn())
    }
    throw failure.err
  }
  return res.text()
}

// ---- Wire types (mirror webui/panel JSON) ----

/** Self-evolution patch set as GET /api/selfevo/{id} returns it. */
export interface SelfEvoSet {
  id: string
  state: string
  title: string
  base: string
  version: string
  producer: string
  files: string[]
  critical: boolean
  critical_paths?: string[]
  gate_ok: boolean
}

export interface TaskEvent {
  /** The task_events row id. It is the cursor an incremental read resumes
   *  from, so a page already showing a timeline asks only for what is new.
   *  Absent from an older panel's payload. */
  id?: number
  ts: number
  type: string
  data: string
}

// — Decision-orbit wire types. Mirrors the Go taskJSON additions in
// webui/panel/panel.go. Every field is optional so old task payloads paint
// without crashing; the orbit degrades gracefully to a hidden/collapsed
// placeholder when traces are empty.

export type TraceKind =
  | 'classify_result'
  | 'route_decision'
  | 'delegation_hop'
  | 'exec_agent_start'
  | 'supervision_round'
  | 'tier2_triggered'
  | 'plan_stage_changed'
  | 'plan_intervention'
  | 'plan_adjustment_read'
  | 'artifact_transfer'
  // Live-narrative set streamed alongside the orbit tracks (panel events.go):
  // agent-level activity — the work happening *inside* a phase.
  | 'agent_event'
  | 'progress'
  | 'agent_usage'
  | 'agent_fallback'
  | 'agent_switch'
  | 'adapter_execution_profile'
  | 'harness_attempt_result'
  | 'judge_start'
  | 'supervise'
  | 'result'

export interface ScoreBreakdown {
  resource_efficiency: number
  user_priority?: number
  scheduler_tier: number
  wait_time: number
  project_residence?: number
  link_latency?: number
  reputation?: number
  // heartbeat_age is the wire-contract age in seconds: 0 = brand-new
  // heartbeat, higher = stale. heartbeat_freshness is the internal (0,1]
  // weight used by routing; both are populated so the orbit can show either
  // a friendly age label ("12s ago") or a fitness bar.
  heartbeat_age?: number
  heartbeat_freshness?: number
  local_bonus?: number
  total: number
}

export interface ScoredCandidate {
  node_id: string
  node_name?: string
  // total_score is the flat numeric ranking (docs/design/routing-and-scheduling.md); consumers
  // that want the "why" read score_breakdown.*. Both are populated on the wire.
  total_score: number
  score_breakdown: ScoreBreakdown
}

export interface TraceEvent {
  id: number
  ts: number
  /** TraceKind for stream frames; last_event stamps may carry ANY event
   *  type (submit/queue/session_summary…) — the `(string & {})` union arm
   *  keeps the kind autocomplete while admitting arbitrary rows. */
  type: TraceKind | (string & {})
  task_id?: string
  data?: any
  data_raw?: string
}

export interface PlanMeta {
  plan_id?: string
  stage_id?: string
  stage_count?: number
  stage_labels?: string[]
  needs?: string
  output_artifact?: string
}

// delegationHop is a single leg of a task's trip. hop=1 is the originator →
// first executor leg. accepted=true means the TO node wrote back an
// acknowledgement event; if only the outbound leg is present the hop was
// attempted but never confirmed. via = "route" | "direct" | "retarget".
export interface DelegationHop {
  hop: number
  from_node: string
  to_node: string
  via?: 'route' | 'direct' | 'retarget'
  accepted: boolean
  ts: number
}

// supervision rolls up the latest supervision_round event so UI badges can
// show "Round 1 / 5" without re-scanning traces. latest_verdict is absent
// until the first round completes (typically "done" | "continue").
export interface Supervision {
  round: number
  budget: number
  latest_verdict?: string
}

// tier2Op is one irreversible operation the defense layer flagged. Users
// review these in the approval dock before clicking Approve.
export interface Tier2Op {
  op: string
  target?: string
  risk: 'high' | 'medium' | 'low' | string
}

// Stall detection mirrors the CLI watcher's rules (cmd/panda/repl_watch.go):
// a task in a state that should still move on its own, whose row has not been
// touched past its own bound, is stalled — no scheduler is consuming it, its
// executor went silent, or no monitor is expiring it. The console must show
// that instead of letting the card sit forever.
export const STALL_QUEUED_MS = 10 * 60 * 1000
export const STALL_ACTIVE_MS = 25 * 60 * 1000

export function isTaskStalled(task: Task, now = Date.now()): boolean {
  const updated = task.updated_at ? Date.parse(task.updated_at) : 0
  if (!updated) return false
  const age = now - updated
  switch (task.state) {
    case 'submitted':
      // An unreleased plan stage waits on its dependency graph by design —
      // the plan sweep owns that wait and propagates failures.
      if (task.plan_meta?.plan_id) return false
      return age > STALL_QUEUED_MS
    case 'queued':
      return age > STALL_QUEUED_MS
    case 'dispatched':
    case 'waiting_context':
    case 'running':
      // Lease renewals bump updated_at every lease/3 (~7min at the default),
      // so a row frozen this long means the executor is gone and nothing
      // expired the task.
      return age > STALL_ACTIVE_MS
    default:
      return false
  }
}

/** One sub-agent reference inside a parent task's detail payload. */
export interface TaskChild {
  id: string
  state: string
  title?: string
  isolate?: boolean
  scope_paths?: string[]
}

export interface Task {
  operation_id?: string
  dispatch_order?: number
  dispatch_open?: boolean
  executing?: boolean
  /** Adapter or native capability actually invoked in the current attempt. */
  call_name?: string
  blocked_by?: string
  work_source?: { connectionId: string; taskKey: string; requestId: string }
  id: string
  parent_id: string
  /** Sub-agent generation inside a delegation tree: 1 = direct child,
      2 = grandchild, ... Absent (0) for root/standalone tasks. */
  spawn_depth?: number
  project: string
  title: string
  state: string
  owner: string
  attempt_id: string
  intent?: string
  spec?: string
  result?: string
  /** Bounded report from the current attempt on session-list rows. */
  delivery_excerpt?: string
  /** Paths the run reported touching, from the runner's workdir snapshot.
   *  Present on list rows too (brief reads blank `result` but keep this), and
   *  the only change signal a thread in a non-git folder gets. */
  files_changed?: string[]
  /** What the run could establish about those paths without version control:
   *  a created file carries its line count, an edit or a deletion only its
   *  kind (there is no "before" content left to count). */
  files_stat?: { path: string; kind: string; lines?: number }[]
  /** The delivery contract's verdict (verified|failed|partial|skipped), empty
   *  when the task carried no acceptance checks. The report fold reads it. */
  verification?: string
  risk?: string
  /** The adapter that ran (or is running) this task, bare of its extension
   *  ("claude_code"). Present on list rows as well as the detail, so a light
   *  row can name the employee without dragging the task's traces along. */
  agent?: string
  /** The agent's newest request-scoped context reading: prompt tokens of its
   *  latest model call, the model id that served it, and the window the
   *  catalogue resolves for that id (0 = unknown). The rail and the dock
   *  print these instead of the entry model's own turn — the working agent
   *  is the one with a window to fill. Absent on rows that never ran an
   *  adapter, or whose CLI reports no per-request usage. */
  context_tokens?: number
  context_model?: string
  context_window?: number
  /** The capability set the task was routed with, `agent:<name>` included
   *  when the submitter pinned one. The dispatch card reads it to name the
   *  employee a job was given to when the trace never got an
   *  `exec_agent_start` (a route failure, a task cancelled while queued). */
  requires?: string[]
  // Queue redesign fields: the board sorts by seq (drag order) then
  // priority, and jumps into session_id when set.
  priority?: 'high' | 'normal' | 'low'
  seq?: number
  session_id?: string
  resource_keys?: string[]
  scheduled?: boolean
  /** Set only on state=review: what approving the task would do —
   *  accept_work (work already produced, approve accepts it as done),
   *  resume_execution (parked before running, approve re-runs it), or
   *  needs_changed_input (approve alone cannot help). */
  approval_disposition?: 'accept_work' | 'resume_execution' | 'needs_changed_input'
  /** Review rows only: the server's classification of why the task parked.
   *  `model_config` means the endpoint refused the agent's own model id (or
   *  login) — a re-run and a reworded prompt both fail the same way, so the
   *  card names that agent's configuration instead of asking for new input.
   *  Empty for every other park; callers fall back to the disposition. */
  review_cause?: 'authentication_required' | 'stagnation' | 'model_config' | 'rate_limited' | 'input_rejected' | 'provider_error' | ''
  /** Latest review failure, redacted on the server and available on brief rows. */
  review_reason?: string
  /** Explicit re-execution is available; this never accepts failed work. */
  retry_available?: boolean
  install_agent?: string
  needs_followup?: boolean
  /** Review rows only: approving cannot succeed because the MAX-objective
   *  evidence gate has no assessments to check (the reviewing model answered
   *  without a usable verdict). The card offers a re-review instead — the same
   *  stored work, judged again. */
  needs_rejudge?: boolean
  /** Review rows only: the clarification the agent parked on, and the
   *  bounded option set as a ClarifySpec JSON string when it offered one.
   *  Computed server-side so the client never parses the whole result JSON
   *  (which also carries the run's stdout) to find them. */
  question?: string
  question_spec?: string
  /** Same-tree parallelism declaration: the project-relative lanes this
   *  task claims (disjoint siblings run simultaneously), or — when isolate
   *  is set — a private copy whose changes merge back on completion. */
  scope_paths?: string[]
  isolate?: boolean
  /** chain[0] — the device that FIRST created this task: this node's id for
      locally submitted rows (sub-agents inherit the parent's chain), the
      delegator's id for rows that arrived over the wire. Empty on legacy
      rows predating the chain column. */
  origin_node?: string
  /** True when origin_node names this console's own node. */
  origin_local?: boolean
  /** WorkDir is the submitter's pin (a session worktree); ExecWorkDir is where
   *  the run actually happened. The detail card shows the latter — a finished
   *  row should be locatable on the machine that ran it. */
  work_dir?: string
  exec_work_dir?: string
  /** Spawned sub-agents (getTask only): the tree a parent is orchestrating,
   *  with each child's live state and its own parallel mode. */
  children?: TaskChild[]
  created_at: string
  updated_at: string
  events?: TaskEvent[]

  /** The task's newest event row, clipped — stamped by listTasks/getTask so
   *  the live line says what a mid-flight task is doing on first paint,
   *  before the SSE trace stream's first frame lands. */
  last_event?: TraceEvent
  // Decision-orbit visibility (docs/design/routing-and-scheduling.md). All optional.
  traces?: TraceEvent[]
  // extended visibility: structured delegation hops with per-hop
  // confirmation + round counters + tier-2 operation rollups.
  delegation_chain?: DelegationHop[]
  plan_meta?: PlanMeta
  supervision?: Supervision
  tier2_ops?: Tier2Op[]
}

/** One probed agent CLI (GET /api/agents): install state + version + install guidance. */
export interface AgentInfo {
  name: string
  display_name?: string
  binary: string
  installed: boolean
  path?: string
  version?: string
  install_hint?: string
  install_url?: string
  /** What this agent is good at, from the registry's own defaults. The team
   *  picker reads these as the person's role. */
  best_at?: string[]
  /** Routing cost tier ("low" … "high") — how expensive this hire is. */
  cost_tier?: string
}

export type AgentTestResult = {
  name: string
  ok: boolean
  path?: string
  version?: string
  error?: string
  installed?: boolean
  running?: boolean
  ready?: boolean
  readiness?: string
}

export type CreateTaskResult = {
  task_id: string
  session_id: string
  state: string
  /** Advisory when the task queued into a store no live consumer drains —
   *  parked work, not dispatch. Server-localized; empty when fine. */
  warning?: string
}

export type TaskMessageResult = {
  task_id: string
  /** "interrupted" — a live round was aborted and the text leads the next
   *  one; "queued" — the note waits for the next round (or the first run). */
  status: 'queued' | 'interrupted' | string
  /** No consumer drains this store — the note is durable but nobody reads
   *  it until a daemon or console picks the queue up. Server-localized. */
  warning?: string
}

/** One board entry under the task's own scope: a queued user note, a steer,
 *  or a sibling-task message the agent could read at a round boundary. */
export interface TaskBoardMessage {
  scope: string
  sender: string
  rcpt: string
  sender_seq: number
  sender_label: string
  /** status = advisory note, report = structured summary, steer = user inject,
   *  artifact_ref = produced-file pointer. */
  grade: 'status' | 'report' | 'steer' | 'artifact_ref' | string
  body: string
  sent_at: number
  recv_at: number
  /** When the task's round loop folded this note into its prompt; 0 = still
   *  waiting. recv_at cannot answer that (it is stamped on arrival), so this
   *  is the only field that separates "queued" from "read". */
  consumed_at?: number
}

/** One row of the composer's pending strip — a note typed mid-turn that no
 *  round has folded yet. Board note keys are local to their `task_id`. */
export interface SessionNote {
  key: string
  task_id?: string
  text: string
  attachments?: string[]
  /** queue = waits for the next round; inject = leads it. */
  mode: 'queue' | 'inject' | string
  at: number
  /** True for a board row (durable across reloads and restarts). */
  durable?: boolean
}

function sessionNotePath(id: string, key: string, taskID?: string, suffix = ''): string {
  const path = `/api/sessions/${encodeURIComponent(id)}/notes/${encodeURIComponent(key)}${suffix}`
  return taskID ? `${path}?task_id=${encodeURIComponent(taskID)}` : path
}

/** Outcome of an edit/drop/promote on a pending note. `warning` carries the
 *  server's caveat when an inject could not abort (another process runs the
 *  round), so the surface never claims a cut it did not make. */
export interface NoteResult {
  key: string
  task_id?: string
  status: 'edited' | 'dropped' | 'queued' | 'interrupted' | string
  warning?: string
}

export interface ApprovalOperation {
  operation_id: string
  task_id: string
  status: 'running' | 'done' | 'review' | 'failed' | 'cancelled' | 'expired' | string
  error?: string
}

export type ApprovalResult =
  | { id: string; status: 'done' }
  | ApprovalOperation

export interface AskResult {
  kind: 'answer' | 'task' | 'plan'
  answer?: string
  task_id?: string
  /** A plan classification: the plan row the turn started, its goal and the
   *  stages it released. The transcript renders the plan card from the ref. */
  plan_id?: string
  plan_goal?: string
  plan_stages?: string[]
  task_state?: string
  ok?: boolean
  stdout?: string
  stderr?: string
  exit_code?: number
  /** Execution attribution: the agent harness that ran the task, the node it
   *  ran on, the model it used, and whether panda injected that model. */
  agent?: string
  model?: string
  injected?: boolean
  executor?: string
  /** The entry model that served the ask's own classify/answer calls. */
  entry_model?: string
  /** Compact, privacy-safe attribution for why this answer was produced. */
  intelligence?: TurnIntelligence
  /** LLM-generated summary of the task outcome. Filled by SummarizeResult
   *  after every inline task so the UI shows a human-readable summary
   *  instead of raw stdout/stderr. */
  report?: string
  /** Chain of thought / reasoning accumulated during the turn. */
  thought?: string
  /** Billed total (input + output) the entry model consumed for this turn. */
  tokens?: number
  /** Approval flow: a parked tier-2 task asks for a foreground decision;
   *  denied marks a standing remembered "no" that answered first; a set
   *  consent_scope (session|project) names the remembered scope that supplied
   *  consent without prompting. */
  needs_approval?: boolean
  approval?: AskApproval
  denied?: boolean
  consent_scope?: 'session' | 'project' | string
  /** Non-fatal advisory from the engine — e.g. the work was queued but no
   *  live consumer drains this store, so the receipt is parked work, not
   *  dispatch. Rendered verbatim (server-localized). */
  warning?: string
  /** A pre-execution question the non-stream ask path could not answer
   *  inline; the streaming session path delivers the same shape on the
   *  `question` SSE event instead. */
  needs_clarification?: boolean
  clarification?: ClarifySpec
}

/** The pre-execution question round: optional plan prose plus up to four
 *  bounded questions. Mirrors entry.ClarifySpec on the server. */
export interface ClarifySpec {
  plan?: string
  questions: ClarifyQuestion[]
}

export interface ClarifyQuestion {
  id: string
  header: string
  question: string
  options: ClarifyOption[]
  multi_select?: boolean
  recommended?: string
}

export interface ClarifyOption {
  label: string
  description?: string
  /** Optional markdown sample of what this option produces; single-select
   *  only. */
  preview?: string
}

/** One question's answer, sent to POST /api/sessions/{id}/clarify. */
export interface ClarifyAnswer {
  id: string
  selected?: string[]
  other?: string
}

/** The parked tier-2 request inside an ask result — what it is, and the
 *  remember scope the approval card should preselect. */
export interface AskApproval {
  task_id: string
  title: string
  reason?: string
  project?: string
  scope: ApprovalScope
}

/** Where a "remember this answer" lands: once = this action only, session =
 *  this chat, project = every session of the project (persisted). */
export type ApprovalScope = 'once' | 'session' | 'project'

/** GET /api/sessions/{id}/approval — the policy the session's next tier-2
 *  gate will apply: resolved mode, the preselected remember scope, and any
 *  standing remembered decision (and which bucket it lives in). */
export interface SessionApprovalState {
  mode: 'never' | 'on-request' | 'always' | string
  scope: ApprovalScope
  decision?: 'approve' | 'deny' | ''
  decision_scope?: '' | 'session' | 'project' | string
  project?: string
}

export interface ChooseDirectoryResult {
  path?: string
  canceled?: boolean
  /** Older panels emit the British spelling; accept either. */
  cancelled?: boolean
  /** This request cannot be served by a native chooser — the panel is being
   *  viewed from another device, or the host has no desktop shell. The
   *  console opens its own in-page browser instead of waiting. */
  unsupported?: boolean
  error?: string
}

/** The console's node-wide preferences (GET /api/prefs). */
export interface Prefs {
  /** Starred directories, most recently starred first. */
  favorites: string[]
}

export interface DirectoryListing {
  current: string
  parent: string
  separator: string
  /** An empty folder answers `[]`; a panel built before that fix answered
   *  `null`, so readers must tolerate it (the picker filters this list the
   *  moment it arrives). */
  directories: { name: string; path: string }[] | null
}

/** GET /api/update — the self-update pipeline status snapshot. */
export interface UpdateStatus {
  downloaded_bytes?: number
  total_bytes?: number
  stage: 'idle' | 'checking' | 'available' | 'downloading' | 'staged' | 'applying' | 'done' | 'error'
  current: string
  /** The running build's release codename (e.g. "Periapsis"), when known. */
  current_codename?: string
  latest?: string
  /** The pending release's codename, parsed from the GitHub release title. */
  latest_codename?: string
  /** Changelog digest of the latest release (present once a check found one). */
  notes?: string
  available: boolean
  idle: boolean
  error?: string
  /** True when the update loop has backed off to idle for this run due to
   *  a transient upstream error (GitHub 403/rate limit, network offline).
   *  The UI shows a soft "updates paused" banner in this case. */
  degraded?: boolean
}

/** Renders a release for humans: "v0.0.9 Periapsis" when the codename is
 *  known, bare "v0.0.9" when it is not. Empty version renders as-is so a
 *  not-yet-checked status never shows a dangling "v". */
export function displayVersion(version?: string, codename?: string): string {
  if (!version) return ''
  return 'v' + version + (codename ? ' ' + codename : '')
}

/** One agent declared on a node's capability card (GET /api/nodes). */
export interface NodeAgentDetail {
  capabilities?: string[]
  best_at?: string[]
  not_for?: string[]
  cost_tier?: string
  tier?: number
}

/** One decoded ledger directory row — the full capability card. */
export interface NodeInfo {
  id: string
  name: string
  status: string
  node_kind: 'physical' | 'vm' | string
  node_identity?: string
  is_local?: boolean
  running: boolean
  chip?: string
  last_seen: string
  scheduler_tier: number
  abilities: string[]
  native_ids?: string[]
  agents?: Record<string, NodeAgentDetail>
  capacity: { execution_protocol?: number; cpu_cores: number; ram_gb: number; max_concurrent_tasks: number; current_tasks: number; queued_tasks?: number }
  resource_profile?: { cpu: number; ram_gb: number; gpu_vram_gb: number; duration_hint: string }
  /** Fleet observability: advertised software version (empty until a
   *  new-protocol peer speaks), and this node's measured edge toward the
   *  peer — transport kind ("ws"/"udp") and ping RTT in ms. Absent for
   *  the local row and peers only reachable via gossip. */
  ver?: string
  rtt_ms?: number
  transport?: string
  /** Trust-zone tier pinned on the row (experimental): absent/"mesh" is the
   *  default fleet-wide trust; guarded/open mark a zoned peer. */
  trust?: string
  /** Machine facts advertised by the node itself (v50): the system it runs
   *  ("darwin"/"windows"/"linux") and its form factor ("laptop"/"desktop"/
   *  "mini"/"server"/"vm"). Empty on a peer that predates the fields. */
  os?: string
  form_factor?: string
  /** Link-state advertisement: the peer ids this row holds a live connection
   *  to, plus the measured RTT / transport for those edges. The workspace
   *  topology draws one edge per entry. */
  neighbors?: string[]
  link_metrics?: Record<string, number>
  link_kinds?: Record<string, string>
}

/** GET /api/self — this machine's device profile (+ its ledger card),
 *  plus the running version and a projection of the updater's live status.
 *  `update` is omitted entirely when the node runs without an updater
 *  (e.g. some dev or daemon-only binaries). */
export interface SelfInfo {
  hostname: string
  os: string
  arch: string
  chip?: string
  cpu_cores: number
  ram_gb?: number
  node_name?: string
  node_id?: string
  node_kind?: 'physical' | 'vm' | string
  node_identity?: string
  node_running: boolean
  /** This machine's form factor as the node probed it ("laptop"/"desktop"/
   *  "mini"/"server"/"vm"); empty when no probe answered. */
  form_factor?: string
  node?: NodeInfo
  version: string
  codename?: string
  update?: UpdateStatus
  /** Release line's ship date ("2026-10-15"), empty on ad-hoc builds. */
  release_date?: string
  /** Mesh counters published by the process that owns this node's row.
   *  Absent when no owner has published a snapshot — the console says so
   *  instead of painting zeros. */
  mesh?: MeshInfo
}

/** The eleven monotonic mesh counters (internal/core/meshmetrics.go). Rates
 *  are the caller's subtraction between two polls. */
export interface MeshCounters {
  transit_bytes_tx: number
  transit_bytes_rx: number
  transit_relayed: number
  transit_refused: number
  dir_rows_in: number
  dir_rows_out: number
  dir_pulls: number
  punch_attempts: number
  punch_success: number
  dial_check_ok: number
  dial_check_fail: number
}

/** One run of the mesh owner. `epoch` changes when the owner restarts, which
 *  is what separates "counters restarted from zero" from "traffic stopped";
 *  `stale` is true once the snapshot has not been refreshed for a while, so a
 *  stopped owner does not read as a healthy idle mesh. */
export interface MeshInfo {
  epoch: string
  pid: number
  started_at: number
  observed_at: number
  stale: boolean
  counters: MeshCounters
  previous?: MeshPrevious
}

/** Final counters of the run before the current one, kept by the owner so a
 *  restart does not erase what came before it. */
export interface MeshPrevious {
  epoch: string
  started_at: number
  observed_at: number
  counters: MeshCounters
}

/** One day of activity from GET /api/stats. Days with no activity are not
 *  sent at all; `models` splits that day's tokens by model and is absent on
 *  days whose calls reported no usage. */
export interface StatsDay {
  date: string
  sessions: number
  messages: number
  tasks: number
  tokens: number
  models?: Record<string, number>
}

/** GET /api/stats — the profile page's usage rollup. `daily` is chronological
 *  and sparse (active days only). */
export interface StatsInfo {
  sessions: number
  messages: number
  tasks: number
  tokens: number
  active_days: number
  total_days: number
  /** Busiest hour of the day, 0–23; null on a node that has never worked. */
  peak_hour: number | null
  /** All-time top model by tokens, falling back to the configured model. */
  favorite_model?: string
  first_day?: string
  last_day?: string
  daily: StatsDay[]
}

/** — Capability card (stage 6): GET /api/card's parsed form mirrors
 * ledger.Card on the wire (snake_case). native/manual are lists, agents a
 * name-keyed record; tier is 1 (reversible) or 2 (irreversible/needs auth). */
export interface CardNative {
  id: string
  command: string
  args?: string[]
  tier: number
  description?: string
}

export interface CardAgent {
  adapter: string
  install_check?: string
  /** argv template generic.py expands — {prompt} placeholder, plus {stdin},
   *  {cwd}, {resume} and {max_turns}. Set only for agents wired through the
   *  generic adapter. */
  command?: string
  capabilities?: string[]
  best_at?: string[]
  not_for?: string[]
  cost_tier?: string
  tier: number
}

export interface CardManual {
  id: string
  notify: string
}

export interface CapabilityCard {
  device: string
  resource_class: string
  node_kind?: string
  node_identity?: string
  chip?: string
  native?: CardNative[]
  agents?: Record<string, CardAgent>
  manual?: CardManual[]
}

/** GET /api/card — parsed card + raw YAML + path (the raw editor's text). */
export interface CardFile {
  path: string
  raw: string
  card: CapabilityCard
}

/** POST /api/nodes/add — what `panda nodes add` prints, structured: the
 * join guide for the other machine (steps + install command + where the
 * shared secret lives) plus whether the peer was dialed live. The secret
 * itself is never on the wire — only the file it lives in. */
export interface NodesAddResult {
  addr: string
  added: boolean
  /** True when an existing dial-list entry was renamed or its tier changed. */
  updated?: boolean
  secret_generated: boolean
  dialed: boolean
  dial_error?: string
  cleartext_hint?: boolean
  config_path: string
  listen_addr: string
  invite_steps: string[]
  install_command: string
}

/** One configured network.peers entry, joined with the directory row its
 *  address resolves to when the daemon has seen that peer. */
export interface PeerEntry {
  addr: string
  trust: string
  node_id?: string
  name?: string
  status?: string
  online: boolean
  last_seen?: string
  offline_id?: string
}

/** GET /api/peers — the dial list the add-device card manages. HasSecret says
 *  whether the next add still needs a join guide (no shared secret yet). */
export interface PeersView {
  peers: PeerEntry[]
  listen_addr?: string
  has_secret: boolean
}

/** GET /api/pair — the Bluetooth-style pairing surface: inbound requests
 *  awaiting this operator's answer, devices the LAN heard recently, and
 *  the console's own outgoing sessions (the pair dialog polls these). */
export interface PairView {
  requests: PairRequest[]
  discovered: DiscoveredDevice[]
  outgoing: OutgoingPair[]
  /** Nodes already in this fleet that are online. A joined node is not a
   *  pairing candidate, so an empty discover list with linked > 0 means
   *  "already connected", not "nothing on the network". */
  linked: number
  /** This machine's own name and, where the mesh listener accepts connections
   *  from other machines, its LAN address — printed above the list so the
   *  operator can find it on the other screen and type it there when the
   *  beacon never arrives. Empty when the host has no non-loopback IPv4, or
   *  when the listener is loopback-bound and the address could not be dialed. */
  self_name: string
  self_addr: string
  /** Bare hosts of fleet nodes already online. A joined node still answers the
   *  sweep, so its row is labelled instead of offering a pairing it cannot
   *  complete. */
  linked_hosts: string[]
  /** Whether this node listens for LAN beacons: "on" | "off". A loopback node
   *  switches discovery off entirely — such a node can never fill
   *  `discovered`, and the list has to say so rather than report an empty
   *  LAN. */
  discovery?: string
  /** The config key that keeps discovery off, as the server spells it
   *  (`network.exposure_mode: loopback` for a loopback node). Absent while
   *  discovery is on. */
  discovery_cause?: string
}

/** One address an active LAN sweep found accepting TCP on the mesh port. */
export interface ScanCandidate {
  addr: string
}

/** POST /api/pair/scan — the fallback for access points that filter the
 *  discovery broadcast. Reachability only: identity still comes from the
 *  pairing handshake, so a hit is a candidate to dial, never a peer. */
export interface PairScanResult {
  port: number
  subnets: string[]
  candidates: ScanCandidate[]
  probed: number
  elapsed_ms: number
  truncated?: boolean
}

/** One inbound pairing request (a row in pair_sessions on the daemon). */
export interface PairRequest {
  id: string
  peer_name: string
  peer_addr: string
  code: string
  state: string
  expires_at: string
  /** Seconds left, measured by the daemon's clock. Present on every current
   *  build; optional only so a console can drive an older node, where the
   *  countdown falls back to parsing `expires_at` against the local clock. */
  expires_in?: number
}

/** One LAN-discovered device the pair button can target. */
export interface DiscoveredDevice {
  id: string
  addr: string
  verified: boolean
}

/** One console-initiated pairing session, polled until done/rejected. */
export interface OutgoingPair {
  session: string
  target: string
  addr: string
  code: string
  state: string // waiting | done | rejected | expired | error
  err?: string
}

/** POST /api/pair/initiate — the session + code to show while waiting. */
export interface DeviceSession {
  session_id: string
  label: string
  peer_addr: string
  user_agent: string
  created_at: number
  last_seen_at: number
  expires_at: number
  revoked_at: number
  revoked_reason: string
  revoked: boolean
}

export interface PairInitiated {
  session: string
  code: string
  target: string
  state: string
}

/** GET/POST /api/onboarding — the first-run wizard's persisted state. */
export interface OnboardingState {
  locale: string
  terms_accepted: boolean
  /** Revision of the accepted terms — MIT-era installs have
   *  terms_accepted without a version, so a license change re-shows the
   *  terms step. Compare against terms_version_current. */
  terms_version: number
  /** The revision this binary enforces. Comes from the server so the
   *  comparison can never drift from config.TermsVersionCurrent. */
  terms_version_current: number
  onboarded: boolean
  approval_mode: 'always' | 'on-request' | 'never'
  sandbox_mode?: 'off' | 'standard' | 'strict'
  autonomy_tempo?: 'off' | 'light' | 'balanced' | 'abundant'
  model_count?: number
  model_configured: boolean
}

export interface OnboardingPatch {
  locale?: string
  terms_accepted?: boolean
  onboarded?: boolean
  approval_mode?: 'always' | 'on-request' | 'never'
  sandbox_mode?: 'off' | 'standard' | 'strict'
  autonomy_tempo?: 'off' | 'light' | 'balanced'
}

export interface OnboardingAgentSummary {
  name: string
  display_name: string
}

export interface OnboardingContext {
  os: string
  arch: string
  model_name: string
  model_count: number
  installed_agents: OnboardingAgentSummary[]
  approval_mode: 'always' | 'on-request' | 'never'
  sandbox_mode: 'off' | 'standard' | 'strict'
  autonomy_tempo: 'off' | 'light' | 'balanced' | 'abundant'
}

export type InterviewFocus = 'intro' | 'routine' | 'preference'
export type InterviewChangeKind =
  | 'user_name'
  | 'panda_name'
  | 'about'
  | 'preference'
  | 'routine'
  | 'interest'
  | 'approval_mode'
  | 'sandbox_mode'
  | 'autonomy_tempo'
  | 'theme'
export interface InterviewChange {
  kind: InterviewChangeKind
  value: string
  origin?: 'confirmed' | 'inferred'
  reason?: string
}
export interface InterviewTurn {
  role: 'user' | 'assistant'
  content: string
}
export interface OnboardingInterviewResult {
  reply: string
  reasoning?: string
  changes: InterviewChange[]
  quick_replies?: string[]
  done?: boolean
}
export interface OnboardingStreamHandlers {
  onReasoning?(text: string): void
  onDelta?(text: string): void
  onPatch?(changes: InterviewChange[]): void
  onDone?(result: OnboardingInterviewResult): void
  onError?(message: string): void
}

/** Native CLI model selections and effective local execution limits. */
export interface ExecutionSettings {
  agent_models: Record<string, string[]> | null
  subagent_models: Record<string, string[]> | null
  max_concurrent: number
  agent_concurrency: Record<string, number> | null
  delegation: {
    enabled: boolean | null
    max_concurrent: number
    max_children: number
    fanout: number
    max_depth: number
  }
}

/** GET/PUT/PATCH /api/settings/app — the app policy groups (C1). */
export interface AppSettings {
  injection_model: 'auto' | 'always' | 'never'
  preferred_agents: string[]
  memory_limits: { user: number; memory: number; project: number }
  approval_mode: 'always' | 'on-request' | 'never'
  /** Agent tool face: minimal keeps each adapter's whitelist, extended reaches
   *  the agent's own skills, sub-agents and MCP servers. */
  tools_policy: 'minimal' | 'extended'
  /** The platform half is read-only: backend is the OS mechanism in effect
   *  (seatbelt|bwrap|"") and active is false when mode is configured but no
   *  backend exists. mode is the writable half — send it back as sandbox_mode. */
  sandbox?: { work_path: string; mode?: string; backend?: string; active?: boolean }
  /** Write half of sandbox.mode: off | standard | strict. Absent leaves the
   *  configured mode alone. The server re-installs the process-wide policy, so
   *  no restart is involved. */
  sandbox_mode?: string
}

/** Changes only the named policy fields. Each memory limit is independent. */
export type AppSettingsPatch = Partial<Omit<AppSettings, 'memory_limits' | 'sandbox'>> & {
  memory_limits?: Partial<AppSettings['memory_limits']>
}

/** One topics/*.md (or daily/*.md) file in GET /api/memory. */
export interface TopicFile {
  name: string
  content: string
  version?: string
}

export interface ProjectMemory {
  project: string
  content: string
  limit: number
  version: string
}

// ProjectDetail is a project as the console now sees it: metadata, how big its
// memory is, and whether it is the one currently entered. `projects` keeps the
// name-only array so callers that just want names do not have to change.
export interface ProjectDetail {
  name: string
  work_dir?: string
  description?: string
  created_at: string
  updated_at: string
  active: boolean
  memory_entries: number
  memory_chars: number
  sessions?: number
  /** Work filed under the project: state → count (queued/running/review/done/…).
   *  Absent on nodes whose panel predates the summary. */
  tasks?: Record<string, number>
  /** Per-project approval policy: '' mode inherits the global approval.mode;
   *  scope is where the approval card preselects its remember; decision is a
   *  remembered project-scope answer ('' | approve | deny). */
  approval_mode?: '' | 'never' | 'on-request' | 'always'
  approval_scope?: ApprovalScope
  approval_decision?: '' | 'approve' | 'deny'
}

export interface ProjectList {
  projects: string[]
  detail: ProjectDetail[]
  active: string
}

export interface HealthStatus {
  status: 'ok' | 'degraded'
  database: string
  uptime: string
  version: string
  timestamp: string
}

// ---- Endpoints ----

export const api = {
  workConnections(): Promise<WorkConnection[]> {
    return request('GET', '/api/work/connections')
  },
  connectWork(body: { connectionId: string; rootUrl: string; scopes?: string[] }): Promise<{ connection: WorkConnection; authorization: WorkAuthorization }> {
    return request('POST', '/api/work/connections', body)
  },
  syncWorkConnection(id: string): Promise<{ queued: boolean }> {
    return request('POST', `/api/work/connections/${encodeURIComponent(id)}/sync`)
  },
  disconnectWork(id: string): Promise<{ disconnected: boolean }> {
    return request('POST', `/api/work/connections/${encodeURIComponent(id)}/disconnect`)
  },
  workMembers(id: string, space: string): Promise<{ accountId: string; name: string; role: string }[]> {
    return request('GET', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/members`)
  },
  workPolicy(id: string, space: string): Promise<WorkPolicy & { configured?: boolean }> {
    return request('GET', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/policy`)
  },
  workBindings(id: string, space: string): Promise<WorkProjectBinding[]> {
    return request('GET', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/bindings`)
  },
  setWorkBinding(id: string, space: string, binding: WorkProjectBinding): Promise<WorkProjectBinding[]> {
    return request('PUT', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/bindings`, binding)
  },
  setWorkPolicy(id: string, space: string, policy: WorkPolicy): Promise<WorkPolicy> {
    return request('PUT', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/policy`, policy)
  },
  applyWorkPolicyPreset(id: string, space: string, preset: 'assist' | 'research_only' | 'off'): Promise<WorkPolicy> {
    return request('POST', `/api/work/connections/${encodeURIComponent(id)}/spaces/${encodeURIComponent(space)}/policy-preset`, { preset })
  },
  workOverview(): Promise<WorkOverview> {
    return request('GET', '/api/work/overview')
  },
  workRuns(connection = '', key = ''): Promise<WorkRunSummary[]> {
    return request('GET', `/api/work/runs?${new URLSearchParams({ connection, key })}`)
  },
  workResult(id: string): Promise<WorkRun> { return request('GET', `/api/work/runs/${encodeURIComponent(id)}`) },
  exportWork(id: string): Promise<string> { return requestText('GET', `/api/work/runs/${encodeURIComponent(id)}/export`) },
  workResearch(connection: string, key: string): Promise<WorkResearch[]> {
    return request('GET', `/api/work/tasks/${encodeURIComponent(key)}/research?connection=${encodeURIComponent(connection)}`)
  },
  decideWorkAction(id: string, fingerprint: string, decision: 'approve' | 'reject'): Promise<{ recorded: boolean }> {
    return request('POST', `/api/work/actions/${encodeURIComponent(id)}/decisions`, { fingerprint, decision })
  },
  decideWorkDelivery(id: string, revision: number, decision: 'accept' | 'return', reason: string): Promise<{ recorded: boolean }> {
    return request('POST', `/api/work/deliveries/${encodeURIComponent(id)}/decisions`, { revision, decision, reason })
  },
  pauseWork(id: string): Promise<{ recorded: boolean }> { return request('POST', `/api/work/runs/${encodeURIComponent(id)}/pause`, {}) },
  workTasks(connection?: string): Promise<WorkTask[]> {
    return request('GET', `/api/work/tasks${connection ? `?connection=${encodeURIComponent(connection)}` : ''}`)
  },
  workTask(key: string, connection = 'local'): Promise<WorkTask> {
    return request('GET', `/api/work/tasks/${encodeURIComponent(key)}?connection=${encodeURIComponent(connection)}`)
  },
  workHistory(key: string, connection = 'local'): Promise<WorkHistory[]> {
    return request('GET', `/api/work/tasks/${encodeURIComponent(key)}/history?connection=${encodeURIComponent(connection)}`)
  },
  createWork(body: WorkInput, idempotencyKey: string): Promise<WorkTask> {
    return request('POST', '/api/work/tasks', body, { headers: { 'Idempotency-Key': idempotencyKey } })
  },
  createRemoteWork(connection: string, space: string, body: RemoteWorkInput, key: string): Promise<WorkTask> {
    return request('POST', `/api/work/connections/${encodeURIComponent(connection)}/spaces/${encodeURIComponent(space)}/tasks`, body, { headers: { 'Idempotency-Key': key } })
  },
  patchRemoteWork(connection: string, task: WorkTask, body: RemoteWorkInput, key: string): Promise<WorkTask> {
    return request('PATCH', `/api/work/tasks/${encodeURIComponent(workTaskKey(task))}?connection=${encodeURIComponent(connection)}`, body, { headers: { 'Idempotency-Key': key, 'If-Match': JSON.stringify(task.snapshot.taskRevision) } })
  },
  requestFirstDraft(task: WorkTask, authEpoch: string, requestId: string): Promise<{ requestId: string; alreadyStarted: boolean; state: string }> {
    return request('POST', `/api/work/tasks/${encodeURIComponent(workTaskKey(task))}/draft?connection=${encodeURIComponent(task.connectionId)}`, {
      accountId: task.accountId, authEpoch, taskRevision: task.snapshot.taskRevision,
    }, { headers: { 'Idempotency-Key': requestId } })
  },
  requestWork(connection: string, taskKey: string, requestId: string): Promise<{ requestId: string; alreadyStarted: boolean; state: string }> {
    return request('POST', `/api/work/tasks/${encodeURIComponent(taskKey)}/run?connection=${encodeURIComponent(connection)}`, { requestId, purpose: 'execute' }, { headers: { 'Idempotency-Key': requestId } })
  },
  patchWork(key: string, revision: string, body: Partial<WorkInput>, idempotencyKey: string): Promise<WorkTask> {
    return request('PATCH', `/api/work/tasks/${encodeURIComponent(key)}`, body, {
      headers: { 'Idempotency-Key': idempotencyKey, 'If-Match': JSON.stringify(revision) },
    })
  },
  runWork(key: string, requestId: string): Promise<{ task: Task; requestId: string; alreadyStarted: boolean; warning: string }> {
    return request('POST', `/api/work/tasks/${encodeURIComponent(key)}/run`, { requestId, purpose: 'rerun' }, {
      headers: { 'Idempotency-Key': requestId },
    })
  },
  health(): Promise<HealthStatus> {
    return request('GET', '/api/healthz')
  },
  assistantPulse(): Promise<AssistantPulse> {
    return request('GET', '/api/assistant/pulse')
  },
  assistantCapture(text: string): Promise<{ ok: boolean; event_id: string; matched_intents?: AssistantIntent[] }> {
    return request('POST', '/api/assistant/capture', { text })
  },
  assistantCreateIntent(body: { title: string; kind?: string; horizon?: string; opportunity_patterns?: string[] }): Promise<AssistantIntent> {
    return request('POST', '/api/assistant/intents', body)
  },
  assistantSearchMemory(q: string): Promise<{ query: string; hits: AssistantMemorySearchHit[] }> {
    return request('GET', `/api/assistant/memory/search?q=${encodeURIComponent(q)}`)
  },
  assistantMemoryFacts(): Promise<{ facts: AssistantMemoryFact[]; episodes: AssistantMemoryEpisode[] }> {
    return request('GET', '/api/assistant/memory/facts')
  },
  assistantCreateFact(
    content: string,
    category: AssistantMemoryCategory | 'interest',
    opts?: { subject?: string; visibility?: string; attr_key?: string },
  ): Promise<{ ok: boolean; fact: AssistantMemoryFact }> {
    return request('POST', '/api/assistant/memory/facts', {
      content,
      category,
      ...(opts?.attr_key ? { attr_key: opts.attr_key } : {}),
      ...(opts?.subject ? { subject: opts.subject } : {}),
      ...(opts?.visibility ? { visibility: opts.visibility } : {}),
    })
  },
  assistantUpdateFact(id: string, content: string, visibility?: string): Promise<{ ok: boolean; fact: AssistantMemoryFact }> {
    return request('PUT', `/api/assistant/memory/facts/${encodeURIComponent(id)}`, {
      content,
      ...(visibility ? { visibility } : {}),
    })
  },
  assistantDeleteFact(id: string): Promise<{ ok: boolean; deleted: string }> {
    return request('DELETE', `/api/assistant/memory/facts/${encodeURIComponent(id)}`)
  },
  assistantDeleteEpisode(id: string): Promise<{ ok: boolean; deleted: string }> {
    return request('DELETE', `/api/assistant/memory/episodes/${encodeURIComponent(id)}`)
  },
  assistantMemoryNarrative(loc?: string): Promise<{ narrative: AssistantMemoryNarrative; has_material: boolean }> {
    const q = loc ? `?locale=${encodeURIComponent(loc)}` : ''
    return request('GET', `/api/assistant/memory/narrative${q}`)
  },
  assistantSaveNarrative(content: string, expectedSha256?: string): Promise<{ ok: boolean; narrative: AssistantMemoryNarrative }> {
    return request('PUT', '/api/assistant/memory/narrative', { content, expected_sha256: expectedSha256 ?? '' })
  },
  assistantSynthesizeNarrative(loc?: string): Promise<{ ok: boolean; narrative: AssistantMemoryNarrative }> {
    return request('POST', '/api/assistant/memory/narrative/synthesize', { locale: loc ?? '' })
  },
  assistantVault(): Promise<{ root: string; profiles: AssistantVaultDoc[]; docs?: AssistantVaultBrowseDoc[] }> {
    return request('GET', '/api/assistant/vault')
  },
  assistantSaveVaultDoc(relPath: string, expectedSha256: string, content: string): Promise<{ ok: boolean; doc?: AssistantVaultBrowseDoc }> {
    return request('PUT', '/api/assistant/vault-doc', { rel_path: relPath, expected_sha256: expectedSha256, content })
  },
  assistantSaveVaultProfile(name: string, expectedSha256: string, content: string): Promise<{ ok: boolean; profile?: AssistantVaultDoc }> {
    return request('POST', `/api/assistant/vault/${encodeURIComponent(name)}`, { expected_sha256: expectedSha256, content })
  },
  assistantToggleInnerLife(enabled: boolean): Promise<{ ok: boolean; enabled: boolean }> {
    return request('POST', '/api/assistant/innerlife/toggle', { enabled })
  },
  assistantPersonality(): Promise<{ ok: boolean; personality: AssistantPersonalitySliders }> {
    return request('GET', '/api/assistant/personality')
  },
  assistantSavePersonality(sliders: AssistantPersonalitySliders): Promise<{ ok: boolean; personality: AssistantPersonalitySliders }> {
    return request('POST', '/api/assistant/personality', sliders)
  },
  assistantSensoryScan(): Promise<{ ok: boolean; cards_created: number }> {
    return request('POST', '/api/assistant/sensory/scan')
  },
  assistantSetPaused(paused: boolean): Promise<{ ok: boolean; paused: boolean }> {
    return request('POST', '/api/assistant/proactive/pause', { paused })
  },
  assistantSnoozePartnerTurn(session_id: string, turn_key: string, minutes: number): Promise<{ ok: boolean; snoozed_until: number; session: Session }> {
    return request('POST', '/api/assistant/partner/snooze', { session_id, turn_key, minutes })
  },
  assistantAutonomy(): Promise<AssistantAutonomy> {
    return request('GET', '/api/assistant/autonomy')
  },
  assistantGrants(): Promise<{ ok: boolean; grants: AssistantGrant[]; action_classes: Record<string, unknown> }> {
    return request('GET', '/api/assistant/grants')
  },
  assistantCreateGrant(action_class: string, scope_json: string, ttl_hours: number): Promise<{ ok: boolean; grant: AssistantGrant }> {
    return request('POST', '/api/assistant/grants', { action_class, scope_json, ttl_hours })
  },
  assistantDeleteGrant(id: string): Promise<{ ok: boolean; revoked: string }> {
    return request('DELETE', `/api/assistant/grants/${encodeURIComponent(id)}`)
  },
  assistantSaveAutonomy(body: AssistantAutonomyRequest): Promise<AssistantAutonomy> {
    return request('PUT', '/api/assistant/autonomy', body)
  },
  assistantInterpretAutonomy(text: string): Promise<AutonomyInterpretResponse> {
    return request('POST', '/api/assistant/autonomy/interpret', { text })
  },
  assistantModelPools(): Promise<AssistantModelPoolsResponse> {
    return request('GET', '/api/assistant/model-pools')
  },
  assistantSaveModelPools(body: { tempo?: string; model_pools?: Record<string, AssistantModelPool> }): Promise<AssistantModelPoolsResponse> {
    return request('PUT', '/api/assistant/model-pools', body)
  },
  assistantCommitments(status?: string): Promise<AssistantCommitmentsResponse> {
    const q = status && status !== 'all' ? `?status=${encodeURIComponent(status)}` : ''
    return request('GET', `/api/assistant/commitments${q}`)
  },
  assistantCreateCommitment(body: { counterparty?: string; summary: string; direction?: 'i_owe' | 'they_owe'; due_at?: number; source_ref?: string }): Promise<{ ok: boolean; commitment: AssistantCommitment }> {
    return request('POST', '/api/assistant/commitments', body)
  },
  assistantCommitmentAction(id: string, action: string, opts?: { confirm_and_grant?: boolean }): Promise<{ ok: boolean; commitment: AssistantCommitment }> {
    return request('POST', `/api/assistant/commitments/${encodeURIComponent(id)}/action`, {
      action,
      ...(opts?.confirm_and_grant ? { confirm_and_grant: true } : {}),
    })
  },
  assistantProactiveDiagnostics(): Promise<ProactiveDiagnosticsResponse> {
    return request('GET', '/api/assistant/proactive/diagnostics')
  },
  assistantProactiveReachNow(): Promise<{ ok: boolean; session_id: string }> {
    return request('POST', '/api/assistant/proactive/reach-now')
  },
  nodeProfile(): Promise<{ ok: boolean; profile: NodeProfileData }> {
    return request('GET', '/api/node/profile')
  },
  saveNodeProfile(body: { display_name: string; bio: string }): Promise<{ ok: boolean; profile: NodeProfileData }> {
    return request('PUT', '/api/node/profile', body)
  },
  generateNodeBio(): Promise<{ ok: boolean; bio: string }> {
    return request('POST', '/api/node/profile/generate-bio', {})
  },
  assistantCalendar(): Promise<{ ok: boolean; events: CalendarEventItem[]; undo_tokens: CalendarUndoToken[] }> {
    return request('GET', '/api/assistant/calendar')
  },
  assistantParseCalendarImage(body: { image_base64: string; visibility: 'private' | 'personal_circle' }): Promise<{ ok: boolean; bundle_id: string; events: CalendarEventItem[]; conflicts: CalendarEventItem[] }> {
    return request('POST', '/api/assistant/calendar/parse-image', body)
  },
  assistantParseCalendar(body: { text: string; visibility?: 'private' | 'personal_circle'; bundle_id?: string; owner_peer_id?: string }): Promise<{ ok: boolean; bundle_id: string; events: CalendarEventItem[]; conflicts: CalendarEventItem[] }> {
    return request('POST', '/api/assistant/calendar/parse', body)
  },
  assistantMutateBundle(bundleId: string, action: 'reschedule' | 'cancel', deltaSeconds?: number, event_id?: string, delivery_key?: string): Promise<{ ok: boolean; receipt: BundleMutationReceipt }> {
    return request('POST', `/api/assistant/bundles/${encodeURIComponent(bundleId)}/mutate`, { action, delta_seconds: deltaSeconds, event_id: action === 'reschedule' ? event_id : undefined, delivery_key })
  },
  assistantUndoBundle(undoId: string): Promise<{ ok: boolean; receipt: BundleMutationReceipt }> {
    return request('POST', '/api/assistant/bundles/undo', { undo_id: undoId })
  },
  assistantJournal(): Promise<AssistantJournalResponse> {
    return request('GET', '/api/assistant/journal')
  },
  assistantUpdateJournal(body: { granularity: 'daily' | 'monthly' | 'yearly'; period_key: string; content: string }): Promise<{ ok: boolean }> {
    return request('PUT', '/api/assistant/journal', body)
  },
  assistantDeleteJournal(body: { granularity: 'daily' | 'monthly' | 'yearly'; period_key: string }): Promise<{ ok: boolean }> {
    return request('DELETE', '/api/assistant/journal', body)
  },
  assistantPromoteJournal(body: { entry_id?: string; content?: string; subject?: string }): Promise<{ ok: boolean; entry_id: string }> {
    return request('POST', '/api/assistant/journal/promote', body)
  },
  assistantRevokeJournalPromotion(entryId: string): Promise<{ ok: boolean }> {
    return request('POST', '/api/assistant/journal/revoke', { entry_id: entryId })
  },
  assistantPersuadePropose(body: { entry_id: string; peer_id: string; peer_name?: string }): Promise<{ ok: boolean; proposal: { persuasion_id: string; digest: string; peer_id: string; proposed_summary: string } }> {
    return request('POST', '/api/assistant/persuade/propose', body)
  },
  pendingShares(): Promise<{ persuasion_id: string; digest: string; peer_id: string; proposed_summary: string }[]> {
    return request('GET', '/api/assistant/persuade/pending')
  },
  reviewShare(persuasion_id: string, digest: string, approve: boolean): Promise<{ sent?: boolean }> {
    return request('POST', approve ? '/api/assistant/persuade/confirm' : '/api/assistant/persuade/reject', { persuasion_id, digest })
  },
  assistantPeerCircle(): Promise<AssistantPeerCircleResponse> {
    return request('GET', '/api/assistant/peers/circle')
  },
  assistantSendPeerNote(body: { summary: string; visibility?: string; importance?: number; to_peer_id?: string }): Promise<{ ok: boolean; queued?: boolean; note_id: string; sent_peers: number }> {
    return request('POST', '/api/assistant/peers/note', body)
  },
  assistantCreatePeerGroup(body: { title?: string; peer_ids?: string[] }): Promise<{ ok: boolean; group_id: string; session: Session; sent_peers: string[]; pending_peers: string[] }> {
    return request('POST', '/api/assistant/peers/group', body)
  },
  assistantSendPeerGroupMessage(body: { group_id: string; text: string }): Promise<{ ok: boolean; group_id: string; message_id: string; sent_peers: string[]; pending_peers: string[] }> {
    return request('POST', '/api/assistant/peers/group/message', body)
  },
  assistantCorrect(text: string): Promise<{ ok: boolean; message: string }> {
    return request('POST', '/api/assistant/proactive/correct', { text })
  },
  assistantPreviewCard(cardId: string): Promise<{ ok: boolean; card: AssistantCard; files: AssistantCardPreviewFile[] }> {
    return request('GET', `/api/assistant/cards/${encodeURIComponent(cardId)}/preview`)
  },
  assistantEditCardDraft(cardId: string, filename: string, content: string): Promise<{ ok: boolean; filename: string; feedback: { edit_ratio: number; classification: string; episode_recorded: boolean } }> {
    return request('POST', `/api/assistant/cards/${encodeURIComponent(cardId)}/edit`, { filename, content })
  },
  assistantResolveCard(cardId: string, action: 'accept' | 'dismiss'): Promise<{ ok: boolean; applied_path?: string; applied_files?: string[] }> {
    return request('POST', `/api/assistant/cards/${encodeURIComponent(cardId)}/${action}`)
  },
  assistantSnoozeCard(cardId: string, seconds: number): Promise<{ ok: boolean; card_id: string; snoozed_until: number }> {
    return request('POST', `/api/assistant/cards/${encodeURIComponent(cardId)}/snooze`, { seconds })
  },
  assistantResolveTension(key: string): Promise<{ ok: boolean; key: string }> {
    return request('POST', `/api/assistant/tensions/${encodeURIComponent(key)}/resolve`, {})
  },
  assistantRoutingInsights(): Promise<{
    ok: boolean
    agents: AgentRoutingStat[]
    brief_prefs?: Array<{ fact_id: string; applied: number; done: number; failed: number; success_rate: number }>
    decision_calibration?: { samples: number; min_samples: number; learned_active: boolean }
  }> {
    return request('GET', '/api/assistant/routing-insights')
  },
  colliderProposals(): Promise<ColliderProposal[]> {
    return request('GET', '/api/collider/proposals')
  },
  resolveColliderProposal(id: string, action: 'accept' | 'dismiss'): Promise<{ ok: boolean; proposal_id: string; status: string }> {
    return request('POST', `/api/collider/proposals/${encodeURIComponent(id)}/${action}`, {})
  },
  subplansPending(planId?: string): Promise<SubPlanProposal[]> {
    const q = planId ? `?plan_id=${encodeURIComponent(planId)}` : ''
    return request('GET', `/api/subplans/pending${q}`)
  },
  rejectSubPlan(id: string): Promise<{ ok: boolean; proposal_id: string }> {
    return request('POST', `/api/subplans/${encodeURIComponent(id)}/reject`, {})
  },
  assistantUpdateIntent(id: string, body: { action: 'promote' | 'status' | 'archive' | 'block'; status?: string; horizon?: string; north_star_md?: string }): Promise<{ ok: boolean; intent_id: string }> {
    return request('POST', `/api/assistant/intents/${encodeURIComponent(id)}`, body)
  },
  assistantDecisionOutcome(body: { chosen: Record<string, unknown>; rejected: Record<string, unknown>; tainted?: boolean }): Promise<{ ok: boolean; weights: Record<string, number> }> {
    return request('POST', '/api/assistant/decision/outcome', body)
  },
  assistantMind(verify?: boolean): Promise<AssistantMindResponse> {
    return request('GET', verify ? '/api/assistant/mind?verify=1' : '/api/assistant/mind')
  },
  assistantFractalCompact(): Promise<{ ok: boolean; report: AssistantFractalReport }> {
    return request('POST', '/api/assistant/fractal/compact')
  },
  assistantVaultSync(): Promise<{ ok: boolean; synced: number; notes: string[] }> {
    return request('POST', '/api/assistant/vault/sync')
  },
  assistantBrainStatus(): Promise<AssistantBrainStatus> {
    return request('GET', '/api/assistant/brain')
  },
  assistantBrainOrphans(): Promise<{ ok: boolean; orphans: AssistantOrphanSegment[] }> {
    return request('GET', '/api/assistant/brain/orphans')
  },
  assistantProtectedRelationships(): Promise<{ ok: boolean; relationships: AssistantProtectedRelationship[] }> {
    return request('GET', '/api/assistant/relationships')
  },
  assistantConfirmProtectedRelationship(personId: string): Promise<{ ok: boolean; person_id: string }> {
    return request('POST', `/api/assistant/relationships/${encodeURIComponent(personId)}/confirm`)
  },
  assistantBrainSyncNow(peerUrl?: string): Promise<AssistantBrainSyncNowResponse> {
    return request('POST', '/api/assistant/brain/sync-now', peerUrl ? { peer_url: peerUrl } : {})
  },
  assistantPrefConflicts(): Promise<{ ok: boolean; conflicts: AssistantPrefConflict[] }> {
    return request('GET', '/api/assistant/preferences/conflicts')
  },
  assistantResolvePrefConflict(id: string, acceptProposed: boolean): Promise<{ ok: boolean; conflict_id: string }> {
    return request('POST', `/api/assistant/preferences/conflicts/${encodeURIComponent(id)}/resolve`, { accept_proposed: acceptProposed })
  },
  assistantRateIdea(body: { card_id: string; valuable: boolean; novelty_rating?: number; week_key?: string }): Promise<{ ok: boolean; expression_bar: number }> {
    return request('POST', '/api/assistant/ideas/rate', body)
  },
  assistantBlindEvalSummary(): Promise<{ ok: boolean; summary: AssistantBlindEvalSummary }> {
    return request('GET', '/api/assistant/eval/blind')
  },
  assistantRecordBlindEval(body: { task_summary: string; winner: 'engine' | 'direct' | 'tie'; notes?: string }): Promise<{ ok: boolean }> {
    return request('POST', '/api/assistant/eval/blind', body)
  },
  assistantAdoptionSummary(): Promise<{ ok: boolean; summary: AssistantAdoptionSummary }> {
    return request('GET', '/api/assistant/eval/adoption')
  },

  tasks(params?: {
    state?: string
    project?: string
    session?: string
    /** Drop the row's spec/result/intent — the chat's per-frame read renders
     *  none of them, and they are the heaviest columns a task row carries. */
    brief?: boolean
  }): Promise<Task[]> {
    const q = new URLSearchParams()
    if (params?.state) q.set('state', params.state)
    if (params?.project) q.set('project', params.project)
    // One conversation's tasks — the chat header's orchestration card. Server
    // side this is a different read (by session_id, uncapped) than the board's
    // state listing, so it must not be emulated by filtering a board response.
    if (params?.session) q.set('session', params.session)
    if (params?.brief) q.set('brief', '1')
    const suffix = q.size > 0 ? `?${q}` : ''
    return request('GET', `/api/tasks${suffix}`)
  },

  // ---- Board task management (queue redesign) ----

  /** Submit a task from the board: enqueues it and links a fresh session
   *  (title = task title, prompt = first user turn). */
  createTask(body: {
    title: string
    prompt?: string
    priority?: 'high' | 'normal' | 'low'
    project?: string
    resource_keys?: string[]
    node?: string
    scope_paths?: string[]
    isolate?: boolean
    workdir?: string
  }): Promise<CreateTaskResult> {
    return request('POST', '/api/tasks', body)
  },

  /** Quick priority change from a board card. */
  patchTask(id: string, priority: 'high' | 'normal' | 'low'): Promise<{ id: string; priority: string }> {
    return request('PATCH', `/api/tasks/${encodeURIComponent(id)}`, { priority })
  },

  /** Deliver a user message into a running or queued task — the two send
   *  modes: queue (board context the agent reads at its next round) or
   *  inject (a steer that leads the next round, aborting the in-flight one
   *  when this console runs the task). */
  handoffTask(id: string, attempt_id: string, agent = '', device = false): Promise<TaskMessageResult> {
    return request('POST', '/api/tasks/' + encodeURIComponent(id) + '/handoff', { attempt_id, agent, device })
  },
  sendTaskMessage(id: string, text: string, inject: boolean, attachments: string[] = []): Promise<TaskMessageResult> {
    return request('POST', `/api/tasks/${encodeURIComponent(id)}/messages`, { text, inject, attachments })
  },

  /** The task's own board scope — queued user notes, steers and sibling
   *  messages the detail view renders so a posted note is visible, not just
   *  accepted. */
  taskBoardMessages(id: string): Promise<{ task_id: string; messages: TaskBoardMessage[] }> {
    return request('GET', `/api/tasks/${encodeURIComponent(id)}/messages`)
  },

  /** Type into a thread while its turn streams — the composer's queue/inject
   *  pair. A thread whose task is still live takes the durable board path
   *  (the response then carries its task_id); a plain answer turn rides the
   *  streaming ask's steer channel, which only exists while the turn runs.
   *  attachments are upload mentions (see uploadSessionFiles); the server
   *  appends them to the note as `@path` refs, so a screenshot can ride a
   *  queue/inject instead of being refused with "no files mid-turn". */
  sendSessionMessage(
    id: string,
    text: string,
    inject: boolean,
    attachments: string[] = [],
  ): Promise<TaskMessageResult> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/messages`, {
      text,
      inject,
      attachments,
    })
  },

  /** The composer's pending strip: notes this user queued or injected that no
   *  round has folded yet. Board rows survive a reload; `mem:` keys are the
   *  process-local steer queue of a plain answer turn. */
  sessionNotes(id: string): Promise<{ session_id: string; notes: SessionNote[] }> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/notes`)
  },

  /** Rewrite a pending note before a round reads it. Refused with 409 once the
   *  round has consumed it — the board must not disagree with the prompt. */
  editSessionNote(id: string, key: string, text: string, attachments: string[] = [], taskID?: string): Promise<NoteResult> {
    return request('PATCH', sessionNotePath(id, key, taskID), {
      text,
      attachments,
    })
  },

  /** Take a pending note back out of the queue. */
  deleteSessionNote(id: string, key: string, taskID?: string): Promise<NoteResult> {
    return request('DELETE', sessionNotePath(id, key, taskID))
  },

  /** Escalate a queued note to an inject in place — no second row, so the
   *  round reads the same words once. Reports "interrupted" only when this
   *  console's engine actually aborted the running round. */
  promoteSessionNote(id: string, key: string, taskID?: string): Promise<NoteResult> {
    return request('POST', sessionNotePath(id, key, taskID, '/promote'))
  },

  /** Persist a drag: ids arrive top-to-bottom and get seq 1..n. */
  reorderTasks(ids: string[]): Promise<{ updated: number }> {
    return request('POST', '/api/tasks/reorder', { ids })
  },

  // ---- Agent CLIs (settings visibility) ----

  agents(refresh = false): Promise<AgentInfo[]> {
    return request('GET', `/api/agents${refresh ? '?refresh=1' : ''}`)
  },

  testAgent(name: string): Promise<AgentTestResult> {
    return request('POST', `/api/agents/${encodeURIComponent(name)}/test`)
  },

  installAgent(name: string): Promise<AgentTestResult> {
    return request('POST', `/api/agents/${encodeURIComponent(name)}/install`, { confirmed: true }, { timeoutMs: 660_000 })
  },

  /** One task's row. `after` asks for the timeline past that event id: the
   *  row and its rollups (traces, hops, supervision) stay complete, only the
   *  events are incremental — a page following a long run would otherwise
   *  re-download the whole history every second. Omit it for a full read. */
  task(id: string, after?: number): Promise<Task> {
    return request('GET', `/api/tasks/${id}${after ? `?after=${after}` : ''}`)
  },
  /** The light projection a chat bubble re-reads on every change frame:
   *  state, plan stage, running adapter and the newest event line, with no
   *  event timeline. The full detail carries up to a couple of thousand
   *  agent_event rows, and a thread with several task bubbles would pull
   *  that once a second for each of them. */
  taskBrief(id: string): Promise<Task> {
    return request('GET', `/api/tasks/${id}?brief=1`)
  },

  /** Self-evolution patch sets: the merge-review surface. A proposal is a
   *  review task whose spec.kind === 'self_merge'; these endpoints show the
   *  diff the approve button would merge. */
  selfEvoSet(id: string): Promise<SelfEvoSet> {
    return request('GET', `/api/selfevo/${encodeURIComponent(id)}`)
  },

  selfEvoFile(id: string, name: string): Promise<string> {
    return requestText('GET', `/api/selfevo/${encodeURIComponent(id)}/file?n=${encodeURIComponent(name)}`)
  },

  /** Artifact data plane: the file listing inside the task's output
   *  archive (a screenshot a computer-use run took, a plan stage's tree).
   *  The archive and per-file bytes stream through fetchBlob — browsers
   *  cannot send the Bearer header on <a href>/<img src>. */
  taskArtifactFiles(id: string): Promise<ArtifactFileList> {
    return request('GET', `/api/tasks/${encodeURIComponent(id)}/artifact/files`)
  },

  approve(id: string, scope?: ApprovalScope): Promise<ApprovalResult> {
    return request('POST', `/api/tasks/${id}/approve`, scope && scope !== 'once' ? { scope } : undefined)
  },

  async retryTask(id: string, install?: { attempt_id: string; installed_agent: string }): Promise<ApprovalResult> {
    const query = install ? '?' + new URLSearchParams(install) : ''
    const operation = await request<ApprovalOperation>('POST', `/api/tasks/${encodeURIComponent(id)}/retry${query}`)
    // A detached operation can refuse before it claims the task (for example,
    // its executor was removed). Surface that error instead of a false success
    // toast while the card remains on the old failure.
    for (let i = 0; i < 10; i++) {
      await new Promise((resolve) => setTimeout(resolve, 100))
      const current = await api.approvalOperation(id, operation.operation_id)
      if (current.status !== 'running') {
        if (current.error && current.status !== 'done') throw new Error(current.error)
        return current
      }
      if ((await api.taskBrief(id)).state !== 'review') return current
    }
    return operation
  },

  /** Ask the reviewing model again about work already stored on a review-parked
   *  task. It never re-runs the agent: only a verdict that accepts the work can
   *  move the task, and the ordinary accept path then closes it. The judge call
   *  outlives the one-second probe below, so a still-running operation is a
   *  normal answer — the card re-reads the row on the next change frame. */
  async rejudgeTask(id: string): Promise<ApprovalResult> {
    const operation = await request<ApprovalOperation>('POST', `/api/tasks/${encodeURIComponent(id)}/rejudge`)
    for (let i = 0; i < 10; i++) {
      await new Promise((resolve) => setTimeout(resolve, 100))
      const current = await api.approvalOperation(id, operation.operation_id)
      if (current.status !== 'running') {
        if (current.error && current.status !== 'done') throw new Error(current.error)
        return current
      }
    }
    return operation
  },

  /** Resume a task parked on a clarification question with the answer. The
   *  structured form is composed against the parked spec server-side; the
   *  text form covers agents that asked in plain prose. */
  approveWithAnswer(
    id: string,
    reply: { answers?: ClarifyAnswer[]; answer?: string },
  ): Promise<ApprovalResult> {
    return request('POST', `/api/tasks/${encodeURIComponent(id)}/approve`, reply)
  },

  approvalOperation(id: string, operationID: string): Promise<ApprovalOperation> {
    return request('GET', `/api/tasks/${encodeURIComponent(id)}/operations/${encodeURIComponent(operationID)}`)
  },

  /** Requeue a follow-up-parked task: the supervisor said more work remains
   *  and the operator's answer is "keep going" — the queue scheduler runs
   *  the continuation under a fresh round budget, keeping the agent session
   *  and work dir. An optional note leads the continued round's intent. */
  continueTask(id: string, note?: string): Promise<{ id: string; state: string; warning: string }> {
    return request(
      'POST',
      `/api/tasks/${encodeURIComponent(id)}/continue`,
      note ? { note } : undefined,
    )
  },

  reject(id: string, reason?: string, scope?: ApprovalScope): Promise<void> {
    const body: Record<string, string> = {}
    if (reason) body.reason = reason
    if (scope && scope !== 'once') body.scope = scope
    return request('POST', `/api/tasks/${id}/reject`, Object.keys(body).length ? body : undefined)
  },

  cancel(id: string): Promise<{ id: string; cancelled: number }> {
    return request('POST', `/api/tasks/${id}/cancel`)
  },

  /** Delete one task and its subtree (queued or finished only; the server
   *  answers 409 for a task still moving — cancel first). */
  deleteTask(id: string): Promise<{ id: string; deleted: number }> {
    return request('DELETE', `/api/tasks/${encodeURIComponent(id)}`)
  },

  /** One-click board wipe: cancel everything still moving, delete every
   *  task record. */
  clearTasks(): Promise<{ cancelled: number; deleted: number }> {
    return request('DELETE', '/api/tasks')
  },

  logs(id: string, after?: number, tail?: number): Promise<{ id: string; events: TaskEvent[] }> {
    const q = new URLSearchParams()
    if (after) q.set('after', String(after))
    else if (tail) q.set('tail', String(tail))
    return request('GET', `/api/tasks/${id}/logs${q.size ? `?${q.toString()}` : ''}`)
  },

  ask(prompt: string, authorize: boolean): Promise<AskResult> {
    return request('POST', '/api/ask', { prompt, authorize })
  },

  projects(): Promise<ProjectList> {
    return request('GET', '/api/projects')
  },

  createProject(body: {
    name: string
    work_dir?: string
    description?: string
    enter?: boolean
  }): Promise<ProjectDetail> {
    return request('POST', '/api/projects', body)
  },

  project(name: string): Promise<ProjectDetail> {
    return request('GET', `/api/projects/${encodeURIComponent(name)}`)
  },

  patchProject(
    name: string,
    body: {
      name?: string
      work_dir?: string
      description?: string
      approval_mode?: 'inherit' | 'never' | 'on-request' | 'always' | ''
      approval_scope?: ApprovalScope
    },
  ): Promise<ProjectDetail> {
    return request('PATCH', `/api/projects/${encodeURIComponent(name)}`, body)
  },

  deleteProject(
    name: string,
    keepMemory: boolean,
    sessions?: 'keep' | 'delete',
  ): Promise<{ removed: string; memory_kept: boolean; sessions_action?: string; sessions_affected?: number }> {
    const params = new URLSearchParams()
    if (keepMemory) params.set('keep_memory', '1')
    if (sessions) params.set('sessions', sessions)
    const q = params.toString() ? `?${params.toString()}` : ''
    return request('DELETE', `/api/projects/${encodeURIComponent(name)}${q}`)
  },

  enterProject(name: string): Promise<ProjectDetail> {
    return request('POST', `/api/projects/${encodeURIComponent(name)}/enter`)
  },

  /** Forget the project's stored approval decision — the row a project-scope
   *  "remember this" answer wrote. Returns the refreshed project view. */
  clearProjectApproval(name: string): Promise<ProjectDetail> {
    return request('DELETE', `/api/projects/${encodeURIComponent(name)}/approval`)
  },

  exitProject(): Promise<{ left: string }> {
    return request('POST', '/api/projects/exit')
  },


  nodes(): Promise<NodeInfo[]> {
    return request('GET', '/api/nodes')
  },

  /** Drop a stale node row (offline remote only — the server refuses the
   *  local node and online nodes, since both re-register themselves). */
  removeNode(id: string): Promise<{ id: string; removed: boolean }> {
    return request('DELETE', `/api/nodes/${encodeURIComponent(id)}`)
  },

  /** Join a device: append the peer to config.yaml (+ shared secret when
   *  missing) and dial it live when an engine is running. Returns the join
   *  guide for the other machine. trust pins the peer's trust-zone tier
   *  (experimental): absent = mesh, the pre-feature default. */
  addNode(addr: string, trust?: string, originalAddr?: string): Promise<NodesAddResult> {
    const body: { addr: string; trust?: string; original_addr?: string } = { addr }
    if (trust) body.trust = trust
    if (originalAddr) body.original_addr = originalAddr
    return request('POST', '/api/nodes/add', body)
  },

  /** GET /api/peers — the configured dial list (network.peers), with the
   *  directory row each address currently resolves to. Never carries the
   *  shared secret. */
  peers(): Promise<PeersView> {
    return request('GET', '/api/peers')
  },

  /** DELETE /api/peers?addr=… — drop one entry from the dial list. The
   *  daemon's peer sync closes the keepalive loop for that address. */
  removePeer(addr: string): Promise<{ addr: string; removed: boolean }> {
    return request('DELETE', `/api/peers?addr=${encodeURIComponent(addr)}`)
  },

  /** POST /api/nodes/{id}/trust — the console twin of `panda nodes trust`:
   *  pin a trust-zone tier on a known node row (or every sibling row of a
   *  "k:<pubkey>" stable identity). Live on the running daemon. */
  setNodeTrust(id: string, trust: string): Promise<{ id: string; trust: string }> {
    return request('POST', `/api/nodes/${encodeURIComponent(id)}/trust`, { trust })
  },

  // ---- Bluetooth-style pairing (`panda pair`'s web twin) ----

  pair(): Promise<PairView> {
    return request('GET', '/api/pair')
  },

  /** Start pairing with a discovered device id/name or a literal
   *  host:port — returns the code to compare on the other screen. */
  pairInitiate(target: string): Promise<PairInitiated> {
    return request('POST', '/api/pair/initiate', { target })
  },

  /** Answer an inbound request: confirm admits the device and the daemon
   *  hands over the mesh secret; reject ends the session. */
  pairAnswer(id: string, confirm: boolean): Promise<{ state: string }> {
    return request('POST', '/api/pair/answer', { id, confirm })
  },

  /** POST /api/devices/pair — loopback-only mint of a 6-digit console device
   *  pairing code. The local browser shows the code; a LAN terminal redeems it
   *  through the claim endpoint without being paired before. */
  createDevicePair(): Promise<{ code: string; platform_hint: string; expires_at: number }> {
    return request('POST', '/api/devices/pair', {})
  },

  /** POST /api/devices/pair/claim — exchange a one-time pairing code for a
   *  live X-Device-Token. Sent without a device token (the gate exempts it);
   *  the panel Bearer token still authenticates the request. */
  claimDevicePair(code: string, label?: string): Promise<{ session_id: string; token: string; label: string; expires_at: number }> {
    return request('POST', '/api/devices/pair/claim', { code, label })
  },

  /** GET /api/devices — every paired console terminal, revoked included. */
  listDevices(): Promise<{ devices: DeviceSession[] }> {
    return request('GET', '/api/devices')
  },

  /** POST /api/devices/{id}/revoke — retire one paired terminal immediately. */
  revokeDevice(id: string, reason?: string): Promise<{ session_id: string; revoked: boolean }> {
    return request('POST', `/api/devices/${encodeURIComponent(id)}/revoke`, { reason })
  },

  /** Sweep the node's own IPv4 /24 for a listening mesh port. This is what
   *  "rescan" falls back to when the access point filters broadcast beacons —
   *  the case where every device on the LAN is present and invisible. */
  pairScan(): Promise<PairScanResult> {
    return request('POST', '/api/pair/scan', {}, { timeoutMs: 20_000 })
  },

  // ---- Capability card (structured editor + raw YAML editor) ----

  card(): Promise<CardFile> {
    return request('GET', '/api/card')
  },

  /** Whole-file replacement (the raw editor's save). Server-side validation
   *  via ledger.LoadCard; the previous card is kept as .bak. */
  putCardRaw(yaml: string): Promise<{ status: string; live: boolean }> {
    return request('PUT', '/api/card', { yaml })
  },

  addNativeAbility(body: {
    id: string
    command: string
    args?: string[]
    tier?: number
    description?: string
  }): Promise<{ status: string; live: boolean }> {
    return request('POST', '/api/card/native', body)
  },

  removeNativeAbility(id: string): Promise<{ status: string; live: boolean }> {
    return request('DELETE', `/api/card/native/${encodeURIComponent(id)}`)
  },

  addCardAgent(
    name: string,
    body: {
      adapter: string
      install_check?: string
      command?: string
      capabilities?: string[]
      best_at?: string[]
      not_for?: string[]
      cost_tier?: string
      tier?: number
    },
  ): Promise<{ status: string; live: boolean }> {
    return request('POST', `/api/card/agents/${encodeURIComponent(name)}`, body)
  },

  /** Partial update — only the fields present in the body are rewritten
   *  (undefined stays "leave the card alone"). */
  patchCardAgent(
    name: string,
    body: Partial<{
      adapter: string
      install_check: string
      command: string
      capabilities: string[]
      best_at: string[]
      not_for: string[]
      cost_tier: string
      tier: number
    }>,
  ): Promise<{ status: string; live: boolean }> {
    return request('PATCH', `/api/card/agents/${encodeURIComponent(name)}`, body)
  },

  removeCardAgent(name: string): Promise<{ status: string; live: boolean }> {
    return request('DELETE', `/api/card/agents/${encodeURIComponent(name)}`)
  },

  addManualAbility(body: { id: string; notify: string }): Promise<{ status: string; live: boolean }> {
    return request('POST', '/api/card/manual', body)
  },

  removeManualAbility(id: string): Promise<{ status: string; live: boolean }> {
    return request('DELETE', `/api/card/manual/${encodeURIComponent(id)}`)
  },

  /** This machine's device profile and its capability card. */
  self(): Promise<SelfInfo> {
    return request('GET', '/api/self')
  },

  /** Usage rollup behind the profile page's calendar: per-day activity plus
   *  the six headline numbers. Only days with activity are returned — the
   *  console owns the 26-week grid and paints the quiet days itself. */
  stats(): Promise<StatsInfo> {
    return request('GET', '/api/stats')
  },

  // ---- First-run onboarding wizard ----

  getOnboarding(): Promise<OnboardingState> {
    return request('GET', '/api/onboarding')
  },

  onboardingContext(): Promise<OnboardingContext> {
    return request('GET', '/api/onboarding/context')
  },

  postOnboarding(patch: OnboardingPatch): Promise<OnboardingState> {
    return request('POST', '/api/onboarding', patch)
  },

  onboardingInterview(turns: InterviewTurn[], collected: InterviewChange[], signal: AbortSignal): Promise<OnboardingInterviewResult> {
    return request('POST', '/api/onboarding/interview', {
      turns, collected,
    }, { signal, timeoutMs: 50_000 })
  },

  onboardingInterviewStream(
    turns: InterviewTurn[],
    collected: InterviewChange[],
    handlers: OnboardingStreamHandlers,
    signal: AbortSignal,
  ): Promise<void> {
    return openSSE('/api/onboarding/interview/stream', {
      method: 'POST',
      body: { turns, collected },
      signal,
      idleTimeoutMs: 60_000,
      onEvent(event, data) {
        if (!data) return
        try {
          const parsed = JSON.parse(data)
          if (event === 'reasoning' && typeof parsed.text === 'string') {
            handlers.onReasoning?.(parsed.text)
          } else if (event === 'delta' && typeof parsed.text === 'string') {
            handlers.onDelta?.(parsed.text)
          } else if (event === 'patch' && Array.isArray(parsed.changes)) {
            handlers.onPatch?.(parsed.changes as InterviewChange[])
          } else if (event === 'done') {
            handlers.onDone?.(parsed as OnboardingInterviewResult)
          } else if (event === 'error' && typeof parsed.error === 'string') {
            handlers.onError?.(parsed.error)
          }
        } catch {
          // ignore malformed SSE frame
        }
      },
    })
  },

  // ---- App policy settings (injection / routing / memory caps / approval) ----

  getExecutionSettings(): Promise<ExecutionSettings> {
    return request('GET', '/api/settings/execution')
  },

  putExecutionSettings(s: ExecutionSettings): Promise<ExecutionSettings> {
    return request('PUT', '/api/settings/execution', s)
  },

  getChannels(): Promise<{
    enabled: boolean
    platforms: string[]
    live?: Array<{ platform: string; connected: boolean; last_error?: string }>
    bindings: Array<{
      binding_id: string
      platform: string
      external_user_id: string
      external_chat_id: string
      display_name: string
      paired_at: number
    }>
    config: {
      enabled: boolean
      weixin: { enabled: boolean; bot_id: string; owner_user_id: string; has_token: boolean }
      feishu: { enabled: boolean; app_id: string; domain: string; has_secret: boolean }
      wecom: {
        enabled: boolean
        corp_id: string
        agent_id: number
        callback_listen: string
        callback_path: string
        has_secret: boolean
        has_token: boolean
        has_encoding_aes_key: boolean
      }
      qq: { enabled: boolean; app_id: string; sandbox: boolean; has_secret: boolean }
      dingtalk: { enabled: boolean; client_id: string; has_secret: boolean }
      telegram: { enabled: boolean; has_token: boolean }
    }
  }> {
    return request('GET', '/api/channels')
  },

  startChannelQR(platform: 'weixin' | 'feishu', domain = 'feishu'): Promise<{
    session_id: string
    platform: string
    qr_url: string
    qr_svg: string
    interval?: number
    expires_in: number
  }> {
    return request('POST', '/api/channels/qr/start', { platform, domain })
  },

  pollChannelQR(sessionId: string): Promise<{
    status: string
    platform?: string
    app_id?: string
    pair_code?: string
    connected?: boolean
    error?: string
  }> {
    return request('GET', `/api/channels/qr/poll?session=${encodeURIComponent(sessionId)}`)
  },

  connectTelegramQuick(botToken: string): Promise<{
    ok: boolean
    bot_username: string
    deep_link: string
    qr_svg: string
    pair_code: string
  }> {
    return request('POST', '/api/channels/telegram/connect', { bot_token: botToken })
  },

  connectQQQuick(token: string, sandbox = false): Promise<{
    ok: boolean
    app_id: string
    pair_code: string
  }> {
    return request('POST', '/api/channels/qq/connect', { token, sandbox })
  },

  disconnectChannel(platform: string): Promise<{ ok: boolean; platforms: string[] }> {
    return request('POST', '/api/channels/disconnect', { platform })
  },

  saveChannelsConfig(payload: Record<string, unknown>): Promise<{ ok: boolean; enabled: boolean; platforms: string[] }> {
    return request('PUT', '/api/channels/config', payload)
  },

  createChannelPairCode(platform = ''): Promise<{ code: string; platform_hint?: string; created_at: number; expires_at: number }> {
    return request('POST', '/api/channels/pair', { platform })
  },

  revokeChannelBinding(bindingId: string): Promise<{ ok: boolean; binding_id: string }> {
    return request('DELETE', `/api/channels/bindings/${encodeURIComponent(bindingId)}`)
  },

  getAppSettings(): Promise<AppSettings> {
    return request('GET', '/api/settings/app')
  },

  putAppSettings(s: AppSettings): Promise<AppSettings> {
    return request('PUT', '/api/settings/app', s)
  },

  patchAppSettings(patch: AppSettingsPatch): Promise<AppSettings> {
    return request('PATCH', '/api/settings/app', patch)
  },

  // ---- Model settings ----

  getModelSettings(): Promise<ModelSettings> {
    return request('GET', '/api/settings/model')
  },

  putModelSettings(s: ModelSettings): Promise<ModelSettings> {
    return request('PUT', '/api/settings/model', s)
  },

  testModelSettings(s: ModelSettings): Promise<{ ok: boolean; reply?: string; error?: string }> {
    return request('POST', '/api/settings/model/test', s)
  },

  // ---- Chat sessions (worktree-isolated threads) ----
 
  sessions(project?: string): Promise<Session[]> {
    const q = project !== undefined ? `?project=${encodeURIComponent(project)}` : ''
    return request('GET', `/api/sessions${q}`)
  },

  createSession(title?: string, project?: string, team?: string[]): Promise<Session> {
    return request('POST', '/api/sessions', {
      title,
      project,
      team: team && team.length > 0 ? team : undefined,
    })
  },

  session(id: string): Promise<Session> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}`)
  },

  /** This node's pinned partner thread — created on first use, idempotent. */
  partnerSession(): Promise<Session> {
    return request('POST', '/api/sessions/partner', {})
  },

  /** Clear a thread's unread badge once the user has engaged with it. */
  markSessionRead(id: string, turnId?: string): Promise<{ ok: boolean }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/read`, turnId ? { turn_id: turnId } : {})
  },

  deleteSession(id: string): Promise<void> {
    return request('DELETE', `/api/sessions/${encodeURIComponent(id)}`)
  },

  sessionDiff(id: string): Promise<SessionDiff> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/diff`)
  },

  sessionMerge(id: string, message?: string): Promise<{ merged: boolean; subject: string }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/merge`, message ? { message } : {})
  },

  /** Undo a recorded session merge — the console's `panda session revert`. */
  sessionRevert(id: string): Promise<{ reverted: boolean; subject: string }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/revert`, {})
  },

  /** Roll a task's git checkout back to its pre-run baseline. */
  taskRevert(id: string): Promise<{ reverted: boolean; restored: string[]; removed: string[]; dir: string }> {
    return request('POST', `/api/tasks/${encodeURIComponent(id)}/revert`, {})
  },

  patchSession(
    id: string,
    body: { title?: string; project?: string; pinned?: boolean; team?: string[]; permission_mode?: string },
  ): Promise<Session> {
    return request('PATCH', `/api/sessions/${encodeURIComponent(id)}`, body)
  },

  /** Batch delete — one round trip for the rail's select-N flow. The reply
   *  splits ids into deleted vs failed so the caller can keep the failed
   *  rows selected rather than pretending they are gone. */
  deleteSessions(ids: string[]): Promise<SessionBulkDeleteResult> {
    return request('POST', '/api/sessions/bulk-delete', { ids })
  },

  cancelSession(id: string, operationID: string): Promise<{ id: string; operation_id: string; cancelled: boolean }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/cancel`, { operation_id: operationID })
  },
  sessionRound(id: string, round: string): Promise<{ state: 'running' | 'review' | 'finished' | 'interrupted' }> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/rounds/${encodeURIComponent(round)}`)
  },
  conversationState(id: string): Promise<ConversationState> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/control`)
  },
  controlConversation(id: string, control: ConversationControl): Promise<ConversationState> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/control`, control)
  },
  stopSessionRound(id: string, round: string): Promise<{ stopped: boolean }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/rounds/${encodeURIComponent(round)}/stop`, {})
  },

  /** The server-owned conversations beside a thread: the history list plus one
   *  transcript. This is the reconnect surface — a pane that reloads
   *  mid-answer reads it instead of starting over. `chat` picks the
   *  conversation to read; the active one is the default. */
  sideConversation(id: string, chat?: string): Promise<SideConversation> {
    const q = chat ? `?chat=${encodeURIComponent(chat)}` : ''
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/side${q}`)
  },

  /** Start another conversation beside the thread. Nothing is discarded: the
   *  previous chats stay in the list. */
  newSideChat(id: string): Promise<SideConversation> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/side/new`, {})
  },

  /** Move the pane to a stored conversation and read its transcript. */
  selectSideChat(id: string, chatID: string): Promise<SideConversation> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/side/select`, { chat_id: chatID })
  },

  /** Discard one conversation and cancel its running ask. */
  deleteSideChat(id: string, chatID: string): Promise<SideConversation> {
    return request(
      'DELETE',
      `/api/sessions/${encodeURIComponent(id)}/side?chat=${encodeURIComponent(chatID)}`,
    )
  },

  /** Discard the conversation the pane is showing (a console that predates the
   *  history list uses this as its `+`). */
  resetSideConversation(id: string): Promise<SideConversation> {
    return request('DELETE', `/api/sessions/${encodeURIComponent(id)}/side`)
  },

  /** Answer the pre-execution question a running session turn is parked on.
   *  The same SSE turn resumes; this is not a new ask. */
  answerSessionClarify(
    id: string,
    operationID: string,
    answers: ClarifyAnswer[],
  ): Promise<{ id: string; operation_id: string; answered: boolean }> {
    return request('POST', `/api/sessions/${encodeURIComponent(id)}/clarify`, {
      operation_id: operationID,
      answers,
    })
  },

  /** The approval policy the session's next tier-2 gate will apply. */
  sessionApproval(id: string): Promise<SessionApprovalState> {
    return request('GET', `/api/sessions/${encodeURIComponent(id)}/approval`)
  },

  /** Forget the session's remembered approval answers (session bucket plus
   *  the project row's stored decision). Returns the now-clean state. */
  clearSessionApproval(id: string): Promise<SessionApprovalState> {
    return request('DELETE', `/api/sessions/${encodeURIComponent(id)}/approval`)
  },

  /** Raise the host's own folder chooser and answer with the folder picked.
   *  `defaultPath` is where it opens; `title` is the dialog's caption, which
   *  the caller localizes because the panel does not know the UI language.
   *  No timeout: the OS window stays up until the user decides, and cutting
   *  the request at a minute would discard a choice about to be made. */
  chooseDirectory(defaultPath?: string, title?: string): Promise<ChooseDirectoryResult> {
    const body: Record<string, string> = {}
    if (defaultPath) body.default_path = defaultPath
    if (title) body.title = title
    return request('POST', '/api/dialog/choose-directory', body, { timeoutMs: 0 })
  },

  listDirectories(path?: string): Promise<DirectoryListing> {
    const q = path ? `?path=${encodeURIComponent(path)}` : ''
    return request('GET', `/api/fs/directories${q}`)
  },

  /** The console's node-wide preferences. Today that is the starred
   *  directories; the shape is an object so the next one does not change the
   *  call. */
  prefs(): Promise<Prefs> {
    return request('GET', '/api/prefs')
  },

  /** Star or unstar one directory. The answer is the whole list, so the card
   *  never has to guess what the store holds after a toggle. */
  setFavorite(path: string, favorite: boolean): Promise<Prefs> {
    return request('POST', '/api/prefs/favorite', { path, favorite })
  },

  /** Create one folder (the parent must exist). The picker's "创建文件夹"
   *  row uses it so the directory exists while the card is still open. */
  mkdir(path: string): Promise<{ ok: boolean; path: string }> {
    return request('POST', '/api/fs/mkdir', { path })
  },

  // ---- Reminders ----

  reminders(): Promise<Reminder[]> {
    return request('GET', '/api/reminders')
  },

  createReminder(body: { message: string; after_minutes?: number; due_at?: string; repeat_seconds?: number }): Promise<Reminder> {
    return request('POST', '/api/reminders', body)
  },

  deleteReminder(id: number): Promise<{ deleted: number }> {
    return request('DELETE', `/api/reminders/${id}`)
  },

  // ---- Memory (USER.md / MEMORY.md / DREAMS.md) ----

  memory(): Promise<MemoryFiles> {
    return request('GET', '/api/memory')
  },

  /** Rewrite USER.md / MEMORY.md (§ entries) or DREAMS.md (free-form diary). */
  saveMemory(
    file: 'user' | 'memory' | 'dreams',
    content: string,
    version?: string,
  ): Promise<{ file: string; chars: number; limit: number }> {
    return request('PUT', `/api/memory/${file}`, { content, version })
  },

  /** Create or rewrite one topics/<name>.md file (§ entries). */
  saveMemoryTopic(name: string, content: string, version?: string): Promise<{ topic: string; chars: number; limit: number }> {
    return request('PUT', `/api/memory/topics/${encodeURIComponent(name)}`, { content, version })
  },

  deleteMemoryTopic(name: string): Promise<{ topic: string; status: string }> {
    return request('DELETE', `/api/memory/topics/${encodeURIComponent(name)}`)
  },

  /** Remove one daily/<name>.md warm-layer diary file. */
  deleteMemoryDaily(name: string): Promise<{ daily: string; status: string }> {
    return request('DELETE', `/api/memory/daily/${encodeURIComponent(name)}`)
  },

  /** Apply the diary retention windows (30d archive / 90d delete) right now. */
  pruneMemoryDaily(): Promise<{ status: string }> {
    return request('POST', '/api/memory/daily/prune')
  },

  /** One project's MEMORY.md (§ entries) with its configured cap. */
  projectMemory(name: string): Promise<ProjectMemory> {
    return request('GET', `/api/projects/${encodeURIComponent(name)}/memory`)
  },

  saveProjectMemory(name: string, content: string, version?: string): Promise<{ project: string; chars: number; limit: number }> {
    return request('PUT', `/api/projects/${encodeURIComponent(name)}/memory`, { content, version })
  },

  /** Retained long-term facts, their source files and valid promotion receipts. */
  memoryGraph(entities = 20): Promise<MemoryGraph> {
    return request('GET', '/api/memory/graph?co=1&entities=' + entities)
  },

  // ---- MCP settings ----

  getMCPSettings(): Promise<MCPSettings> {
    return request('GET', '/api/settings/mcp')
  },

  putMCPSettings(s: MCPSettings): Promise<MCPSettings> {
    return request('PUT', '/api/settings/mcp', s)
  },

  // ---- Web Push (approval notifications) ----

  pushStatus(): Promise<{ enabled: boolean }> {
    return request('GET', '/api/push/status')
  },
  pushKey(): Promise<{ key: string }> {
    return request('GET', '/api/push/key')
  },

  pushSubscribe(sub: PushSubscriptionJSON): Promise<{ status: string }> {
    return request('POST', '/api/push/subscribe', sub)
  },

  pushUnsubscribe(endpoint: string): Promise<{ status: string }> {
    return request('POST', '/api/push/unsubscribe', { endpoint })
  },

  // ---- System (version / metrics / audit / skills) ----

  version(): Promise<{ version: string; codename?: string }> {
    return request('GET', '/api/version')
  },

  // ---- Self-update (check / download / apply / discard) ----

  updateStatus(): Promise<UpdateStatus> {
    return request('GET', '/api/update')
  },

  checkUpdate(): Promise<UpdateStatus> {
    return request('POST', '/api/update/check')
  },

  downloadUpdate(): Promise<UpdateStatus> {
    return request('POST', '/api/update/download?background=1')
  },

  applyUpdate(): Promise<UpdateStatus> {
    return request('POST', '/api/update/apply')
  },

  cancelUpdate(): Promise<UpdateStatus> {
    return request('POST', '/api/update/cancel')
  },

  metrics(): Promise<DelegationMetric[]> {
    return request('GET', '/api/metrics')
  },

  verifyAudit(taskId?: string): Promise<{ ok: boolean; scope: string; entries?: number; error?: string }> {
    const q = taskId ? `?task_id=${encodeURIComponent(taskId)}` : ''
    return request('GET', `/api/audit${q}`)
  },

  auditEntries(): Promise<AuditEntry[]> {
    return request('GET', '/api/audit/entries')
  },

  readSkill(skill: SkillEntry, path = 'SKILL.md', offset = 0, sha256 = ''): Promise<SkillRead> {
    const params = new URLSearchParams({ name: skill.name, scope: skill.scope, key: skill.key ?? '', path, offset: String(offset) })
    if (sha256) params.set('sha256', sha256)
    return request('GET', '/api/skills/read?' + params.toString())
  },

  skills(): Promise<SkillEntry[]> {
    return request('GET', '/api/skills')
  },

  approveSkill(name: string, scope?: string, key?: string): Promise<void> {
    return request('POST', '/api/skills/approve', { name, scope, key })
  },

  rejectSkill(name: string, scope?: string, key?: string): Promise<void> {
    return request('POST', '/api/skills/reject', { name, scope, key })
  },

  resetSkill(name: string): Promise<{ ok: boolean; name: string }> {
    return request('POST', '/api/skills/reset', { name })
  },

  hubSkills(query?: string): Promise<HubSkillEntry[]> {
    const p = query ? `?q=${encodeURIComponent(query)}` : ''
    return request('GET', `/api/skills/hub${p}`)
  },

  hubCatalog(query = ''): Promise<HubSkillCatalog> {
    const params = new URLSearchParams({ q: query, meta: '1' })
    return request('GET', '/api/skills/hub?' + params.toString())
  },

  installHubSkill(name: string, scope?: string, force?: boolean): Promise<{ name: string; status: string }> {
    return request('POST', '/api/skills/hub/install', { name, scope, force })
  },

  importSkill(req: ImportSkillRequest): Promise<{ names?: string[]; name?: string; count: number; status: string }> {
    return request('POST', '/api/skills/import', req)
  },

  installRecommendedSkills(): Promise<{ count: number; names: string[]; status: string }> {
    return request('POST', '/api/skills/hub/install-recommended')
  },

  discoverSkill(query: string): Promise<{ name: string; description: string; status: string; is_new: boolean }> {
    return request('POST', '/api/skills/discover', { query })
  },

  // ---- Multi-model registry (TUI /model parity) ----

  models(): Promise<ModelsResponse> {
    return request('GET', '/api/models')
  },

  addModel(req: AddModelRequest): Promise<ModelEntry> {
    return request('POST', '/api/models', req)
  },

  useModel(alias: string, ref?: ModelRef): Promise<ModelEntry> {
    return request('POST', `/api/models/${encodeURIComponent(alias)}/use${refQuery(ref)}`)
  },

  /** Rewrite one registry row in place — the console's "edit". `ref` narrows
   *  which row a legacy config's duplicate alias means. */
  updateModel(alias: string, req: AddModelRequest, ref?: ModelRef): Promise<ModelEntry> {
    return request('PUT', `/api/models/${encodeURIComponent(alias)}${refQuery(ref)}`, req)
  },

  removeModel(
    alias: string,
    ref?: ModelRef,
  ): Promise<{ removed: string; switched_to?: string; cleared?: boolean }> {
    return request('DELETE', `/api/models/${encodeURIComponent(alias)}${refQuery(ref)}`)
  },

  /** The batch form of `removeModel`: one request per connection card, one
   *  config write on the server. `refs` are the rows the card is showing — the
   *  server deletes exactly those and skips ones already gone, so a list that
   *  went stale cannot take a neighbouring account with it. `removed` is what
   *  actually went, not what was asked for. */
  removeModels(
    refs: ModelRefWire[],
  ): Promise<{ removed: number; switched_to?: string; cleared?: boolean }> {
    return request('POST', '/api/models/remove', { refs })
  },

  /** The provider's catalogue plus, when it ships one, the vendor it
   *  attributes each id to (`/v1/models` → `owned_by`). */
  fetchModels(req: ModelRefRequest): Promise<{
    ok: boolean
    alias?: string
    models?: string[]
    owners?: Record<string, string>
    error?: string
  }> {
    return request('POST', '/api/models/fetch', req)
  },

  testModelRef(req: ModelRefRequest): Promise<{ ok: boolean; alias?: string; reply?: string; error?: string }> {
    return request('POST', '/api/models/test', req)
  },

  /** What this machine can already serve: the Codex / Claude Code / OpenCode
   *  configs plus any inference server answering on loopback. Read-only — the
   *  panel probes, it does not write. The scan runs the OpenCode CLI, so the
   *  deadline is longer than a normal call's. */
  async discoverModels(): Promise<{ sources: DiscoverSource[] }> {
    const { sources } = await request<{ sources: DiscoverSource[] }>('GET', '/api/models/discover', undefined, { timeoutMs: 90_000 })
    return { sources: sources.map((source) => ({ ...source, candidates: source.candidates ?? [] })) }
  },

  /** CC Switch's four app rosters, each as its own group. A separate call from
   *  discovery because the console shows it behind its own button and one
   *  roster at a time. */
  async ccswitchGroups(): Promise<{ groups: DiscoverSource[] }> {
    const { groups } = await request<{ groups: DiscoverSource[] }>('GET', '/api/models/ccswitch', undefined, { timeoutMs: 60_000 })
    return { groups: groups.map((group) => ({ ...group, candidates: group.candidates ?? [] })) }
  },

  /** Register the ticked candidates in one write. Items carry a credential
   *  *reference* (`env:NAME`, `codex:<provider>`), never a key: the server
   *  resolves it, so a console session never sees a secret. */
  importModels(items: ModelImportItem[]): Promise<ModelImportResult> {
    return request('POST', '/api/models/import', { items }, { timeoutMs: 80_000 })
  },

  // ---- Plans (TUI /plans parity) ----

  plans(): Promise<PlanSummary[]> {
    return request('GET', '/api/plans')
  },

  plan(id: string): Promise<PlanDetail> {
    return request('GET', `/api/plans/${encodeURIComponent(id)}`)
  },

  // ---- Diagnostics & parity extras ----

  doctor(): Promise<DoctorReport> {
    return request('GET', '/api/doctor')
  },

  /** Apply the repairs behind the given check keys; an empty list means every
   *  fixable finding. `exposure` only matters for a legacy-exposure repair. */
  doctorFix(keys: string[] = [], exposure = ''): Promise<DoctorFixResult[]> {
    return request<{ results?: DoctorFixResult[] }>('POST', '/api/doctor/fix', {
      keys,
      exposure,
    }).then((r) => r.results ?? [])
  },

  contextInfo(): Promise<ContextInfo> {
    return request('GET', '/api/context')
  },

  cost(): Promise<CostReport> {
    return request('GET', '/api/cost')
  },

  /** A prompt-sized blob of one file. `session` anchors a relative path at the
   *  thread's own workspace and admits that worktree as a readable root — the
   *  same ladder /api/fs/file walks. Without it `@same.txt` expands the file
   *  from work_path while the panel is reading the thread's copy. */
  fsRead(path: string, session?: string): Promise<FsReadResult> {
    const q = new URLSearchParams({ path })
    if (session) q.set('session', session)
    return request('GET', `/api/fs/read?${q}`)
  },

  /** One file for the transcript's read-only drawer: the lines around a focus
   *  line, resolved against the thread's own worktree. Distinct from fsRead,
   *  which answers a prompt-sized blob with no line numbers. */
  fsFile(params: { path: string; session?: string; line?: number; count?: number }): Promise<FsFileResult> {
    const q = new URLSearchParams({ path: params.path })
    if (params.session) q.set('session', params.session)
    if (params.line && params.line > 0) q.set('line', String(params.line))
    if (params.count && params.count > 0) q.set('count', String(params.count))
    return request('GET', `/api/fs/file?${q}`)
  },

  /** Where the console should frame a task's artifact. `state: "remote"` means
   *  the bytes are still on the node that ran the task; fetch pulls them. */
  previewTaskArtifact(id: string): Promise<ArtifactPreviewMeta> {
    return request('GET', `/api/tasks/${encodeURIComponent(id)}/artifact/preview`)
  },

  /** The browser pane's frame prefix. An iframe cannot send the Bearer header,
   *  so the pane frames `<prefix>?url=...` where the prefix carries a
   *  capability scoped to that one verb — never the console's own token. */
  browseOrigin(): Promise<{ prefix: string }> {
    return request('GET', '/api/browse/origin')
  },

  /** A project's dev server, as .panda/dev.json declares it. `url` is the
   *  tokenized entry link, present only once the server answers. */
  devStatus(project: string): Promise<DevStatus> {
    return request('GET', `/api/dev/${encodeURIComponent(project)}`)
  },

  /** Start the project's declared dev command. Returns before the server is
   *  ready; poll devStatus for the transition. */
  startDev(project: string): Promise<DevStatus> {
    return request('POST', `/api/dev/${encodeURIComponent(project)}/start`, {})
  },

  /** Stop the project's dev server and close its preview listener. */
  stopDev(project: string): Promise<DevStatus> {
    return request('POST', `/api/dev/${encodeURIComponent(project)}/stop`, {})
  },

  /** Pull a task's artifact back from the executor so the preview has bytes. */
  fetchTaskArtifact(id: string): Promise<{ hash: string; files?: number; already?: boolean; source?: string }> {
    // A cross-node pull can legitimately take minutes on a slow link; the
    // server bounds it with its own transfer budget, and the request context
    // is what stops it if the user walks away.
    return request('POST', `/api/tasks/${encodeURIComponent(id)}/artifact/fetch`, {}, { timeoutMs: 30 * 60_000 })
  },

  /** One directory of the thread's workspace. `session` is what makes an empty
   *  path mean "where this thread works" — its worktree, or its project's work
   *  dir — instead of the node's own data tree. */
  fsFiles(path?: string, session?: string): Promise<FsFilesResult> {
    const q = new URLSearchParams()
    if (path) q.set('path', path)
    if (session) q.set('session', session)
    const qs = q.toString()
    return request('GET', `/api/fs/files${qs ? `?${qs}` : ''}`)
  },

  /** Ask the node to open `path` in the desktop's file manager. The panel
   *  only accepts directories inside its owned roots — the same boundary
   *  /api/fs/read enforces — so this cannot be used to browse the machine. */
  revealPath(path: string): Promise<{ opened: string }> {
    return request('POST', '/api/fs/reveal', { path })
  },

  /** Multipart upload into a session's uploads dir. Returns mention-ready
   *  paths, so the composer inserts whatever the server computed. */
  uploadSessionFiles(id: string, files: File[]): Promise<SessionUploadResult> {
    const body = new FormData()
    for (const f of files) body.append('file', f, f.name)
    return upload('POST', `/api/sessions/${encodeURIComponent(id)}/upload`, body)
  },

  /** Dictation: one recorded clip to the node's speech-to-text endpoint. The
   *  clip carries no filename — MediaRecorder blobs never have one — so the
   *  part's Content-Type is what names the container. A failure here is the
   *  vendor's own sentence (bad model, unsupported format) and is shown as-is. */
  transcribeAudio(clip: Blob): Promise<{ text: string }> {
    const body = new FormData()
    const ext = clip.type.includes('ogg') ? 'ogg'
      : clip.type.includes('mp4') ? 'mp4'
        : clip.type.includes('wav') ? 'wav'
          : 'webm'
    body.append('audio', clip, `dictation.${ext}`)
    return upload('POST', '/api/voice/transcribe', body)
  },
  /** 30-day egress summary plus live pauses and per-source privacy tiers. */
  privacyEgress(): Promise<PrivacyEgressView> {
    return request('GET', '/api/privacy/egress')
  },
  /** One-click pause/resume by source, provider, or the global switch. */
  privacySetPause(body: { scope_kind: string; scope_value?: string; paused: boolean; reason?: string }): Promise<{ scope_kind: string; scope_value: string; paused: boolean; reason: string }> {
    return request('POST', '/api/privacy/pause', body)
  },
  /** Raise or lower one source's privacy tier (standard | strict | local_only). */
  privacySetTier(source: string, tier: string): Promise<{ source: string; tier: string; note: { key: string; text: string } }> {
    return request('POST', '/api/privacy/tier', { source, tier })
  },
}

/** GET /api/privacy/egress — a source- or provider-keyed 30-day egress view. */
export interface EgressScopeRow {
  name: string
  rows: number
  tokens: number
  redacted_rows: number
  redaction_applied: boolean
}

export interface PrivacyPause {
  scope_kind: string
  scope_value: string
  paused: boolean
  reason: string
  created_at: number
  updated_at: number
}

export interface PrivacyEgressView {
  days: number
  since: number
  providers: EgressScopeRow[]
  sources: EgressScopeRow[]
  pauses: PrivacyPause[]
  tiers: Record<string, string>
  tier_values: string[]
  global_paused: boolean
}

// ---- Multi-model registry wire types ----

/** The pair that tells two rows with one alias apart — a legacy config can
 *  hold both, and the address has to say which one is meant. `key` is the
 *  key_fingerprint the list returned, not the secret. */
export interface ModelRef {
  model?: string
  base_url?: string
  key?: string
}

/** One row's address for the batch delete: `ModelRef` again, with the alias the
 *  single-row endpoints take from the path. A row whose alias is missing cannot
 *  be addressed at all, so it is required here rather than optional. */
export interface ModelRefWire extends ModelRef {
  alias: string
}

function refQuery(ref?: ModelRef): string {
  if (!ref) return ''
  const q = new URLSearchParams()
  if (ref.model) q.set('model', ref.model)
  if (ref.base_url) q.set('base_url', ref.base_url)
  if (ref.key) q.set('key', ref.key)
  const s = q.toString()
  return s ? `?${s}` : ''
}

export interface ModelEntry {
  alias: string
  provider?: string
  provider_label?: string
  /** The discovery collector this row was imported from — "codex", "claude",
   *  "opencode", "local". Empty for a hand-written row. The console names a
   *  connection after it instead of showing a relay's loopback address. */
  source?: string
  /** The console's own name for the connection this row belongs to. A
   *  connection has no record of its own — it is the rows sharing a provider,
   *  endpoint, dialect and key — so the name travels on every one of them and
   *  the card paints the first one it sees. Empty = name it from the vendor. */
  conn_name?: string
  api_type: string
  base_url: string
  model: string
  max_tokens?: number
  context_window?: number
  thinking?: string // "on" | "off"; unset = provider default
  thinking_budget?: number
  max_retries?: number
  no_auth?: boolean
  active: boolean
  key_set: boolean
  key_hint?: string
  /** Subscription credential this row signs in with instead of an api_key —
   *  today only "codex", whose token is the CLI's own ChatGPT login. */
  auth?: string
  /** A short digest of the stored key. key_hint is the last four
   *  characters, which two accounts of one vendor can share; the console
   *  groups connections by this instead, so "extend" cannot borrow the
   *  other account's key. Empty when no key is set. */
  key_fingerprint?: string
  /** The stored consent to dial this endpoint over plain http. */
  allow_plaintext?: boolean
  /** True when the stored limit is the catalogue's own answer, i.e. the user
   *  expressed no opinion — the form shows the number as a placeholder. */
  context_auto?: boolean
  max_tokens_auto?: boolean
  auto_context_window?: number
  auto_max_tokens?: number
  /** "endpoint-owner": the endpoint belongs to the row named by warning_arg.
   *  The console turns it into a sentence (and a fix), the wire stays stable. */
  warning_code?: string
  warning_arg?: string
}

export interface ProviderInfo {
  id: string
  label: string
  api_type: string
  base_url: string
  default_model: string
  context_window?: number
  no_auth: boolean
  key_saved: boolean
  region: string
}

export interface ModelsResponse {
  active: ModelEntry
  models: ModelEntry[]
  providers: ProviderInfo[]
}

/** One model a collector found on this machine, shaped like a registry row.
 *  `key_ref` names where the credential lives — an env var, the Codex config,
 *  the Claude settings file — and never carries the secret itself. */
export interface DiscoveredModel {
  id: string
  source: string
  provider: string
  provider_label?: string
  model: string
  label?: string
  base_url: string
  api_type: string
  key_ref?: string
  no_auth?: boolean
  /** Subscription credential the row signs in with instead of a key — today
   *  only "codex", whose token is the CLI's own ChatGPT login. */
  auth?: string
  context_window?: number
  loaded?: boolean
  /** Default tick: the CLI's configured model, a settings-file alias, a live
   *  local server. A vendor's built-in catalogue is listed but unticked. */
  suggested?: boolean
  /** False for a model with no endpoint this build can dial — shown greyed. */
  importable: boolean
  note?: string
  /** The section this row belongs to when one source reports several
   *  endpoints — CC Switch's per-client provider lists. The console draws one
   *  heading per group; both fields are absent for a flat source. */
  group?: string
  group_label?: string
  /** The endpoint answered for this model during the scan. Only loopback rows
   *  are checked — a remote catalogue of forty rows is not worth a minute of
   *  network — so false means "not checked", never "broken". */
  verified?: boolean
  /** The endpoint's own words when a loopback row failed to answer. */
  check?: string
  /** The credential is a literal from a config file that is not shaped like a
   *  secret (a local proxy's "PROXY_MANAGED"). The row still sends it; the
   *  console just must not present it as a key. */
  placeholder?: boolean
  /** Already in `models:`; importing again would only suffix an alias. */
  existing?: boolean
}

export interface DiscoverSource {
  id: string
  label: string
  /** ok | empty | missing | error */
  status: string
  detail?: string
  candidates: DiscoveredModel[]
}

export interface ModelImportItem {
  candidate_id?: string
  provider: string
  model: string
  base_url?: string
  api_type?: string
  key_ref?: string
  no_auth?: boolean
  auth?: string
  context_window?: number
  alias?: string
}

export interface ModelImportResult {
  added: number
  aliases: string[]
  labeled?: number
  completed_ids?: string[]
  skipped?: string[]
  activation_failed?: boolean
}

export interface AddModelRequest {
  provider: string
  model?: string
  api_key?: string
  alias?: string
  /** Display name for the connection this row joins. Omitted = keep the
   *  stored one (an edit that does not touch the name); "" = go back to the
   *  vendor's own name. Every row of the connection carries the same value. */
  conn_name?: string
  /** Alias of the entry whose key this one borrows — says *which* account of
   *  a vendor is being extended when one vendor is registered twice. */
  reuse_from?: string
  /** The lender row's key_fingerprint. The alias alone resolves to the first
   *  row carrying it, which is the other account when both share a name. */
  reuse_from_key?: string
  api_type?: string
  base_url?: string
  // Explicit consent to reach a plain-http endpoint (the network guard refuses
  // a non-loopback http endpoint without it).
  allow_plaintext?: boolean
  max_tokens?: number
  /** Put the limit back on the catalogue's answer. Distinct from omitting the
   *  number, which means "leave what is stored". */
  max_tokens_reset?: boolean
  context_window?: number
  context_window_reset?: boolean
  thinking?: string // "on" | "off" | "auto"
  thinking_budget?: number
  thinking_budget_reset?: boolean
  max_retries?: number
  max_retries_reset?: boolean
  no_auth?: boolean
  params?: Record<string, unknown>
  headers?: Record<string, string>
  /** Alias of the row to duplicate. The source's key, raw params/headers and
   *  plaintext waiver are filled in server-side — the panel never echoes them
   *  back, so a client-side copy would submit an empty credential. */
  copy_from?: string
  /** The source row's key_fingerprint, when two rows share its alias. */
  copy_from_key?: string
}

export interface ModelRefRequest {
  alias?: string
  provider?: string
  api_key?: string
  model?: string
  api_type?: string
  base_url?: string
  allow_plaintext?: boolean
}

// ---- Plan wire types ----

export interface PlanSummary {
  plan_id: string
  stages: number
  done: number
  withdrawn?: number
  failed: number
  running: number
  review: number
  goal?: string
  stage_ids?: string[]
  created_at: number
  updated_at: number
}

export interface PlanArtifact {
  stage?: string
  hash: string
  source?: string
}

export interface ArtifactEntry {
  path: string
  mode: number
  size: number
}

export interface ArtifactFileList {
  id: string
  hash: string
  entries: ArtifactEntry[]
}

/** fetchBlob is the binary sibling of request(): same Bearer header and
 *  401 eviction, but hands back the raw bytes. Downloads and image previews
 *  need it — an <a href> or <img src> cannot carry Authorization. */
export async function fetchBlob(path: string): Promise<Blob> {
  const headers: Record<string, string> = {}
  const token = currentToken()
  if (token) headers.Authorization = `Bearer ${token}`
  const devToken = currentDeviceToken()
  if (devToken) headers['X-Device-Token'] = devToken
  const res = await fetch(path, { headers, signal: AbortSignal.timeout(120_000) })
  if (!res.ok) {
    const failure = unauthorizedFailure(res, await res.text().catch(() => ''))
    if (failure.clear) {
      clearToken()
      unauthorizedListeners.forEach((fn) => fn())
    }
    throw failure.err
  }
  return res.blob()
}

export interface PlanStage {
  blocked_by?: string
  stage: string
  task_id: string
  title?: string
  state: string
  owner?: string
  executor?: string
  target?: string
  final?: boolean
  needs?: string[]
  inputs?: PlanArtifact[]
  output_artifact?: string
  created_at: number
  updated_at: number
  priority?: string
}

export interface PlanDetail {
  plan_id: string
  stages: PlanStage[]
}

// ---- Diagnostics wire types ----

export interface DoctorCheck {
  key: string
  ok: boolean
  pairs?: string[]
  /** Repair id for a failure the console can fix itself (path, secret,
   *  exposure, retention, adapters); absent means the fix is a human
   *  decision. */
  fix?: string
}

export interface DoctorFixResult {
  /** The check this repair ran for. */
  key: string
  fix: string
  ok: boolean
  /** i18n key for the outcome sentence. */
  msg: string
  pairs?: string[]
  /** The running process keeps its old settings until a restart. */
  restart?: boolean
}

export interface DoctorReport {
  checks: DoctorCheck[]
  problems: number
}

export interface ContextInfo {
  work_dir?: string
  node_name?: string
  model?: ModelEntry
  memory_files?: number
  project?: string
  project_work_dir?: string
  has_card?: boolean
}

export interface CostExecutor {
  executor: string
  calls: number
  tokens: number
  cost_usd: number
  successes: number
}

export interface CostReport {
  total_tokens: number
  total_cost_usd: number
  calls: number
  success_rate: number
  by_executor: CostExecutor[]
  since: number
  unavailable?: boolean
}

export interface FsFileEntry {
  name: string
  path: string
  dir: boolean
  size?: number
  mod_ts?: number
}

export interface FsFilesResult {
  current: string
  entries: FsFileEntry[]
}

export interface FsReadResult {
  path: string
  content: string
  size: number
  truncated: boolean
}

/** One file window from /api/fs/file. Start/End are 1-based line numbers of
 *  Content; TotalLines is -1 when the file was too large to count. */
export interface FsFileResult {
  path: string
  rel?: string
  content: string
  start: number
  end: number
  total_lines: number
  line?: number
  truncated: boolean
  binary: boolean
  size: number
  ext?: string
}

/** /api/tasks/{id}/artifact/preview. `state` is the only field always present:
 *  "ready" carries the preview URL, "remote" carries where the archive still
 *  lives. */
export interface ArtifactPreviewMeta {
  state: 'ready' | 'remote'
  hash: string
  id?: string
  entry?: string
  kind?: 'html' | 'media' | 'file' | 'none'
  url?: string
  origin?: string
  files?: number
  source?: string
  can_fetch?: boolean
}

/** /api/dev/{project}: a project's declared dev server. `url` is the
 *  tokenized entry link and exists only in `ready`. */
export interface DevStatus {
  project: string
  configured: boolean
  state: 'stopped' | 'starting' | 'ready' | 'failed'
  command?: string
  target?: string
  url?: string
  auto_start?: boolean
  ready_timeout_s?: number
  error?: string
  log?: string
  since?: number
}

export interface SessionDiffStat {
  files_changed: number
  insertions: number
  deletions: number
  untracked: number
  binary?: string[]
  sensitive?: string[]
}

export interface SessionDiff {
  id: string
  branch: string
  changes: { status: string; path: string }[]
  patch: string
  /** Merge-preview roll-up; absent when the stat could not be computed. */
  stat?: SessionDiffStat
}

export interface DelegationMetric {
  id: number
  task_id: string
  delegator: string
  executor: string
  abilities: string
  success: boolean
  latency_ms: number
  tokens: number | null
  created_at: string
}

export interface AuditEntry {
  ts: string
  who: string
  what: string
  target: string
  result: string
  detail: string
}

export interface SkillProvenance {
  source_url: string
  revision: string
  license: string
  sha256: string
}

export interface SkillEntry {
  name: string
  description: string
  scope: string
  key?: string
  status: string
  use_count: number
  builtin?: boolean
  provenance?: SkillProvenance
}

export interface HubSkillEntry {
  name: string
  description: string
  scope: string
  author?: string
  version?: string
  tags?: string[]
  url?: string
  doc_url?: string
  recommended?: boolean
  alias?: string
  installed: boolean
  provenance?: SkillProvenance
}

export interface HubSkillCatalog {
  skills: HubSkillEntry[]
  source: 'bundled' | 'remote' | 'fallback'
}

export interface ImportSkillRequest {
  source?: string
  content?: string
  name?: string
  scope?: string
  project?: string
  device?: string
  pending?: boolean
  force?: boolean
}

export interface ModelSettings {
  provider?: string
  name?: string
  api_type: 'anthropic' | 'openai' | 'responses' | 'google'
  base_url: string
  model: string
  max_tokens: number // 0 = provider/entry default; omitted = keep current
  context_window?: number // 0 = unknown/auto; omitted = keep current
  thinking?: string // "on" | "off" | "auto" | ""; "auto" resets to provider default
  thinking_budget?: number // 0 = provider default; omitted = keep current
  max_retries?: number // 0 = default (5), negative disables; omitted = keep current
  no_auth?: boolean // omitted = keep current
  api_key?: string // write-only: empty = keep the stored key
  api_key_set?: boolean
  api_key_hint?: string
}

export interface MCPSettings {
  command: string // space-separated stdio MCP server argv; "" = disabled
  from_config?: boolean
}

export interface Reminder {
  id: number
  message: string
  due_at: number // Unix seconds — for recurring rows this is the NEXT occurrence
  created_at: number
  fired_at: number // 0 = never fired; for recurring rows it is the LAST fire time
  source: string // "tool" | "cli" | "web"
  repeat_seconds: number // >0 = recurring; the row stays pending between fires
}

export interface MemoryFiles {
  user: string
  memory: string
  dreams: string
  versions: { user: string; memory: string; dreams: string }
  dreams_truncated: boolean
  time: string // node's current time, RFC3339
  user_limit: number // char caps for the live edit counter (config values)
  mem_limit: number
  project_limit: number
  topics: TopicFile[] // topics/*.md — selective-load memory files
  daily: TopicFile[] // warm-layer diary (read-only, newest first)
  legacy_has_content?: boolean // true when Hermes USER/MEMORY/topics/daily hold data
}

/** GET /api/memory/graph — admitted long-term facts and their owning files.
 *  Stable fact IDs survive value changes. Daily history and skill text are
 *  excluded. Promotion edges require a diary receipt for a retained fact. */
export interface MemoryGraphNode {
  id: string
  kind: 'core' | 'topic' | 'project' | 'daily' | 'skill' | 'entity' | string
  /** Owning files vs classified long-term facts. */
  layer?: 'file' | 'entity' | string
  label: string
  category?: 'identity' | 'preference' | 'personal' | 'environment' | 'convention' | 'project'
  key?: string
  chars?: number
  entries?: number // §-entry count (entry-shaped surfaces)
  files?: number // diary node: daily-log count
  status?: string
  /** Evidence mass — entries/files/chars for surfaces, occurrences for
   *  entities — scaling the rendered node. */
  weight?: number
  /** Dated evidence (YYYY-MM-DD) where the data honestly carries it; empty
   *  means "always visible" on the timeline. */
  first_seen?: string
  last_seen?: string
  /** Retained assertion text (fact nodes only) — the
   *  detail card shows them so a node explains itself. */
  evidence?: string[]
}

export interface MemoryGraphEdge {
  from: string
  to: string
  kind: 'promotion' | 'reference' | 'mention' | 'co' | string
  weight?: number // evidence count: promotions / mentions / co-occurrences
}

export interface MemoryGraph {
  meta?: { entities_total: number; entities_shown: number; entity_limit: number; entity_max: number }
  nodes: MemoryGraphNode[]
  edges: MemoryGraphEdge[]
}

export interface OperationActivity {
 id: string; sequence: number; round: number; tool_id?: string; name: string
 status: string; input?: unknown; output?: string; started_at: number
 finished_at?: number; truncated?: boolean
}

export interface SessionTurn {
  warning?: string
  idempotency_key?: string
  urgency?: 'quiet' | 'gentle' | 'urgent'
  category?: string
  suggested_replies?: string[]
  snoozed_until?: number
  delivery_status?: 'manual' | 'verified' | 'unverified'
  approval_wait_ms?: number
  activities?: OperationActivity[]
  /** Display-only agent handoff, separate from the bounded replay digest. */
  delivery_attempt_id?: string
  delivery?: string
  delivery_truncated?: boolean
  /** Panda's own judgement of the work (the supervision verdict), display-only
   *  and never replayed. It sits above the delivery so the agent's report is
   *  not mistaken for the house's assessment. */
  verdict?: string
  /** Provider-supplied reasoning summary, never replayed as answer text. */
  thought?: string
  /** Identifies a saved report that closes a multi-task round. */
  round_id?: string
  operation_id?: string
  role: 'user' | 'assistant'
  text: string
  /** `plan` is the multi-stage receipt the panel files when the ask started a
   *  plan instead of a single task (sessions.go, `case "plan"`); its `ref` is
   *  the plan id, so the thread can draw the stages the panda cut the job
   *  into. */
  kind?: 'answer' | 'task' | 'plan' | 'error' | 'plan_confirmation'
  ref?: string
  /** Peer attribution (e.g. "阿墨") when a proactive turn relays a peer note. */
  source_name?: string
  /** Machine reason on an error-kind turn (e.g. "model_config") — the panel
   *  stamps it so a replayed transcript keeps the matching fix-it CTA. */
  code?: string
  /** Classified model-error kind an error turn came from (entry.ErrKind*) —
   *  picks which troubleshooting <details> renders under the bubble.
   *  err_detail is the provider's own bounded reply, shown inside it. */
  err_kind?: string
  err_detail?: string
  /** How long the turn took, stamped by the panel when it files the reply.
   *  Absent on user turns and on transcripts written before the field
   *  existed; the console then has no duration to show. */
  duration_ms?: number
  /** Billed token total (input + output) the entry model consumed for this
   *  turn, stamped when the panel files the reply. Absent on user turns and
   *  on transcripts written before the field existed. */
  tokens?: number
  /** The entry model that wrote the reply, filed with the turn so the console
   *  can name it beside the copy button — including after a reload, where the
   *  live `result` object no longer exists. Absent on user turns, on task
   *  turns (their card names the executor) and on older transcripts. */
  model?: string
  /** When the turn was written, in Unix seconds (the store stamps every turn).
   *  The console prints it beside the copy affordance under a question, so a
   *  long thread can be read against the clock. Absent on transcripts written
   *  before the field existed. */
  ts?: number
  /** Compact, privacy-safe, display-only attribution for why this answer was
   *  produced (recalled memories, active context counts, routing rationale). */
  intelligence?: TurnIntelligence
}

export interface SessionOperation {
  activities?: OperationActivity[]
  last_activity?: string
  tokens?: number
  estimated?: boolean
  started_at?: string
  text?: string
  thought?: string
  progress?: AskStatusEvent
  id: string
  status: 'running' | 'done' | 'review' | 'failed' | 'cancelled' | 'expired' | string
  task_id?: string
  error?: string
  updated_at: string
}

export type GoalStatus = 'active' | 'paused' | 'blocked' | 'usage_limited' | 'budget_limited' | 'complete'
export interface ServerGoal {
  id: string; session_id: string; objective: string; status: GoalStatus
  reason?: string; round_id?: string; generation: number; rounds: number
  tokens: number; token_budget?: number; paused_by_plan: boolean; waiting_for?: string; waiting_round?: string
}
export interface ConversationState {
  planning: boolean; proposal_version: number; proposal?: string
  confirmed_version: number; goal?: ServerGoal
  /** Progress for an unsettled confirmed proposal, including a pending answer. */
  implementation?: {
    round: string; phase: string; detail?: string; task_id?: string
  }
}
export interface ConversationControl {
  action: 'mode' | 'confirm' | 'create' | 'edit' | 'pause' | 'resume' | 'clear' | 'stop'
  planning?: boolean; version?: number; goal_id?: string; objective?: string; token_budget?: number
}

export interface Session {
  id: string
  title: string
  created_at: string
  updated_at: string
  branch?: string
  worktree?: string
  project?: string
  turns: SessionTurn[]
  operation?: SessionOperation
  pinned?: boolean
  /** The thread's agent roster — who may take this conversation's work.
   *  Empty/absent means no restriction. */
  team?: string[]
  /** The thread's permission policy (auto/manual/edits/plan/bypass). Absent
   *  reads as auto. Saved with the thread so it follows it across devices. */
  permission_mode?: string
  kind?: 'primary_partner' | 'work_thread' | 'peer_group'
  /** Mesh-wide id shared by every Panda participating in a peer group. */
  peer_group_id?: string
  initiated_by?: 'user' | 'panda'
  unread_count?: number
  last_read_turn_id?: string
}

export interface SessionBulkDeleteResult {
  deleted: string[]
  failed: { id: string; error: string }[]
}

// ---- SSE transport ---------------------------------------------------------
//
// Both the streaming ask (POST) and the live event feed (GET) speak the same
// `event: …\ndata: …\n\n` framing over fetch + ReadableStream. One shared
// opener + one shared frame parser keep the two call sites honest: the token
// rides in an Authorization header (never in the URL, so it cannot leak via
// access logs, referrer headers, or shared links), and framing bugs get fixed
// exactly once.

/** Incremental SSE frame parser. Feed it decoded chunks; complete frames are
 *  delivered as (event, data) pairs — multi-line `data:` rejoined with \n,
 *  frames without data dropped, unknown lines ignored. Exported for tests. */
export function makeSSEFrameParser(onFrame: (event: string, data: string) => void): {
  push(chunk: string): void
} {
  let parts: string[] = []
  let event = ''
  let dataLines: string[] = []
  let skipLF = false
  let first = true
  const line = (value: string) => {
    if (value === '') {
      const type = event || 'message'
      const data = dataLines
      event = ''
      dataLines = []
      if (data.length > 0) onFrame(type, data.join('\n'))
      return
    }
    const colon = value.indexOf(':')
    const field = colon < 0 ? value : value.slice(0, colon)
    let content = colon < 0 ? '' : value.slice(colon + 1)
    if (content.startsWith(' ')) content = content.slice(1)
    if (field === 'event') event = content
    else if (field === 'data') dataLines.push(content)
  }
  return {
    push(chunk: string): void {
      if (!chunk) return
      if (first) {
        first = false
        if (chunk.startsWith('\uFEFF')) chunk = chunk.slice(1)
      }
      // Scan only new characters. Retaining incomplete line fragments avoids
      // repeatedly concatenating and rescanning a long, fragmented data line.
      let start = 0
      for (let i = 0; i < chunk.length; i++) {
        const char = chunk[i]
        if (skipLF) {
          skipLF = false
          if (char === '\n') {
            start = i + 1
            continue
          }
        }
        if (char !== '\n' && char !== '\r') continue
        parts.push(chunk.slice(start, i))
        const value = parts.length === 1 ? parts[0]! : parts.join('')
        parts = []
        start = i + 1
        skipLF = char === '\r'
        line(value)
      }
      if (start < chunk.length) parts.push(chunk.slice(start))
    },
  }
}

export interface OpenSSEOptions {
  /** Aborting ends the stream promptly. An abort RESOLVES the promise —
   *  callers that need AbortError semantics (the composer's stop button)
   *  re-derive them from their own signal. */
  signal?: AbortSignal
  method?: 'GET' | 'POST'
  /** JSON request body for POST streams. */
  body?: unknown
  /** Fired once the response headers arrive with 2xx — the moment the
   *  (re)connection is proven live. */
  onOpen?(): void
  /** Fired on every chunk that arrives, heartbeat comments included. This is
   *  the stream's liveness clock: a subscriber uses it to tell a live link
   *  from a half-open one the browser will never error on its own. */
  onActivity?(): void
  /** Every complete SSE frame. `data` is the raw payload string. */
  onEvent(event: string, data: string): void
  /** Reject when no bytes arrive for this long. The panel heartbeats every
   *  15s on /api/events and every 5s on the ask streams, so silence past
   *  this window means the connection died without an error. 0 disables the
   *  watchdog (tests that drive a body by hand). */
  idleTimeoutMs?: number
}

/** How long a stream may stay silent before it is presumed dead: three
 *  missed heartbeats on the slowest feed, nine on the fastest. */
export const SSE_IDLE_MS = 45_000

/**
 * Opens one SSE stream over fetch and pumps frames into `onEvent` until the
 * stream ends. Promise semantics:
 *  - natural end of the stream → resolve
 *  - `signal` aborted → resolve (promptly: the parked reader is cancelled)
 *  - silence past `idleTimeoutMs` → reject  (a half-open socket never errors
 *    on its own; the watchdog is what turns it into a reconnect)
 *  - connection error (network failure, non-2xx) → reject (ApiError carries
 *    the status; a 401 also clears the token and fires `unauthorized`)
 */
export async function openSSE(url: string, opts: OpenSSEOptions): Promise<void> {
  const headers: Record<string, string> = { Accept: 'text/event-stream' }
  const token = currentToken()
  if (token) headers.Authorization = `Bearer ${token}`
  const devToken = currentDeviceToken()
  if (devToken) headers['X-Device-Token'] = devToken
  if (opts.body !== undefined) headers['Content-Type'] = 'application/json'

  let res: Response
  try {
    res = await fetch(url, {
      method: opts.method ?? 'GET',
      headers,
      body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
      signal: opts.signal,
    })
  } catch (err) {
    // Aborting while fetch is in flight rejects; that is a clean end, not a
    // fault (the abort-resolves contract above).
    if (isAbort(err) || opts.signal?.aborted) return
    throw err
  }
  if (!res.ok) {
    const failure = unauthorizedFailure(res, await res.text().catch(() => ''))
    if (failure.clear) {
      clearToken()
      unauthorizedListeners.forEach((fn) => fn())
    }
    throw failure.err
  }
  if (!res.body) throw new ApiError(0, 'no response body')
  const reader = res.body.getReader()
  // fetch's own abort does not always propagate to a reader that is parked in
  // read(); cancelling it explicitly ends the loop immediately.
  const onAbort = () => void reader.cancel().catch(() => {})
  opts.signal?.addEventListener('abort', onAbort, { once: true })
  const decoder = new TextDecoder()
  const parser = makeSSEFrameParser(opts.onEvent)
  // Half-open connections are the failure the browser never reports: the
  // path is gone but read() stays parked forever, so the console silently
  // stops updating until someone reloads the page. The server's heartbeat is
  // the other half of this contract — silence past the window cancels the
  // parked read, which ends the loop and rejects below.
  const idleMs = opts.idleTimeoutMs ?? SSE_IDLE_MS
  let stalled = false
  let idle: ReturnType<typeof setTimeout> | null = null
  const armIdle = () => {
    if (idleMs <= 0) return
    if (idle !== null) clearTimeout(idle)
    idle = setTimeout(() => {
      stalled = true
      void reader.cancel().catch(() => {})
    }, idleMs)
  }
  try {
    // The signal may have fired while fetching headers, or onOpen may abort
    // synchronously. Install the reader's listener before calling consumers.
    if (opts.signal?.aborted) return
    opts.onOpen?.()
    if (opts.signal?.aborted) return
    armIdle()
    for (;;) {
      const { done, value } = await reader.read()
      if (done || opts.signal?.aborted) break
      armIdle()
      opts.onActivity?.()
      if (opts.signal?.aborted) break
      parser.push(decoder.decode(value, { stream: true }))
    }
  } catch (err) {
    if (!isAbort(err) && !opts.signal?.aborted) throw err
  } finally {
    if (idle !== null) clearTimeout(idle)
    opts.signal?.removeEventListener('abort', onAbort)
    // A consumer callback or read can throw before EOF. Always close the
    // network body and release its lock, including on those failure paths.
    void reader.cancel().catch(() => {})
    reader.releaseLock()
  }
  // A cancelled reader ends the loop cleanly — still an abort-driven end.
  if (stalled && !opts.signal?.aborted) {
    throw new ApiError(0, 'event stream stalled')
  }
}

// ---- Streaming session ask (SSE over fetch POST) ----

/** One `status` SSE event. `text` is the server's English fallback; `kind`
 *  names the milestone ("task", "plan", "tool", "route", "exec", "spawn",
 *  "judge", "wait", "retry", "offline") so the console can re-phrase it in the
 *  user's locale. "spawn" marks a delegate fan-out — one per sub-agent the
 *  parent dispatched. The retry fields are populated when kind === 'retry';
 *  "offline" carries `detail` ("waiting" | "resumed") plus `waited_ms`. */
export interface AskStatusEvent {
  text: string
  kind?: string
  attempt?: number
  max?: number
  delay_ms?: number
  http_status?: number
  reason?: string
  /** kind === 'spawn': the child's label and its parallel-mode descriptor
   *  ("isolated", or the claimed lane paths) so the console phrases the
   *  fan-out milestone in the browser's own language. */
  name?: string
  detail?: string
  /** kind === 'offline': how long the outage lasted, on the "resumed" event. */
  waited_ms?: number
}

/** Structured fields on an `error` SSE event beyond the message. `kind` is
 *  the classified model-error kind (entry.ErrKind*) the console maps to a
 *  troubleshooting hint block; `http_status`/`detail` come from the provider. */
export interface AskErrorInfo {
  code?: string
  kind?: string
  http_status?: number
  detail?: string
}

export interface AskStreamHandlers {
  onActivity?(record: OperationActivity): void
  /** Chain-of-thought, on its own stream. Display-only (D14): never merge it
   *  into the answer or the stored turn. */
  onReasoning(text: string): void
  onDelta(text: string): void
  /** Live token usage for this turn: cumulative across every model call the
   *  ask made. `estimated` marks the output share as a character-based guess
   *  rather than the provider's own count. */
  onUsage?(input: number, output: number, estimated?: boolean): void
  onStatus(text: string, ev?: AskStatusEvent): void
  onOperation(operationID: string, sideChatID?: string): void
  /** A task row this turn dispatched, sent the moment the row exists — well
   *  before `onResult`, because the turn keeps running until the task
   *  settles. It is the console's handle on the work while it executes. */
  onTask?(taskID: string): void
  onResult(r: AskResult): void
  /** A note the round loop actually folded into its prompt, with the round that
   *  carries it. The note was accepted earlier (POST /api/sessions/{id}/messages);
   *  this event is the proof it reached the model, so the console can stop
   *  calling it "queued". Fires zero or more times per turn. */
  onSteer?(text: string, round: number): void
  /** A pre-execution question the running turn is parked on. Answer it with
   *  answerSessionClarify(sessionID, operationID, answers); the same stream
   *  resumes. */
  onQuestion?(spec: ClarifySpec, operationID: string): void
  /** Notes the turn ended without any round reading. They are not lost: the
   *  server parked them and the console opens the next turn with them (see
   *  `resumeQueued` on askSessionStream). Fires at most once, after the last
   *  result, before the stream closes. */
  onQueuedTurn?(text: string, count: number): void
  /** `code` carries the panel's machine reason when one exists —
   *  "model_config" marks the fix-in-settings class of failure. */
  onError(message: string, code?: string, info?: AskErrorInfo): void
}

/** POST /api/sessions/{id}/ask and consume its SSE stream. Resolves when the
 * stream ends; errors surface through onError (and reject on transport
 * failure before the stream starts).
 *
 * `signal` aborts the request mid-stream — that is what the composer's stop
 * button is wired to. An abort rejects with an `AbortError`, which the caller
 * is expected to recognize rather than report as a failure: the partial reply
 * already on screen is the useful outcome. */
export async function askSessionStream(
  id: string,
  prompt: string,
  authorize: boolean,
  h: AskStreamHandlers,
  signal?: AbortSignal,
  node?: string,
  /** The thread's roster as the composer shows it. Undefined keeps whatever
   *  the session already carries; an empty array clears the restriction. */
  agents?: string[],
  /** The permission mode to send this turn under. Undefined keeps the
   *  thread's stored policy; the console normally PATCHes the session on a
   *  flip, so this only covers a send that races the PATCH. */
  permissionMode?: string,
  /** Marks this ask as the automatic continuation of notes a finished turn
   *  never read. The server drains its parked notes as this turn's input.
   *  Send an empty `prompt` and read the accepted text from the session. */
  resumeQueued?: boolean,
  /** The current prompt's interaction mode, independent of its permissions. */
  mode?: 'plan',
  /** The proposal version the reviewer was looking at. A plan revision that
   *  names a version the store has already replaced is refused instead of
   *  retiring the newer proposal. */
  planVersion?: number,
  replyTo?: string,
  fallbackAgents?: string[],
): Promise<void> {
  await openSSE(`/api/sessions/${encodeURIComponent(id)}/ask`, {
    method: 'POST',
    body: {
      prompt,
      authorize,
      node: node || undefined,
      agents,
      fallback_agents: fallbackAgents,
      permission_mode: permissionMode || undefined,
      resume_queued: resumeQueued || undefined,
      mode,
      plan_version: planVersion || undefined,
      reply_to: replyTo || undefined,
      // Server-written prose for this round (its closing summary) is read
      // back here, so the round records the console's language instead of
      // the engine's.
      locale: locale(),
    },
    signal,
    onEvent: (event, data) => dispatchAskEvent(event, data, h),
  })
  // openSSE resolves on abort; the composer's stop button contract is an
  // AbortError, so surface the abort the way fetch would have.
  if (signal?.aborted) throw new DOMException('aborted', 'AbortError')
}

/** One SSE frame from either ask endpoint. Both streams carry the same event
 *  vocabulary — a side ask is the same engine with a different scope — so the
 *  decode lives once, next to neither caller. */
function dispatchAskEvent(event: string, data: string, h: AskStreamHandlers): void {
  let raw: unknown
  try {
    raw = JSON.parse(data)
  } catch {
    return
  }
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return
  const payload = raw as Record<string, any>
  if (event === 'reasoning') h.onReasoning(payload.text ?? '')
  else if (event === 'activity') h.onActivity?.(payload as OperationActivity)
  else if (event === 'delta') h.onDelta(payload.text ?? '')
  else if (event === 'usage')
    h.onUsage?.(payload.input ?? 0, payload.output ?? 0, Boolean(payload.estimated))
  else if (event === 'status') h.onStatus(payload.text ?? '', payload as AskStatusEvent)
  else if (event === 'operation')
    h.onOperation(payload.operation_id ?? '', typeof payload.side_chat === 'string' ? payload.side_chat : undefined)
  else if (event === 'task') {
    const taskID = typeof payload.task_id === 'string' ? payload.task_id : ''
    if (taskID) h.onTask?.(taskID)
  } else if (event === 'steer') h.onSteer?.(payload.text ?? '', payload.round ?? 0)
  else if (event === 'queued_turn') h.onQueuedTurn?.(payload.text ?? '', payload.count ?? 0)
  else if (event === 'question') {
    const spec = payload.clarification as ClarifySpec | undefined
    if (spec && Array.isArray(spec.questions)) {
      h.onQuestion?.(spec, typeof payload.operation_id === 'string' ? payload.operation_id : '')
    }
  } else if (event === 'result') h.onResult(payload as AskResult)
  else if (event === 'error')
    h.onError(payload.message ?? 'unknown error', payload.code || undefined, {
      code: payload.code || undefined,
      kind: payload.kind || undefined,
      http_status: payload.http_status,
      detail: payload.detail || undefined,
    })
}

/** One stored message in a session's server-side side conversation. It
 *  carries the display-only evidence (tools, tokens) so a reloaded pane shows
 *  what the live stream showed. */
export interface StoredSideTurn {
  operation_id?: string
  activities?: OperationActivity[]
  thought?: string
  role: 'user' | 'assistant'
  text: string
  tools?: string[]
  tokens?: number
  /** The task this answer dispatched, when it started work. */
  task_id?: string
  duration_ms?: number
  error?: string
  ts?: number
}

/** One conversation beside a thread, as the pane's history list sees it. The
 *  title is the chat's first question; `turns` is how many messages it holds. */
export interface SideChatSummary {
  id: string
  title?: string
  turns: number
  updated_at?: number
  /** An answer is still being produced server-side for this chat. */
  running?: boolean
}

/** GET /api/sessions/{id}/side. `chats` is the history the pane's header lists
 *  (newest first); `turns` is the transcript of `chat` — the one asked for, or
 *  the active one. The operation is that chat's latest ask: `running` means the
 *  answer is still being produced server-side, so the pane should keep
 *  following it instead of offering a new question. */
export interface SideConversation {
  chats: SideChatSummary[]
  active?: string
  chat?: string
  turns: StoredSideTurn[]
  operation?: SessionOperation | null
}

/** POST /api/sessions/{id}/ask with `side: true`: the full conversation beside
 *  the thread. The server owns the transcript (Session.SideChats), files the
 *  question before the model runs, and keeps producing the answer after this
 *  stream closes — so the caller sends only the prompt and reads the result
 *  back through GET /api/sessions/{id}/side. `chat` names the conversation the
 *  question belongs to; `fresh` starts a new one instead. */
export async function askSideStream(
  id: string,
  prompt: string,
  opts: { chat?: string; fresh?: boolean },
  h: AskStreamHandlers,
  signal?: AbortSignal,
): Promise<void> {
  await openSSE(`/api/sessions/${encodeURIComponent(id)}/ask`, {
    method: 'POST',
    body: {
      prompt,
      authorize: false,
      side: true,
      side_chat: opts.chat ?? '',
      side_new: !!opts.fresh,
      locale: locale(),
    },
    signal,
    onEvent: (event, data) => dispatchAskEvent(event, data, h),
  })
  if (signal?.aborted) throw new DOMException('aborted', 'AbortError')
}

/** Whether a caught error is an abort (the user pressing stop), not a fault. */
export function isAbort(err: unknown): boolean {
  return err instanceof DOMException && err.name === 'AbortError'
}

// ---- SSE live subscriptions -----------------------------------------------

/** Change payload delivered on `event: change` — the "what changed" portion of
 *  the SSE line: `kinds taskFP/nodeFP/reminderFP/sessionFP/todoFP/pairFP/asstFP`.
 *  Old servers that only send `init` or fewer slots still deserialize safely
 *  (missing slots read as undefined). */
export interface ChangeEvent {
  kinds: string[]
  taskFP?: string
  nodeFP?: string
  reminderFP?: string
  sessionFP?: string
  todoFP?: string
  pairFP?: string
  assistantFP?: string
  raw: string
}

/** SSE subscription options. Pass `trace: true` to opt into the orbit-level
 *  `event: trace` stream; by default you only get `event: change` and the
 *  15-second heartbeat comment — byte-for-byte identical to the old feed. */
export interface SubscribeEventsOptions {
  trace?: boolean
  onChange?: (ev: ChangeEvent) => void
  onTrace?: (ev: TraceEvent) => void
  signal?: AbortSignal
}

/**
 * Opens GET /api/events as a long-lived SSE stream and keeps it alive:
 * transient connection errors, server-side closes and silent half-open
 * sockets all lead to a reconnect — errors and closes through openSSE's own
 * rejection, silence through its idle watchdog (SSE_IDLE_MS). The link also
 * re-dials the moment the browser says it is back (`online`) or the tab
 * becomes visible again with a heartbeat already missed, because neither
 * event makes an already-dead stream fail on its own. Backoff is 1s → 15s
 * except for those forced redials, which go out immediately.
 *
 * The returned Promise resolves when the subscription is deliberately ended —
 * the AbortSignal fires, or the panel answers 401 (which also clears the
 * token and fires `unauthorized`; the gate screen handles the rest, so
 * reconnecting into a revoked token would be pointless).
 *
 * Each successful reconnection delivers a synthetic `onChange` event with
 * kinds ['reconnect'] so subscribers can re-fetch once and reconcile whatever
 * happened while the link was down — the same "refetch after reconnect"
 * semantics the old EventSource path had.
 *
 * Authentication rides in an Authorization: Bearer header via openSSE; the URL
 * stays token-free.
 */
export function subscribeEvents(opts: SubscribeEventsOptions): Promise<void> {
  const params = new URLSearchParams()
  if (opts.trace) params.set('trace', '1')
  const url = '/api/events' + (params.size ? '?' + params.toString() : '')

  return new Promise<void>((resolve) => {
    let stopped = false
    let delay = RECONNECT_MIN_MS
    let attempt = 0
    let timer: ReturnType<typeof setTimeout> | null = null
    // The attempt currently on the wire. A forced redial hangs this one up
    // rather than waiting out the idle watchdog; only `finish` ends the
    // subscription itself.
    let live: AbortController | null = null
    // The next dial should follow the current attempt immediately (the link
    // came back, the tab woke) instead of waiting out the backoff.
    let redialNow = false
    // Last byte that arrived, heartbeat comments included. The heartbeat is a
    // comment, so onEvent never sees it — this clock is the only honest
    // answer to "is this link still moving".
    let lastActivity = Date.now()

    const detachWake = () => {
      if (typeof window !== 'undefined') window.removeEventListener('online', onOnline)
      if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisible)
    }
    const finish = () => {
      if (stopped) return
      stopped = true
      if (timer !== null) {
        clearTimeout(timer)
        timer = null
      }
      detachWake()
      opts.signal?.removeEventListener('abort', onAbort)
      live?.abort()
      live = null
      resolve()
    }
    const onAbort = () => finish()
    if (opts.signal) {
      if (opts.signal.aborted) {
        resolve()
        return
      }
      opts.signal.addEventListener('abort', onAbort, { once: true })
    }

    const dispatch = (event: string, data: string) => {
      if (event === 'conversation') {
        opts.onChange?.({ kinds: ['conversation'], raw: data })
      } else if (event === 'change') {
        if (!opts.onChange) return
        const parts = data.split(' ')
        const kinds = (parts[0] ?? '').split(',').filter(Boolean)
        const fps = (parts[1] ?? '').split('/')
        opts.onChange({
          kinds,
          taskFP: fps[0],
          nodeFP: fps[1],
          reminderFP: fps[2],
          sessionFP: fps[3],
          todoFP: fps[4],
          pairFP: fps[5],
          assistantFP: fps[6],
          raw: data,
        })
      } else if (event === 'trace') {
        if (!opts.onTrace) return
        try {
          const payload = JSON.parse(data || '{}') as any
          opts.onTrace({
            id: payload.id ?? 0,
            ts: payload.ts ?? 0,
            task_id: payload.task_id,
            type: payload.type,
            data: payload.data,
            data_raw: typeof payload.data === 'string' ? payload.data : undefined,
          })
        } catch {
          // Malformed trace frames are dropped: the orbit fall-back is the
          // hydrate-from-getTask() call, not the live stream.
        }
      }
    }

    const scheduleReconnect = () => {
      if (stopped) return
      const wait = delay
      delay = Math.min(delay * 2, RECONNECT_MAX_MS)
      timer = setTimeout(() => {
        timer = null
        connect()
      }, wait)
    }

    /** Hang up the current attempt and re-dial at once. The promise of the
     *  live attempt settles on the abort, and its handler consumes the flag,
     *  so exactly one new connection goes out. */
    const forceRedial = () => {
      if (stopped) return
      if (timer !== null) {
        clearTimeout(timer)
        timer = null
      }
      delay = RECONNECT_MIN_MS
      redialNow = true
      if (live !== null) {
        live.abort()
        return
      }
      redialNow = false
      connect()
    }

    const onOnline = () => forceRedial()
    const onVisible = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return
      // A tab that slept through the heartbeat window may hold a socket the
      // browser never closed. Re-dial so the console reconciles on wake
      // instead of waiting for a change that may never be pushed.
      if (Date.now() - lastActivity >= SSE_IDLE_MS) forceRedial()
    }
    if (typeof window !== 'undefined') window.addEventListener('online', onOnline)
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVisible)

    const connect = () => {
      if (stopped) return
      attempt++
      const nth = attempt
      const ctrl = new AbortController()
      live = ctrl
      const release = () => {
        if (live === ctrl) live = null
      }
      const afterAttempt = () => {
        if (stopped || opts.signal?.aborted) return finish()
        if (redialNow) {
          redialNow = false
          connect()
          return
        }
        scheduleReconnect()
      }
      openSSE(url, {
        signal: ctrl.signal,
        onOpen: () => {
          if (stopped) return
          // Link proven live again: reset the backoff and, when this was a
          // recovery rather than the first connection, tell subscribers to
          // re-fetch once (the synthetic "reconnect" change event).
          delay = RECONNECT_MIN_MS
          if (nth > 1) {
            try {
              opts.onChange?.({ kinds: ['reconnect'], raw: 'reconnect' })
            } catch {
              /* a throwing subscriber must not kill the bus */
            }
          }
        },
        onActivity: () => {
          lastActivity = Date.now()
        },
        onEvent: dispatch,
      })
        .then(() => {
          // Abort-driven or server-side end of the stream. An aborted signal
          // means the subscriber walked away; anything else we treat like a
          // dropped link and re-dial — the old EventSource reconnected on
          // every close too.
          release()
          afterAttempt()
        })
        .catch((err: unknown) => {
          release()
          if (stopped || isAbort(err)) return finish()
          if (err instanceof ApiError && err.status === 401) {
            // Token revoked: openSSE already cleared it and broadcast
            // `unauthorized`. Reconnecting would just hammer a 401.
            return finish()
          }
          afterAttempt()
        })
    }

    connect()
  })
}

const RECONNECT_MIN_MS = 1000
const RECONNECT_MAX_MS = 15000

export interface SkillRead {
 name: string
 scope: string
 key?: string
 path: string
 content: string
 sha256: string
 total_bytes: number
 offset: number
 next_offset: number
 truncated: boolean
 resources?: string[]
}

/** One row of the autonomy schedule, with what the server says it will run
 *  at given the Grants in force. */
export interface AssistantAutonomySlot {
  pool?: AssistantModelPool
  purpose: string
  model: string
  level: string
  allowed_actions: string[]
  bucket: string
  daily_limit_tokens: number
  active_hours: string
  effective_level: string
  missing_grants: string[]
}

export interface AutonomyCapabilities {
  sensing: boolean
  thinking: boolean
  sandbox: boolean
  research: boolean
}

export interface AutonomyPolicy {
  tempo: AssistantModelPoolsResponse['tempo']
  capabilities: AutonomyCapabilities
  active_hours: string
  daily_budget_tier: 'low' | 'standard' | 'high' | 'custom' | string
  daily_budget: number
  model_strategy: string
  external_actions: boolean
  auto_enqueue?: boolean
}

export interface AutonomyInterpretResponse {
  ok: boolean
  policy: AutonomyPolicy
  changes: string[]
  summary: string[]
  slot_count: number
}

export interface AssistantGrant {
  grant_id: string
  action_class: string
  scope_json: string
  expires_at: number
  revoked_at: number
  source: string
  epoch?: number
  created_at: number
}

export interface OutreachConfig {
  im_enabled: boolean
  im_min_urgency: 'urgent' | 'gentle' | 'all' | string
  im_platforms: string[]
  morning_briefing: boolean
  evening_review: boolean
  idle_check_in: boolean
  quiet_start_hour: number
  quiet_end_hour: number
}

export interface SensorySourcesSummary {
  imap_count: number
  calendar_dir: boolean
  rss_count: number
  watch_url_count: number
  vault_count: number
  watch_dir_count: number
  im_bindings: number
  im_platforms: string[]
}

export interface AssistantAutonomy {
  simple_mode?: boolean
  tempo: AssistantModelPoolsResponse['tempo']
  ok: boolean
  enabled: boolean
  paused?: boolean
  slots: AssistantAutonomySlot[]
  purposes: string[]
  levels: string[]
  buckets: string[]
  action_classes: string[]
  models: string[]
  grants: string[]
  grants_detail?: AssistantGrant[]
  policy?: AutonomyPolicy
  summary?: string[]
  outreach?: OutreachConfig
  sources?: SensorySourcesSummary
  recommended_model?: string
  local_model?: string
  registered_models?: RegisteredModelView[]
  effective_models?: Record<string, string>
  model_pools?: Record<string, AssistantModelPool>
}

export interface AssistantAutonomyRequest {
  enabled?: boolean
  policy?: AutonomyPolicy
  outreach?: Partial<OutreachConfig>
  slots?: Array<{
    pool?: AssistantModelPool
    purpose: string
    model: string
    level: string
    allowed_actions: string[]
    bucket: string
    daily_limit_tokens: number
    active_hours: string
  }>
}

export interface AssistantCard {
  card_id: string
  kind: string
  title: string
  summary: string
  artifact_path?: string
  handoff_space_id?: string
  why_json?: string
  status: string
  expires_at?: number
  created_at?: number
  updated_at?: number
}

export interface AssistantScheduleBlock {
  start: string
  end: string
  kind: string
  title: string
  source: string
}

export interface AssistantIntent {
  id: string
  kind: string
  horizon: string
  title: string
  status: string
  domain_safety: string
  opportunity_patterns?: string[]
}

export interface AssistantMemorySearchHit {
  doc_id: string
  scope: string
  content: string
  score: number
  kind?: string
  subject?: string
  category?: string
  importance?: number
  age_days?: number
  rel?: number
  sem?: number
  kw?: number
  visibility?: string
  editable?: boolean
  deletable?: boolean
}

export interface AssistantVaultDoc {
  name: string
  path: string
  sha256: string
  content: string
}

export interface AssistantVaultBrowseDoc extends AssistantVaultDoc {
  rel_path: string
  group: 'profile' | 'world' | 'projects'
}

export interface AssistantWeeklyReview {
  accepted_cards: number
  dismissed_cards: number
  expired_cards: number
  egress_calls: number
  egress_tokens: number
  active_grants: number
  due_drift_count: number
  suggestions: string[]
}

export interface AssistantCardPreviewFile {
  name: string
  content: string
  size: number
  binary?: boolean
}

export interface AssistantMindResponse {
  ok: boolean
  mind: {
    stage: string
    turn_count: number
    worldview?: string[]
    taste?: string[]
    milestones?: string[]
  }
  fractal_counts: Record<string, number>
  chain_ok: boolean
  events_verified: number
  twin?: {
    tensions?: Array<{ key: string; stated: string; revealed: string; observations?: number }>
  }
  weekly_review?: AssistantWeeklyReview
  egress_summary?: Array<{ provider: string; calls: number; total_tokens: number; redacted_calls: number }>
}

export interface AssistantFractalReport {
  daily_created: number
  weekly_created: number
  monthly_created: number
  yearly_created: number
  archived_files: number
}

export interface AssistantPrefConflict {
  conflict_id: string
  scope: string
  attr_key: string
  existing_fact_id: string
  existing_content: string
  proposed_content: string
  status: string
  created_at: number
}

export interface AssistantBlindEvalSummary {
  total_runs: number
  engine_wins: number
  direct_wins: number
  ties: number
  engine_win_rate: number
  meets_gate: boolean
  threshold: number
}

/** The 14-day adoption rate over user decisions on proactive cards. */
export interface AssistantAdoptionSummary {
  adopted: number
  edited: number
  dismissed: number
  undone: number
  missed: number
  synthetic_rows: number
  denominator: number
  rate: number
  measured: boolean
  meets_gate: boolean
  threshold: number
  gate: string
}

export interface AssistantBrainSyncSummary {
  local_seq: number
  local_chain_hash: string
  vault_digest: string
  vault_file_count: number
  pending_outbox: number
  orphan_count: number
}

export interface AssistantBrainStatus {
  ok: boolean
  initialized: boolean
  local_node: string
  is_primary: boolean
  configured_peers: number
  lease: {
    owner_node: string
    epoch: number
    failover_mode: string
    last_heartbeat_at: number
    last_sync_seq: number
  }
  sync_summary?: AssistantBrainSyncSummary
}

export interface AssistantBrainSyncNowResponse {
  ok: boolean
  error?: string
  mesh_peers_triggered: number
  results: Array<{
    peer_key: string
    events_applied: number
    facts_applied: number
    episodes_applied: number
    vault_files_applied: number
    vault_conflicts?: string[]
    lag: number
  }>
  sync_summary?: AssistantBrainSyncSummary
}

export interface AssistantCommitment {
  commitment_id: string
  counterparty: string
  summary: string
  action_class: string
  status: string
  due_at?: number
  direction?: string
  direction_label?: string
  source_kind?: string
  source_ref?: string
  confidence?: number
  waiting_since?: number
  last_followup_at?: number
  waiting?: boolean
  waiting_days?: number
  overdue?: boolean
  created_at?: number
  updated_at?: number
}

export interface AssistantCommitmentsResponse {
  ok: boolean
  commitments: AssistantCommitment[]
  counts?: Record<string, number>
  statuses?: string[]
  actions?: string[]
  server_time?: number
}

export type AssistantMemoryCategory = 'about' | 'preferences' | 'projects' | 'events'

export interface AssistantMemoryFact {
  fact_id: string
  scope: string
  subject?: string
  visibility?: string
  attr_key: string
  category: AssistantMemoryCategory
  content: string
  confidence: number
  provenance_tier: string
  shareable_to_agents: boolean
  updated_at: number
}

export interface AssistantMemoryEpisode {
  episode_id: string
  granularity: string
  period_key: string
  summary: string
  created_at: number
}

export interface AssistantMemoryNarrative {
  path?: string
  content: string
  sha256: string
  source_hash?: string
  user_edited: boolean
  generated_by: string
  updated_at: number
  stale: boolean
}

export interface AssistantPersonalitySliders {
  directness: number
  warmth: number
  humor: number
  taste_strictness: number
  proactive_freq: number
}

export interface AssistantPulse {
  paused: boolean
  cards: AssistantCard[]
  resolved_cards?: AssistantCard[]
  intents: AssistantIntent[]
  commitments?: AssistantCommitment[]
  schedule: AssistantScheduleBlock[]
  recent_captures: Array<{ episode_id: string; summary: string; period_key: string }>
  budgets: Array<{ bucket: string; daily_limit_tokens: number; used_today_tokens: number; paused_until: number }>
  egress_summary: Array<{ provider: string; calls: number; total_tokens: number; redacted_calls: number }>
  innerlife: Array<{ emotion: string; level: number; enabled: boolean }>
  personality?: AssistantPersonalitySliders
  weekly_review: AssistantWeeklyReview
  weekly_notice?: string
  brain_lease?: { owner_node: string; epoch: number; failover_mode: string }
  brain_initialized?: boolean
  preference_conflicts?: AssistantPrefConflict[]
  collider_proposals?: ColliderProposal[]
  subplans?: SubPlanProposal[]
  reminders?: Array<{ id: string; text: string; fire_at: number }>
  todos?: Array<{ id: string; title: string; status: string; due_at: number }>
  relationship_stage?: string
  turn_count?: number
  decision_calibration?: { samples: number; learned_active: boolean; min_samples: number }
  agent_routing_stats?: AgentRoutingStat[]
}

export interface RecalledRef {
  id: string
  title: string
  subject?: string
  score?: number
  source?: string
  kind?: string
  private?: boolean
}

export interface TurnIntelligence {
  recalled_memories?: RecalledRef[]
  active_context?: { commitments?: number; intents?: number; calendar?: number; pending_cards?: number; todos?: number; reminders?: number }
  route_rationale?: { model?: string; pool?: string; fast_path?: boolean; fallback_from?: string; reason?: string }
  skills_loaded?: string[]
  deep_recall_used?: boolean
  memory_tokens?: number
  collision_note?: { trigger?: string; confidence?: number; text?: string; proposal_id?: string }
}

export interface AgentRoutingStat {
  agent: string
  runs: number
  success_rate: number
  avg_latency_ms: number
}

export interface ColliderProposal {
  proposal_id: string
  unresolved_id?: string
  trigger_fragment?: string
  insight_md?: string
  confidence: number
  status: string
  pushed_at?: number
  created_at: number
}

export interface SubPlanProposal {
  proposal_id: string
  parent_plan_id: string
  anchor_stage: string
  source_task_id?: string
  proposer_node?: string
  sub_plan?: { Goal?: string }
  rationale?: string
  status: string
  created_at: number
  resolved_at?: number
}

export interface NodeProfileData {
  node_id: string
  display_name: string
  bio: string
  updated_at?: string
}

export interface AssistantPoolMember {
  model: string
  weight?: number
  capabilities?: string[]
}

export interface AssistantModelPool {
  members: AssistantPoolMember[]
  strategy?: 'priority' | 'weighted' | 'quota_aware' | 'capability_match'
  daily_limit_tokens?: number
}

export interface RegisteredModelView {
  id: string
  alias: string
  name?: string
  model: string
  provider?: string
  local: boolean
  active: boolean
}

export interface AssistantModelPoolsResponse {
  ok: boolean
  tempo: 'off' | 'light' | 'balanced' | 'abundant'
  simple_mode?: boolean
  model_slots: string[]
  model_pools: Record<string, AssistantModelPool>
  registered_models?: RegisteredModelView[]
  effective_models?: Record<string, string>
}

export interface ProactiveSilenceReason {
  code: string
  blocking: boolean
  params?: Record<string, unknown>
}

export interface ExplorationSnapshot {
  allowed: boolean
  source_paused: boolean
  topics: { topic: string; interest: boolean; visited?: number; observation?: string; hypothesis?: string }[]
  background?: { used: number; limit: number }
}

export interface ProactiveDiagnostics {
  exploration?: ExplorationSnapshot
  paused: boolean
  tempo: 'off' | 'light' | 'balanced' | 'abundant'
  can_speak: boolean
  reasons: ProactiveSilenceReason[]
  material: {
    calendar_upcoming: number
    commitments_due: number
    ephemeral_due: number
    peer_notes: number
    pending_cards: number
    curiosity_ready: boolean
    candidate_ready: boolean
  }
  relationship_stage: string
  relationship_turns: number
  rhythm: {
    late_night_last_night: boolean
    unanswered_streak: number
    budget_remaining: number
    quiet_hours: boolean
  }
  quiet_start_hour: number
  quiet_end_hour: number
  last_proactive_at?: number
  has_curiosity_topic: boolean
  curiosity_allowed: boolean
}

export interface AutonomyDiscoveryBlocker {
  code: string
  kind?: string
  purpose?: string
  detail?: string
  fix?: string
}

export interface AutonomyDiscoveryKindStatus {
  kind: string
  purpose: string
  tempo_ok: boolean
  scheduled: boolean
  policy_ok: boolean
  router_ok: boolean
  candidates: number
  blockers?: AutonomyDiscoveryBlocker[]
}

export interface AutonomyDiscoveryExplanation {
  tempo: string
  effective_tempo: string
  enabled: boolean
  paused: boolean
  primary: boolean
  kinds: AutonomyDiscoveryKindStatus[]
  blockers?: AutonomyDiscoveryBlocker[]
  last_tick_at: number
  last_proposal_at: number
}

export interface ProactiveDiagnosticsResponse {
  ok: boolean
  diagnostics: ProactiveDiagnostics
  autonomy?: AutonomyDiscoveryExplanation
  delivery: {
    os_notify: boolean
    push_enabled: boolean
    push_subscriptions: number
    runner_active?: boolean
  }
}

export interface CalendarEventItem {
  delivery_key?: string
  event_id: string
  title: string
  start_at: string
  end_at: string
  kind: 'human_block' | 'agent_block'
  bundle_id: string
  node_kind: 'event' | 'reminder' | 'prep_task' | 'ephemeral_watch' | 'knowledge_artifact'
  owner_peer_id: string
  status: 'active' | 'cancelled' | 'completed'
  prep_summary?: string
  prep_state: string
}

export interface BundleMutationReceipt {
  bundle_id: string
  action: string
  undo_id?: string
  affected_events: number
  affected_entries: number
  preserved_artifacts: number
  conflicts?: CalendarEventItem[]
}

/** Snapshot-free Soft-Undo capability returned with the calendar. The server
 *  never includes the undo snapshot: titles and preparation summaries stay
 *  private while the console still regains its Undo entry after a reopen. */
export interface CalendarUndoToken {
  undo_id: string
  bundle_id: string
  created_at?: string
  expires_at?: string
}

export interface AssistantOrphanSegment {
  orphan_id: string
  epoch: number
  node_name: string
  start_seq: number
  end_seq: number
  chain_hash: string
  summary: string
  recorded_at: number
}

export interface AssistantProtectedRelationship {
  person_id: string
  name: string
  relation: string
  status: string
  note?: string
  updated_at: number
}

export interface LocalJournalItem {
  granularity: 'daily' | 'monthly' | 'yearly'
  period_key: string
  path: string
  content: string
  mod_time: number
}

export interface AssistantJournalResponse {
  ok: boolean
  retention: string
  daily: LocalJournalItem[]
  monthly: LocalJournalItem[]
  yearly: LocalJournalItem[]
  promoted: Array<{ entry_id: string; subject: string; content: string; visibility?: string; origin_class?: string }>
}

export interface PeerCircleCard {
  node_id: string
  display_name: string
  bio: string
  status_line: string
  online: boolean
  unread_count: number
  is_self?: boolean
}

export interface PeerCircleGroup {
  group_id: string
  title: string
  member_ids: string[]
  members: PeerCircleCard[]
  last_at: number
}

export interface PeerCircleGroupMessage {
  group_id: string
  message_id: string
  from_peer_id: string
  from_name: string
  text: string
  sent_at: number
}

export interface AssistantPeerCircleResponse {
  ok: boolean
  peers: PeerCircleCard[]
  notes: Array<{
    note_id: string
    from_peer_id: string
    from_name: string
    summary: string
    importance: number
    received_at: number
  }>
  groups: PeerCircleGroup[]
  group_messages: PeerCircleGroupMessage[]
}
