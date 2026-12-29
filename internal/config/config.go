// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config loads PANDA node configuration from YAML.
package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/trust"
	"gopkg.in/yaml.v3"
)

// Config is the top-level node configuration.
type Config struct {
	CardPath  string          `yaml:"card_path,omitempty"`
	Node      NodeConfig      `yaml:"node"`
	Network   NetworkConfig   `yaml:"network"`
	Storage   StorageConfig   `yaml:"storage"`
	Log       LogConfig       `yaml:"log"`
	Model     ModelConfig     `yaml:"model"`
	Models    []ModelConfig   `yaml:"models,omitempty"`
	Push      PushConfig      `yaml:"push"`
	MCP       MCPConfig       `yaml:"mcp"`
	Search    SearchConfig    `yaml:"search"`
	Injection InjectionConfig `yaml:"injection"`
	Routing   RoutingConfig   `yaml:"routing"`
	Memory    MemoryConfig    `yaml:"memory"`
	// Journal is this node's independent diary and its retention policy.
	Journal JournalConfig `yaml:"journal,omitempty"`
	// Delegation bounds the sub-agent orchestration a running task may build:
	// how many PANDA_DELEGATE children it may spawn, how many of them run at
	// once, and how deep the causal tree may grow.
	Delegation DelegationConfig `yaml:"delegation"`
	Approval   ApprovalConfig   `yaml:"approval"`
	Timeouts   TimeoutsConfig   `yaml:"timeouts"`
	Execution  ExecutionConfig  `yaml:"execution"`
	Messages   MessagesConfig   `yaml:"messages"`
	UI         UIConfig         `yaml:"ui"`
	Skills     SkillsConfig     `yaml:"skills"`
	Sandbox    SandboxConfig    `yaml:"sandbox"`
	// ASR is the speech-to-text endpoint behind the composer's dictation
	// button. It is deliberately separate from `model:` — a chat model cannot
	// transcribe, and the two routinely live on different vendors. Leaving it
	// empty is not an error: the panel falls back to the active model's
	// endpoint and `whisper-1`, which is what an OpenAI-compatible relay
	// already serves.
	ASR ASRConfig `yaml:"asr"`
	// SelfEvolution is the opt-in self-modification pipeline. Entirely inert
	// while enabled=false: no
	// worktree, no queue, no merge proposals.
	SelfEvolution SelfEvolutionConfig `yaml:"self_evolution"`
	// Hooks are the operator's own commands bound to task lifecycle points.
	// Inert while enabled=false, which is the default: this is the one place
	// the node runs a command nobody typed into a chat.
	Hooks HooksConfig `yaml:"hooks"`
	// Intake is the inbound half of the same loop: a webhook listener that
	// turns a source event into queued work. Inert while enabled=false, which
	// is the default — a port that accepts the internet is opt-in.
	Intake IntakeConfig `yaml:"intake"`
	// Channels configures outbound-first mobile IM gateways (Feishu WS,
	// WeCom/WeChat, QQ Bot WS, DingTalk Stream, Telegram long-polling). Inert
	// while enabled=false.
	Channels ChannelsConfig `yaml:"channels"`
	// Assistant configures v0.2.0 personal assistant sensory sources (web/IMAP
	// watchers), optional local embeddings, semantic distillation, and brain peers.
	Assistant AssistantConfig `yaml:"assistant,omitempty"`
}

// IntakeConfig configures the inbound webhook listener.
//
// The listener is the one surface where somebody other than the operator can
// create work on this node, so every field is a requirement rather than a
// preference: an enabled listener with no secret, no repository or no actor
// list refuses every delivery instead of defaulting open.
type IntakeConfig struct {
	Enabled bool `yaml:"enabled"`
	// Listen is the bind address. Loopback by default; the body is
	// authenticated by the source's HMAC, but the port carries no TLS, so a
	// reverse proxy terminates it before any wider exposure.
	Listen string             `yaml:"listen,omitempty"`
	GitHub GitHubIntakeConfig `yaml:"github,omitempty"`
}

// GitHubIntakeConfig is the admission policy for GitHub deliveries.
type GitHubIntakeConfig struct {
	// Secret is the webhook HMAC key. Required when enabled; prefer
	// OPENPANDA_INTAKE_SECRET so it stays out of the config file.
	Secret string `yaml:"secret,omitempty"`
	// Repos are "owner/name" entries. Empty refuses every delivery.
	Repos []string `yaml:"repos,omitempty"`
	// Actors are the logins allowed to originate work. Empty refuses every
	// delivery.
	Actors []string `yaml:"actors,omitempty"`
	// Mention is the handle a request must address, with or without the "@".
	// Empty disables the check.
	Mention string `yaml:"mention,omitempty"`
	// Self is this node's own login on the source. Its messages are dropped so
	// an agent cannot read its own answer back as a new request.
	Self string `yaml:"self,omitempty"`
	// RequireMention demands the handle in the text. Unset means true; only a
	// source that already delivers addressed events should turn it off.
	RequireMention *bool `yaml:"require_mention,omitempty"`
	// Project is the OpenPanda project the task belongs to. Empty runs it in
	// the node's work path.
	Project string `yaml:"project,omitempty"`
	// Priority places inbound work on the queue board: high, normal or low.
	Priority string `yaml:"priority,omitempty"`
}

// WantsMention reports the addressing requirement, defaulting to true.
func (g GitHubIntakeConfig) WantsMention() bool {
	if g.RequireMention == nil {
		return true
	}
	return *g.RequireMention
}

// Validate refuses a listener that would be reachable but not gate-able.
func (c IntakeConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("config: intake.listen %q is not host:port: %w", c.Listen, err)
	}
	if strings.TrimSpace(c.GitHub.Secret) == "" {
		return fmt.Errorf("config: intake.github.secret is required when intake.enabled is true")
	}
	if len(c.GitHub.Repos) == 0 {
		return fmt.Errorf("config: intake.github.repos is empty — an enabled listener with no repository refuses every delivery")
	}
	for i, repo := range c.GitHub.Repos {
		if !strings.Contains(repo, "/") {
			return fmt.Errorf("config: intake.github.repos[%d] %q is not owner/name", i, repo)
		}
	}
	if len(c.GitHub.Actors) == 0 {
		return fmt.Errorf("config: intake.github.actors is empty — an enabled listener with no allowed actor refuses every delivery")
	}
	switch strings.ToLower(strings.TrimSpace(c.GitHub.Priority)) {
	case "", "high", "normal", "low":
	default:
		return fmt.Errorf("config: intake.github.priority %q is invalid (want high, normal, or low)", c.GitHub.Priority)
	}
	return nil
}

// HooksConfig binds commands to task lifecycle edges.
//
// The list shape (rather than one map entry per event) is what lets a node have
// two reactions to the same edge — a notification and a log line — without
// inventing a syntax for it.
type HooksConfig struct {
	Enabled bool `yaml:"enabled"`
	// TimeoutS is the default budget for a hook that does not set its own.
	TimeoutS int `yaml:"timeout_s,omitempty"`
	// AllowTier2 lets a hook run commands the defense tier grades irreversible.
	// Off by default, and it should stay off unless the operator means it: a
	// hook is unattended by definition, and an irreversible command with no one
	// watching is exactly the case the tier exists for.
	AllowTier2 bool        `yaml:"allow_tier2,omitempty"`
	On         []HookEntry `yaml:"on,omitempty"`
}

// HookEntry is one binding: an event name and the shell command to run.
//
// The command is a template. {task_id}, {title}, {state}, {project}, {owner}
// and {event} are substituted with shell-quoted values — a title is model
// output, and model output is a sentence, not a script.
type HookEntry struct {
	Event    string `yaml:"event"`
	Command  string `yaml:"command"`
	TimeoutS int    `yaml:"timeout_s,omitempty"`
}

// SelfEvolutionConfig gates the self-modification pipeline. Repo is the
// project's git checkout the merge worktree clones from — it is REQUIRED once
// enabled (a node cannot produce patches against a tree it cannot see).
// RebaseOnUpdate lets a self-built node attempt to carry its queued patch
// sets onto a freshly applied official release; conflicts mark the set
// conflicted and the node stays on the release binary (docs/design/self-evolution.md).
// Producers bounds which manifest signers a merge proposal accepts: "self"
// (only this node's own key) or "mesh" (any peer whose tier admits it — the
// cross-node transfer is phase-5, the enum is reserved).
type SelfEvolutionConfig struct {
	Enabled        bool   `yaml:"enabled"`
	Repo           string `yaml:"repo"`
	RebaseOnUpdate bool   `yaml:"rebase_on_update"`
	Producers      string `yaml:"producers"`
}

// Validate checks the self-evolution section's enumerations and required
// fields.
func (s SelfEvolutionConfig) Validate() error {
	if !s.Enabled {
		return nil
	}
	switch s.Producers {
	case "", "self", "mesh":
	default:
		return fmt.Errorf("config: self_evolution.producers %q is invalid (want self or mesh)", s.Producers)
	}
	if strings.TrimSpace(s.Repo) == "" {
		return fmt.Errorf("config: self_evolution.repo is required when self_evolution is enabled — point it at this node's OpenPanda checkout")
	}
	return nil
}

// SkillsConfig controls procedural memory and skills hub settings.
type SkillsConfig struct {
	HubURL string `yaml:"hub_url"`
}

// UIConfig holds front-end preferences. Locale is the language /lang last
// switched to (en | zh-CN | ja | es | de); empty means "detect from the
// environment", which keeps a fresh install following the terminal's LANG.
//
// Mouse picks who owns the terminal mouse in the full-screen TUI:
//
//	"select" (default) — the terminal keeps it, so drag-select and the
//	                     terminal's copy shortcut work; wheel gestures arrive
//	                     as arrow keys via alternate scroll and still scroll
//	                     the transcript.
//	"scroll"           — the app captures it, so the wheel pages the transcript
//	                     and clicks answer the approval/asking buttons, at the
//	                     cost of terminal-native selection.
//
// Empty means "use the default (select)". PANDA_MOUSE overrides this per run,
// and ctrl+t flips it live.
// TermsVersionCurrent is the revision of the terms card a user must accept.
// Bump it when the terms materially change: v1 predates the AGPL relicensing,
// so every acceptance recorded by an MIT-era build carries version 0/1 and is
// re-prompted once. v2 was the AGPL card; v3 adds TERMS.md (full terms of use
// and disclaimer); v4 drops the commercial-license track from the Terms
// (single AGPL licensing), which existing users must re-acknowledge once.
const TermsVersionCurrent = 4

type UIConfig struct {
	Locale        string `yaml:"locale"`
	Mouse         string `yaml:"mouse,omitempty"`
	TermsAccepted bool   `yaml:"terms_accepted,omitempty"`
	// TermsVersion records which terms revision was accepted — a bare
	// terms_accepted bool can't tell a stale MIT-era consent from a current
	// one, and upgrades must re-show the card.
	TermsVersion int `yaml:"terms_version,omitempty"`
	// TermsAcceptedAt records when (UTC, RFC3339) the current terms were
	// accepted — first-order consent evidence. The signed audit chain carries
	// the same event with the node key's attestation whenever a store was
	// open at acceptance time (see core.NewSignedAudit, `panda audit verify`).
	TermsAcceptedAt string `yaml:"terms_accepted_at,omitempty"`
	Onboarded       bool   `yaml:"onboarded,omitempty"`
}

// TermsCurrent reports whether the stored consent covers the current terms
// revision. MIT-era installs have TermsAccepted=true but no version, so the
// version check alone decides.
func (u UIConfig) TermsCurrent() bool {
	return u.TermsAccepted && u.TermsVersion >= TermsVersionCurrent
}

// DefaultASRModel is what the dictation endpoint asks for when the asr section
// names no model. Every OpenAI-compatible vendor that serves speech-to-text at
// /audio/transcriptions answers to this id or aliases it (Groq, SiliconFlow and
// the relays in between), so it is the one default worth carrying.
const DefaultASRModel = "whisper-1"

// ASRConfig is the speech-to-text side of the composer's dictation button: an
// OpenAI-compatible `POST {base_url}/audio/transcriptions`. Empty BaseURL and
// APIKey inherit the active model's — a relay that serves both chat and
// Whisper is the common case, and making the user repeat the endpoint to get a
// microphone working is a worse default than trying the one they already have.
// Language is an ISO-639-1 hint ("zh", "en"); empty lets the vendor detect.
type ASRConfig struct {
	BaseURL  string `yaml:"base_url,omitempty"`
	APIKey   string `yaml:"api_key,omitempty"`
	Model    string `yaml:"model,omitempty"`
	Language string `yaml:"language,omitempty"`
}

// ASRTarget resolves the section against the active model. It never fails: an
// endpoint with nothing configured still returns a usable target (the model's
// own base URL and DefaultASRModel), and the caller reports the upstream's
// refusal — which names the vendor's real reason — instead of a guess about
// missing configuration.
func (a ASRConfig) ASRTarget(active ModelConfig) ASRConfig {
	out := a
	if out.BaseURL == "" {
		out.BaseURL = active.BaseURL
	}
	if out.APIKey == "" {
		out.APIKey = active.APIKey
	}
	if out.Model == "" {
		out.Model = DefaultASRModel
	}
	out.BaseURL = strings.TrimRight(strings.TrimSpace(out.BaseURL), "/")
	out.Model = strings.TrimSpace(out.Model)
	out.Language = strings.TrimSpace(out.Language)
	return out
}

// Injection model strategies (injection.model).
const (
	// InjectionModelAuto injects the panda model endpoint into an agent
	// subprocess only when the agent carries no model credentials of its own
	// (env vars, login state, or its config files) and panda has a model
	// configured. This is the default: agent-native models win.
	InjectionModelAuto = "auto"
	// InjectionModelAlways always overrides the agent with the panda model
	// endpoint (legacy behavior).
	InjectionModelAlways = "always"
	// InjectionModelNever never injects; agents always use their own models.
	InjectionModelNever = "never"
)

// InjectionConfig controls what panda injects into agent subprocesses.
type InjectionConfig struct {
	Model string `yaml:"model"` // auto | always | never (default auto)
	// Agents pins a per-agent model used ONLY for injection. One node model
	// cannot satisfy every agent: a harness that speaks Anthropic Messages
	// (deepseek_harness) rejects an OpenAI-dialect endpoint and vice versa, so
	// switching the node model to please one agent silently removes the
	// failure-time injection rescue for the others. An entry here overrides
	// the node model for that agent's injected env and for the dialect gate
	// that decides whether injection is safe, without touching the model
	// panda's own ask/judge calls use.
	//
	// Keyed by agent name (the capability card's key); the adapter file name
	// ("deepseek_harness.py") also matches, so a renamed card entry still
	// resolves. Unset fields inherit the node model — api_key and model
	// included, so the common case is two lines:
	//
	//	injection:
	//	  agents:
	//	    deepseek_harness:
	//	      api_type: anthropic
	//	      base_url: https://open.bigmodel.cn/api/anthropic
	Agents map[string]ModelConfig `yaml:"agents,omitempty"`
}

// NormalizedModel returns the validated injection.model strategy, defaulting
// to auto when unset.
func (i InjectionConfig) NormalizedModel() string {
	switch i.Model {
	case InjectionModelAlways, InjectionModelNever:
		return i.Model
	default:
		return InjectionModelAuto
	}
}

// RoutingConfig tunes local agent routing.
type RoutingConfig struct {
	// MaxConcurrent caps active agent calls in this worker runtime. Zero
	// uses the capability card capacity. Running calls drain when lowered.
	MaxConcurrent int `yaml:"max_concurrent,omitempty" json:"max_concurrent"`
	// AgentConcurrency applies an additional per-agent cap (name or adapter).
	AgentConcurrency map[string]int `yaml:"agent_concurrency,omitempty" json:"agent_concurrency"`
	// SubagentModels overrides AgentModels for orchestrated children (depth > 0).
	// Missing entries inherit the root agent's choices; an empty list uses
	// the child CLI's default model instead.
	SubagentModels map[string][]string `yaml:"subagent_models,omitempty" json:"subagent_models"`
	// PreferredAgents lists agent names that receive a score bonus during
	// routing, so the user can pin favorites without editing capability cards.
	PreferredAgents []string `yaml:"preferred_agents"`
	// AgentModels lists, per agent, the models that agent's own CLI should
	// prefer, in order. It is an ordered candidate list, not one pin: the
	// adapter takes the first entry its install actually serves and falls
	// back to the next one. Keys are agent names (the capability card's key)
	// or adapter file names. The list rides every agent run as
	// OPENPANDA_AGENT_MODELS, injected or not; an adapter that picks among
	// several served models selects a candidate (opencode.py); single-model
	// CLIs take the first entry.
	// Precedence: an injected model (injection.model=always or an
	// injection.agents pin) still overrides this list, and the adapter's own
	// single-model env pin wins over it. An entry under the OpenCode Go
	// subscription provider needs the CLI's own login (`opencode auth login`)
	// or OPENCODE_API_KEY in the daemon environment; panda's model registry
	// key is not forwarded to the agent CLI.
	//
	//	routing:
	//	  agent_models:
	//	    opencode:
	//	      - opencode-go/kimi-k3
	//	      - opencode-go/deepseek-v4.1-flash
	AgentModels map[string][]string `yaml:"agent_models,omitempty" json:"agent_models"`
	// ToolsPolicy grades the tool face agent adapters run with: minimal
	// (default) keeps each adapter's safe whitelist; extended lifts the
	// restriction so the agent's own skills, sub-agent tooling and MCP
	// servers configured for the work directory are reachable. Widening the
	// tool face is an explicit operator choice, never a default.
	ToolsPolicy string `yaml:"tools_policy"`
	// PandaTools gates the self-management surface agents get: the openpanda
	// MCP server (panda mcp) materialized for MCP-capable CLIs under the
	// extended tools policy, plus the command reference pointing
	// shell-capable agents at the panda binary on PATH. The reference rides
	// under both policies — minimal's whitelist already includes Bash, so
	// knowing the CLI exists grants nothing new — while the MCP server stays
	// extended-only. Nil means enabled; an explicit false closes both paths.
	PandaTools *bool `yaml:"panda_tools"`
	// Reputation opts node scoring into a local track-record term
	// (SECURITY.md): each executor's smoothed success rate out of this
	// node's own delegation_metrics joins the DCPS weighted sum. Default
	// off — it is a routing-behaviour change, and an opt-in one.
	Reputation bool `yaml:"reputation"`
}

// Agent tool policies (routing.tools_policy).
const (
	// ToolsPolicyMinimal keeps the adapter's safe tool whitelist (default).
	ToolsPolicyMinimal = "minimal"
	// ToolsPolicyExtended lifts the whitelist so agent-native skills, the
	// sub-agent Task tool and project MCP servers are usable.
	ToolsPolicyExtended = "extended"
)

// NormalizedToolsPolicy returns the validated agent tools policy, defaulting
// to minimal when unset.
func (r RoutingConfig) NormalizedToolsPolicy() string {
	if r.ToolsPolicy == ToolsPolicyExtended {
		return ToolsPolicyExtended
	}
	return ToolsPolicyMinimal
}

// NormalizedPandaTools reports whether the self-management tool surface is
// enabled (routing.panda_tools, default true). The MCP server still only
// materializes under the extended tools policy; the prompt command reference
// rides under either policy, because the minimal whitelist already includes a
// shell. The flag is an opt-out, not an opt-in.
func (r RoutingConfig) NormalizedPandaTools() bool {
	return r.PandaTools == nil || *r.PandaTools
}

// Default delegation bounds (docs/design/routing-and-scheduling.md). They
// are the runtime's compile-time fallback as well as the load-time fill for
// a config that leaves the section empty.
const (
	// DefaultDelegationMaxChildren caps the total PANDA_DELEGATE children
	// one task may spawn across all its rounds — the same bound the
	// structured result schema advertises as maxItems.
	DefaultDelegationMaxChildren = 8
	// DefaultDelegationFanOut caps how many of a parent's children execute
	// concurrently: extra requests wait for a sibling slot rather than all
	// launching at once. Node-wide concurrency stays bounded separately by
	// the card's MaxConcurrent.
	DefaultDelegationFanOut = 4
	// DefaultDelegationMaxDepth bounds spawn generations: the user's task
	// is depth 0, its children 1, and a task at the limit may not spawn.
	// Mesh hops are bounded separately by scheduler.MaxChainDepth.
	DefaultDelegationMaxDepth = 3
)

// DelegationConfig tunes the sub-agent orchestration limits. Zero or
// negative values fall back to the defaults at load time, so a config
// without a delegation section keeps working.
type DelegationConfig struct {
	// MaxConcurrent bounds all local child agent subprocesses across parents.
	// Zero shares the node-wide budget without an extra child-only cap.
	MaxConcurrent int `yaml:"max_concurrent,omitempty" json:"max_concurrent"`
	// MaxChildren caps the total delegate children one task may spawn
	// across all its rounds (default 8).
	MaxChildren int `yaml:"max_children" json:"max_children"`
	// FanOut caps how many children one parent executes concurrently
	// (default 4).
	FanOut int `yaml:"fanout" json:"fanout"`
	// MaxDepth bounds spawn generations — a task at this depth is refused
	// further delegation (default 3).
	MaxDepth int `yaml:"max_depth" json:"max_depth"`
	// Enabled is a pointer so "absent" (delegation allowed — the pre-toggle
	// behavior) is distinguishable from an explicit `enabled: false` that
	// forbids all agent-driven sub-agent spawning on this node.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled"`
}

// NormalizedDelegation returns the bounds with defaults applied for
// zero/negative fields — the accessor cores read so a config-free process
// gets the same policy as an explicitly configured one.
func (d DelegationConfig) NormalizedDelegation() DelegationConfig {
	if d.MaxChildren <= 0 {
		d.MaxChildren = DefaultDelegationMaxChildren
	}
	if d.FanOut <= 0 {
		d.FanOut = DefaultDelegationFanOut
	}
	if d.MaxDepth <= 0 {
		d.MaxDepth = DefaultDelegationMaxDepth
	}
	return d
}

// Default memory size limits (characters). They override the compile-time
// constants in internal/memory once that package becomes config-driven.
const (
	DefaultMemoryLimitUser    = 5000
	DefaultMemoryLimitMemory  = 10000
	DefaultMemoryLimitProject = 30000
)

// MemoryConfig holds memory-system tunables.
type MemoryConfig struct {
	Limits MemoryLimitsConfig `yaml:"limits"`
	// BlockExternalPromotion, when true, closes the narrow daily->dream
	// repeated-emphasis whitelist for external-sourced log lines so untrusted
	// task titles never promote into global MEMORY.md.
	BlockExternalPromotion bool `yaml:"block_external_promotion,omitempty"`
	// Collider configures the opt-in minimal honest presence collider attached
	// after the daily Dreaming consolidation cycle.
	Collider ColliderConfig `yaml:"collider,omitempty"`
}

// JournalConfig is the node's own first-person diary (local journal retention). It
// lives under data/journal, outside Open Vault, so one node's journal never
// P2P-replicates onto another.
type JournalConfig struct {
	// Retention says what happens to the daily files once their month has been
	// distilled into a monthly journal: compress (default — tar.gz the days
	// and drop the originals), prune (keep only the monthly journal) or keep
	// (leave every daily file in place).
	Retention string `yaml:"retention,omitempty" json:"retention,omitempty"`
}

// ColliderConfig bounds the post-dream collision window (daily budget hard
// cap, high expression threshold, silence by default).
type ColliderConfig struct {
	Enabled            bool    `yaml:"enabled" json:"enabled"`
	MaxDailyCollisions int     `yaml:"max_daily_collisions,omitempty" json:"max_daily_collisions,omitempty"`
	MinConfidence      float64 `yaml:"min_confidence,omitempty" json:"min_confidence,omitempty"`
	PushToChannels     bool    `yaml:"push_to_channels,omitempty" json:"push_to_channels,omitempty"`
}

// MemoryLimitsConfig caps the size of each memory file class. Zero or
// negative values fall back to the defaults at load time, so old config
// files without a memory section keep working.
type MemoryLimitsConfig struct {
	User    int `yaml:"user"`    // USER.md cap (default 5000)
	Memory  int `yaml:"memory"`  // MEMORY.md cap (default 10000)
	Project int `yaml:"project"` // per-project MEMORY.md cap (default 30000)
}

// Approval modes (approval.mode).
const (
	// ApprovalModeAlways requires explicit user approval for every task.
	ApprovalModeAlways = "always"
	// ApprovalModeOnRequest requires approval only when the entry model marks
	// a task as needing it (default).
	ApprovalModeOnRequest = "on-request"
	// ApprovalModeNever never asks; tasks run as classified.
	ApprovalModeNever = "never"
)

// ApprovalConfig controls the task approval gate.
type ApprovalConfig struct {
	Mode string `yaml:"mode"` // always | on-request | never (default on-request)
}

// NormalizedMode returns the validated approval mode, defaulting to
// on-request when unset.
func (a ApprovalConfig) NormalizedMode() string {
	switch a.Mode {
	case ApprovalModeAlways, "strict":
		return ApprovalModeAlways
	case ApprovalModeNever, "auto":
		return ApprovalModeNever
	default:
		return ApprovalModeOnRequest
	}
}

// NodeConfig identifies this node.
type NodeConfig struct {
	Name          string `yaml:"name"`
	ResourceClass string `yaml:"resource_class"`      // Micro | Standard | Full
	Kind          string `yaml:"kind"`                // physical | vm (default physical)
	Identity      string `yaml:"identity,omitempty"`  // stable VM identity; physical nodes use host fingerprint
	CardPath      string `yaml:"card_path,omitempty"` // path to capabilities.yaml
}

// PeerEntry is one network.peers item. The scalar form ("host:port") is the
// pre-trust-zones syntax and unmarshals to {Addr, ""}; the mapping form adds
// a trust tier (SECURITY.md):
// "mesh" keeps today's full delegation, "guarded" narrows what delegates may
// carry toward the peer, "open" admits the node to the directory but bars it
// from task delegation entirely until the offer/bid market exists. Empty
// trust means mesh — a fleet that never names a tier is byte-for-byte the
// old behaviour.
type PeerEntry struct {
	Addr  string `yaml:"addr"`
	Trust string `yaml:"trust,omitempty"`
	// RelayPriority marks this peer as a designated fallback relay: when a
	// destination has failed two punch windows (nat_suspect) and the frame
	// has to leave through transit, this peer is tried as the hop BEFORE
	// the automatic relay election. Empty (the default) means "no opinion —
	// elect as usual".
	//
	// It is a purely local preference, held by the node that sends: nothing
	// about it is advertised, gossiped or imposed on anyone else, and it
	// grants the peer no scheduling weight. Several entries are allowed and
	// are tried in config order — a second relay is a backup for the first,
	// not a second route table.
	RelayPriority string `yaml:"relay_priority,omitempty"`
}

// RelayPriorityFallback is the only non-empty relay_priority value: "use
// this peer first when a suspected-symmetric-NAT destination must be
// relayed". Spelled out as a constant so the config, the core policy and
// the doctor rendering cannot drift on the literal.
const RelayPriorityFallback = "fallback"

// UnmarshalYAML accepts the legacy scalar (a bare address) alongside the
// structured {addr, trust} mapping, so existing configs parse unchanged.
func (e *PeerEntry) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		e.Addr = value.Value
		e.Trust = ""
		e.RelayPriority = ""
		return nil
	}
	type plain PeerEntry
	return value.Decode((*plain)(e))
}

// MarshalYAML writes the scalar form only when the entry carries no
// structured fields, so files that never opted into zones keep their
// original shape on rewrite — and a peer marked as a fallback relay keeps
// that mark through `panda nodes trust`'s config rewrite.
func (e PeerEntry) MarshalYAML() (any, error) {
	if e.Trust == "" && e.RelayPriority == "" {
		return e.Addr, nil
	}
	return struct {
		Addr          string `yaml:"addr"`
		Trust         string `yaml:"trust,omitempty"`
		RelayPriority string `yaml:"relay_priority,omitempty"`
	}{Addr: e.Addr, Trust: e.Trust, RelayPriority: e.RelayPriority}, nil
}

// TrustSendPolicy is the operator-tunable half of the guarded outbound
// exposure ceiling (network.trust.send.guarded). Unset fields fall back to
// the tier's defaults (internal/trust.DefaultSend). Mesh has no table —
// full trust is the ceiling already — and open has none because open peers
// never receive a delegate at all in this phase.
type TrustSendPolicy struct {
	ContextLevel string `yaml:"context_level"` // ceiling: full|pointer|summary
	ProjectPack  *bool  `yaml:"project_pack"`  // ship project memory inline
	Inputs       *bool  `yaml:"inputs"`        // ship artifact/worktree references
	Consent      *bool  `yaml:"consent"`       // let the tier-2 grant ride the delegate
	// Screen lets the tier execute screen-capture tasks — the output IS this
	// desktop's pixels, so the default is deny even under "inputs: true":
	// display content only crosses mesh links unless the operator says
	// otherwise (the same-owner VPS case).
	Screen *bool `yaml:"screen"` // may the tier run screen-capture tasks
}

// TrustAcceptPolicy is the inbound admission rule for delegates whose origin
// is guarded (network.trust.accept.guarded). mode: auto|review|refuse;
// policy_llm: off|shadow|enforce — the optional zero-tool classifier that
// judges the task's desirability before the mode runs; foreign_consent:
// strip|honor — whether the origin's own tier-2 consent may substitute for
// this node's approval (strip = restricted tool face + local irreversible
// review; honor for the same-owner guarded case like an own VPS);
// model_creds: withhold|provide — whether this node's model credentials may
// reach the agent subprocess that origin's work runs in (withhold is the
// default: a semi-trusted peer's task text must not read this node's API
// keys out of env; provide for the same-owner case).
// self_signed: honor|strip|refuse — how work whose origin runs a
// self-evolution-built binary is treated at this tier (strip drops its
// consent grant like foreign_consent; refuse declines the delegate).
type TrustAcceptPolicy struct {
	Mode           string `yaml:"mode"`
	PolicyLLM      string `yaml:"policy_llm"`
	ForeignConsent string `yaml:"foreign_consent"`
	ModelCreds     string `yaml:"model_creds"`
	SelfSigned     string `yaml:"self_signed"`
}

// TrustConfig carries the per-tier trust-zone tables. Only guarded is
// operator-tunable in this phase; mesh is fixed allow-all and open is fixed
// deny, so the only thing the file can express is how wide the guarded
// middle tier sits.
type TrustConfig struct {
	Send   TrustSendConfig   `yaml:"send"`
	Accept TrustAcceptConfig `yaml:"accept"`
	Relay  TrustRelayConfig  `yaml:"relay"`
}

// TrustRelayConfig is the transit-relay permission surface (cross-network
// mesh docs/protocol.md). Transit is the inbound table — whose relayed frames this node
// will forward on; Serve is the outbound one — through which peers' relays
// this node will route its own frames. Both default to the design's policy
// (serve: mesh + guarded, use: mesh only), so a fleet that never touches
// this block behaves exactly as the hard-coded policy before it existed.
//
// MaxKbps and MaxSessions bound what serving others may cost this node:
// max_kbps is a token bucket on relayed bytes (0 = unlimited), and
// max_sessions caps concurrently relayed frames (0 = unlimited) — the
// self-harm protection for a metered link, not a fairness scheduler.
type TrustRelayConfig struct {
	Transit     TrustRelayMatrix `yaml:"transit"`
	Serve       TrustRelayMatrix `yaml:"serve"`
	MaxKbps     int              `yaml:"max_kbps"`
	MaxSessions int              `yaml:"max_sessions"`
}

// TrustRelayMatrix is the per-tier switch table. A nil field means "use the
// built-in default for this matrix", so a config that sets only "open:
// false" keeps every other tier at its design value.
type TrustRelayMatrix struct {
	Mesh    *bool `yaml:"mesh"`
	Guarded *bool `yaml:"guarded"`
	Open    *bool `yaml:"open"`
}

// forLevel returns the operator's explicit answer for a tier, or nil when
// the tier was not mentioned and the caller's default applies.
func (m TrustRelayMatrix) forLevel(l trust.Level) *bool {
	switch l {
	case trust.Mesh:
		return m.Mesh
	case trust.Guarded:
		return m.Guarded
	case trust.Open:
		return m.Open
	}
	return nil
}

// RelayAcceptFor answers "will this node relay a transit frame handed to it
// by a peer at this tier" — the inbound half of docs/protocol.md trust.relay.transit.
func (t TrustConfig) RelayAcceptFor(l trust.Level) bool {
	if v := t.Relay.Transit.forLevel(l); v != nil {
		return *v
	}
	return l != trust.Open
}

// RelayServeFor answers "may this node route its own transit frames through
// a relay at this tier" — the outbound half, trust.relay.serve.
func (t TrustConfig) RelayServeFor(l trust.Level) bool {
	if v := t.Relay.Serve.forLevel(l); v != nil {
		return *v
	}
	return l == trust.Mesh
}

// TrustSendConfig groups the outbound ceilings by tier.
type TrustSendConfig struct {
	Guarded TrustSendPolicy `yaml:"guarded"`
}

// TrustAcceptConfig groups the inbound admission rules by tier.
type TrustAcceptConfig struct {
	Guarded TrustAcceptPolicy `yaml:"guarded"`
}

// Validate checks the trust tables' enumerations. Peer levels themselves are
// validated next to their addresses in Config.Validate.
func (t TrustConfig) Validate() error {
	switch t.Send.Guarded.ContextLevel {
	case "", "full", "pointer", "summary":
	default:
		return fmt.Errorf("config: network.trust.send.guarded.context_level %q is invalid (want full, pointer, or summary)", t.Send.Guarded.ContextLevel)
	}
	switch t.Accept.Guarded.Mode {
	case "", "auto", "review", "refuse":
	default:
		return fmt.Errorf("config: network.trust.accept.guarded.mode %q is invalid (want auto, review, or refuse)", t.Accept.Guarded.Mode)
	}
	switch t.Accept.Guarded.PolicyLLM {
	case "", "off", "shadow", "enforce":
	default:
		return fmt.Errorf("config: network.trust.accept.guarded.policy_llm %q is invalid (want off, shadow, or enforce)", t.Accept.Guarded.PolicyLLM)
	}
	switch t.Accept.Guarded.ForeignConsent {
	case "", "strip", "honor":
	default:
		return fmt.Errorf("config: network.trust.accept.guarded.foreign_consent %q is invalid (want strip or honor)", t.Accept.Guarded.ForeignConsent)
	}
	switch t.Accept.Guarded.ModelCreds {
	case "", "withhold", "provide":
	default:
		return fmt.Errorf("config: network.trust.accept.guarded.model_creds %q is invalid (want withhold or provide)", t.Accept.Guarded.ModelCreds)
	}
	switch t.Accept.Guarded.SelfSigned {
	case "", "honor", "strip", "refuse":
	default:
		return fmt.Errorf("config: network.trust.accept.guarded.self_signed %q is invalid (want honor, strip, or refuse)", t.Accept.Guarded.SelfSigned)
	}
	if t.Relay.MaxKbps < 0 {
		return fmt.Errorf("config: network.trust.relay.max_kbps %d is negative (0 means unlimited)", t.Relay.MaxKbps)
	}
	if t.Relay.MaxSessions < 0 {
		return fmt.Errorf("config: network.trust.relay.max_sessions %d is negative (0 means unlimited)", t.Relay.MaxSessions)
	}
	return nil
}

// SendPolicyFor resolves the outbound ceiling for a tier: defaults plus any
// operator overrides. Only guarded is tunable; mesh and open always return
// the built-ins.
func (t TrustConfig) SendPolicyFor(l trust.Level) trust.SendPolicy {
	p := trust.DefaultSend(l)
	if l != trust.Guarded {
		return p
	}
	g := t.Send.Guarded
	if g.ContextLevel != "" {
		p.MaxContext = g.ContextLevel
	}
	if g.ProjectPack != nil {
		p.ProjectPack = *g.ProjectPack
	}
	if g.Inputs != nil {
		p.Inputs = *g.Inputs
	}
	if g.Consent != nil {
		p.Consent = *g.Consent
	}
	if g.Screen != nil {
		p.Screen = *g.Screen
	}
	return p
}

// AcceptPolicyFor resolves the inbound admission rule for a tier the same
// way: defaults plus guarded overrides.
func (t TrustConfig) AcceptPolicyFor(l trust.Level) trust.AcceptPolicy {
	p := trust.DefaultAccept(l)
	if l != trust.Guarded {
		return p
	}
	g := t.Accept.Guarded
	if g.Mode != "" {
		p.Mode = g.Mode
	}
	if g.PolicyLLM != "" {
		p.PolicyLLM = g.PolicyLLM
	}
	if g.ForeignConsent != "" {
		p.ForeignConsent = g.ForeignConsent
	}
	if g.ModelCreds != "" {
		p.ModelCreds = g.ModelCreds
	}
	if g.SelfSigned != "" {
		p.SelfSigned = g.SelfSigned
	}
	return p
}

// PeerAddrs flattens the configured peer list to the dial addresses every
// pre-zones consumer wants.
func (n NetworkConfig) PeerAddrs() []string {
	out := make([]string, 0, len(n.Peers))
	for _, p := range n.Peers {
		if a := strings.TrimSpace(p.Addr); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// PeerTrustHints returns the configured addr→level map the runtime applies
// to a peer row once its hello resolves an identity. Entries without a tier
// (or an invalid one — validation runs first) are absent.
func (n NetworkConfig) PeerTrustHints() map[string]string {
	var out map[string]string
	for _, p := range n.Peers {
		if p.Trust != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[strings.TrimSpace(p.Addr)] = p.Trust
		}
	}
	return out
}

// RelayFallbackAddrs lists the peers marked relay_priority: fallback, in
// config order. The order IS the preference order — the first one that is
// connected and advertises transit relaying is the hop a nat_suspect
// destination's frames leave on.
func (n NetworkConfig) RelayFallbackAddrs() []string {
	var out []string
	for _, p := range n.Peers {
		if p.RelayPriority != RelayPriorityFallback {
			continue
		}
		if a := strings.TrimSpace(p.Addr); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// NetworkConfig controls the WebSocket listener and manual peers. PanelAddr and
// PanelToken are read only by the optional webui sidecar (webui/cmd/panel), not
// by the kernel daemon.
type NetworkConfig struct {
	// ExposureMode is the single source of truth for every listening socket.
	// See exposure.go for the four modes and the legacy compatibility rule.
	ExposureMode        string      `yaml:"exposure_mode"`          // loopback (fresh installs) | lan | public | legacy
	ListenAddr          string      `yaml:"listen_addr"`            // e.g. ":7836"
	PanelAddr           string      `yaml:"panel_addr"`             // webui sidecar HTTP listener; loopback by default (P1-24)
	PanelToken          string      `yaml:"panel_token"`            // Bearer token guarding /api/* in the webui sidecar
	SharedSecret        string      `yaml:"shared_secret"`          // HMAC secret authenticating node-to-node hellos; the WS listener refuses to start without it
	Peers               []PeerEntry `yaml:"peers"`                  // scalar "worker-1:7836" / "punch:<id>", or {addr, trust, relay_priority} for a zoned peer
	Trust               TrustConfig `yaml:"trust"`                  // trust-zone policy tables; empty means every peer is mesh (pre-feature behaviour)
	MaxConnections      int         `yaml:"max_connections"`        // global concurrent WS connection limit (0 = unlimited)
	MaxConnectionsPerIP int         `yaml:"max_connections_per_ip"` // per-remote-IP concurrent WS connection limit (0 = unlimited)
	// AllowCleartext opts the node back into dialing plaintext ws:// peers
	// beyond the safe set. Hello proves membership, but every frame after it
	// travels unsigned and unencrypted — a network MITM on a plaintext link
	// can read task content AND inject frames (a forged task_delegate is
	// remote code execution). The safe set needs no flag: loopback,
	// Tailscale (CGNAT 100.64.0.0/10, the fd7a:115e:a214::/48 ULA and
	// *.ts.net MagicDNS names) ride an encrypted underlay already. Anything
	// else must be wss://, a punch: entry, or this explicit escape hatch —
	// keeping the flag spelled "cleartext" is deliberate, so opting out is
	// never confused for a good idea.
	AllowCleartext bool `yaml:"allow_cleartext"`
	// AllowCleartextFor is the scoped version of AllowCleartext: CIDRs,
	// literal IPs or exact hostnames where plaintext ws:// dials are also
	// permitted — e.g. ["192.168.0.0/16"] opens the home LAN without
	// disarming the MITM gate for peers anywhere else. Prefer it over the
	// global flag whenever the plaintext links live on one known segment.
	AllowCleartextFor []string `yaml:"allow_cleartext_for"`
	// UDPListen is the farsky datagram-plane bind (encrypted AEAD envelopes +
	// NAT-punch frames). "" follows listen_addr's port on the same host —
	// the default keeps punching available whenever the WS listener is
	// reachable-shaped. "off" disables the plane (constrained nodes that
	// must not open a second socket).
	UDPListen string `yaml:"udp_listen"`
	// STUNServers optionally adds external reflexive-address discovery
	// (RFC 5389 binding). Empty is the privacy-preserving default: nodes
	// answer binding requests for each other, and a hello reply already
	// reports the peer's observed IP, so most meshes never need a public
	// STUN server.
	STUNServers []string `yaml:"stun_servers"`
	// Contacts is this node's DTN contact plan (docs/protocol.md): scheduled
	// transmission windows toward peers that custody routing plans around.
	// Nodes with only always-on links leave it empty — the plan is gossiped
	// in heartbeats like the live adjacency.
	Contacts []ContactConfig `yaml:"contacts,omitempty"`
	// DiscoveryAddr is the LAN discovery UDP socket (broadcast beacons —
	// "a node lives here", no credentials). "" binds :7837; "off" disables
	// both the listener and the announcer. Admission is unaffected by the
	// beacon: pairing still needs the shared secret and the signed hello.
	DiscoveryAddr string `yaml:"discovery_addr"`
	// DiscoveryAutoDial turns a src-pinned LAN beacon into an outbound dial
	// so same-secret nodes join without `nodes admit`: the beacon only
	// supplies the address (and only ever the broadcaster's own — a row is
	// dialed only when its host is the datagram's source IP), the signed
	// hello still decides membership. Default on; false keeps the manual
	// pending-list → admit flow. Ignored without a shared_secret (a hello
	// that cannot authenticate would only churn).
	DiscoveryAutoDial bool `yaml:"discovery_auto_dial"`

	// BootstrapEdges is the rendezvous-edge target K (cross-network mesh
	// M2): how many long-lived edges this node keeps to peers that advertise
	// relay.rendezvous. 0 selects manual mode — no edge is elected and the
	// mesh is exactly the configured peer list, which is the behaviour every
	// release before the feature had.
	BootstrapEdges int `yaml:"bootstrap_edges"`
	// AutoPunch enables the reachability ladder's hole-punch rung: a send
	// with no live track kicks a background dial and then a punch for a
	// directory peer that advertises a udp_port, instead of waiting for a
	// hand-written punch:<id> entry. Explicit punch: entries keep their own
	// semantics either way.
	AutoPunch bool `yaml:"auto_punch"`
	// Transit enables this node's client half of the blind-relay plane: it
	// will hand a frame to a relay hop when it has no live track. The
	// serving half — relaying other members' frames — is governed by
	// trust.relay, so a node can consume relays without ever serving one.
	Transit bool `yaml:"transit"`
	// Rendezvous is this node's own willingness to be a rendezvous point:
	// "auto" advertises the role only once this node can prove reachability
	// (a globally routable advertised address today; the AutoNAT callback
	// proof upgrades this in P5), "always" is an operator assertion that
	// skips the proof, "never" keeps the role off the card entirely. Reading
	// OTHER nodes' rendezvous rows is unaffected — a node that never serves
	// still uses everyone else's edges.
	Rendezvous string `yaml:"rendezvous"`
}

// defaultDiscoveryAddr is the port LAN-discovery binds when the operator
// left discovery_addr empty — distinct from the WS listen port so a beacon
// never collides with the task plane.
const defaultDiscoveryAddr = ":7837"

// DiscoveryAddrOrDefault resolves the discovery bind for callers that have
// already excluded "off": an empty value means the default beacon port.
func (n NetworkConfig) DiscoveryAddrOrDefault() string {
	if n.DiscoveryAddr == "" {
		return defaultDiscoveryAddr
	}
	return n.DiscoveryAddr
}

// DiscoveryEnabled reports whether LAN discovery is on for this node — the
// one answer every surface that renders a discovered-device list asks. The
// exposure modes that keep the node to itself force discovery_addr to "off"
// while loading (applyExposure), so a config that merely LOOKS discovery-on
// (the file `panda init` wrote for 0.1.5–0.1.7 pairs `exposure_mode:
// loopback` with `listen_addr: 0.0.0.0:7836` and `discovery_auto_dial:
// true`) is not. Testing the mode as well keeps a config that never went
// through Load — Default(), a hand-built struct — from reporting a listener
// its own exposure forbids.
func (n NetworkConfig) DiscoveryEnabled() bool {
	switch n.Exposure() {
	case ExposureLoopback, ExposurePublic:
		return false
	}
	return n.DiscoveryAddr != "off"
}

// DiscoveryOffCause names the setting that keeps LAN discovery off, spelled
// the way the operator finds it in config.yaml — the remediation every
// discovered-device list prints when it is empty for that reason. Empty while
// discovery is on.
func (n NetworkConfig) DiscoveryOffCause() string {
	if n.DiscoveryEnabled() {
		return ""
	}
	switch n.Exposure() {
	case ExposureLoopback, ExposurePublic:
		return "network.exposure_mode: " + n.Exposure()
	}
	return `network.discovery_addr: "off"`
}

// ContactConfig is one scheduled transmission window. start/end accept an
// RFC3339 timestamp ("2026-09-25T02:00:00Z") or unix seconds; period accepts
// a Go duration ("24h") or seconds and repeats the window when set;
// rate_bps is the window's usable bitrate — the custody router refuses a
// bundle whose transfer cannot finish before close (0 = unknown, size never
// disqualifies).
type ContactConfig struct {
	Peer    string `yaml:"peer"`
	Start   string `yaml:"start"`
	End     string `yaml:"end"`
	Period  string `yaml:"period,omitempty"`
	RateBps int64  `yaml:"rate_bps,omitempty"`
}

// ContactPlanEntry is a ContactConfig resolved to absolute unix times.
type ContactPlanEntry struct {
	Peer    string
	Start   int64
	End     int64
	Period  int64
	RateBps int64
}

// Resolve validates and normalizes the window to unix seconds.
func (c ContactConfig) Resolve() (ContactPlanEntry, error) {
	e := ContactPlanEntry{Peer: strings.TrimSpace(c.Peer), RateBps: c.RateBps}
	if e.Peer == "" {
		return e, fmt.Errorf("contact: peer is required")
	}
	var err error
	if e.Start, err = parseContactTime(c.Start); err != nil {
		return e, fmt.Errorf("contact %s: start: %w", e.Peer, err)
	}
	if e.End, err = parseContactTime(c.End); err != nil {
		return e, fmt.Errorf("contact %s: end: %w", e.Peer, err)
	}
	if e.End <= e.Start {
		return e, fmt.Errorf("contact %s: end must be after start", e.Peer)
	}
	if s := strings.TrimSpace(c.Period); s != "" {
		if d, derr := time.ParseDuration(s); derr == nil {
			e.Period = int64(d.Seconds())
		} else if v, verr := strconv.ParseInt(s, 10, 64); verr == nil {
			e.Period = v
		} else {
			return e, fmt.Errorf("contact %s: period %q: not a duration or seconds", e.Peer, s)
		}
		if e.Period <= 0 {
			return e, fmt.Errorf("contact %s: period must be positive", e.Peer)
		}
	}
	return e, nil
}

// parseContactTime reads an RFC3339 timestamp or a unix-seconds integer.
func parseContactTime(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty timestamp")
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil {
		return v, nil
	}
	return 0, fmt.Errorf("%q is neither RFC3339 nor unix seconds", s)
}

// StorageConfig controls local persistence.
type StorageConfig struct {
	DBPath       string `yaml:"db_path"`
	ContextPath  string `yaml:"context_path"`
	MemoryPath   string `yaml:"memory_path"`   // Hermes personal memory root (memory/)
	ProjectsPath string `yaml:"projects_path"` // per-project memory root (projects/)
	SkillsPath   string `yaml:"skills_path"`   // procedural-memory root (skills/)
	WorkPath     string `yaml:"work_path"`     // agents execute here; scope drift is measured against it
	ArtifactPath string `yaml:"artifact_path"` // packed task artifacts (artifacts/), named by hash
	// ArtifactExtraPaths are additional pool volumes (other disks, mounted
	// media). A write lands on the volume with the most usable space that
	// fits it — extra paths add capacity, they do not replicate.
	ArtifactExtraPaths []string `yaml:"artifact_extra_paths"`
	// ArtifactMaxBytes bounds a single artifact, packed or unpacked. Zero —
	// the default — accepts whatever a volume can hold: the transport streams
	// in 1 MiB chunks, so size never translates into memory pressure, and
	// free space is the honest bound. Set it on nodes where artifacts share
	// a disk with more delicate state.
	ArtifactMaxBytes int64 `yaml:"artifact_max_bytes"`
	// ArtifactMinFreeBytes is the headroom every volume keeps between the
	// pool's last byte and a full disk — a full filesystem wedges SQLite's
	// WAL, so an artifact may fill a volume only down to this mark. The
	// default is 256 MiB; 0 disables the watermark.
	ArtifactMinFreeBytes int64 `yaml:"artifact_min_free_bytes"`
	// TaskRetentionDays bounds how long a settled task row (done, failed,
	// cancelled, expired) and its event timeline are kept before the hourly
	// sweep deletes them. A daemon's task table otherwise only grows, and
	// every task listing pays for the archive. Omitted means the default
	// (30 days); an explicit 0 disables the sweep and keeps everything.
	// review tasks never age out — a row parked for a human is not history.
	TaskRetentionDays *int `yaml:"task_retention_days,omitempty"`
}

// DefaultTaskRetentionDays is how long settled task history is kept when the
// config does not say: a month is long enough that anything worth revisiting
// has been, short enough that the board stays a working set.
const DefaultTaskRetentionDays = 30

// EffectiveTaskRetentionDays resolves the retention knob: unset means the
// default, explicit 0 means keep forever.
func (s StorageConfig) EffectiveTaskRetentionDays() int {
	if s.TaskRetentionDays == nil {
		return DefaultTaskRetentionDays
	}
	return *s.TaskRetentionDays
}

// LogConfig controls structured logging.
type LogConfig struct {
	Level string `yaml:"level"` // debug | info | warn | error
}

// SandboxConfig controls the OS-level confinement applied to every subprocess
// the commander spawns — native commands and agent adapters alike. It sits on
// top of the environment filter security.Sandbox has always provided.
//
//	mode: off | standard | strict   (default off — historical behavior)
//	  off:      environment filtering only, no OS boundary.
//	  standard: deny-default file-write confinement — a subprocess can write
//	            only the task directory plus whitelisted runtime dirs; every
//	            other write fails with EPERM. deny_write_paths lose write
//	            access even when they sit under a whitelisted parent.
//	  strict:   standard plus read denial of the system's credential
//	            locations (~/.ssh, ~/.aws, agent credential dirs belonging
//	            to a different adapter, …) and deny_read_paths.
//
//	mode: standard/strict refuses subprocess launches without a backend
//	  (seatbelt on macOS, bubblewrap on Linux). Off explicitly permits
//	  running without OS confinement; it is never an automatic fallback.
//
// Path lists accept absolute paths, "~"-relative paths, and bare names
// (resolved against $HOME), so they match the spelling credential manifests
// already use.
type SandboxConfig struct {
	Mode           string   `yaml:"mode"`
	AllowNetwork   *bool    `yaml:"allow_network"` // default true; false cuts sockets entirely
	WritablePaths  []string `yaml:"writable_paths"`
	DenyReadPaths  []string `yaml:"deny_read_paths"`
	DenyWritePaths []string `yaml:"deny_write_paths"`
}

// The three canonical spellings of sandbox.mode. Off is the shipped default;
// standard and strict turn OS confinement on.
const (
	SandboxModeOff      = "off"
	SandboxModeStandard = "standard"
	SandboxModeStrict   = "strict"
)

// NormalizedMode folds unset/unknown spellings into the canonical mode names
// ("off", "standard", "strict") — anything unrecognized fails closed-ish by
// degrading to "off" rather than inventing a policy.
func (s SandboxConfig) NormalizedMode() string {
	switch strings.ToLower(strings.TrimSpace(s.Mode)) {
	case SandboxModeStandard:
		return SandboxModeStandard
	case SandboxModeStrict:
		return SandboxModeStrict
	default:
		return SandboxModeOff
	}
}

// ParseSandboxMode is the write-side twin of NormalizedMode: it accepts the
// three spellings (case- and space-insensitive) and rejects everything else.
// The two differ on purpose. Reading a file, an unrecognized spelling has to
// degrade to "off" — refusing to boot over a typo would be worse than running
// unconfined and saying so. Writing one, silence is the dangerous answer: an
// operator who asked for "standrad" must be told, not handed a node that
// reports off and was never confined.
func ParseSandboxMode(in string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(in)); mode {
	case SandboxModeOff, SandboxModeStandard, SandboxModeStrict:
		return mode, nil
	default:
		return "", fmt.Errorf("sandbox.mode must be off, standard, or strict, got %q", in)
	}
}

// NetworkEnabled reports the effective network flag: unset means allowed,
// matching the historical no-confinement behavior.
func (s SandboxConfig) NetworkEnabled() bool {
	return s.AllowNetwork == nil || *s.AllowNetwork
}

// Built-in timeout defaults, used when timeouts.* is unset. The lease must stay
// comfortably above the agent budget: a task whose lease expires while its
// adapter is still legitimately running gets force-failed and re-routed, so the
// same work runs twice on two nodes at once. DefaultTaskLeaseS is written as
// 2×(agent + 30s hard-stop grace) — exactly the floor core clamps to — so a
// default config never trips the "lease raised" warning, while a larger
// agent_s still lifts it.
const (
	DefaultAgentTimeoutS     = 600
	DefaultTaskLeaseS        = 2 * (DefaultAgentTimeoutS + 30)
	DefaultSuperviseRoundsCf = 5
	// DefaultSilenceS bounds how long one agent execution may emit zero
	// progress notes or output before the watchdog calls it stalled and
	// aborts. Four minutes is far above any healthy provider request or
	// tool call's quiet stretch, so a longer silence is a wedge (hung API
	// call, dead CLI), not a slow-but-live run — and a stalled attempt that
	// dies early retries into a working one instead of burning the whole
	// agent budget on a corpse.
	DefaultSilenceS = 240
	// DefaultTaskTokenBudget is the per-task metered-token quota stamped at
	// creation when nothing upstream set one (docs/design/routing-and-scheduling.md). Telemetry puts a heavy
	// single-agent audit at ~0.3M input+output tokens per round; 2M covers
	// roughly ten such rounds — generous for real work, lethal to a retry or
	// resume loop re-running full explorations. It bounds only the adapter's
	// reported input+output spend (cache reads ride free), and an exhausted
	// task parks in review for a top-up rather than dying.
	DefaultTaskTokenBudget = 2_000_000
)

// MessagesConfig bounds the inter-task sibling board (the message layer
// between same-scope tasks — plan stages, or a parent's delegate children).
type MessagesConfig struct {
	// Budget caps how many posts one task episode may send. The cap meters
	// rather than forbids: a spent budget is reported back to the agent in
	// the next round's prompt. 0 uses the built-in default.
	Budget int `yaml:"budget"`
}

// TimeoutsConfig bounds long-running task execution. All durations are seconds;
// zero means "use the built-in default". Operators need these knobs because a
// deep-learning stage can legitimately run far longer than a code edit, and the
// defaults are tuned for the latter.
type TimeoutsConfig struct {
	// TaskLeaseS is how long one task attempt may hold its lease before the
	// monitor treats the executor as dead. The lease is renewed on a heartbeat
	// while execution is live, so this bounds silence, not total runtime.
	TaskLeaseS int `yaml:"task_lease_s"`
	// AgentS is the wall-clock budget for one agent-adapter execution
	// (advertised to the adapter and enforced with a hard deadline).
	AgentS int `yaml:"agent_s"`
	// AgentByKind overrides AgentS for specific plan kinds (e.g. "training",
	// "qa"). A kind not listed falls back to AgentS. This lets long-running
	// training stages get a larger budget without inflating the default for
	// quick code-edit tasks.
	AgentByKind map[string]int `yaml:"agent_by_kind"`
	// SuperviseRounds caps the execute → judge → re-delegate loop per task.
	SuperviseRounds int `yaml:"supervise_rounds"`
	// SilenceS is how long execution may produce zero progress notes or output
	// before the watchdog treats it as stalled and aborts. 0 = DefaultSilenceS;
	// a negative value disables the kill (heartbeat notes still post — the
	// stall stays visible, it just is not aborted).
	SilenceS int `yaml:"silence_s"`
	// NativeS is the wall-clock budget for one native-ability command. 0 keeps
	// the executor's built-in default (5 minutes). Native work is not always
	// short — a build, a benchmark, a data reduction can legitimately run past
	// five minutes, and before this knob existed such a task was killed at the
	// default with "command timed out" and no way to extend it.
	NativeS int `yaml:"native_s"`
	// TaskTokenBudget is the per-task metered-token quota stamped on newly
	// created local tasks (docs/design/routing-and-scheduling.md): agent rounds and judge calls draw it down,
	// and an exhausted task parks in review instead of burning on. 0 uses
	// DefaultTaskTokenBudget; a negative value leaves new tasks unbounded —
	// the pre-budget legacy behaviour.
	TaskTokenBudget int64 `yaml:"task_token_budget"`
}

// ExecutionConfig tunes task execution beyond the raw timeouts. P0 reads only
// Acceptance; the strategy/profile fields noted in the design doc land in
// later phases and are deliberately absent until then.
type ExecutionConfig struct {
	Acceptance AcceptanceConfig `yaml:"acceptance"`
}

// AcceptanceConfig bounds the delivery-contract checks the orchestrator runs
// itself. The zero value is the recommended configuration: a 10-minute cap per
// check, a 30-minute cap per phase, and one retry to tell a flaky suite from a
// regression.
type AcceptanceConfig struct {
	// CheckTimeoutS bounds one acceptance command. 0 uses the built-in
	// default; a value below one minute is ignored as misconfiguration.
	CheckTimeoutS int `yaml:"check_timeout_s"`
	// BudgetS bounds the whole phase (baseline or final). 0 uses the built-in
	// default; a negative value leaves the phase unbounded.
	BudgetS int `yaml:"budget_s"`
	// RetryFlaky retries a failing final check once. Nil means on: a single
	// retry is what separates a flaky suite from a regression, and dropping it
	// silently turns flakes into task failures.
	RetryFlaky *bool `yaml:"retry_flaky"`
}

// CheckTimeout resolves the per-check budget.
func (a AcceptanceConfig) CheckTimeout() time.Duration {
	if a.CheckTimeoutS <= 0 {
		return 0 // caller applies the contract package default
	}
	return time.Duration(a.CheckTimeoutS) * time.Second
}

// Budget resolves the whole-phase budget: 0 means the default, negative means
// unbounded.
func (a AcceptanceConfig) Budget() time.Duration {
	switch {
	case a.BudgetS < 0:
		return -1
	case a.BudgetS == 0:
		return 0 // caller applies the contract package default
	default:
		return time.Duration(a.BudgetS) * time.Second
	}
}

// FlakyRetry reports whether a failing final check may be retried once.
func (a AcceptanceConfig) FlakyRetry() bool {
	return a.RetryFlaky == nil || *a.RetryFlaky
}

// SilenceTimeout returns the configured progress silence limit: DefaultSilenceS
// when unset, 0 when explicitly disabled with a negative value.
func (t TimeoutsConfig) SilenceTimeout() time.Duration {
	switch {
	case t.SilenceS < 0:
		return 0
	case t.SilenceS == 0:
		return DefaultSilenceS * time.Second
	default:
		return time.Duration(t.SilenceS) * time.Second
	}
}

// TaskLease returns the configured task lease, or the default when unset.
func (t TimeoutsConfig) TaskLease() time.Duration {
	if t.TaskLeaseS > 0 {
		return time.Duration(t.TaskLeaseS) * time.Second
	}
	return DefaultTaskLeaseS * time.Second
}

// AgentTimeout returns the configured agent-execution budget, or the default
// when unset.
func (t TimeoutsConfig) AgentTimeout() time.Duration {
	if t.AgentS > 0 {
		return time.Duration(t.AgentS) * time.Second
	}
	return DefaultAgentTimeoutS * time.Second
}

// NativeTimeout returns the configured native-command budget. Zero means
// "unset" — the commander's executor keeps its own 5-minute default — so an
// unconfigured fleet behaves exactly as before.
func (t TimeoutsConfig) NativeTimeout() time.Duration {
	if t.NativeS > 0 {
		return time.Duration(t.NativeS) * time.Second
	}
	return 0
}

// Rounds returns the configured supervision round budget, or the default.
func (t TimeoutsConfig) Rounds() int {
	if t.SuperviseRounds > 0 {
		return t.SuperviseRounds
	}
	return DefaultSuperviseRoundsCf
}

// TokenBudget resolves the per-task metered-token quota stamped at creation:
// DefaultTaskTokenBudget when unset, the configured value when positive, and
// -1 when explicitly disabled — the caller leaves such tasks unbounded.
func (t TimeoutsConfig) TokenBudget() int64 {
	switch {
	case t.TaskTokenBudget < 0:
		return -1
	case t.TaskTokenBudget == 0:
		return DefaultTaskTokenBudget
	default:
		return t.TaskTokenBudget
	}
}

// API type wire values: which request/response dialect the provider speaks.
const (
	// APITypeAnthropic is the Anthropic Messages API (/v1/messages, x-api-key
	// header). DeepSeek's /anthropic endpoint and Anthropic itself use it.
	APITypeAnthropic = "anthropic"
	// APITypeOpenAI is the OpenAI Chat Completions API (/v1/chat/completions,
	// Authorization: Bearer). OpenAI, DeepSeek's OpenAI endpoint, and most
	// third-party gateways (Ollama, vLLM, OneAPI…) use it.
	APITypeOpenAI = "openai"
	// APITypeResponses is the OpenAI Responses API (/v1/responses,
	// Authorization: Bearer). OpenAI's GPT-5/6 family and the Grok/Muse models
	// on OpenCode's gateway are served there instead of Chat Completions.
	APITypeResponses = "responses"
	// APITypeGoogle is the Google Generative AI API
	// (…/v1beta/models/<model>:generateContent, x-goog-api-key). Gemini models
	// on OpenCode's gateway and Google's own endpoint use it.
	APITypeGoogle = "google"
)

// ModelConfig selects the LLM provider for the entry model and the agent
// adapters. api_type picks the wire format — "anthropic" (Messages API,
// default), "openai" (Chat Completions), "responses" (OpenAI Responses) or
// "google" (Gemini generateContent) — so any provider works with a custom
// base_url + model; the user is never locked to a fixed vendor.
//
// Name and Provider power the multi-model registry: Name is the alias
// `/model <name>` switches to (empty means "the model id is the alias"),
// Provider is the built-in catalogue id (see internal/providers) whose
// endpoint, dialect and per-vendor tuning the entry client merges in at
// construction time. Both are optional — a bare ModelConfig is unchanged
// legacy behaviour.
type ModelConfig struct {
	Name     string `yaml:"name,omitempty"`     // alias for /model switch; empty = model id
	Provider string `yaml:"provider,omitempty"` // built-in provider id (internal/providers)
	// Source records where a row came from when nobody typed it: the id of the
	// discovery collector that reported it ("codex" | "claude" | "opencode" |
	// "local"). It is provenance, not routing — the client never reads it — and
	// the console uses it to name a connection after the tool it was imported
	// from instead of painting a relay as "custom base_url" plus a loopback
	// port. Empty means hand-written.
	Source string `yaml:"source,omitempty"`
	// ConnName is the console's name for the connection this row belongs to.
	// A connection has no record of its own — it is the rows that share a
	// provider, an endpoint, a dialect and a key — so the name is repeated on
	// each of them the way BaseURL already is, and the console paints the
	// first one it sees. It exists because the derived heading cannot tell two
	// relays apart: both are "custom base_url" on a loopback port, and a page
	// of identical cards is a page nobody can pick from. Empty means "name it
	// from the vendor", which is what every row written before this field
	// existed says. Display only: nothing in the request path reads it.
	ConnName string `yaml:"conn_name,omitempty"`
	APIType  string `yaml:"api_type"` // "anthropic" | "openai" | "responses" | "google" (default anthropic)
	BaseURL  string `yaml:"base_url"` // e.g. https://api.deepseek.com/anthropic
	APIKey   string `yaml:"api_key"`  // secret; prefer env OPENPANDA_MODEL_API_KEY
	// KeyEnv names an environment variable to read this row's key from at call
	// time instead of storing it here. It exists because a registry row is a
	// copy: importing a model from another tool's config would otherwise copy
	// that tool's secret into config.yaml, which is exactly what the comment
	// above tells people not to do. APIKey still wins when both are set, so an
	// explicit key on the row keeps working.
	KeyEnv string `yaml:"key_env,omitempty"`
	// KeyRef names a credential another application owns, spelled
	// "ccswitch:<app_type>:<provider_id>". It is the reference counterpart of
	// KeyEnv for secrets that live in a file rather than an environment
	// variable: the client reads the value when it is built, so rotating the
	// key in the owning app needs no re-import and no copy in config.yaml.
	// APIKey still wins when both are set.
	KeyRef string `yaml:"key_ref,omitempty"`
	// KeyScheme selects the header this row's credential travels in. "" (or
	// "api_key") keeps the dialect default — Bearer for OpenAI, x-api-key for
	// Anthropic. "bearer" always sends `Authorization: Bearer`, which is what
	// an OAuth-style token (Claude Code's ANTHROPIC_AUTH_TOKEN) expects; sent
	// as x-api-key it would 401 on every call.
	KeyScheme string `yaml:"key_scheme,omitempty"`
	// Auth names an OAuth provider from internal/auth ("anthropic"): the
	// client then authenticates with the stored subscription token instead
	// of api_key, refreshing it transparently. Experimental — see
	// `panda auth login`.
	Auth          string `yaml:"auth,omitempty"`
	Model         string `yaml:"model"`                    // e.g. deepseek-flash | gpt-6.1-sol — fully user-defined
	MaxTokens     int    `yaml:"max_tokens"`               // completion cap; 0 = provider/entry default
	ContextWindow int    `yaml:"context_window,omitempty"` // advertised context length; 0 = unknown
	NoAuth        bool   `yaml:"no_auth,omitempty"`        // true for local models that need no API key
	// AllowPlaintext lets this one endpoint speak http. The network guard
	// requires https so the API key never travels cleartext, and exempts only
	// loopback; a relay reached over plain http on any other address has to
	// say so here, per model, because the key is exactly what the rule is
	// protecting. Spelled "plaintext" for the same reason
	// network.allow_cleartext is: opting out should never read as a good idea.
	AllowPlaintext bool `yaml:"allow_plaintext,omitempty"`
	// Thinking selects the reasoning mode: "on" requests the provider's
	// thinking/reasoning pass, "off" suppresses it, and "" or "auto" leaves
	// the provider default (no thinking field is sent at all). The wire shape
	// is chosen per provider dialect (Anthropic budget object, DashScope
	// enable_thinking flag, Ark thinking object, OpenAI reasoning_effort).
	Thinking string `yaml:"thinking,omitempty"` // "on" | "off" | ""/"auto" (provider default)
	// ThinkingBudget caps the reasoning budget in tokens where the dialect
	// supports it (Anthropic budget_tokens, DashScope thinking_budget). 0 =
	// provider default.
	ThinkingBudget int `yaml:"thinking_budget,omitempty"`
	// MaxRetries is the transport retry budget: retries past the first
	// attempt on a 429/5xx or a dropped connection. 0 = built-in default
	// (5); a negative value disables retries entirely — useful for
	// deterministic endpoints where a replay would mask a fault.
	MaxRetries int `yaml:"max_retries,omitempty"`
	// OfflineWait arms the offline gate: when the endpoint needs the
	// internet and the machine loses it, the call waits — probing until the
	// link returns, then replaying — instead of spending its retry budget on
	// a dead route in a few seconds. Unset means on; false restores the old
	// fail-fast behaviour (one ladder, then the error). Endpoints that need
	// no internet (a local model on loopback or the LAN) are exempt either
	// way, and the wait is bounded by the caller's cancellation, not a timer.
	OfflineWait *bool `yaml:"offline_wait,omitempty"`
	// Params are extra request-body fields merged into every call — the
	// escape hatch for relay-specific knobs a first-class field does not
	// cover (temperature, top_p, enable_search, …). Top-level fields win
	// over Params on conflict, so a key cannot override model/messages.
	Params map[string]any `yaml:"params,omitempty"`
	// Headers are extra HTTP headers sent with every request — custom auth
	// schemes or relay routing headers (e.g. "X-Tenant: blue"). They never
	// replace the built-in auth/content-type headers.
	Headers map[string]string `yaml:"headers,omitempty"`
}

// Configured reports whether a model endpoint was explicitly selected. A
// provider can resolve its own endpoint; model names alone are not endpoints.
func (m ModelConfig) Configured() bool {
	return strings.TrimSpace(m.Provider) != "" || strings.TrimSpace(m.BaseURL) != ""
}

// NormalizedAPIType returns the validated api type, defaulting to Anthropic.
func (m ModelConfig) NormalizedAPIType() string {
	switch m.APIType {
	case APITypeOpenAI, APITypeResponses, APITypeGoogle:
		return m.APIType
	}
	return APITypeAnthropic
}

// Alias returns the switchable name for this model: Name when set, otherwise
// the model id. `/model <alias>` resolves against it.
func (m ModelConfig) Alias() string {
	if m.Name != "" {
		return m.Name
	}
	return m.Model
}

// SearchConfig configures the entry model's web tools. Provider selects the
// web_search backend: "" or "auto" picks from what is configured (base_url →
// searxng, api_key → brave), "searxng" | "brave" | "tavily" | "bocha" force a
// backend, and "off" removes web_search and web_fetch from the registry.
// BaseURL is the SearXNG instance root (its /search endpoint must enable
// format=json); APIKey serves the keyed providers — prefer the
// OPENPANDA_SEARCH_API_KEY env var over writing it here. MaxResults caps the
// result list handed to the model; 0 uses the built-in default.
type SearchConfig struct {
	Provider   string `yaml:"provider,omitempty"`
	APIKey     string `yaml:"api_key,omitempty"`
	BaseURL    string `yaml:"base_url,omitempty"`
	MaxResults int    `yaml:"max_results,omitempty"`
}

// MCPConfig selects the stdio MCP server whose tools the ask engine may call
// (docs/design/execution-and-defense.md). Command is a space-separated argv (quotes honored), e.g.
// `npx -y @modelcontextprotocol/server-filesystem /tmp`. Empty disables MCP;
// a CLI --mcp flag overrides it.
type MCPConfig struct {
	Command string `yaml:"command"`
}

// PushConfig enables Web Push notifications (design P3-26) for the optional
// webui sidecar (webui/cmd/panel); the kernel daemon does not read it. VAPID
// (RFC 8292) needs a stable P-256 keypair and a mailto:/https: subject
// identifying the sender; the key is persisted at vapid_key_path so browser
// subscriptions stay valid across restarts.
type PushConfig struct {
	Enabled      bool   `yaml:"enabled"`
	VAPIDSubject string `yaml:"vapid_subject"` // e.g. mailto:ops@example.com
	VAPIDKeyPath string `yaml:"vapid_key_path"`
}

// validResourceClasses are the resource classes schedulerTier understands;
// anything else silently degrades to a worker tier, so catch typos at startup.
var validResourceClasses = map[string]bool{"Micro": true, "Standard": true, "Full": true, "": true}

const (
	NodeKindPhysical = "physical"
	NodeKindVM       = "vm"
)

// ValidNodeKind reports whether kind is a supported node identity class.
func ValidNodeKind(kind string) bool {
	return kind == "" || kind == NodeKindPhysical || kind == NodeKindVM
}

// hasEphemeralSuffix reports whether s ends with -<8 hex digits>, which is
// reserved for runtime ephemeral node instance identifiers.
func hasEphemeralSuffix(s string) bool {
	i := strings.LastIndex(s, "-")
	if i <= 0 || len(s)-i-1 != 8 {
		return false
	}
	for _, c := range s[i+1:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// Validate reports statically invalid configuration before the node starts:
// an unknown resource_class (a typo silently downgrades the scheduler tier),
// malformed peer addresses (must be host:port), or a listen/panel address that
// is not host:port. Reachability is NOT checked here — peers may come and go
// at runtime; the daemon's MaintainPeer loop already warns on dial failures.
func (c *Config) Validate() error {
	if err := c.Assistant.Autonomy.Validate(); err != nil {
		return err
	}
	if !validResourceClasses[c.Node.ResourceClass] {
		return fmt.Errorf("config: node.resource_class %q is invalid (want Micro, Standard, or Full)", c.Node.ResourceClass)
	}
	if !ValidNodeKind(c.Node.Kind) {
		return fmt.Errorf("config: node.kind %q is invalid (want physical or vm)", c.Node.Kind)
	}
	if c.Node.Kind == NodeKindVM && strings.TrimSpace(c.Node.Identity) == "" {
		return fmt.Errorf("config: node.identity is required for vm nodes")
	}
	if hasEphemeralSuffix(c.Node.Name) {
		return fmt.Errorf("config: node.name %q ends with an ambiguous ephemeral suffix (-<8 hex digits>); please use a stable name without this suffix", c.Node.Name)
	}
	if hasEphemeralSuffix(c.Node.Identity) {
		return fmt.Errorf("config: node.identity %q ends with an ambiguous ephemeral suffix (-<8 hex digits>); please use a stable identity without this suffix", c.Node.Identity)
	}
	if c.Network.UDPListen != "" && c.Network.UDPListen != "off" {
		if _, _, err := net.SplitHostPort(c.Network.UDPListen); err != nil {
			return fmt.Errorf("config: network.udp_listen %q is not host:port or \"off\": %w", c.Network.UDPListen, err)
		}
	}
	if c.Network.DiscoveryAddr != "" && c.Network.DiscoveryAddr != "off" {
		if _, _, err := net.SplitHostPort(c.Network.DiscoveryAddr); err != nil {
			return fmt.Errorf("config: network.discovery_addr %q is not host:port or \"off\": %w", c.Network.DiscoveryAddr, err)
		}
	}
	if err := c.validateExposure(); err != nil {
		return err
	}
	if c.Network.BootstrapEdges < 0 || c.Network.BootstrapEdges > 8 {
		return fmt.Errorf("config: network.bootstrap_edges %d is out of range (0 disables rendezvous edges; more than 8 is not a personal mesh)", c.Network.BootstrapEdges)
	}
	switch c.Network.Rendezvous {
	case "", "auto", "always", "never":
	default:
		return fmt.Errorf("config: network.rendezvous %q is invalid (want auto, always, or never)", c.Network.Rendezvous)
	}
	for _, addr := range []struct{ name, value string }{
		{"network.listen_addr", c.Network.ListenAddr},
		{"network.panel_addr", c.Network.PanelAddr},
	} {
		if addr.value == "" {
			continue // optional / disabled
		}
		if _, _, err := net.SplitHostPort(addr.value); err != nil {
			return fmt.Errorf("config: %s %q is not host:port: %w", addr.name, addr.value, err)
		}
	}
	for i, peer := range c.Network.Peers {
		if err := ValidatePeerAddr(peer.Addr); err != nil {
			return fmt.Errorf("config: network.peers[%d] %q: %w", i, peer.Addr, err)
		}
		level, err := trust.ParseLevel(peer.Trust)
		if err != nil {
			return fmt.Errorf("config: network.peers[%d] %q: %w", i, peer.Addr, err)
		}
		switch peer.RelayPriority {
		case "", RelayPriorityFallback:
		default:
			return fmt.Errorf("config: network.peers[%d] %q: relay_priority %q is invalid (want \"\" or %q)",
				i, peer.Addr, peer.RelayPriority, RelayPriorityFallback)
		}
		if peer.RelayPriority == RelayPriorityFallback && level == trust.Open {
			// Open peers never receive a delegate and never serve a relay
			// (trust.RelayServeFor), so the mark would be dead config that
			// reads as a working fallback in the file and never gets used.
			return fmt.Errorf("config: network.peers[%d] %q: relay_priority %q cannot ride an \"open\" trust tier — that tier may not serve transit",
				i, peer.Addr, RelayPriorityFallback)
		}
	}
	if err := c.Network.Trust.Validate(); err != nil {
		return err
	}
	if err := c.SelfEvolution.Validate(); err != nil {
		return err
	}
	if err := c.Intake.Validate(); err != nil {
		return err
	}
	if err := c.Channels.Validate(); err != nil {
		return err
	}
	for i, entry := range c.Network.AllowCleartextFor {
		if err := validateCleartextScope(entry); err != nil {
			return fmt.Errorf("config: network.allow_cleartext_for[%d] %q: %w", i, entry, err)
		}
	}
	for i, cc := range c.Network.Contacts {
		if _, err := cc.Resolve(); err != nil {
			return fmt.Errorf("config: network.contacts[%d]: %w", i, err)
		}
	}
	switch c.Injection.Model {
	case "", InjectionModelAuto, InjectionModelAlways, InjectionModelNever:
	default:
		return fmt.Errorf("config: injection.model %q is invalid (want auto, always, or never)", c.Injection.Model)
	}
	switch c.Approval.Mode {
	case "", ApprovalModeAlways, ApprovalModeOnRequest, ApprovalModeNever, "prompt", "strict", "auto":
	default:
		return fmt.Errorf("config: approval.mode %q is invalid (want always, on-request, or never)", c.Approval.Mode)
	}
	for _, limit := range []struct {
		name  string
		value int
	}{
		{"memory.limits.user", c.Memory.Limits.User},
		{"memory.limits.memory", c.Memory.Limits.Memory},
		{"memory.limits.project", c.Memory.Limits.Project},
	} {
		if limit.value < 0 {
			return fmt.Errorf("config: %s %d must not be negative", limit.name, limit.value)
		}
	}
	return ValidateAgentExecution(c.Routing, c.Delegation)
}

// ValidatePeerAddr checks one network.peers entry against the wire-address
// grammar the daemon dials: a punch:<node-id> NAT-traversal handle, a ws://
// or wss:// URL (ws is plaintext and gated at dial time), or a bare
// host:port. Bare host:port entries get a numeric-port check because the
// dial path hands them to net.Dial, where a service-name port silently
// resolves to something else — a stored "peer:smtp" would misdial instead
// of failing loudly at write time.
func ValidatePeerAddr(peer string) error {
	if strings.Contains(peer, "://") {
		u, err := url.Parse(peer)
		if err != nil || u.Hostname() == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
			return fmt.Errorf("not a ws:// or wss:// URL with a host")
		}
		return nil
	}
	if strings.HasPrefix(peer, "punch:") {
		// A NAT-bound peer entry names a node id, not an address — the
		// daemon reaches it through the punch handshake instead of a TCP
		// dial.
		if strings.TrimPrefix(peer, "punch:") == "" {
			return fmt.Errorf("empty node id after the punch: prefix")
		}
		return nil
	}
	host, port, err := net.SplitHostPort(peer)
	if err != nil {
		return fmt.Errorf("not host:port (or punch:<node-id> or ws(s)://url): %w", err)
	}
	if host == "" {
		return fmt.Errorf("host is empty")
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return fmt.Errorf("port %q is not a number between 1 and 65535", port)
	}
	return nil
}

// validateCleartextScope checks one network.allow_cleartext_for entry. The
// accepted shapes mirror what the dial-time matcher can apply: a CIDR, a
// literal IP, or an exact hostname — nothing with a scheme, port, or path,
// because the match runs against the bare host a peer URL resolves to.
func validateCleartextScope(entry string) error {
	e := strings.TrimSpace(entry)
	if e == "" {
		return fmt.Errorf("empty entry")
	}
	if _, _, err := net.ParseCIDR(e); err == nil {
		return nil
	}
	if net.ParseIP(e) != nil {
		return nil
	}
	if strings.ContainsAny(e, " \t:/*") {
		return fmt.Errorf("want a CIDR, literal IP, or bare hostname — not %q", e)
	}
	return nil
}

// normalize fills in defaults for fields that load as zero on old config
// files (or explicit empties), so callers can read every field without
// nil-checks. Load runs it after unmarshal; Default() already carries these
// values, so this is a no-op for a fresh config.
func (c *Config) normalize() {
	// Simple mode is a runtime invariant, not a form-only hint: a node with
	// at most one registered model stays at tempo=off even when an old config
	// or a settings request asks for a higher tier.
	c.Assistant.Autonomy.NormalizeForModels(c.Models)
	if c.Node.Kind == "" {
		c.Node.Kind = NodeKindPhysical
	}
	if c.Node.Kind != NodeKindVM && strings.TrimSpace(c.Node.Identity) == "" {
		c.Node.Identity = MachineIdentity()
	}
	if c.Injection.Model == "" {
		c.Injection.Model = InjectionModelAuto
	}
	switch c.Approval.Mode {
	case "prompt":
		c.Approval.Mode = ApprovalModeOnRequest
	case "strict":
		c.Approval.Mode = ApprovalModeAlways
	case "auto":
		c.Approval.Mode = ApprovalModeNever
	case "":
		c.Approval.Mode = ApprovalModeOnRequest
	}
	if c.Memory.Limits.User <= 0 {
		c.Memory.Limits.User = DefaultMemoryLimitUser
	}
	if c.Memory.Limits.Memory <= 0 {
		c.Memory.Limits.Memory = DefaultMemoryLimitMemory
	}
	if c.Memory.Limits.Project <= 0 {
		c.Memory.Limits.Project = DefaultMemoryLimitProject
	}
	c.Delegation = c.Delegation.NormalizedDelegation()
	// Artifacts are task *outputs* that travel between nodes: a build tree, a
	// trained model. They get a root of their own because they belong neither
	// in ctxstore (whose LRU keeps as few as 5 entries on a Micro node and
	// would silently evict them) nor in SQLite (they are measured in GB). The
	// root is derived from the database's directory rather than fixed at
	// Default() time, so it follows storage wherever the deployer put it.
	if strings.TrimSpace(c.Storage.ArtifactPath) == "" {
		c.Storage.ArtifactPath = filepath.Join(filepath.Dir(c.Storage.DBPath), "artifacts")
	}
}

// UserDataDir returns the per-user state directory used when no config
// overrides storage paths. It follows the install / uninstall layout from
// docs/install.md and the READMEs:
//   - Unix: ${XDG_DATA_HOME:-$HOME/.local/share}/openpanda
//   - macOS: ~/Library/Application Support/openpanda (falls back to the
//     Unix convention when os.UserHomeDir fails)
//   - Windows: %LOCALAPPDATA%\openpanda-data
//
// On Windows the directory is deliberately NOT "openpanda": the installer
// prefix is %LOCALAPPDATA%\OpenPanda and NTFS is case-insensitive, so a
// same-named data dir would collapse into the install prefix and an
// uninstall would take the database with it.
//
// A best-effort fallback (./data relative to cwd) is used when the home
// directory cannot be determined — that keeps test and container scenarios
// working without user intervention.
func UserDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if base := os.Getenv("LOCALAPPDATA"); base != "" {
			return filepath.Join(base, "openpanda-data"), nil
		}
	} else if runtime.GOOS == "darwin" {
		if dir, err := os.UserConfigDir(); err == nil {
			// os.UserConfigDir on macOS = ~/Library/Application Support.
			// Keep data alongside config for a single easy-to-find folder.
			return filepath.Join(dir, "openpanda"), nil
		}
	}
	// Generic Unix / fallback: XDG_DATA_HOME or ~/.local/share/openpanda.
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "openpanda"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("user home dir: %w", err)
	}
	return filepath.Join(home, ".local", "share", "openpanda"), nil
}

// userDataDirBestEffort mirrors UserDataDir but returns ./data as a safe
// fallback when the user's home cannot be resolved — used by Default() so
// callers that do not check the error still get a usable path.
func userDataDirBestEffort() string {
	if d, err := UserDataDir(); err == nil {
		return d
	}
	return "data"
}

// DefaultNodeName is the node name a fresh config gets: this machine's
// hostname, normalised. It used to be the literal "macbook", which meant every
// node in a network that never ran `panda init` announced itself under the
// author's laptop name — and node names are how peers and the queue refer to a
// machine, so two such nodes are indistinguishable in every listing.
//
// Normalisation matters because the name travels in wire payloads and log
// lines: a hostname may be "Xenith-MacBook-Pro.local" or carry non-ASCII.
func DefaultNodeName() string {
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}
	// A .local / .lan suffix is mDNS decoration, not part of the machine name.
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(host) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "panda-" + runtime.GOOS + "-" + runtime.GOARCH
	}
	return name
}

// Default returns a Config with per-user absolute paths by default, so
// running `panda` from any working directory hits the same SQLite store.
func Default() *Config {
	data := userDataDirBestEffort()
	return &Config{
		Node: NodeConfig{
			Name:          DefaultNodeName(),
			ResourceClass: "Standard",
			Kind:          NodeKindPhysical,
		},
		Network: NetworkConfig{
			// The mode has to be written down: every writer that materialises
			// Default() on disk — `panda init`, UpdateNetworkSection on a
			// missing file — otherwise emits `listen_addr: 0.0.0.0:7836`
			// with an empty exposure_mode, which resolveExposureMode reads
			// back as LEGACY. That is how a brand-new install ended up
			// flagged "legacy exposure" by doctor on its first run. lan is
			// the default — a node its own LAN cannot reach cannot be
			// discovered or paired (see exposure.go).
			ExposureMode: ExposureLAN,
			// These are the pre-0.1.5 (legacy) binds, and what a lan node
			// binds. Load() resolves exposure_mode from the YAML and rewrites
			// every one of them for loopback; an existing config that declared
			// a bind keeps these values verbatim. Keeping the legacy values
			// here is what makes decodeStrict preserve old behaviour for
			// configs that omit discovery_addr / udp_listen.
			ListenAddr: "0.0.0.0:7836",
			// Loopback by default (P1-24): the panel speaks plain HTTP, so a
			// wildcard bind would expose the Bearer token and task contents to
			// the LAN. Set panel_addr explicitly to expose it (e.g. behind a
			// TLS reverse proxy).
			PanelAddr: "127.0.0.1:7840",
			// Conservative defaults for a personal device network.
			MaxConnections:      64,
			MaxConnectionsPerIP: 8,
			// Auto-dial src-pinned LAN beacons by default: the hello's shared
			// secret still gates admission, so opting out is for operators
			// who want every peer to be an explicit act.
			DiscoveryAutoDial: true,
			// Two rendezvous edges survive one loss without a partition (M2).
			BootstrapEdges: 2,
			// The ladder and the relay plane are on by default: they are the
			// whole point of the cross-network work, and both fail honestly
			// (outbox/DTN) when no peer can serve them.
			AutoPunch:  true,
			Transit:    true,
			Rendezvous: "auto",
		},
		Storage: StorageConfig{
			DBPath:       filepath.Join(data, "openpanda.db"),
			ContextPath:  filepath.Join(data, "context"),
			MemoryPath:   filepath.Join(data, "memory"),
			ProjectsPath: filepath.Join(data, "projects"),
			SkillsPath:   filepath.Join(data, "skills"),
			WorkPath:     data,
			// ArtifactPath is deliberately left empty here and derived in
			// normalize() from whatever the database path ends up being. A
			// config file that moves storage next to itself but predates
			// artifact_path would otherwise keep the per-user default and
			// scatter a node's state across two roots.
			// The free-space watermark defaults to a quarter GiB — enough to
			// keep a filled artifact volume from taking SQLite down with it —
			// and an explicit 0 in the file disables it.
			ArtifactMinFreeBytes: 256 << 20,
		},
		Log: LogConfig{
			Level: "info",
		},
		// Model is deliberately empty: a fresh install has no provider, and
		// seeding one here would make the author's endpoint choice
		// indistinguishable from the user's — it would surface on the
		// startup banner, get materialised into any config file the update
		// helpers create, and silently route an unconfigured node's prompts
		// to that vendor. `panda init`, the onboarding wizard and
		// `panda model add` write a real model section instead.
		Model: ModelConfig{},
		Push: PushConfig{
			Enabled:      false,
			VAPIDSubject: "mailto:panda@localhost",
			VAPIDKeyPath: filepath.Join(data, "vapid.pem"),
		},
		Injection: InjectionConfig{
			Model: InjectionModelAuto,
		},
		Routing: RoutingConfig{
			PreferredAgents: []string{},
		},
		Memory: MemoryConfig{
			Limits: MemoryLimitsConfig{
				User:    DefaultMemoryLimitUser,
				Memory:  DefaultMemoryLimitMemory,
				Project: DefaultMemoryLimitProject,
			},
		},
		Approval: ApprovalConfig{
			Mode: ApprovalModeOnRequest,
		},
		Delegation: DelegationConfig{
			MaxChildren: DefaultDelegationMaxChildren,
			FanOut:      DefaultDelegationFanOut,
			MaxDepth:    DefaultDelegationMaxDepth,
		},
		Timeouts: TimeoutsConfig{
			TaskLeaseS:      DefaultTaskLeaseS,
			AgentS:          DefaultAgentTimeoutS,
			SuperviseRounds: DefaultSuperviseRoundsCf,
			TaskTokenBudget: DefaultTaskTokenBudget,
		},
		// Loopback until the operator says otherwise: the signature check
		// authenticates the body, not the port, and a listener bound wide is
		// reachable by anything on the LAN.
		Intake: IntakeConfig{
			Listen: "127.0.0.1:7788",
		},
	}
}

// SystemConfigDir is the machine-wide configuration directory: /etc/openpanda
// on unix (byte-for-byte the historical path), %ProgramData%\OpenPanda on
// Windows, where /etc does not exist and ProgramData is the sanctioned home
// for machine-scoped application state.
func SystemConfigDir() string {
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramData")
		if base == "" {
			// ProgramData is set on every real Windows install, but a broken
			// environment (service account without a profile) must not turn
			// this into the relative path "OpenPanda" relative to the cwd.
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "OpenPanda")
	}
	return "/etc/openpanda"
}

// SystemConfigPath is the machine-wide config file location derived from
// SystemConfigDir.
func SystemConfigPath() string {
	return filepath.Join(SystemConfigDir(), "config.yaml")
}

// DefaultPath is where the node looks for its config file when nothing more
// specific is found. A var (not a const) so it can follow SystemConfigDir's
// platform split; on unix it stays exactly /etc/openpanda/config.yaml.
var DefaultPath = SystemConfigPath()

// UserConfigPath returns a user-writable config location —
// ~/.config/openpanda/config.yaml on Linux,
// ~/Library/Application Support/openpanda/config.yaml on macOS,
// %APPDATA%\openpanda\config.yaml on Windows (os.UserConfigDir resolves to
// the roaming AppData profile there — the same directory scripts/install.ps1
// checks). It is where `panda init` writes by default, so a first run never
// needs root to place its config.
func UserConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "openpanda", "config.yaml"), nil
}

// ResolvePath returns the config path a node actually reads, in order:
// explicit flag > OPENPANDA_CONFIG_PATH > a user-level config (if present) >
// the system default. Load and the panel mirrors all go through here, so a
// `panda init`-written user config is picked up automatically by `panda web`
// and the daemon without extra flags.
func ResolvePath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env := os.Getenv("OPENPANDA_CONFIG_PATH"); env != "" {
		return env
	}
	if user, err := UserConfigPath(); err == nil {
		if _, err := os.Stat(user); err == nil {
			return user
		}
	}
	if _, err := os.Stat(DefaultPath); err == nil {
		return DefaultPath
	}
	if user, err := UserConfigPath(); err == nil && user != "" {
		return user
	}
	return DefaultPath
}

// resolveRelativePaths rebases every storage path that is still relative
// onto baseDir. Old config files written by `panda init` (when Default used
// ./data relatives) keep working regardless of the process's cwd: they are
// interpreted relative to the config file's directory, not the user's shell
// location. Absolute paths are untouched.
func (c *Config) resolveRelativePaths(baseDir string) {
	if !filepath.IsAbs(c.Storage.DBPath) {
		c.Storage.DBPath = filepath.Join(baseDir, c.Storage.DBPath)
	}
	if !filepath.IsAbs(c.Storage.ContextPath) {
		c.Storage.ContextPath = filepath.Join(baseDir, c.Storage.ContextPath)
	}
	if !filepath.IsAbs(c.Storage.MemoryPath) {
		c.Storage.MemoryPath = filepath.Join(baseDir, c.Storage.MemoryPath)
	}
	if !filepath.IsAbs(c.Storage.ProjectsPath) {
		c.Storage.ProjectsPath = filepath.Join(baseDir, c.Storage.ProjectsPath)
	}
	if !filepath.IsAbs(c.Storage.SkillsPath) {
		c.Storage.SkillsPath = filepath.Join(baseDir, c.Storage.SkillsPath)
	}
	if !filepath.IsAbs(c.Storage.WorkPath) {
		c.Storage.WorkPath = filepath.Join(baseDir, c.Storage.WorkPath)
	}
	// artifact_path is the one storage path with no default of its own: an
	// empty value must not become baseDir itself, which would drop multi-GB
	// archives next to the YAML. normalize() derives it instead.
	if c.Storage.ArtifactPath != "" && !filepath.IsAbs(c.Storage.ArtifactPath) {
		c.Storage.ArtifactPath = filepath.Join(baseDir, c.Storage.ArtifactPath)
	}
	for i, p := range c.Storage.ArtifactExtraPaths {
		if p != "" && !filepath.IsAbs(p) {
			c.Storage.ArtifactExtraPaths[i] = filepath.Join(baseDir, p)
		}
	}
	if !filepath.IsAbs(c.Push.VAPIDKeyPath) {
		c.Push.VAPIDKeyPath = filepath.Join(baseDir, c.Push.VAPIDKeyPath)
	}
	if c.Node.CardPath != "" && !filepath.IsAbs(c.Node.CardPath) {
		c.Node.CardPath = filepath.Join(baseDir, c.Node.CardPath)
	}
	if c.CardPath != "" && !filepath.IsAbs(c.CardPath) {
		c.CardPath = filepath.Join(baseDir, c.CardPath)
	}
}

// EffectiveCardPath returns the configured card path, checking Node.CardPath then top-level CardPath.
func (c *Config) EffectiveCardPath() string {
	if c == nil {
		return ""
	}
	if c.Node.CardPath != "" {
		return c.Node.CardPath
	}
	return c.CardPath
}

// HostStatePaths returns the node's own bookkeeping paths — its SQLite file
// and sidecars, pid/session/lock files, the context and artifact stores,
// memory and skill trees, the push private key, and the agent CLI's own
// project config — so scope-drift detection ignores the host's side-effect
// writes and artifact pack/extract never ships or overwrites live node
// state. The database's parent directory stays on the list for installs
// that keep a dedicated data dir: Core.filterHostDrift ignores any entry
// equal to or containing the snapshot root, so the default layout (where
// work_path IS the data dir) cannot mask the agent's own changes the way a
// blind prefix match once did — it emptied files_changed on every run.
// Empty entries are dropped: an unset optional path would otherwise resolve
// to the process working directory and swallow the world again.
// ProjectsPath is deliberately absent: projects/<name> doubles as the
// project work dir (Core.projectWorkDir), so masking the whole root hides
// the agent's output there — and the per-project MEMORY.md inside it is a
// task-visible change anyway (memory consolidation is a task side effect).
func (c *Config) HostStatePaths() []string {
	dbDir := filepath.Dir(c.Storage.DBPath)
	paths := []string{
		dbDir,
		c.Storage.DBPath,
		c.Storage.DBPath + "-wal", // the sidecars, whose loss splits the db
		c.Storage.DBPath + "-shm",
		filepath.Join(dbDir, "daemon.pid"),
		filepath.Join(dbDir, "sessions"), // session snapshots, rewritten per task
		filepath.Join(dbDir, "locks"),    // flock files, held while tasks run
		c.Storage.ContextPath,
		c.Storage.ArtifactPath, // packed trees written at stage completion
		c.Push.VAPIDKeyPath,    // web-push private key — never task output
		c.Storage.MemoryPath,
		c.Storage.SkillsPath,
		// The runtime work root itself: task dirs, plan staging, and landed
		// copies of REMOTE project trees live either under it (the default
		// data-dir layout) or under its .openpanda subdir (a workspace work
		// root — SetScratchRoot registers that one itself at read time). A
		// project pack that shipped them would carry a peer's files back out,
		// and worse, re-pack them into the next delegation forever (observed:
		// nested work/projects/<peer>/… recursion in real artifacts).
		c.Storage.WorkPath,
		filepath.Join(c.Storage.WorkPath, ".claude"), // the agent CLI's own project config
	}
	out := paths[:0]
	for _, p := range paths {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// SelfEvolutionDir resolves the self-evolution state root — patch-set queue,
// merge worktree, archive — as a sibling of the database, matching the
// node-state convention HostStatePaths enumerates. Always returned (even
// while disabled) so status/doctor can name where state would live.
func (c *Config) SelfEvolutionDir() string {
	return filepath.Join(filepath.Dir(c.Storage.DBPath), "self")
}

// ScratchRoot returns where the node's runtime scratch (per-task dirs, plan
// stages, landed remote project copies) belongs: "<work_path>/.openpanda"
// when the work path is a user-visible workspace — an adopted launch dir or
// an explicit path pointing at a checkout — so panda's bookkeeping hides in
// one hidden, git-ignorable directory instead of tasks/, plans/ and
// projects/ appearing in the user's tree. "" when the work path IS the node
// data dir, where scratch staying at the top level beside openpanda.db is
// the right shape. Both daemon wiring (main.go) and embedded engines
// (askengine) feed this to Core.SetScratchRoot so the rule lives in one
// place. An unresolvable UserDataDir still returns the .openpanda path —
// hiding scratch is always the safer default outside the data dir.
func (c *Config) ScratchRoot() string {
	work := c.Storage.WorkPath
	if work == "" {
		return ""
	}
	absWork, err := filepath.Abs(work)
	if err != nil {
		return ""
	}
	if ud, err := UserDataDir(); err == nil && filepath.Clean(absWork) == filepath.Clean(ud) {
		return ""
	}
	return filepath.Join(absWork, ".openpanda")
}

// DefaultCardTarget returns the canonical path where capabilities.yaml belongs.
// It prioritizes next to the resolved config file, then user config dir,
// then system config dir.
func DefaultCardTarget(explicitConfig string) string {
	cfgPath := ResolvePath(explicitConfig)
	if cfgPath != "" && cfgPath != DefaultPath {
		return filepath.Join(filepath.Dir(cfgPath), "capabilities.yaml")
	}
	if userCfg, err := UserConfigPath(); err == nil && userCfg != "" {
		return filepath.Join(filepath.Dir(userCfg), "capabilities.yaml")
	}
	return filepath.Join(SystemConfigDir(), "capabilities.yaml")
}

// decodeStrict parses config YAML with unknown fields rejected, matching what
// the plan loader already does (internal/plan/yaml.go).
//
// Without this a misspelled key is silently dropped, and the failure mode is
// never "the setting I wrote did nothing" — it is the default quietly taking
// over. `storage: db_path` typo'd starts the daemon against an empty database
// and reads as "all my tasks vanished"; `timeouts: silence_s` typo'd leaves 0,
// which means the watchdog is disabled; `network: shared_secrett` typo'd turns
// the node local-only with just a log line. A rejected key names itself and the
// line it is on, which is the difference between a five-second fix and a
// mystery.
func decodeStrict(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(cfg)
}

// Load reads the config from path. If path is empty, the OPENPANDA_CONFIG_PATH env
// var (if set) or DefaultPath is used. A missing file is not an error; defaults
// apply. An unreadable or malformed file is an error so a bad deployment
// surfaces loudly.
func Load(path string) (*Config, error) {
	if path == "" {
		path = ResolvePath("")
	}
	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// No config file on disk: Default already has absolute per-user
			// paths, so there is nothing to rebase.
			cfg.applyEnv()
			cfg.Network.ExposureMode = resolveExposureMode(nil, false)
			cfg.applyExposure()
			if err := cfg.Validate(); err != nil {
				return nil, err
			}
			cfg.normalize()
			return cfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := decodeStrict(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	hardenSecretPerms(path, data)
	// Rebase relative storage paths onto the config file's directory so
	// `./data/openpanda.db` in config.yaml always points next to the YAML,
	// never next to whatever directory the user ran `panda` from.
	if abs, err := filepath.Abs(path); err == nil {
		cfg.resolveRelativePaths(filepath.Dir(abs))
	}
	cfg.applyEnv()
	// Exposure is resolved from the raw document, not the decoded struct:
	// Default() fills in wildcard binds even when the operator never wrote a
	// listen_addr, so the struct alone cannot tell a fresh install from a
	// pre-0.1.5 config that deliberately bound every interface.
	if os.Getenv("OPENPANDA_EXPOSURE_MODE") == "" {
		cfg.Network.ExposureMode = resolveExposureMode(data, exposureFromEnv())
	}
	cfg.applyExposure()
	if cfg.Node.Name == "" {
		return nil, fmt.Errorf("config %s: node.name must not be empty", path)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	cfg.normalize()
	return cfg, nil
}

// applyEnv lets individual env vars override config fields, useful for tests
// and containerized deploys.
func (c *Config) applyEnv() {
	if v := os.Getenv("OPENPANDA_NODE_NAME"); v != "" {
		c.Node.Name = v
	}
	if v := os.Getenv("OPENPANDA_NODE_KIND"); v != "" {
		c.Node.Kind = v
	}
	if v := os.Getenv("OPENPANDA_NODE_IDENTITY"); v != "" {
		c.Node.Identity = v
	}
	if v := os.Getenv("OPENPANDA_EXPOSURE_MODE"); v != "" {
		c.Network.ExposureMode = strings.ToLower(strings.TrimSpace(v))
	}
	if v := os.Getenv("OPENPANDA_LISTEN_ADDR"); v != "" {
		c.Network.ListenAddr = v
	}
	if v := os.Getenv("OPENPANDA_PANEL_ADDR"); v != "" {
		c.Network.PanelAddr = v
	}
	if v := os.Getenv("OPENPANDA_PANEL_TOKEN"); v != "" {
		c.Network.PanelToken = v
	}
	if v := os.Getenv("OPENPANDA_SHARED_SECRET"); v != "" {
		c.Network.SharedSecret = v
	}
	// The webhook secret is the one credential here that a third party
	// (GitHub) also holds; passing it through the environment keeps it out of
	// the config file that gets copied between machines.
	if v := os.Getenv("OPENPANDA_INTAKE_SECRET"); v != "" {
		c.Intake.GitHub.Secret = v
	}
	if v := os.Getenv("OPENPANDA_FEISHU_APP_SECRET"); v != "" {
		c.Channels.Feishu.AppSecret = v
	}
	if v := os.Getenv("OPENPANDA_WECOM_SECRET"); v != "" {
		c.Channels.WeCom.Secret = v
	}
	if v := os.Getenv("OPENPANDA_QQ_APP_SECRET"); v != "" {
		c.Channels.QQ.AppSecret = v
	}
	if v := os.Getenv("OPENPANDA_DINGTALK_CLIENT_SECRET"); v != "" {
		c.Channels.DingTalk.ClientSecret = v
	}
	if v := os.Getenv("OPENPANDA_TELEGRAM_BOT_TOKEN"); v != "" {
		c.Channels.Telegram.BotToken = v
	}
	if v := os.Getenv("OPENPANDA_UDP_LISTEN"); v != "" {
		c.Network.UDPListen = v
	}
	if v := os.Getenv("OPENPANDA_STUN_SERVERS"); v != "" {
		var servers []string
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				servers = append(servers, s)
			}
		}
		c.Network.STUNServers = servers
	}
	if v := os.Getenv("OPENPANDA_DB_PATH"); v != "" {
		c.Storage.DBPath = v
	}
	if v := os.Getenv("OPENPANDA_MEMORY_PATH"); v != "" {
		c.Storage.MemoryPath = v
	}
	if v := os.Getenv("OPENPANDA_PROJECTS_PATH"); v != "" {
		c.Storage.ProjectsPath = v
	}
	if v := os.Getenv("OPENPANDA_SKILLS_PATH"); v != "" {
		c.Storage.SkillsPath = v
	}
	if v := os.Getenv("OPENPANDA_SKILLS_HUB_URL"); v != "" {
		c.Skills.HubURL = v
	}
	if v := os.Getenv("OPENPANDA_WORK_PATH"); v != "" {
		c.Storage.WorkPath = v
	}
	if v := os.Getenv("OPENPANDA_ARTIFACT_PATH"); v != "" {
		c.Storage.ArtifactPath = v
	}
	if v := os.Getenv("OPENPANDA_ARTIFACT_MAX_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			c.Storage.ArtifactMaxBytes = n
		}
	}
	if v := os.Getenv("OPENPANDA_ARTIFACT_EXTRA_PATHS"); v != "" {
		c.Storage.ArtifactExtraPaths = append(c.Storage.ArtifactExtraPaths, filepath.SplitList(v)...)
	}
	if v := os.Getenv("OPENPANDA_ARTIFACT_MIN_FREE_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			c.Storage.ArtifactMinFreeBytes = n
		}
	}
	if v := os.Getenv("OPENPANDA_MODEL_API_TYPE"); v != "" {
		c.Model.APIType = v
	}
	if v := os.Getenv("OPENPANDA_MODEL_BASE_URL"); v != "" {
		c.Model.BaseURL = v
	}
	if v := os.Getenv("OPENPANDA_MODEL_API_KEY"); v != "" {
		c.Model.APIKey = v
	}
	if v := os.Getenv("OPENPANDA_SEARCH_PROVIDER"); v != "" {
		c.Search.Provider = v
	}
	if v := os.Getenv("OPENPANDA_SEARCH_API_KEY"); v != "" {
		c.Search.APIKey = v
	}
	if v := os.Getenv("OPENPANDA_SEARCH_BASE_URL"); v != "" {
		c.Search.BaseURL = v
	}
	if v := os.Getenv("OPENPANDA_MODEL"); v != "" {
		c.Model.Model = v
	}
	if v := os.Getenv("OPENPANDA_MODEL_MAX_TOKENS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Model.MaxTokens = n
		}
	}
	if v := os.Getenv("OPENPANDA_PUSH_VAPID_SUBJECT"); v != "" {
		c.Push.VAPIDSubject = v
	}
	if v := os.Getenv("OPENPANDA_PUSH_VAPID_KEY_PATH"); v != "" {
		c.Push.VAPIDKeyPath = v
	}
	if v := os.Getenv("OPENPANDA_MCP_COMMAND"); v != "" {
		c.MCP.Command = v
	}
}

// UpdateModelSection persists mc's model fields into the YAML file at path,
// creating the file (from defaults) when missing. It round-trips the document
// as a yaml.Node so every other section — and its comments — survives the
// edit byte-for-byte; only the model mapping's values are replaced. Fields mc
// leaves empty-string are dropped from the file so defaults apply again.
func UpdateModelSection(path string, mc ModelConfig) error {
	return updateModelSection(path, mc, false)
}

// ClearModelSection writes an empty `model:` section on purpose. It is the
// delete-the-last-model path: the caller has removed every entry from the
// registry and asked the active model to go with them. guardModelDowngrade
// exists to refuse the *accidental* clear (a writer working from a stale
// document); this is the deliberate one, so it skips that guard and nothing
// else.
func ClearModelSection(path string) error {
	return updateModelSection(path, ModelConfig{}, true)
}

func updateModelSection(path string, mc ModelConfig, allowClear bool) error {
	return updateModelSections(path, &mc, nil, allowClear)
}

// UpdateModelAndModelsSections persists an edit to the active model and its
// registry row in one file replacement.
func UpdateModelAndModelsSections(path string, mc ModelConfig, models []ModelConfig) error {
	return updateModelSections(path, &mc, &models, false)
}

func updateModelSections(path string, mc *ModelConfig, models *[]ModelConfig, allowClear bool) error {
	var root yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("config %s: not a YAML mapping", path)
		}
	case os.IsNotExist(err):
		doc := Default()
		if mc != nil {
			doc.Model = *mc
		}
		if models != nil {
			doc.Models = *models
		}
		out, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return writeConfigFile(path, out)
	default:
		return fmt.Errorf("read config %s: %w", path, err)
	}
	top := root.Content[0]
	if mc != nil {
		if err := setModelSection(top, path, *mc); err != nil {
			return err
		}
	}
	if models != nil {
		setModelsSection(top, *models)
	}
	out, err := marshalYAML(&root)
	if err != nil {
		return err
	}
	if allowClear {
		err = writeConfigFileAllowingClear(path, out)
	} else {
		err = writeConfigFile(path, out)
	}
	if err != nil {
		return err
	}
	hardenSecretPerms(path, out)
	return nil
}

func setModelSection(top *yaml.Node, path string, mc ModelConfig) error {
	// Locate or create the model mapping.
	model := mappingValue(top, "model")
	if model == nil {
		keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "model"}
		model = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		top.Content = append(top.Content, keyNode, model)
	}
	if model.Kind != yaml.MappingNode {
		return fmt.Errorf("config %s: model is not a mapping", path)
	}

	fields := []struct {
		name  string
		value string
	}{
		{"name", mc.Name},
		// The console's name for the connection this row belongs to. It is
		// display metadata — nothing on the request path reads it — but the
		// live section is rewritten field by field here, so a name that is not
		// in this list is lost on the next restart.
		{"conn_name", mc.ConnName},
		{"provider", mc.Provider},
		{"source", mc.Source},
		{"api_type", mc.NormalizedAPIType()},
		{"base_url", mc.BaseURL},
		{"api_key", mc.APIKey},
		// The credential's other forms travel with it. A row can read its key
		// from an environment variable or another app's store, and the header
		// it travels in is part of the credential: writing only api_key left a
		// stale key_env/key_ref behind on a switch (the live section then
		// still named the account that was just left) and dropped key_scheme
		// (a Bearer token came back on the dialect default and 401'd).
		{"key_env", mc.KeyEnv},
		{"key_ref", mc.KeyRef},
		{"key_scheme", mc.KeyScheme},
		{"auth", mc.Auth},
		{"model", mc.Model},
	}
	for _, f := range fields {
		setMapField(model, f.name, f.value)
	}
	setMapFieldInt(model, "max_tokens", mc.MaxTokens)
	setMapFieldInt(model, "context_window", mc.ContextWindow)
	setMapField(model, "thinking", mc.Thinking)
	setMapFieldInt(model, "thinking_budget", mc.ThinkingBudget)
	// max_retries is the one signed knob: a negative value disables retries,
	// so the positive-only writer would silently drop it and reload as the
	// default budget.
	setMapFieldIntSigned(model, "max_retries", mc.MaxRetries)
	setMapFieldBool(model, "no_auth", mc.NoAuth)
	setMapFieldBool(model, "allow_plaintext", mc.AllowPlaintext)
	setMapFieldBoolPtr(model, "offline_wait", mc.OfflineWait)
	setMapFieldAnyMap(model, "params", mc.Params)
	setMapFieldStringMap(model, "headers", mc.Headers)

	return nil
}

// UpdateModelsSection persists the multi-model registry (the models: list)
// into the YAML file at path, creating the file from defaults when missing.
// It round-trips the document as a yaml.Node so every other section and its
// comments survive byte-for-byte; only the models sequence is replaced. An
// empty list removes the key, so a config with no registry stays clean.
//
// The active model (the model: section) is intentionally NOT touched here —
// callers switch it with UpdateModelSection, keeping the two concerns
// separate so an add/remove never silently re-selects a model.
func UpdateModelsSection(path string, models []ModelConfig) error {
	return updateModelSections(path, nil, &models, false)
}

func setModelsSection(top *yaml.Node, models []ModelConfig) {
	for i := 0; i+1 < len(top.Content); i += 2 {
		if top.Content[i].Value != "models" {
			continue
		}
		if len(models) == 0 {
			top.Content = append(top.Content[:i], top.Content[i+2:]...)
		} else {
			top.Content[i+1] = modelsSeqNode(models)
		}
		return
	}
	if len(models) > 0 {
		top.Content = append(top.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "models"},
			modelsSeqNode(models),
		)
	}
}

// modelsSeqNode builds a block-style sequence of model mappings, one per
// registry entry, in stable field order.
func modelsSeqNode(models []ModelConfig) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, mc := range models {
		seq.Content = append(seq.Content, modelConfigNode(mc))
	}
	return seq
}

// modelConfigNode renders one ModelConfig as a YAML mapping node by round-
// tripping it through the marshaller, so field order and omitempty semantics
// stay identical to a hand-edited config.
func modelConfigNode(mc ModelConfig) *yaml.Node {
	b, err := yaml.Marshal(mc)
	if err != nil {
		return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 {
		return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	return doc.Content[0]
}

// UpdateMCPSection persists the mcp.command field into the YAML file at
// path, creating the file (from defaults) when missing. It round-trips the
// document like UpdateModelSection so other sections and their comments
// survive byte-for-byte. An empty command removes the field, disabling MCP.
func UpdateMCPSection(path string, command string) error {
	var root yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("config %s: not a YAML mapping", path)
		}
	case os.IsNotExist(err):
		doc := Default()
		doc.MCP.Command = command
		out, err := yaml.Marshal(doc)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return writeConfigFile(path, out)
	default:
		return fmt.Errorf("read config %s: %w", path, err)
	}
	top := root.Content[0]

	mcp := mappingValue(top, "mcp")
	if mcp == nil {
		if command == "" {
			return nil // disabling with nothing stored: nothing to write
		}
		keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "mcp"}
		mcp = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		top.Content = append(top.Content, keyNode, mcp)
	}
	if mcp.Kind != yaml.MappingNode {
		return fmt.Errorf("config %s: mcp is not a mapping", path)
	}
	setMapField(mcp, "command", command)

	out, err := marshalYAML(&root)
	if err != nil {
		return err
	}
	if err := writeConfigFile(path, out); err != nil {
		return err
	}
	hardenSecretPerms(path, out)
	return nil
}

// UpdateNetworkSection persists the network fields a device join (or a
// doctor repair) changes — exposure_mode, listen_addr, panel_addr,
// udp_listen, shared_secret, peers — into the YAML file at path, creating
// the file (from defaults) when missing. It round-trips the document like
// UpdateModelSection so every other section — and its comments — survives the
// edit byte-for-byte.
//
// Zero values mean "leave the stored value alone": a caller that only adds a
// peer passes ListenAddr/SharedSecret empty, and a caller that only sets the
// secret passes a nil Peers. Removing a peer is expressed by passing the full
// remaining list; an empty-but-non-nil list clears the key so defaults apply.
// The four bind/mode fields are written only when non-empty, so an existing
// caller's zero-valued NetworkConfig cannot blank a bind it never meant to
// touch.
func UpdateNetworkSection(path string, nc NetworkConfig) error {
	var root yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
			return fmt.Errorf("config %s: not a YAML mapping", path)
		}
	case os.IsNotExist(err):
		// Materialize defaults, then fall through to the same field writes
		// below. Replacing the whole network section with nc (the old
		// behaviour) dropped every default the caller did not name — and a
		// config whose listen_addr is empty or missing exposure_mode reads
		// back as LEGACY, so a first-run `panda nodes add` used to create a
		// wide-open config that doctor then flagged.
		doc := Default()
		out, err := marshalYAML(doc)
		if err != nil {
			return err
		}
		// The config directory may not exist yet: on a machine that never ran
		// `panda init`, the join path (`panda pair --secret … --peer …`,
		// `panda nodes add …`) writes the network section into a config that
		// does not exist — and its parent with it. Every sibling writer
		// (UpdateModelSection, UpdateModelsSection, UpdateSectionField*)
		// creates the directory first; this one did not, so the write died
		// with a raw "create temp file: … no such file or directory".
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := yaml.Unmarshal(out, &root); err != nil || len(root.Content) == 0 {
			return fmt.Errorf("config %s: not a YAML mapping", path)
		}
	default:
		return fmt.Errorf("read config %s: %w", path, err)
	}
	top := root.Content[0]

	network, err := ensureNetworkMapping(top, path)
	if err != nil {
		return err
	}
	if nc.ExposureMode != "" {
		setMapField(network, "exposure_mode", nc.ExposureMode)
	}
	if nc.ListenAddr != "" {
		setMapField(network, "listen_addr", nc.ListenAddr)
	}
	if nc.PanelAddr != "" {
		setMapField(network, "panel_addr", nc.PanelAddr)
	}
	if nc.UDPListen != "" {
		setMapField(network, "udp_listen", nc.UDPListen)
	}
	if nc.SharedSecret != "" {
		setMapField(network, "shared_secret", nc.SharedSecret)
	}
	if nc.Peers != nil {
		setPeerSeq(network, "peers", nc.Peers)
	}
	if nc.AllowCleartextFor != nil {
		setMapFieldSeq(network, "allow_cleartext_for", nc.AllowCleartextFor)
	}

	out, err := marshalYAML(&root)
	if err != nil {
		return err
	}
	if err := writeConfigFile(path, out); err != nil {
		return err
	}
	hardenSecretPerms(path, out)
	return nil
}

// ensureNetworkMapping returns the network mapping node, creating the section
// when the config has none yet.
func ensureNetworkMapping(top *yaml.Node, path string) (*yaml.Node, error) {
	if v := mappingValue(top, "network"); v != nil {
		if v.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("config %s: network is not a mapping", path)
		}
		return v, nil
	}
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "network"}
	v := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	top.Content = append(top.Content, key, v)
	return v, nil
}

// setMapFieldSeq upserts key: [values…] in mapping node m as a block-style
// sequence, preserving order and neighbouring comments.
func setMapFieldSeq(m *yaml.Node, key string, values []string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if len(values) == 0 {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1] = stringSeqNode(values)
			return
		}
	}
	if len(values) == 0 {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		stringSeqNode(values),
	)
}

// stringSeqNode builds a block-style sequence node of plain string scalars.
func stringSeqNode(values []string) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, v := range values {
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v})
	}
	return seq
}

// setPeerSeq is setMapFieldSeq for the structured peers list: each entry
// writes as a bare scalar only when it carries no structured fields (matching
// PeerEntry.MarshalYAML), or as a mapping preserving trust and relay_priority.
func setPeerSeq(m *yaml.Node, key string, entries []PeerEntry) {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, e := range entries {
		if e.Trust == "" && e.RelayPriority == "" {
			seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Addr})
			continue
		}
		fields := []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "addr"},
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Addr},
		}
		if e.Trust != "" {
			fields = append(fields,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "trust"},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Trust},
			)
		}
		if e.RelayPriority != "" {
			fields = append(fields,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "relay_priority"},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.RelayPriority},
			)
		}
		seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: fields})
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if len(entries) == 0 {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1] = seq
			return
		}
	}
	if len(entries) == 0 {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		seq,
	)
}

// mappingValue returns the value node paired with key in a mapping node, or
// nil when absent.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// setMapField upserts key: value (empty value removes the key) in mapping
// node m, preserving order and neighbouring comments.
func setMapField(m *yaml.Node, key, value string) {
	// Drop existing entries for the key first (a duplicate key would be a
	// parse error on reload).
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if value == "" {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1].Value = value
			m.Content[i+1].Tag = "!!str"
			return
		}
	}
	if value == "" {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

// setMapFieldInt upserts key: intValue (value <= 0 removes the key) in
// mapping node m, tagging it as !!int so unmarshaling preserves integer types.
func setMapFieldInt(m *yaml.Node, key string, value int) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if value <= 0 {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1].Value = strconv.Itoa(value)
			m.Content[i+1].Tag = "!!int"
			return
		}
	}
	if value <= 0 {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(value)},
	)
}

// setMapFieldBool upserts key: true in mapping node m; false removes the key,
// matching the field's omitempty reload semantics (false is the default).
func setMapFieldBool(m *yaml.Node, key string, value bool) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if !value {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1].Value = "true"
			m.Content[i+1].Tag = "!!bool"
			return
		}
	}
	if !value {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"},
	)
}

// setMapFieldBoolPtr is setMapFieldBool for a tri-state field: nil removes the
// key (the documented default), a pointer writes the value it names — an
// explicit false is a setting, not an omission.
func setMapFieldBoolPtr(m *yaml.Node, key string, value *bool) {
	if value == nil {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
		}
		return
	}
	text := "false"
	if *value {
		text = "true"
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1].Value = text
			m.Content[i+1].Tag = "!!bool"
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: text},
	)
}

// setMapFieldIntSigned is setMapFieldInt for fields where a negative value is
// meaningful (max_retries: below zero disables retries). Only zero removes the
// key, so -1 survives a save/reload instead of reverting to the default.
func setMapFieldIntSigned(m *yaml.Node, key string, value int) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if value == 0 {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1].Value = strconv.Itoa(value)
			m.Content[i+1].Tag = "!!int"
			return
		}
	}
	if value == 0 {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(value)},
	)
}

// setMapFieldAnyMap upserts key: {…} in mapping node m from a
// map[string]any, round-tripping through the marshaller so nested values keep
// their natural YAML types. An empty map removes the key.
func setMapFieldAnyMap(m *yaml.Node, key string, value map[string]any) {
	setMapFieldNode(m, key, value)
}

// setMapFieldStringMap upserts key: {…} in mapping node m from a
// map[string]string. An empty map removes the key.
func setMapFieldStringMap(m *yaml.Node, key string, value map[string]string) {
	setMapFieldNode(m, key, value)
}

// setMapFieldNode is the shared upsert: the value is marshalled to a yaml.Node
// so arbitrary maps slot into the round-tripped document; a nil/empty value
// removes the key.
func setMapFieldNode(m *yaml.Node, key string, value any) {
	var node *yaml.Node
	if value != nil {
		b, err := yaml.Marshal(value)
		if err == nil {
			var doc yaml.Node
			if err := yaml.Unmarshal(b, &doc); err == nil && len(doc.Content) > 0 {
				node = doc.Content[0]
			}
		}
	}
	// Marshal of an empty map yields "{}\n" — treat that as absent.
	if node != nil && node.Kind == yaml.MappingNode && len(node.Content) == 0 {
		node = nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if node == nil {
				m.Content = append(m.Content[:i], m.Content[i+2:]...)
				return
			}
			m.Content[i+1] = node
			return
		}
	}
	if node == nil {
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		node,
	)
}

// hardenSecretPerms enforces 0600 on a config file that contains secrets
// (P1-19). api_key / shared_secret / panel_token in a world- or
// group-readable file are recoverable by any local user, so the file's
// permission bits are tightened at load time. Prefer the OPENPANDA_* env vars
// (which leave nothing on disk) — a startup warning says so when a secret is
// found in the file. A chmod failure is logged, not fatal: the config is
// still usable, and refusing to boot would lock out existing deployments.
func hardenSecretPerms(path string, data []byte) {
	// Probe only the secret-bearing fields; a YAML anchor or comment cannot
	// forge a non-empty value here.
	var probe struct {
		Network struct {
			SharedSecret string `yaml:"shared_secret"`
			PanelToken   string `yaml:"panel_token"`
		} `yaml:"network"`
		Model struct {
			APIKey  string            `yaml:"api_key"`
			Headers map[string]string `yaml:"headers"`
		} `yaml:"model"`
		Models []struct {
			APIKey  string            `yaml:"api_key"`
			Headers map[string]string `yaml:"headers"`
		} `yaml:"models"`
		ASR struct {
			APIKey string `yaml:"api_key"`
		} `yaml:"asr"`
		Search struct {
			APIKey string `yaml:"api_key"`
		} `yaml:"search"`
		Intake struct {
			GitHub struct {
				Secret string `yaml:"secret"`
			} `yaml:"github"`
		} `yaml:"intake"`
		Injection struct {
			Agents map[string]struct {
				APIKey  string            `yaml:"api_key"`
				Headers map[string]string `yaml:"headers"`
			} `yaml:"agents"`
		} `yaml:"injection"`
		Channels ChannelsConfig `yaml:"channels"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return // the real unmarshal already reported any syntax error
	}
	hasAuthHeader := func(headers map[string]string) bool {
		for k, v := range headers {
			if strings.TrimSpace(v) == "" {
				continue
			}
			kl := strings.ToLower(k)
			if strings.Contains(kl, "auth") || strings.Contains(kl, "key") ||
				strings.Contains(kl, "token") || strings.Contains(kl, "secret") ||
				strings.Contains(kl, "cookie") {
				return true
			}
		}
		return false
	}
	hasKey := probe.Network.SharedSecret != "" ||
		probe.Network.PanelToken != "" ||
		probe.Model.APIKey != "" ||
		hasAuthHeader(probe.Model.Headers) ||
		probe.ASR.APIKey != "" ||
		probe.Search.APIKey != "" ||
		probe.Intake.GitHub.Secret != "" ||
		len(probe.Channels.Secrets()) > 0
	if !hasKey {
		for _, m := range probe.Models {
			if m.APIKey != "" || hasAuthHeader(m.Headers) {
				hasKey = true
				break
			}
		}
	}
	if !hasKey {
		for _, a := range probe.Injection.Agents {
			if a.APIKey != "" || hasAuthHeader(a.Headers) {
				hasKey = true
				break
			}
		}
	}
	if !hasKey {
		return
	}

	// Windows has no POSIX mode bits: Perm() reports 0666 for every writable
	// file whatever ACL actually protects it, so the check below could never
	// short-circuit and every load re-warned and re-chmod'ed the same file.
	// The config watcher loads once a second, which is how this warning grew
	// a 120 MB log on a Windows node. Chmod there only toggles the read-only
	// attribute and protects nothing, so the advice is worth saying once and
	// the chmod is not worth doing at all — the profile ACL is the guard.
	if runtime.GOOS == "windows" {
		if secretPermsWarned.CompareAndSwap(false, true) {
			slog.Warn("config file contains secrets; prefer env vars "+
				"(OPENPANDA_SHARED_SECRET / OPENPANDA_PANEL_TOKEN / OPENPANDA_MODEL_API_KEY)", "path", path)
		}
		return
	}

	st, err := os.Stat(path)
	if err != nil {
		return
	}
	if st.Mode().Perm()&0o077 == 0 {
		return // already owner-only
	}

	slog.Warn("config file contains secrets; prefer env vars "+
		"(OPENPANDA_SHARED_SECRET / OPENPANDA_PANEL_TOKEN / OPENPANDA_MODEL_API_KEY)", "path", path)

	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("config contains secrets but permissions could not be tightened to 0600",
			"path", path, "err", err)
		return
	}
	slog.Warn("tightened config file permissions to 0600 (contains secrets)", "path", path)
}

// secretPermsWarned keeps the Windows advice to one line per process — the
// config is loaded from several places, and a warning repeated on a hot path
// is noise, not a reminder.
var secretPermsWarned atomic.Bool

// marshalYAML emits YAML at the 2-space indent every hand-written config
// in this repo uses — yaml.Marshal's 4-space default used to reformat the
// whole file on the first programmatic write and drown the real change in
// whitespace noise.
func marshalYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}
