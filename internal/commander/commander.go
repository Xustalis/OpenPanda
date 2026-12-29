// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/pyexec"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// Router matches a task's required abilities against a node's capability
// card and produces an execution plan (native command / agent adapter /
// manual notification).
type Router struct {
	concurrency    *AgentConcurrency
	subagentModels map[string][]string

	card     ledger.Card
	executor *Executor
	model    config.ModelConfig
	// injectionModel is the normalized injection.model strategy
	// (auto | always | never). Zero value means auto.
	injectionModel string
	// injectionAgents pins a per-agent model for injection only
	// (injection.agents). Empty falls back to model for every agent.
	injectionAgents map[string]config.ModelConfig
	// toolsPolicy is the normalized routing.tools_policy strategy
	// (minimal | extended) the adapters run under. Zero value means minimal.
	toolsPolicy string
	// mcpCommand is the configured stdio MCP server (mcp.command, argv
	// string). Under the extended tools policy it reaches agents that
	// declare an MCP surface: flag-capable CLIs get it on the adapter
	// request's mcp_config field, project-discovery CLIs get a
	// materialized .mcp.json in the work dir for the run. Empty = none.
	mcpCommand string
	// pandaTools gates the openpanda self-management server on the same
	// passthrough (routing.panda_tools, default on). It only ever applies
	// under the extended tools policy — minimal-policy runs get neither
	// server.
	pandaTools bool
	// selfConfigPath is forwarded to `panda mcp --config` inside the
	// passthrough document so the self-tools server resolves the same
	// config the daemon loaded. Empty = the server's own default discovery.
	selfConfigPath string
	// preferred lists agent names that receive a score bonus during routing.
	preferred []string
	// agentModels lists, per agent, that agent's own model preferences in
	// order (routing.agent_models). It is passed to the adapter as an ordered
	// candidate list; a CLI that picks its own model consults it, and the
	// adapter takes the first entry it serves.
	agentModels map[string][]string
	// allowedAgents, when non-empty, is the only agent pool routing may pick
	// from — a chat thread's team roster (see WithAgents). Empty is the
	// ordinary case: every agent on the card is a candidate.
	allowedAgents []string
	// probeAgent reports whether an agent's CLI is usable on this machine.
	// Injectable for tests; production runs AgentDispatchable (static
	// viability plus the provider-endpoint reachability probe).
	probeAgent func(name string, ag ledger.Agent) bool
	// endpointProbe reports whether the resolved model endpoint answers a
	// minimal request within the probe budget. Injectable for tests;
	// production is modelProbe.
	endpointProbe func(spec ProbeSpec) ProbeVerdict
	// runAdapter is injectable for tests; production uses RunAgent.
	runAdapter func(ctx context.Context, adapter string, prompt string, cwd string) AgentResult
	// runProcess runs the adapter process with injected environment.
	runProcess func(ctx context.Context, adapter string, prompt string, cwd string, env []string) AgentResult
	// agentBlocked reports whether the node's agent circuit breaker currently
	// has this agent open (defense.CircuitBreaker.Blocked).
	agentBlocked func(name string) bool
	// agentEmpirical returns a bounded Bayesian multiplier [0.75, 1.25] from
	// historical harness_attempt_result outcomes once an agent has >= 3 runs.
	agentEmpirical func(name string) float64

	// cooldown is the router's own short-memory of dispatch failures. The
	// static availability probe cannot see a CLI that is installed but not
	// logged in (dsh) or whose background service will not start (opencode);
	// the first real failure can. Recording it here keeps a supervisor retry
	// or the next task from handing the same broken CLI another attempt while
	// a healthy candidate exists. Cleared by a successful run. Pointer-held so
	// WithAgents' struct copy shares one state instead of copying a lock.
	cooldown *agentCooldown
	// briefCompiler, when set, compiles a whitelisted <cognitive_proxy_brief>
	// from shareable working habits and current project memory before local
	// agent dispatch (never injected into unconsented remote-origin tasks).
	briefCompiler *BriefCompiler
}

// SetAgentEmpirical installs an optional historical-performance multiplier
// hook queried during agent ranking (cold-start safe when nil or returning 1).
func (r *Router) SetAgentEmpirical(fn func(name string) float64) {
	if r != nil {
		r.agentEmpirical = fn
	}
}

// SetBriefCompiler attaches a v0.2.0 BriefCompiler to enrich local agent runs
// with whitelisted working preferences while preserving the memory isolation wall.
func (r *Router) SetBriefCompiler(bc *BriefCompiler) {
	if r != nil {
		r.briefCompiler = bc
	}
}

// agentCooldown holds the per-agent dispatch-failure cooldown. The mutex lives
// in the pointed-to state, not in Router, so the roster clone in WithAgents
// shares the record without copying a lock.
type agentCooldown struct {
	mu     sync.Mutex
	until  map[string]time.Time
	reason map[string]string
}

// dispatchFailureCooldown is how long a real dispatch failure keeps an agent
// out of the candidate pool. Long enough to cover a supervisor retry ladder,
// short enough that fixing credentials does not require a daemon restart.
const dispatchFailureCooldown = 5 * time.Minute

// NewRouter builds a router from this node's capability card. The model
// config is injected into agent adapter subprocesses only as the injection
// policy allows (default auto: agent-native credentials win); routing honors
// the preferred-agents bonus and falls back across scored candidates.
func NewRouter(card ledger.Card, executor *Executor, model config.ModelConfig, injection config.InjectionConfig, routing config.RoutingConfig) *Router {
	r := &Router{
		card:            card,
		executor:        executor,
		model:           model,
		injectionModel:  injection.NormalizedModel(),
		injectionAgents: injection.Agents,
		toolsPolicy:     routing.NormalizedToolsPolicy(),
		pandaTools:      routing.NormalizedPandaTools(),
		preferred:       routing.PreferredAgents,
		agentModels:     routing.AgentModels,
		subagentModels:  routing.SubagentModels,
		cooldown:        &agentCooldown{},
	}
	r.concurrency = NewAgentConcurrency()
	r.concurrency.Configure(card.Capacity.MaxConcurrent, routing, config.DelegationConfig{})
	r.runProcess = runAdapterProcess
	r.endpointProbe = modelProbe
	// The production probe is credential- AND connectivity-aware
	// (AgentDispatchable), not just a PATH check: routing to an
	// installed-but-locked-out CLI, or one whose model endpoint is
	// unreachable, guarantees a runtime failure after a long hang.
	return r
}

// WithConfig publishes an independent policy snapshot while preserving the
// process runner, test hooks and shared concurrency accounting. Default methods
// are bound at call time so cloned routers never execute against stale policy.
func (r *Router) WithConfig(card ledger.Card, model config.ModelConfig, injection config.InjectionConfig, routing config.RoutingConfig) *Router {
	clone := *r
	clone.card, clone.model = card, model
	clone.SetPolicy(injection, routing)
	clone.cooldown = &agentCooldown{}
	return &clone
}

// SetPolicy configures an unpublished router. Runtime callers use WithConfig
// instead of mutating a snapshot held by active tasks.
func (r *Router) SetPolicy(injection config.InjectionConfig, routing config.RoutingConfig) {
	r.injectionModel = injection.NormalizedModel()
	r.injectionAgents = injection.Agents
	r.toolsPolicy = routing.NormalizedToolsPolicy()
	r.pandaTools = routing.NormalizedPandaTools()
	r.preferred = routing.PreferredAgents
	r.agentModels = routing.AgentModels
	r.subagentModels = routing.SubagentModels
}

// SetConcurrency installs the core-owned gate before publishing a router.
func (r *Router) SetConcurrency(g *AgentConcurrency) { r.concurrency = g }

type subagentKey struct{}
type selectedModelKey struct{}

// WithSubagent marks an orchestrated child, independently of the CLI's native
// internal delegation tools (whose policy remains owned by that CLI).
func WithSubagent(ctx context.Context) context.Context {
	return context.WithValue(ctx, subagentKey{}, true)
}

// agentModelPrefs resolves an agent's ordered model preference list by its
// card name first, then by adapter file name — the same lookup order
// injection.agents uses, so a renamed card entry still finds its list.
func (r *Router) agentModelPrefs(name, adapter string) []string {

	if len(r.agentModels) == 0 {
		return nil
	}
	if prefs, ok := r.agentModels[name]; ok && len(prefs) > 0 {
		return prefs
	}
	if prefs, ok := r.agentModels[adapter]; ok && len(prefs) > 0 {
		return prefs
	}
	return nil
}

// SetMCPPassthrough sets the stdio MCP server (argv string, empty disables)
// that extended-policy agent runs expose — on the adapter request for
// flag-capable CLIs, via a work-dir .mcp.json for discovery-only CLIs. The
// ask engine's own MCP client is independent of this; the passthrough only
// concerns what the delegated agent CLIs may discover.
func (r *Router) SetMCPPassthrough(command string) {
	r.mcpCommand = strings.TrimSpace(command)
}

// SetSelfConfigPath records the daemon's --config path so the passthrough
// document can hand it to `panda mcp`. Empty means the self-tools server
// falls back to the same default discovery every CLI command uses.
func (r *Router) SetSelfConfigPath(path string) {
	r.selfConfigPath = strings.TrimSpace(path)
	if r.selfConfigPath != "" {
		if absolute, err := filepath.Abs(r.selfConfigPath); err == nil {
			r.selfConfigPath = absolute
		}
	}
}

// ToolsPolicy reports the normalized agent tools policy the router runs
// adapters under (config routing.tools_policy).
func (r *Router) ToolsPolicy() string { return r.toolsPolicy }

// PandaTools reports whether the openpanda self-management server is
// enabled (routing.panda_tools). Still gated on the extended tools policy
// by the caller.
func (r *Router) PandaTools() bool { return r.pandaTools }

// SetAdapterRunner overrides the agent adapter invocation. It is a test seam:
// suites that need to exercise agent execution without spawning a real LLM CLI
// (e.g. scope-drift interception in core) inject a fake here.
func (r *Router) SetAdapterRunner(fn func(ctx context.Context, adapter, prompt, cwd string) AgentResult) {
	r.runAdapter = fn
}

// SetAgentProber overrides the agent availability probe. Test seam: suites
// with a fake adapter runner normally pair it with an always-available probe.
func (r *Router) SetAgentProber(fn func(name string, ag ledger.Agent) bool) {
	r.probeAgent = fn
}

// SetAgentBlocked injects the agent circuit-breaker predicate: it reports
// whether the node's breaker currently holds this agent open. Ranking demotes
// such an agent (never excludes it). The core owns the breaker and wires this
// at construction; a router without it ranks exactly as before.
func (r *Router) SetAgentBlocked(fn func(name string) bool) {
	r.agentBlocked = fn
}

// SetEndpointProber overrides the model-endpoint reachability probe. Test
// seam: unit tests must never depend on real network state.
func (r *Router) SetEndpointProber(fn func(spec ProbeSpec) ProbeVerdict) {
	r.endpointProbe = fn
}

// Card returns the router's underlying capability card.
func (r *Router) Card() ledger.Card { return r.card }

// WithAgents returns a copy of the router whose agent pool is limited to
// names — a chat thread's roster, chosen in the composer. Native commands and
// actuators are deliberately untouched: the roster answers "which agent may
// take this work", not "may this declared command run".
//
// Names this node does not carry are ignored, and when none of them are
// present the router comes back unchanged. That is the honest degradation: a
// roster of employees who work on another machine must not strand the task
// here with "no route" when this node has hands of its own.
func (r *Router) WithAgents(names []string) *Router {
	if len(names) == 0 {
		return r
	}
	agents := make(map[string]ledger.Agent, len(names))
	present := make([]string, 0, len(names))
	for _, n := range names {
		if ag, ok := r.card.Agents[n]; ok {
			if _, dup := agents[n]; dup {
				continue
			}
			agents[n] = ag
			present = append(present, n)
		}
	}
	if len(present) == 0 {
		return r
	}
	card := r.card
	card.Agents = agents
	clone := *r
	clone.card = card
	clone.allowedAgents = present
	return &clone
}

// agentAllowed reports whether name is inside the roster (always true when the
// router carries no roster).
func (r *Router) agentAllowed(name string) bool {
	if len(r.allowedAgents) == 0 {
		return true
	}
	for _, n := range r.allowedAgents {
		if n == name {
			return true
		}
	}
	return false
}

// Agent returns the agent definition by name, or ok=false.
func (r *Router) Agent(name string) (ledger.Agent, bool) {
	ag, ok := r.card.Agents[name]
	return ag, ok
}

// Plan describes how to execute a task on this node.
type Plan struct {
	Kind    string // native | agent | manual
	Ability string
	Command string
	Args    []string
	Tier    int // native command tier (docs/design/execution-and-defense.md)
	Agent   string
	Adapter string
	Notify  string
	// Alternates lists the remaining matching agents in score order. When
	// the primary agent's CLI is unavailable at execution time, execAgent
	// falls back through this chain.
	Alternates       []string
	injectAfterProbe map[string]string // native endpoint failed, injected endpoint passed
	// When availability displaces the top-ranked agent, retain the decision for the task trace.
	FallbackFrom   string
	FallbackReason string
	// ActuatorID is set when the plan resolves to a card actuator (docs/design/execution-and-defense.md):
	// the command is that actuator's driver invocation, and the run path
	// substitutes its {intent}/{action}/{param:<name>} placeholders from the
	// task's action_spec before execution. Empty for ordinary plans.
	ActuatorID string
}

// Match finds the first native ability whose id matches any of required.
func (r *Router) MatchNative(required []string) (ledger.NativeAbility, bool) {
	for _, req := range required {
		for _, ab := range r.card.Native {
			if ledger.AbilityMatches(ab.ID, req) {
				return ab, true
			}
		}
	}
	return ledger.NativeAbility{}, false
}

// MatchActuator finds a card actuator whose id satisfies any of required
// (docs/design/execution-and-defense.md). Actuators live on the card's own list — not in card.Native — so
// they need their own matcher; the ability namespace is shared, which is
// what makes a required "hardware:gpio_servo" route here at all.
func (r *Router) MatchActuator(required []string) (ledger.ActuatorProfile, bool) {
	for _, req := range required {
		for _, act := range r.card.Actuators {
			if ledger.AbilityMatches(act.ID, req) {
				return act, true
			}
		}
	}
	return ledger.ActuatorProfile{}, false
}

// preferredBonus is the score bonus an agent listed in
// routing.preferred_agents receives during ranking.
const preferredBonus = 0.5

// agentBlockedPenalty multiplies the rank score of an agent whose circuit the
// node's breaker holds open. The cheapest healthy agent scores 1.0 and the
// most expensive 0.6, so 0.5 lets any healthy candidate win the next dispatch
// while a blocked agent still outranks no one when it is the only match.
const agentBlockedPenalty = 0.5

// allowedFloor is the capability score a roster member gets when it declares
// none of a task's required abilities. Below every real match (0.9/1.0) so a
// capable teammate still wins, above zero so the roster can always answer.
const allowedFloor = 0.5

// retryBackoff is the wait before a single retry on a transient provider
// failure (rate limit / 5xx). Deliberately short: these resolve in seconds.
const retryBackoff = 3 * time.Second

// AgentCandidate is one scored agent match produced by RankAgents.
type AgentCandidate struct {
	Name  string
	Agent ledger.Agent
	Score float64
}

// costMultiplier converts a card's cost_tier label into a routing discount:
// cheaper agents score higher. An unknown/missing tier gets the middle-of-the
// road factor so undeclared agents neither win nor lose on cost alone.
func costMultiplier(tier string) float64 {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "low":
		return 1.0
	case "low_medium":
		return 0.9
	case "medium":
		return 0.8
	case "medium_high":
		return 0.7
	case "high":
		return 0.6
	default:
		return 0.8
	}
}

// PinnedAgentName reports whether req is an "agent:<name>" requirement and, if
// so, the registry key it names on this router's card. known is false when the
// pin names no agent the card carries — an uninstalled CLI or one this node
// never registered — so a caller can tell "not a pin" from "a pin this node
// cannot honour" instead of treating both as "no opinion".
func (r *Router) PinnedAgentName(req string) (name string, pinned, known bool) {
	if _, ok := strings.CutPrefix(req, "agent:"); !ok {
		return "", false, false
	}
	name, _, known = r.resolveAgentName(req)
	return name, true, known
}

// RosterOnCard returns the entries of names this node's capability card
// actually carries. A thread's team can legitimately name agents that only a
// peer has (the pick is mesh-wide), so an executor needs to know whether the
// team it was handed can be staffed HERE before it routes: WithAgents degrades
// to the unrestricted card when none of the names resolve, which silently
// re-staffs a task the user scoped to agents this machine does not have.
func (r *Router) RosterOnCard(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if _, ok := r.card.Agents[n]; ok {
			out = append(out, n)
		}
	}
	return out
}

// resolveAgentName resolves an agent requirement (e.g. "agent:claude_code", "claude",
// "claude-code", "grok") to the registered agent on the card, accounting for
// name variations and CLI binary aliases.
func (r *Router) resolveAgentName(req string) (string, ledger.Agent, bool) {
	name := req
	if stripped, ok := strings.CutPrefix(req, "agent:"); ok {
		name = stripped
	}
	if ag, exists := r.card.Agents[name]; exists {
		return name, ag, true
	}
	norm := strings.ReplaceAll(strings.ToLower(name), "-", "_")
	if ag, exists := r.card.Agents[norm]; exists {
		return norm, ag, true
	}
	if norm == "claude" {
		if ag, exists := r.card.Agents["claude_code"]; exists {
			return "claude_code", ag, true
		}
	}
	for agentName, ag := range r.card.Agents {
		if k, ok := agents.ByAdapter(ag.Adapter); ok {
			if strings.EqualFold(k.Name, name) || strings.EqualFold(k.DisplayName, name) {
				return agentName, ag, true
			}
			for _, b := range k.Binaries {
				if strings.EqualFold(b, name) {
					return agentName, ag, true
				}
			}
		}
	}
	return "", ledger.Agent{}, false
}

// RankAgents scores every agent that satisfies any of required and returns
// the candidates sorted by descending score (ties broken by name, so the
// choice stays deterministic across map iteration orders).
//
// The score starts with average capability coverage (1 exact / 0.9 token-
// subset), discounted by cost tier plus a preferred-agent bonus. Matching a
// card specialty increases it by half; a not_for match halves it. Health
// demotes the rank while the agent sits in a
// transient-failure cooldown (agenthealth.go). A requirement of the form
// "agent:<name>" pins that exact agent — an explicit user choice never fans
// out to substitutes.
//
// A roster (WithAgents) filters the pool before any of that: an agent outside
// the thread's team is not a candidate at all, including one named by an
// "agent:<name>" pin the model emitted. Inside the roster, an agent that
// declares none of the required abilities still scores allowedFloor — the
// team is an instruction, so the smallest roster of one employee must run the
// work rather than fail to route.
func (r *Router) RankAgents(required []string) []AgentCandidate {
	return r.rankAgents(required, TaskRouting{})
}

// TaskRouting describes the work separately from hard capability requirements.
type TaskRouting struct {
	Traits         []string
	Effort         []string
	PreferredAgent string
	FallbackAgents []string
}

func (r *Router) rankAgents(required []string, task TaskRouting) []AgentCandidate {
	for _, req := range required {
		if name, ag, ok := r.resolveAgentName(req); ok && r.agentAllowed(name) {
			return []AgentCandidate{{Name: name, Agent: ag, Score: 1 + r.bonus(name)}}
		}
	}

	// Each distinct required ability contributes once.
	abilities := make([]string, 0, len(required))
	for _, req := range required {
		if req != "" && !slices.Contains(abilities, req) {
			abilities = append(abilities, req)
		}
	}
	var features []string
	for _, list := range [][]string{abilities, task.Traits} {
		for _, feature := range list {
			if value := normalizedTrait(feature); value != "" {
				features = append(features, " "+value+" ")
			}
		}
	}
	var effort []string
	for _, tag := range task.Effort {
		effort = append(effort, " "+normalizedTrait(tag)+" ")
	}
	var out []AgentCandidate
	for name, ag := range r.card.Agents {
		coverage := 0.0
		for _, req := range abilities {
			match := 0.0
			for _, cap := range ag.Capabilities {
				if cap == req {
					match = 1
					break
				}
				if ledger.AbilityMatches(cap, req) {
					match = 0.9
				}
			}
			coverage += match
		}
		if coverage > 0 {
			coverage /= float64(len(abilities))
		} else if len(r.allowedAgents) > 0 || len(abilities) == 0 {
			coverage = allowedFloor / float64(max(1, len(abilities)))
		} else {
			continue
		}
		score := coverage*costMultiplier(ag.CostTier) + r.bonus(name)
		if taskTraitMatches(ag.BestAt, features) {
			score *= 1.5
		}
		if taskTraitMatches(ag.BestAt, effort) {
			score *= 2.25
		}
		if taskTraitMatches(ag.NotFor, features) || taskTraitMatches(ag.NotFor, effort) {
			score *= 0.5
		}
		// An agent the node's breaker holds open keeps its capability rank but
		// loses to every healthy candidate: the next dispatch should not start
		// on the agent the last three failures already ruled out. Still a
		// demotion, never an exclusion — core/run.go's spawn gate makes the
		// final call, and a lone capable agent must remain routable.
		if r.agentBlocked != nil && r.agentBlocked(name) {
			score *= agentBlockedPenalty
		}
		if r.agentEmpirical != nil {
			if m := r.agentEmpirical(name); m >= 0.5 && m <= 1.5 {
				score *= m
			}
		}
		// The same demotion for an agent whose last run never got off the
		// ground (missing credential, dead background service). The static
		// probe cannot see that state; the runtime just did. Demoted rather
		// than dropped so a node with only one capable agent stays routable.
		if _, _, cooling := r.agentCooldown(name); cooling {
			score *= agentBlockedPenalty
		}
		out = append(out, AgentCandidate{Name: name, Agent: ag, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Match whole phrases so a card's code_review also matches "code review".
func taskTraitMatches(tags, features []string) bool {
	for _, tag := range tags {
		if phrase := normalizedTrait(tag); phrase != "" {
			needle := " " + phrase + " "
			for _, feature := range features {
				if strings.Contains(feature, needle) {
					return true
				}
			}
		}
	}
	return false
}

func normalizedTrait(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " "))
}

// bonus returns the preferred-agents score bonus for name.
func (r *Router) bonus(name string) float64 {
	for _, p := range r.preferred {
		if p == name {
			return preferredBonus
		}
	}
	return 0
}

// MatchAgent finds the best-scoring configured agent that satisfies any of
// required — either by name ("agent:<name>", the form the device summary
// advertises) or by one of its declared capabilities. Scoring is
// capability match × cost_tier discount plus the preferred-agents bonus
// (see RankAgents); the deterministic tie-break keeps repeated runs stable.
func (r *Router) MatchAgent(required []string) (string, ledger.Agent, bool) {
	cands := r.RankAgents(required)
	if len(cands) == 0 {
		return "", ledger.Agent{}, false
	}
	return cands[0].Name, cands[0].Agent, true
}

// MatchManual finds a manual ability whose id matches any of required.
func (r *Router) MatchManual(required []string) (ledger.ManualAbility, bool) {
	for _, req := range required {
		for _, ab := range r.card.Manual {
			if ledger.AbilityMatches(ab.ID, req) {
				return ab, true
			}
		}
	}
	return ledger.ManualAbility{}, false
}

// Route picks the best way to execute required capabilities on this node.
// Priority: native > agent > manual (docs/design/execution-and-defense.md) — except an explicit
// `agent:<name>` pin: a bare native or actuator command can never satisfy a
// demand for an agent run, so letting MatchNative win on a sibling
// capability token silently drops the pin. requires ["agent:x","git"] used
// to run `git status` and report the task done without the agent ever
// starting.
func (r *Router) Route(required []string) (Plan, error) {
	return r.route(required, TaskRouting{})
}

func (r *Router) route(required []string, task TaskRouting) (Plan, error) {
	agentPinned := false
	for _, req := range required {
		if strings.HasPrefix(req, "agent:") {
			agentPinned = true
			break
		}
	}
	if ab, ok := r.MatchNative(required); ok && !agentPinned {
		// A card's declared tier may only tighten the command's own
		// classification, never loosen it. Taking the declaration outright
		// meant a card reading `tier: 1` made `rm -rf` reversible — and since
		// cards are writable through the entry model, the gate was only ever as
		// strong as the thing it guards. TierFromCommand (which fails closed on
		// destructive forms and stays Tier 1 otherwise) is the floor; a
		// declaration still wins when it is *more* cautious than the command.
		tier := defense.TierFromCommand(ab.Command, ab.Args...)
		if ab.Tier > tier {
			tier = ab.Tier
		}
		return Plan{Kind: "native", Ability: ab.ID, Command: ab.Command, Args: ab.Args, Tier: tier}, nil
	}
	// docs/design/execution-and-defense.md: an actuator with a declared driver command executes through
	// the same native path — its args are ActionSpec templates the run path
	// substitutes before exec. One without a command stays a routing
	// advertisement only and falls through to the agent tier, which scripts
	// the hardware itself. The agent-pin guard above applies here too.
	if act, ok := r.MatchActuator(required); ok && act.Command != "" && !agentPinned {
		tier := defense.TierFromCommand(act.Command, act.Args...)
		if act.Tier > tier {
			tier = act.Tier
		}
		return Plan{Kind: "native", Ability: act.ID, Command: act.Command,
			Args: act.Args, Tier: tier, ActuatorID: act.ID}, nil
	}
	if agentPinned {
		var target string
		for _, req := range required {
			name, pinned, known := r.PinnedAgentName(req)
			if !pinned {
				continue
			}
			if !known {
				return Plan{}, fmt.Errorf("agent %q is not on this node", req)
			}
			if target != "" && target != name {
				return Plan{}, fmt.Errorf("conflicting agent pins %q and %q", target, name)
			}
			target = name
		}
		// A bare CLI alias elsewhere in requires must not override the explicit pin.
		required = []string{"agent:" + target}
	}
	cands := r.rankAgents(required, task)
	if !agentPinned && task.PreferredAgent != "" {
		preferred, _, _ := r.resolveAgentName(strings.TrimPrefix(task.PreferredAgent, "agent:"))
		for i, candidate := range cands {
			if candidate.Name == preferred {
				copy(cands[1:i+1], cands[:i])
				cands[0] = candidate
				break
			}
		}
	}
	// Apply the primary/backup boundary before probing as well as after
	// injection ordering. A cheap backup must never be reported as the
	// original assignee when the primary was available all along.
	if !agentPinned && len(task.FallbackAgents) > 0 {
		sort.SliceStable(cands, func(i, j int) bool {
			return !slices.Contains(task.FallbackAgents, cands[i].Name) && slices.Contains(task.FallbackAgents, cands[j].Name)
		})
	}
	if len(cands) > 0 {
		top := cands[0]
		// Agent plans carry a tier like native ones, and an undeclared tier now
		// defaults to 1 — delegating to an agent is auto-approved.
		//
		// It used to default to 2, on the reasoning that an LLM agent can run
		// arbitrary commands and so the absence of a declaration must fail closed.
		// The cost of that was the product: every `panda ask` that classified as
		// an agent task was refused by defense.Authorize, parked in review, and
		// waited for a human — so the one thing the network exists to do could
		// not happen unattended. An agent that should ask first declares
		// `tier: 2` on itself in capabilities.yaml; that declaration still wins.
		tier := top.Agent.Tier
		if tier == 0 {
			tier = defense.TierReversible
		}
		plan := Plan{Kind: "agent", Ability: top.Name, Agent: top.Name, Adapter: top.Agent.Adapter, Tier: tier}
		// An explicit `agent:<name>` pin defaults to no alternates. A pin is a
		// statement about WHO must do the work ("test that claude_code can
		// run this"): silently re-running it on a different CLI turns a
		// failed dispatch into a green pass for an agent that never started,
		// and it is exactly how every failing agent used to end up on
		// deepseek_harness. The run fails and names the reason instead.
		if !agentPinned {
			for _, c := range cands[1:] {
				plan.Alternates = append(plan.Alternates, c.Name)
			}
		}
		// For non-coding tasks retain the original capability and pin.
		// Only the explicit one-turn backup grant can relax it, and
		// only within the already restricted execution roster.
		if agentPinned && len(task.FallbackAgents) > 0 && len(r.allowedAgents) > 0 {
			for _, name := range task.FallbackAgents {
				if name != top.Name && r.agentAllowed(name) && !slices.Contains(plan.Alternates, name) {
					plan.Alternates = append(plan.Alternates, name)
				}
			}
		}
		return plan, nil
	}
	if ab, ok := r.MatchManual(required); ok {
		return Plan{Kind: "manual", Ability: ab.ID, Notify: ab.Notify}, nil
	}
	return Plan{}, fmt.Errorf("no capability matches required: %v", required)
}

// DispatchRoute chooses a primary and fallback chain from the agents that
// can receive this task now. Route is the static card lookup used for previews.
func (r *Router) DispatchRoute(required []string, traits ...string) (Plan, error) {
	return r.DispatchTaskRoute(required, TaskRouting{Traits: traits})
}

// MissingCLIError is emitted only by the pre-launch readiness check. A
// model's output must never be able to request a package installation.
type MissingCLIError struct {
	Agent  string
	reason string
}

func (e *MissingCLIError) Error() string { return e.reason }

func (r *Router) DispatchTaskRoute(required []string, task TaskRouting) (Plan, error) {
	p, err := r.route(required, task)
	if err != nil || p.Kind != "agent" {
		return p, err
	}
	candidates := append([]string{p.Agent}, p.Alternates...)
	reasons := make([]string, len(candidates))
	rescue := make([]string, len(candidates))
	injected := make([]bool, len(candidates))
	probe := func(i int) {
		name := candidates[i]
		if r.agentBlocked != nil && r.agentBlocked(name) {
			reasons[i] = "circuit open"
			return
		}
		ag := r.card.Agents[name]
		_, reasons[i] = r.dispatchReadiness(name, ag)
		if reasons[i] == "" {
			injected[i] = r.InjectionDecision(name, ag.Adapter).Kind == InjectionKindAuto
		} else if r.canRescueEndpoint(name, ag, reasons[i]) {
			rescue[i], reasons[i] = reasons[i], ""
			injected[i] = true
		}
	}
	if len(candidates) > 1 && r.probeAgent == nil {
		// Each endpoint has its own deadline. Don't sum the timeouts of a
		// node's entire roster when determining which CLI to dispatch.
		var wg sync.WaitGroup
		for i := range candidates {
			wg.Go(func() { probe(i) })
		}
		wg.Wait()
	} else {
		for i := range candidates {
			probe(i)
		}
	}
	ready := make([]string, 0, len(candidates))
	var deferred []string
	for i, name := range candidates {
		if injected[i] {
			deferred = append(deferred, name)
			if rescue[i] != "" {
				if p.injectAfterProbe == nil {
					p.injectAfterProbe = map[string]string{}
				}
				p.injectAfterProbe[name] = rescue[i]
			}
		} else if reasons[i] == "" {
			ready = append(ready, name)
		} else {
			reasons[i] = name + ": " + reasons[i]
		}
	}
	ready = append(ready, deferred...)
	// Keep the task's ranked order within each group. A cheap backup
	// cannot preempt an available employee explicitly named by the user.
	if len(task.FallbackAgents) > 0 {
		sort.SliceStable(ready, func(i, j int) bool {
			return !slices.Contains(task.FallbackAgents, ready[i]) && slices.Contains(task.FallbackAgents, ready[j])
		})
	}
	if len(ready) == 0 {
		reason := fmt.Sprintf("no usable agent for %v (%s)", required, strings.Join(reasons, "; "))
		for i, name := range candidates {
			k, ok := agents.ByName(name)
			if !ok || k.Adapter != r.card.Agents[name].Adapter || !strings.HasPrefix(k.InstallHint, "npm install -g ") {
				continue
			}
			if reasons[i] == name+": cli "+k.PrimaryBinary()+" not found on PATH" {
				return Plan{}, &MissingCLIError{Agent: name, reason: reason}
			}
		}
		return Plan{}, errors.New(reason)
	}
	name := ready[0]
	if p.Agent != name {
		p.FallbackFrom, p.FallbackReason = p.Agent, reasons[0]
		if p.FallbackReason == "" {
			if slices.Contains(task.FallbackAgents, p.Agent) {
				p.FallbackReason = "prioritizing the explicitly requested team"
			} else {
				p.FallbackReason = "trying a native provider before model injection"
			}
		}
	}
	ag := r.card.Agents[name]
	p.Agent, p.Ability, p.Adapter, p.Tier = name, name, ag.Adapter, max(ag.Tier, defense.TierReversible)
	p.Alternates = ready[1:]
	return p, nil
}

// A transport refusal on a native endpoint need not rule out the installed CLI.
// Verify the endpoint and key the alternative invocation would actually use.
func (r *Router) canRescueEndpoint(name string, ag ledger.Agent, reason string) bool {
	if !strings.HasPrefix(reason, "model endpoint unreachable:") && !strings.HasPrefix(reason, "model credentials/quota rejected by ") {
		return false
	}
	if !r.canInjectRescue(name, ag.Adapter) || r.InjectionDecision(name, ag.Adapter).Inject {
		return false
	}
	forced := *r
	forced.injectionModel = config.InjectionModelAlways
	spec := forced.agentTarget(name, ag)
	v := r.endpointProbe(spec)
	return v.Unknown || (v.OK && v.Status != 404 && v.Status != 405)
}

func (r *Router) canInjectRescue(name, adapter string) bool {
	m := r.injectionModelFor(name, adapter)
	return r.injectionModel != config.InjectionModelNever && modelConfigured(m) && m.APIKey != "" && injectionBlocker(name, adapter, m) == "" && security.CheckModelEndpoint(effectiveBaseURLFor(name, adapter, m), m.AllowPlaintext) == nil
}

// A nonempty cause asks the adapter to start directly on the rescue provider.
type forcedRescueKey struct{}

// Execute runs the plan and returns a formatted result. authorized is the
// user's explicit consent to run Tier-2 (irreversible) commands; a Tier-2
// native command without it is refused before execution.
func (r *Router) Execute(ctx context.Context, plan Plan, prompt string, cwd string, authorized bool) Result {
	switch plan.Kind {
	case "native":
		if needsImmediateCoordination(ctx) {
			return Result{ExitCode: 1, Stderr: "native command cannot satisfy required IMMEDIATE child coordination"}
		}
		if Restricted(ctx) {
			return Result{OK: false, ExitCode: 1, Stderr: "read-only execution refuses native commands without a restricted tool face"}
		}
		if err := defense.Authorize(plan.Tier, authorized); err != nil {
			return Result{OK: false, ExitCode: 1, Stderr: authorizationHint(err, plan)}
		}
		return r.execNative(ctx, plan, cwd)
	case "agent":
		// P1-15: the tier model covers agents too — a Tier-2 agent without
		// consent is refused before the adapter subprocess is spawned.
		if err := defense.Authorize(plan.Tier, authorized); err != nil {
			return Result{OK: false, ExitCode: 1, Stderr: authorizationHint(err, plan)}
		}
		// A remote-origin task arrives unconsented with prompt text authored
		// off-node — the prompt IS the command surface, and a tier-1 agent
		// label only ever meant "the card didn't say otherwise", never "this
		// text is safe to hand a shell". Unconsented remote work gets the
		// read-only tool face; adapters that cannot express it are skipped
		// rather than silently running full-power (fail closed).
		if RemoteTask(ctx) && !authorized {
			ctx = WithRestricted(ctx)
		}
		// Consent must reach the adapter, not just this gate: a CLI that runs
		// with its own permission prompts disabled (claude --permission-prompts
		// none) auto-denies anything its permission mode does not allow, so an
		// approval here used to re-run byte-identical argv and park the task in
		// review again with the same question (issue #165).
		if authorized {
			ctx = WithAuthorized(ctx)
		}
		if r.briefCompiler != nil && !RemoteTask(ctx) && !strings.Contains(prompt, "<cognitive_proxy_brief>") {
			projName := ProjectName(ctx)
			if projName == "" {
				projName = filepath.Base(cwd)
			}
			briefQuery := TaskIntent(ctx)
			if briefQuery == "" {
				briefQuery = prompt
			}
			if brief, _, err := r.briefCompiler.CompileWithAudit(ctx, TaskID(ctx), projName, briefQuery); err == nil && brief != "" {
				prompt = brief + "\n" + prompt
			}
		}
		return r.execAgent(ctx, plan, prompt, cwd)
	case "manual":
		return Result{OK: false, ExitCode: 0, Stdout: plan.Notify, NeedManual: true}
	default:
		return Result{OK: false, ExitCode: 1, Stderr: "unknown plan kind " + plan.Kind}
	}
}

// authorizationHint turns a tier-2 refusal into an actionable message: the
// sentinel alone ("defense: tier-2 command requires authorization") tells the
// user the task was blocked but not how to unblock it. The hint names both
// exits — one-shot consent via --authorize, or a standing tier:1 declaration
// on the agent in capabilities.yaml — and stays inside the sentinel's prefix
// so IsAuthorizationRefusal keeps matching the failure wherever it surfaces.
func authorizationHint(err error, plan Plan) string {
	if !errors.Is(err, defense.ErrNotAuthorized) {
		return err.Error()
	}
	msg := err.Error()
	switch plan.Kind {
	case "agent":
		return msg + fmt.Sprintf(" (agent %q is tier-2; re-submit with --authorize, or declare tier:1 on it in capabilities.yaml)", plan.Agent)
	default:
		return msg + " (re-submit with --authorize to consent to irreversible commands)"
	}
}

// IsAuthorizationRefusal reports whether a failure string carries the tier-2
// authorization refusal. The retry loop uses it to skip pointless re-runs: a
// policy refusal is deterministic — another attempt cannot produce consent.
func IsAuthorizationRefusal(stderr string) bool {
	return strings.Contains(stderr, defense.ErrNotAuthorized.Error())
}

func (r *Router) execNative(ctx context.Context, plan Plan, cwd string) Result {
	// A per-call executor copy so the sandboxed cwd is this task's, not a
	// shared mutable field (native commands may run concurrently).
	ex := *r.executor
	ex.dir = cwd
	nr := ex.Run(ctx, plan.Command, plan.Args...)
	return Result{
		OK:       nr.OK,
		ExitCode: nr.ExitCode,
		Stdout:   nr.Stdout,
		Stderr:   nr.Stderr,
	}
}

// substitutionIdentityNote opens a fallback agent's prompt with the one fact
// the plan's prompt cannot carry: who is running this round, and that it is
// not the agent the prompt keeps naming. The reason rides along because it is
// what the reader would ask next ("unavailable" alone does not say whether to
// retry, log in or install).
func substitutionIdentityNote(planned, running, reason string) string {
	if len([]rune(reason)) > 160 {
		reason = strings.TrimSpace(string([]rune(reason)[:160])) + "…"
	}
	return fmt.Sprintf(
		"[panda] This round runs as %q, not %q. The task was planned for %q, which could not run here (%s). "+
			"Report your own work as %q: do not answer as %q, and do not claim %q ran any command or produced any output.\n"+
			"代理替换：本轮由 %q 代跑 %q 的任务（%s）。请以 %q 的身份汇报，不要冒充 %q，也不要声称 %q 执行过任何命令。",
		running, planned, planned, reason, running, planned, planned,
		running, planned, reason, running, planned, planned)
}

func (r *Router) execAgent(ctx context.Context, plan Plan, prompt string, cwd string) Result {
	// Fallbacks, transient retries and credential rescue share one execution
	// deadline. Giving each nested attempt a fresh full timeout multiplies
	// latency while this task continues to own its worktree lock.
	budget := adapterHardTimeout
	if d, ok := ctx.Value(timeoutKey{}).(time.Duration); ok && d > 0 {
		budget = d + hardTimeoutGrace
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	runAdapter := r.runAdapter
	if runAdapter == nil {
		runAdapter = r.runAdapterDefault
	}
	// Fallback chain: run the highest-scored agent whose CLI is actually
	// available; an unavailable candidate (missing binary / failed probe) is
	// skipped in favor of the next match. All unavailable fails closed with
	// an explicit error the upper layer can turn into a manual plan.
	seenAttempts := make(map[string]bool, len(plan.Alternates)+1)
	var attempts []string
	for _, name := range append([]string{plan.Agent}, plan.Alternates...) {
		if !seenAttempts[name] && name != "" {
			seenAttempts[name] = true
			attempts = append(attempts, name)
		}
	}
	var unavailable []string
	lastSwitch := 0
	var lastExecRes *Result
	rescueCauses := make(map[string]string)
	for name, cause := range plan.injectAfterProbe {
		rescueCauses[name] = cause
	}
	for i := 0; i < len(attempts); i++ {
		name := attempts[i]
		cause := rescueCauses[name]
		if ctx.Err() != nil {
			if lastExecRes != nil {
				return *lastExecRes
			}
			return Result{ExitCode: 124, Stderr: ctx.Err().Error()}
		}
		ag, ok := r.card.Agents[name]
		if !ok {
			unavailable = append(unavailable, name+" (not on card)")
			continue
		}
		if Restricted(ctx) && !AdapterSupportsRestricted(ag.Adapter) {
			// This run is an unconsented remote task: the adapter must
			// express a read-only tool face or it does not run at all —
			// degrading to its default (shell-capable) flags would be the
			// exact hole the restricted mode exists to close. The refusal
			// carries the authorization sentinel: it is deterministic (a
			// retry cannot grow a restricted mode) and consent is the fix,
			// so the orchestration layer parks it for human review.
			unavailable = append(unavailable,
				name+" ("+defense.ErrNotAuthorized.Error()+": adapter has no restricted mode; authorize the task to run it)")
			continue
		}
		if cause != "" {
			if ModelCredsWithheld(ctx) || !r.canInjectRescue(name, ag.Adapter) || (r.agentBlocked != nil && r.agentBlocked(name)) {
				unavailable = append(unavailable, name+" (model rescue unavailable)")
				continue
			}
		} else if ok, reason := r.dispatchReadiness(name, ag); !ok {
			unavailable = append(unavailable, name+" ("+reason+")")
			continue
		}
		if ag.Tier > plan.Tier {
			if err := defense.Authorize(ag.Tier, Authorized(ctx)); err != nil {
				unavailable = append(unavailable, name+" ("+err.Error()+")")
				continue
			}
		}
		// The run is starting on a fallback candidate: say so NOW, at the
		// switch, not only in the end-of-round fallback record — an
		// exec_agent_start tracing the plan's primary must not keep naming
		// an agent that never launched while the real runner works for
		// minutes underneath it.
		runPrompt := prompt
		fallbackFrom, fallbackReason := plan.FallbackFrom, plan.FallbackReason
		if name != plan.Agent {
			reason := "primary failed or skipped"
			if len(unavailable) > 0 {
				reason = unavailable[len(unavailable)-1]
			}
			fallbackFrom, fallbackReason = plan.Agent, reason
			if len(unavailable) > 0 {
				fallbackReason = substitutionReason(plan.Agent, unavailable[0])
			}
		}
		if fallbackFrom != "" && fallbackFrom != name {
			runPrompt = substitutionIdentityNote(fallbackFrom, name, fallbackReason) + "\n\n" + prompt
		}
		// The tools policy rides the context (the runAdapter seam's signature
		// stays unchanged for tests); runAdapterProcess copies it into the
		// request. MCP passthrough materializes a project .mcp.json for the
		// run when the policy is extended and a server is configured. A
		// A task may narrow the operator's tool face, never widen it. This
		// check belongs at the final router boundary: forwarded and resumed
		// tasks can carry untrusted spec_json independently of askengine.
		runCtx := WithAgentName(ctx, name)
		runCtx = withInjectionRescue(runCtx, len(attempts) == 1)
		if cause != "" {
			runCtx = context.WithValue(runCtx, forcedRescueKey{}, cause)
		}
		runCtx = withNodeConfigPath(runCtx, r.selfConfigPath)
		policy, _ := ctx.Value(toolsPolicyKey{}).(string)
		if r.toolsPolicy != config.ToolsPolicyExtended || policy != config.ToolsPolicyMinimal {
			policy = r.toolsPolicy
		}
		runCtx = WithToolsPolicy(runCtx, policy)
		if ag.Command != "" {
			runCtx = WithAgentCommand(runCtx, ag.Command)
		}
		// MCP passthrough: on a CLI with an MCP config flag the servers ride
		// the request (no .mcp.json in the work dir); project-discovery CLIs
		// keep the materialize-and-remove file path.
		runCtx, cleanupMCP := r.wireMCPPassthrough(runCtx, name, ag.Adapter, cwd)
		if needsImmediateCoordination(ctx) && coordinationMode(runCtx) != "IMMEDIATE" {
			cleanupMCP()
			unavailable = append(unavailable, name+" (required IMMEDIATE coordination unavailable; agent currently supports ROUND_END delegation)")
			continue
		}
		if coordinationMode(runCtx) == "IMMEDIATE" {
			runPrompt = "[Panda coordination: IMMEDIATE] Use panda_subtask_spawn/await/cancel during this run. Await yields this task's resources and adopts child evidence before returning. Reuse request_id on retries.\n" + runPrompt
		} else if _, bound := ctx.Value(childRPCKey{}).(childRPCConfig); bound {
			runPrompt = "[Panda coordination: ROUND_END] Child delegation is processed after your turn through PANDA_DELEGATE.\n" + runPrompt
		}
		fullPrompt := runPrompt
		runPrompt = promptForAdapter(runCtx, ag.Adapter, runPrompt)
		if observe, ok := ctx.Value(promptObserverKey{}).(PromptObserver); ok && observe != nil {
			mode := "full"
			if runPrompt != fullPrompt {
				mode = "delta"
			}
			observe(ag.Adapter, mode, len(runPrompt), len(fullPrompt))
		}
		if i > 0 {
			if sink, ok := ctx.Value(progressKey{}).(ProgressFunc); ok {
				sink(fmt.Sprintf("%s → %s", security.Redact(strings.Join(unavailable[lastSwitch:], "; ")), name), "agent_switch")
			}
			lastSwitch = len(unavailable)
		}
		ar := runAdapter(runCtx, ag.Adapter, runPrompt, cwd)
		// One bounded retry on provider-side turbulence (rate limit /
		// overload / 5xx): these resolve in seconds, and the narrow
		// transientAgentFailure patterns keep real task failures — and
		// their side effects — from ever being re-run. cleanupMCP is deferred
		// past this block so the retried run gets the same .mcp.json the first
		// attempt had; removing it between attempts would silently strip the
		// task's MCP tools from exactly the run that decides the outcome.
		if !ar.OK && ar.RescueError == "" && transientAgentFailure(ar) {
			timer := time.NewTimer(retryBackoff)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					<-timer.C
				}
			case <-timer.C:
			}
			if ctx.Err() == nil {
				retry := runAdapter(runCtx, ag.Adapter, runPrompt, cwd)
				if retry.OK {
					retry.Result = "[retried once after transient provider error] " + retry.Result
				}
				ar = retry
			}
		}
		cleanupMCP()
		// On failure the adapter's diagnosis lives in ar.Result (Stdout);
		// mirroring it into Stderr keeps store.Fail and the task-result
		// payload from recording an empty reason.
		stderr := ar.Stderr
		if !ar.OK {
			if stderr == "" {
				stderr = ar.Result
			} else if commanderKill(ar) && ar.Result != "" && !strings.Contains(stderr, ar.Result) {
				stderr = ar.Result + "\n" + stderr
			}
		}

		res := Result{
			OK:                 ar.OK,
			ExitCode:           ar.ExitCode,
			Stdout:             ar.Result,
			Stderr:             stderr,
			Tokens:             ar.Tokens,
			Cost:               ar.Cost,
			Agent:              name,
			Adapter:            ag.Adapter,
			Usage:              ar.Usage,
			SessionID:          ar.SessionID,
			Model:              ar.Model,
			Injected:           ar.Injected,
			RescueError:        ar.RescueError,
			Structured:         ar.Structured,
			SubagentStats:      ar.SubagentStats,
			ResumeRejected:     !ar.outcomeUnconfirmed && rejectedResume(runCtx, ag.Adapter, ar),
			OutcomeUnconfirmed: ar.outcomeUnconfirmed,
		}
		lastExecRes = &res

		// A substituted run carries the two facts a reader needs to tell a
		// swap from a bait-and-switch: which agent the plan pinned, and why it
		// never answered. Both come from the attempt that failed — the
		// successful fallback's own Result knows neither.
		if fallbackFrom != name {
			res.FallbackFrom = fallbackFrom
			res.FallbackReason = fallbackReason
		}

		// If execution succeeded, or if user explicitly cancelled, return immediately.
		if ar.OK || ctx.Err() != nil {
			if ar.OK {
				r.clearAgentDispatchFailure(name)
			}
			return res
		}

		// A timeout (or stall/budget kill — all exit 124) whose run already
		// minted a session is a checkpoint, not a dead end: the orchestrator's
		// retry resumes that conversation where it stopped. Failing over to an
		// alternate here would cold-start a different CLI at minute zero and
		// overwrite the persisted handle with the alternate's fresh session,
		// discarding everything the timed-out run accumulated.
		if ar.SessionID != "" && ar.ExitCode != 124 && ar.Tokens == 0 && !ar.WorkObserved && IsAuthenticationSetupRequired(describeAgentFailure(ar)) {
			// Some CLIs mint a session before they verify login. Preserve the
			// checkpoint but remember the explicit refusal for future dispatches.
			r.markAgentDispatchFailure(name, describeAgentFailure(ar))
		}
		if ar.ExitCode == 124 && ar.SessionID != "" {
			return res
		}

		// Not every failure is a dispatch failure. An agent that ran, produced
		// a result and reported a task-level failure (a failing test, a refused
		// edit, a nonzero command) has done the work, and its outcome is the
		// honest answer: re-running it on another CLI repeats the side effects
		// and then reports the work under a different agent's name. Only a run
		// that never got off the ground — the CLI is missing, the credential
		// was rejected, the provider account is empty — may fall through to
		// the next candidate.
		providerFailure := providerRescueEligible(runCtx, ag.Adapter, ar)
		// A resumed session belongs to the CLI that owns its checkpoint.
		// Handing the work to another agent would silently drop what the
		// caller asked to continue, so the guard sits on the resume in the
		// context — not on the result's session id, which a CLI also mints
		// before it ever checks the login.
		if ResumeID(runCtx) != "" && (ResumeAdapter(runCtx) == "" || ResumeAdapter(runCtx) == ag.Adapter) {
			return res
		}
		if !agentFallbackEligible(ar) && !providerFailure {
			return res
		}
		// No provider work means no tokens and no observed work — not "no
		// session id". Some CLIs (Claude among them) mint a session before
		// they verify the login, so requiring an empty id here made an
		// unauthenticated start look like interrupted work and kept the task
		// from being handed to a healthy peer.
		res.NoProviderWork = !ar.hasWorkEvidence() && (providerFailure || ar.ExitCode == 127)
		// This run never got off the ground. Remember it so a supervisor
		// retry or the next task does not hand the same locked-out CLI
		// another 2.5-minute attempt.
		r.markAgentDispatchFailure(name, describeAgentFailure(ar))
		reason := security.Redact(describeAgentFailure(ar))
		if len(attempts) > 1 && providerFailure && !ar.Injected && cause == "" && !ModelCredsWithheld(ctx) && r.canInjectRescue(name, ag.Adapter) {
			// Every candidate gets one native attempt before a compatible one
			// can be revisited with the node's model. The shared deadline holds.
			attempts = append(attempts, name)
			rescueCauses[name] = reason
		}
		if i == len(attempts)-1 && ar.SessionID == "" && providerFailure && !ar.Injected && !ModelCredsWithheld(ctx) && r.injectionModel != config.InjectionModelNever {
			if why := injectionBlocker(name, ag.Adapter, r.injectionModelFor(name, ag.Adapter)); why != "" {
				res.Stderr += "\npanda model injection unavailable: " + why
			}
		}
		unavailable = append(unavailable, fmt.Sprintf("%s (exec failed: %s)", name, reason))
		// If this was the last attempt, return the failure result
		if i == len(attempts)-1 {
			return res
		}
	}
	if lastExecRes != nil {
		return *lastExecRes
	}
	return Result{
		OK:       false,
		ExitCode: 1,
		Stderr:   "no usable agent (tried " + strings.Join(unavailable, ", ") + "); install an agent CLI or route manually",
	}
}

// substitutionReason turns one `unavailable` entry ("claude_code (exec failed:
// …)") back into the bare diagnosis ("…"). The name is already on the
// substitution line and "exec failed:" is the wrapper's own phrasing; a note
// that repeats them reads as a log line in the middle of a sentence.
func substitutionReason(agent, entry string) string {
	reason := strings.TrimSpace(entry)
	if pre := agent + " ("; strings.HasPrefix(reason, pre) && strings.HasSuffix(reason, ")") {
		reason = strings.TrimSuffix(strings.TrimPrefix(reason, pre), ")")
	}
	reason = strings.TrimPrefix(strings.TrimSpace(reason), "exec failed:")
	return strings.TrimSpace(reason)
}

// agentDispatchFailurePatterns name the ways an agent run fails before the
// work starts: the CLI is not signed in, the provider rejects the credential
// or has no funds left, the model does not exist, the binary is missing, the
// network is down. They are deliberately about DISPATCH, not about tasks — a
// failed test, a refused edit or a nonzero command must never match, because
// those are outcomes the caller needs to see rather than reasons to run the
// same work on someone else's model.
var agentDispatchFailurePatterns = []string{
	"not logged in", "please run /login", "please log in", "login required",
	// grok_build words the same condition as "Not signed in. To authenticate
	// without a browser…", which matched nothing here and left the task on an
	// agent that had never authenticated.
	"not signed in", "please sign in", "sign in to continue",
	"unauthorized", "authentication failed", "authentication error",
	"invalid api key", "invalid_api_key", "incorrect api key",
	"no api key", "missing api key", "missing credentials", "no credentials",
	// dsh and its harness family word the same condition as
	// "MISSING_CREDENTIAL: … no credential for provider …": the underscore
	// and the singular noun escaped every pattern above, so a task stayed on
	// a CLI that could never run instead of falling through to another one.
	"missing_credential", "missing credential", "no credential",
	"insufficient balance", "insufficient account funds", "insufficient credits",
	"insufficient quota", "quota exceeded", "insufficient_quota", "out of credits",
	"billing required", "billing hard limit",
	"model not found", "unknown model", "invalid model", "unrecognized_model",
	"connection refused", "no such host", "network is unreachable",
	"certificate", "tls handshake", "ssl", "x509",
	"rate limit", "rate_limit", "429", "overloaded",
	"bad gateway", "service unavailable", "upstream request failed",
	// A CLI that installs and prints a version but cannot bring up its own
	// background service (opencode) fails before doing any work; retrying it
	// in place is the same dead end.
	"timed out waiting for the background service",
	"background service to start",
	"could not run", "failed to start", "unable to start",
	"adapter output not json",
}

// agentFallbackEligible reports whether a failed agent run may be retried on
// the next alternate. The evidence required is that no model work was billed
// (Tokens == 0) plus a dispatch-level reason, so a run that actually did the
// task — or that failed at the task — is returned to the caller instead of
// being silently re-staffed. Output length is deliberately not part of the
// test: a crashing CLI can dump a long stack trace before it ever reaches the
// model. A timeout is never eligible: the work may be half done, and the
// orchestration layer's retry/resume path owns that decision.
func agentFallbackEligible(ar AgentResult) bool {
	if ar.OK {
		return false
	}
	if ar.ExitCode == 124 || ar.outcomeUnconfirmed || ar.hasWorkEvidence() || ar.SessionDead {
		return false // interrupted work belongs to core recovery, never fresh fallback
	}
	if ar.SessionID != "" {
		// A minted id can precede a CLI login refusal. Permit that known
		// startup outcome but leave other checkpointed failures with their
		// original agent. The adapter-specific provider path has its own
		// checks for an explicitly rejected startup.
		return IsAuthenticationSetupRequired(ar.Result) || IsAuthenticationSetupRequired(ar.Stderr)
	}
	if ar.ExitCode == 126 || ar.ExitCode == 127 {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(ar.Result + "\n" + ar.Stderr))
	if msg == "" {
		// The adapter said nothing at all: only safe if the prompt was never accepted.
		return !ar.promptAccepted
	}
	if dshStartupRefusal.MatchString(msg) {
		return true
	}
	for _, pat := range agentDispatchFailurePatterns {
		if strings.Contains(msg, pat) {
			return true
		}
	}
	return false
}

// describeAgentFailure keeps the reason a run failed visible in the fallback
// note. An empty message ("exec failed: " with nothing after it) is what made
// silent substitutions unreadable; name the exit code instead.
func describeAgentFailure(ar AgentResult) string {
	msg := strings.TrimSpace(ar.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(ar.Result)
	}
	if msg == "" {
		return fmt.Sprintf("no output (exit %d)", ar.ExitCode)
	}
	return msg
}

// Result is the normalized execution result (design doc P0-33).
type Result struct {
	// NoProviderWork is local dispatch evidence used before handing off to a peer.
	NoProviderWork bool `json:"-"`
	// OutcomeUnconfirmed means the CLI received the prompt but no result
	// reached the caller. Recovery must not start a new execution blindly.
	OutcomeUnconfirmed bool `json:"-"`
	OK                 bool
	ExitCode           int
	Stdout             string
	Stderr             string
	Tokens             int
	Cost               float64
	NeedManual         bool
	// ResumeRejected is computed at the adapter boundary, never trusted from
	// adapter-authored JSON. It permits one full-input cold recovery.
	ResumeRejected bool
	// Agent is the agent that actually executed (may differ from the plan's
	// primary when the fallback chain kicked in). Empty for non-agent plans
	// and when no candidate was usable at all.
	Agent string
	// FallbackFrom names the agent the plan pinned when Agent is a substitute,
	// and FallbackReason is why that agent never answered. Both are empty when
	// the plan's own agent ran. They exist because the substitution is only
	// honest if it can be explained: a thread that says "deepseek_harness
	// answered" under a task titled "…claude_code" reads as the reply having
	// been swapped out, unless the sentence also carries the cause.
	FallbackFrom   string
	FallbackReason string
	// Adapter is the adapter file that ran ("opencode.py") — the owner of
	// SessionID's wire shape. Persisted alongside the session handle so a
	// later round offers resume only to the adapter that minted it.
	Adapter string
	// Usage is the structured token breakdown the adapter reported (nil when
	// the adapter is a plain-text one); SessionID is the agent session a
	// follow-up round can resume (empty when the adapter has none).
	Usage     *UsageDetail
	SessionID string
	Model     string `json:"model,omitempty"`
	Injected  bool   `json:"injected,omitempty"`
	// RescueError is the native provider error that triggered model injection.
	RescueError string
	// Structured carries the harness's validated structured output when the
	// run used a result schema — the parsed protocol fields the run loop
	// prefers over text markers. SubagentStats is the harness's own
	// delegation fan-out summary (claude's result.subagent_stats).
	Structured    json.RawMessage `json:"structured,omitempty"`
	SubagentStats json.RawMessage `json:"subagent_stats,omitempty"`
}

// AgentResult is what an adapter returns. Every field carries its wire name
// explicitly: Go's untagged fallback matches keys case-insensitively but NOT
// underscore-insensitively, so without the tags "exit_code" would silently
// drop — adapter-reported 124/127/2 would all decode as 0.
type AgentResult struct {
	OK        bool         `json:"ok"`
	Result    string       `json:"result"`
	Stderr    string       `json:"stderr"`
	ExitCode  int          `json:"exit_code"`
	Tokens    int          `json:"tokens"`
	Cost      float64      `json:"cost"`
	Usage     *UsageDetail `json:"usage"`
	SessionID string       `json:"session_id"`
	Model     string       `json:"model,omitempty"`
	Injected  bool         `json:"injected,omitempty"`
	// Structured is the harness's validated structured output (claude
	// --json-schema → structured_output), passed through verbatim. When the
	// schema carries the panda protocol fields (status/question/
	// delegate_requests) the run loop reads them here instead of parsing
	// markers out of prose.
	Structured json.RawMessage `json:"structured,omitempty"`
	// SubagentStats is the harness's own delegation fan-out summary
	// (claude's result.subagent_stats) — how many sub-agents the run
	// spawned, by type. Passthrough for observability.
	SubagentStats json.RawMessage `json:"subagent_stats,omitempty"`
	// SessionDead marks a session-mode result whose adapter process is
	// gone. The session teardown marker (cmd.Wait) races the envelope
	// when the adapter kills the CLI on its way out, so a failed turn
	// needs the in-band verdict to drive the one-shot fallback.
	SessionDead bool `json:"session_dead,omitempty"`
	// WorkObserved is trusted Go-side tool activity, never adapter-authored.
	WorkObserved bool `json:"-"`
	// An explicit agent receipt and whether the result wire was lost. Only
	// the transport may set these fields.
	promptAccepted, outcomeUnconfirmed bool
	// OpenCode can mint an empty session before its provider accepts a fresh run.
	ProviderStartupFailure bool `json:"provider_startup_failure,omitempty"`
	// RescueError is set by the router, not by the adapter.
	RescueError string `json:"-"`
}

type recoveryModelKey struct{}

func (ar AgentResult) hasWorkEvidence() bool {
	return ar.WorkObserved || ar.Tokens > 0 || ar.Cost > 0 || (ar.Usage != nil && *ar.Usage != (UsageDetail{}))
}

type recoveryModelRequest struct {
	agent, sessionID, cause string
}

// WithRecoveryModel lets a new Panda recovery instruction resume Claude's
// checkpoint with injected credentials. It does not replay the old prompt.
func WithRecoveryModel(ctx context.Context, failed Result) context.Context {
	if failed.OK || failed.Injected || failed.Agent == "" || failed.Adapter != "claude_code.py" ||
		failed.SessionID == "" || !claudeProviderFailure(AgentResult{Result: failed.Stdout}) {
		return ctx
	}
	return context.WithValue(ctx, recoveryModelKey{}, recoveryModelRequest{
		agent: failed.Agent, sessionID: failed.SessionID, cause: security.Redact(strings.TrimSpace(failed.Stdout)),
	})
}

// runAdapterDefault shells out to a Python adapter in adapters/, injecting
// the model config only when the injection policy says so (default auto:
// agent-native credentials win).
func (r *Router) runAdapterDefault(ctx context.Context, adapter string, prompt string, cwd string) AgentResult {
	// The card's agent name (WithAgentName, set by execAgent) resolves the
	// registry record alongside the adapter script: two unrelated CLIs can
	// share generic.py, so the script alone must not inherit an entry's
	// credential manifest or model-env mapping.
	name := AgentName(ctx)
	child, _ := ctx.Value(subagentKey{}).(bool)
	release, err := r.concurrency.acquire(ctx, name, adapter, child)
	if err != nil {
		return AgentResult{Result: err.Error(), ExitCode: 1}
	}
	defer release()
	dec := r.InjectionDecision(name, adapter)
	// The model actually injected into this agent: a per-agent pin
	// (injection.agents) overrides the node model, so the endpoint guard,
	// the env, and the failure-time retry below all have to read the same
	// resolved config rather than r.model.
	injModel := r.injectionModelFor(name, adapter)
	canRescue := !ModelCredsWithheld(ctx) && injectionRescueAllowed(ctx) && r.canInjectRescue(name, adapter)
	if ModelCredsWithheld(ctx) && dec.Inject {
		// Trust-zone cred withholding: the task's admission tier is
		// sub-mesh, and this node's model credentials do not serve its
		// work. The decision is overridden here — at the env-build point,
		// not inside InjectionDecision — so non-task callers (probes,
		// the run-level notice) keep their own policy answer.
		dec = InjectionDecision{
			Inject: false,
			Reason: "trust zone: model credentials withheld from sub-mesh origin",
		}
	}
	recovery, _ := ctx.Value(recoveryModelKey{}).(recoveryModelRequest)
	resumeAdapter := ResumeAdapter(ctx)
	resumingWithInjection := r.canInjectRescue(name, adapter) && !ModelCredsWithheld(ctx) && !dec.Inject && adapter == "claude_code.py" &&
		recovery.agent == name && recovery.sessionID != "" && recovery.sessionID == ResumeID(ctx) &&
		(resumeAdapter == "" || resumeAdapter == adapter)
	forcedCause, _ := ctx.Value(forcedRescueKey{}).(string)
	if forcedCause != "" && (ModelCredsWithheld(ctx) || !r.canInjectRescue(name, adapter)) {
		return AgentResult{ExitCode: 1, Result: "model rescue unavailable"}
	}
	if resumingWithInjection || forcedCause != "" {
		dec.Inject = true
		dec.Model = effectiveModelNameFor(name, adapter, injModel)
	}
	var env []string
	// The agent's own model preference list (routing.agent_models) is
	// advisory: the adapter picks the first entry its install serves. It
	// rides every run, injected or not, because it describes the CLI's own
	// model choice; an injected run ignores it.
	prefs := r.agentModelPrefs(name, adapter)
	if child {
		if models, ok := r.subagentModels[name]; ok {
			prefs = models
		} else if models, ok := r.subagentModels[adapter]; ok {
			prefs = models
		}
	}
	if len(prefs) > 0 {
		ctx = context.WithValue(ctx, selectedModelKey{}, prefs[0])
		raw, _ := json.Marshal(prefs) // []string is always JSON-encodable
		env = append(env, "OPENPANDA_AGENT_MODELS="+string(raw))
	}
	if dec.Inject {
		// The model endpoint must be HTTPS so the API key never travels
		// cleartext, and pinned to the configured host so the allowlist is
		// never empty (D7). Only enforced when we actually inject the env —
		// and against the endpoint the run will really dial, which is the
		// catalogue's when base_url is empty. CheckModelEndpoint pins the same
		// host as the raw guard but honours the model's allow_plaintext, so a
		// plaintext endpoint the model opted into is not refused here.
		if ep := effectiveBaseURLFor(name, adapter, injModel); ep != "" {
			if err := security.CheckModelEndpoint(ep, injModel.AllowPlaintext); err != nil {
				return AgentResult{OK: false, Result: security.Redact(err.Error()), ExitCode: 1}
			}
		}
		// Merged rather than assigned: the preference list rides every run
		// (the adapter ignores it on an injected one), and the agent's own
		// credential vars must survive alongside.
		env = mergeAdapterEnv(env, modelEnvForAdapter(injModel, name, adapter))
		ctx = context.WithValue(ctx, selectedModelKey{}, dec.Model)
	}
	// Native Agent credentials must survive the minimal sandbox even when PANDA
	// does not inject its own model. Only adapter-specific keys are forwarded —
	// and a withheld context forwards none at all: a credential env var read
	// out of this daemon's environment is exactly what the withhold exists to
	// keep out of a semi-trusted task's reach.
	var credEnv []string
	if !ModelCredsWithheld(ctx) {
		credEnv = adapterCredentialEnv(name, adapter)
	}
	env = mergeAdapterEnv(credEnv, env)
	if resumingWithInjection || forcedCause != "" {
		DropAgentSession(ctx, name, adapter)
	}
	launchEnv := env
	if Restricted(ctx) && adapter == "claude_code.py" && !dec.Inject && !ModelCredsWithheld(ctx) {
		launchEnv = mergeAdapterEnv(restrictedClaudeModelEnv(), env)
	}
	res := r.runHarnessAttempt(ctx, adapter, prompt, cwd, launchEnv)
	if forcedCause != "" {
		return injectedRescueResult(res, forcedCause, dec.Model, "")
	}
	if resumingWithInjection {
		return injectedRescueResult(res, recovery.cause, dec.Model, recovery.sessionID)
	}
	if dec.Inject {
		res.Injected = true
		res.Model = dec.Model
	} else if res.Injected && res.Model == "" {
		res.Model = effectiveModelNameFor(name, adapter, injModel)
	}
	// Dynamic injection fallback (Requirement 5):
	// If the agent failed with authentication, quota, provider errors, or timeouts
	// and PANDA had not injected its model key (because the agent declared its own credentials which failed),
	// automatically inject PANDA's configured model API key when no work or timeout was observed.
	// Keep the original diagnosis alongside the injected attempt, including
	// when the latter fails. Its checkpoint and work evidence own recovery.
	//
	// injection.model=never opts out of this too: "never" is documented as
	// "agents always use their own models", and a retry that hands the task
	// panda's key is exactly the override the setting promises not to do.
	// Both sides of the merge survive here: replayableFailure (upstream) keeps
	// the retry from re-running a failure another round cannot answer, and
	// CheckModelEndpoint (local) is the guard call that honours a model's own
	// allow_plaintext — the raw NewNetworkGuard(...).CheckURL(...) upstream
	// uses at this spot builds the same pin but drops the waiver, which would
	// have refused a plaintext endpoint the model explicitly opted into.
	// A kill the commander itself performed is not a provider failure even
	// though its verdict says "timeout" — see commanderKill.
	if ctx.Err() == nil && !res.Injected && canRescue && providerRescueEligible(ctx, adapter, res) {
		if ep := effectiveBaseURLFor(name, adapter, injModel); ep == "" || security.CheckModelEndpoint(ep, injModel.AllowPlaintext) == nil {
			// Merged with the first attempt's environment, not replacing it:
			// the retry is the same run with a different model endpoint, so the
			// agent's own credential vars, preference list and task id still
			// belong in its environment.
			injectedEnv := mergeAdapterEnv(env, modelEnvForAdapter(injModel, name, adapter))
			if len(injectedEnv) > 0 {
				DropAgentSession(ctx, name, adapter)
				model := effectiveModelNameFor(name, adapter, injModel)
				if sink, ok := ctx.Value(progressKey{}).(ProgressFunc); ok {
					sink(fmt.Sprintf("%s: %s → %s (%s)", name, security.Redact(describeAgentFailure(res)), name, model), "agent_switch")
				}
				retryRes := r.runHarnessAttempt(context.WithValue(ctx, selectedModelKey{}, model), adapter, prompt, cwd, injectedEnv)
				cause := strings.TrimSpace(res.Result)
				if cause == "" {
					cause = describeAgentFailure(res)
				}
				return injectedRescueResult(retryRes, cause, effectiveModelNameFor(name, adapter, injModel), "")
			}
		}
	}
	return res
}

func injectedRescueResult(res AgentResult, cause, model, checkpoint string) AgentResult {
	res.Injected = true
	res.Model = model
	res.RescueError = security.Redact(cause)
	if !res.OK {
		res.Stderr = res.RescueError + "\nPanda model injection failed: " + security.Redact(describeAgentFailure(res))
		if res.SessionID == "" {
			res.SessionID = checkpoint
		}
	}
	return res
}

var dshStartupRefusal = regexp.MustCompile("(?im)^dsh: (?:NO_ADAPTER: no adapter registered for provider [^\n]+|MISSING_CREDENTIAL\\b[^\n]*)$")

func providerRescueEligible(ctx context.Context, adapter string, res AgentResult) bool {
	// Claude emits a session id before its first provider response. Its
	// api_retry failure envelope can precede any work. Tool activity, token
	// usage and all ordinary checkpoints still forbid a full replay.
	text := res.Result + " " + res.Stderr
	if res.outcomeUnconfirmed || (ResumeID(ctx) != "" && (ResumeAdapter(ctx) == "" || ResumeAdapter(ctx) == adapter)) {
		return false
	}
	if adapter == "deepseek_harness.py" && res.ProviderStartupFailure && dshStartupRefusal.MatchString(res.Result) {
		return !res.OK && !res.hasWorkEvidence() && !res.SessionDead && !commanderKill(res)
	}
	if adapter == "opencode.py" && res.ProviderStartupFailure && strings.HasPrefix(res.Result, "provider failure: ") {
		res.SessionID = ""
		res.promptAccepted = false
	} else if adapter == "codex.py" && strings.HasPrefix(res.Result, "provider failure: ") &&
		res.Tokens == 0 && !res.WorkObserved && (res.Usage == nil || *res.Usage == (UsageDetail{})) {
		res.SessionID = ""
		res.promptAccepted = false
	} else if adapter == "claude_code.py" && (claudeProviderFailure(res) ||
		// The plain "not logged in" refusal is the other shape of a startup
		// failure, and it does not carry the api_retry prefix. Zero tokens and
		// no observed work mean the minted handle describes nothing.
		(res.Tokens == 0 && !res.WorkObserved && (res.Usage == nil || *res.Usage == (UsageDetail{})) && IsAuthenticationSetupRequired(text))) {
		res.SessionID = ""
		res.promptAccepted = false
	}
	return replayableFailure(res) && !commanderKill(res) &&
		(isProviderFailureOrAuth(text) || IsModelConfigFailure(text))
}

func claudeProviderFailure(res AgentResult) bool {
	text := strings.ToLower(strings.TrimSpace(res.Result))
	return strings.HasPrefix(text, "api_retry error ") ||
		(strings.HasPrefix(text, "api error:") && (isProviderFailureOrAuth(text) || IsModelConfigFailure(text)))
}

// SetAdapterProcessRunner swaps the process runner (test seam).
func (r *Router) SetAdapterProcessRunner(fn func(ctx context.Context, adapter, prompt, cwd string, env []string) AgentResult) {
	r.runProcess = fn
}

// providerStatusRE matches a bare HTTP status token relevant to the injection
// fallback. Word boundaries keep it from matching digits glued into a larger
// token — a task that fails mentioning "port 5030" or "errno 4291" is not a
// provider error, and falling back to injection on it would re-run the task
// with different credentials for no reason (same reasoning as
// transientStatusRE in adapter.go).
var providerStatusRE = regexp.MustCompile(`\b(?:401|402|403|429|500|502|503|504)\b`)

// providerTimeoutRE matches timeout phrasing as a word, so a real task failure
// mentioning e.g. "session timeout file lock" still qualifies, but substring
// accidents ("timeouts5400", a hex blob) do not.
var providerTimeoutRE = regexp.MustCompile(`\b(?:timed out|timeout)\b`)

func isProviderFailureOrAuth(text string) bool {
	low := strings.ToLower(text)
	// Phrase patterns are substrings by design — they are long enough to be
	// unambiguous ("invalid api key" cannot appear by accident).
	patterns := []string{
		"unauthorized", "forbidden", "invalid token",
		"payment required", "payment_required", "budget pool", "exhausted",
		"invalid api key", "invalid_api_key", "额度不足", "quota",
		"insufficient_quota", "credit balance", "out of credit",
		// "not signed in" is grok's wording for a missing login ("Not signed
		// in. To authenticate without a browser, run: grok login
		// --device-code"). Without it a grok_build task that had simply never
		// been logged in was not recognised as a credential failure, so the
		// rescue injection never ran and the fallback chain answered the task
		// as another agent instead.
		"not signed in", "not logged in", "login required", "missing_credential", "no credential for provider",
		"unauthenticated", "invalid credentials", "please log in",
		"failed to authenticate", "auth error",
		"authentication failed", "no api key", "api key missing",
		"server_error", "internal server error",
		"service unavailable", "bad gateway", "overloaded", "rate limit",
		"rate_limit", "connection refused", "connection reset",
		"connect error", "failed to connect",
		"unrecognized_model", "model_not_found", "model not found",
		"api_retry", "api_error", "provider failure",
	}
	for _, p := range patterns {
		if strings.Contains(low, p) {
			return true
		}
	}
	// Bare numeric statuses and timeout wording need word boundaries: "403"
	// inside "port 4030" or "error-14031" is not a provider failure.
	return providerStatusRE.MatchString(low) || providerTimeoutRE.MatchString(low)
}

// IsAuthenticationSetupRequired recognizes a short CLI login diagnostic.
func IsAuthenticationSetupRequired(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if strings.TrimSuffix(strings.TrimPrefix(s, "provider failure: "), ".") == "reconnect opencode console to continue" {
		return true
	}
	if len(s) > 512 {
		return false
	}
	for _, prefix := range []string{"not logged in", "not signed in", "please run /login", "login required", "invalid api key", "invalid_api_key", "missing api key"} {
		if s == prefix || strings.HasPrefix(s, prefix+" ") || strings.HasPrefix(s, prefix+":") {
			return true
		}
	}
	return false
}

// IsModelConfigFailure reports a provider answer that names the model itself:
// the endpoint does not serve this id to the credential the CLI is configured
// with. It is the one class of 400 a blind re-run cannot improve — the CLI,
// the endpoint and the model id are unchanged, so the answer is identical —
// and the fix lives in the agent's own model configuration (a CLI config file,
// a provider switch), never in the task text. Callers use it to skip the retry
// budget and to say so in the review card instead of filing the park as "the
// prompt needs changing".
//
// Matched on the provider's own vocabulary rather than the HTTP status: a bare
// 400 also covers malformed requests and context overflows, which are a
// different story with a different fix.
func IsModelConfigFailure(text string) bool {
	low := strings.ToLower(text)
	for _, p := range []string{
		"model_not_found", "unrecognized_model", "model not found",
		"unsupported model", "model is not supported",
		"not supported when using codex",
		// OpenAI's older wording for the same refusal ("The model `x` does not
		// exist or you do not have access to it"): long enough to be
		// unambiguous, unlike a bare "does not exist".
		"does not exist or you do not have access",
	} {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// commanderKill reports a run this package ended itself — the silence
// watchdog, the tool-call fuse, or the hard deadline. All three carry exit
// 124 and a verdict phrased as a timeout, so isProviderFailureOrAuth would
// read the commander's own kill as provider trouble and answer it with a
// full injected-model re-run: the silent CLI stalls again on the same bound
// four minutes later, and whatever side effects the first attempt already
// performed happen twice. Exit 124 alone is not the test — the adapter
// process may exit 124 on its own for a genuine provider timeout, and that
// run still deserves the rescue.
func commanderKill(ar AgentResult) bool {
	if ar.ExitCode != 124 {
		return false
	}
	return strings.HasPrefix(ar.Result, "adapter stalled: ") ||
		ar.Result == "adapter timed out (hard limit)" ||
		strings.HasPrefix(ar.Result, "agent tool-call budget exhausted")
}

// agentBinary derives the CLI binary for an agent: the card's install_check
// ("which claude") wins, then — for the generic adapter — the command
// template's own first token (the registry cannot name a custom CLI's
// binary), then the canonical probe binary from the agent registry
// (internal/agents) resolved by name+adapter. "" means the probe cannot
// decide and the agent is treated as available (the adapter itself will fail
// loudly if its CLI is really missing).
func agentBinary(name string, ag ledger.Agent) string {
	if fields := strings.Fields(ag.InstallCheck); len(fields) == 2 &&
		(fields[0] == "which" || fields[0] == "command" || fields[0] == "where") {
		return fields[1]
	}
	if ag.Adapter == agents.GenericAdapter || ag.Adapter == agents.GenericNativeAdapter {
		// The template's first token IS the binary to probe — the registry
		// record (whichever agent happens to share generic.py) cannot name a
		// custom CLI's binary. With no template, fall through to Lookup so a
		// name-matched entry (e.g. "zcode") still resolves its binaries.
		// splitArgv, not Fields: a quoted path ("C:\Program Files\tool.exe")
		// must probe as one element, matching what the adapter will exec.
		if fields := splitArgv(ag.Command); len(fields) > 0 {
			return fields[0]
		}
	}
	if k, ok := agents.Lookup(name, ag.Adapter); ok {
		return k.PrimaryBinary()
	}
	return ""
}

// defaultAgentProbe reports whether an agent's CLI resolves on PATH. It is
// the production availability probe behind the fallback chain.
func defaultAgentProbe(name string, ag ledger.Agent) bool {
	bin := agentBinary(name, ag)
	if bin == "" {
		return true // unknown CLI: let the adapter try
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

// AgentViable reports whether an agent can actually execute on this machine:
// the adapter runtime exists, its CLI resolves on PATH, AND it can reach a
// model — either its own credentials (registry manifest) or panda's configured
// model via injection. An installed-but-locked-out CLI (e.g. claude.exe without
// login state on a node with no model key) fails only after minutes of runtime
// hang; probing viability up front keeps both the local fallback chain and the
// capability summary peers route on from ever selecting such an agent.
func (r *Router) AgentViable(name string, ag ledger.Agent) bool {
	// Every script adapter runs through Python, so a host without an
	// interpreter can run none of them however well the CLI itself is
	// installed. The built-in "generic" adapter is the exception — it is
	// implemented in-process and needs no interpreter, which is exactly what
	// makes it the fallback for bare-metal nodes. Without this check such a
	// node advertises coding abilities, wins the routing score, accepts the
	// delegated stage and fails at exec time.
	if ag.Adapter != agents.GenericNativeAdapter && !pyexec.Available() {
		return false
	}
	bin := agentBinary(name, ag)
	if bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			return false
		}
	}
	// Unknown adapters keep the legacy "let the adapter try" behavior: their
	// credential contract is not in the registry, so viability cannot be
	// judged here. A generic.py entry whose card name matches no registry
	// agent resolves to nothing here the same way.
	k, known := agents.Lookup(name, ag.Adapter)
	if !known {
		return true
	}
	if k.SelfContainedModel {
		return true
	}
	if own, _ := probeAgentCredentials(name, ag.Adapter); own {
		return true
	}
	// No credentials of its own: the agent runs only when panda's model can
	// be injected into it — strategy allows it, a key is configured, and the
	// registry declares a safe env mapping for the adapter.
	if r.injectionModel == config.InjectionModelNever {
		return false
	}
	m := r.injectionModelFor(name, ag.Adapter)
	return modelConfigured(m) && m.APIKey != "" && supportsModelInjection(name, ag.Adapter, m)
}

// cooldownState returns the shared record, lazily creating it for a Router
// assembled outside NewRouter (tests). Production always constructs one with
// the field set.
func (r *Router) cooldownState() *agentCooldown {
	if r.cooldown == nil {
		r.cooldown = &agentCooldown{}
	}
	return r.cooldown
}

// markAgentDispatchFailure records that an agent could not even start its
// run (missing credential, dead provider account, background service that
// will not come up). The next routing pass skips it until the cooldown
// expires or a run on it succeeds.
func (r *Router) markAgentDispatchFailure(name, reason string) {
	if name == "" {
		return
	}
	c := r.cooldownState()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.until == nil {
		c.until = make(map[string]time.Time)
		c.reason = make(map[string]string)
	}
	c.until[name] = time.Now().Add(dispatchFailureCooldown)
	c.reason[name] = strings.TrimSpace(reason)
}

// clearAgentDispatchFailure re-admits an agent after a successful run.
func (r *Router) clearAgentDispatchFailure(name string) {
	c := r.cooldownState()
	c.mu.Lock()
	delete(c.until, name)
	delete(c.reason, name)
	c.mu.Unlock()
}

// RetryAgent lets an operator explicitly probe an executor before its automatic
// dispatch cooldown expires. It does not change capability or permission checks.
func (r *Router) RetryAgent(name string) {
	if name != "" {
		r.clearAgentDispatchFailure(name)
	}
}

// agentCooldown reports the remaining cooldown and its recorded reason.
func (r *Router) agentCooldown(name string) (time.Duration, string, bool) {
	c := r.cooldownState()
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.until[name]
	if !ok {
		return 0, "", false
	}
	left := time.Until(until)
	if left <= 0 {
		delete(c.until, name)
		delete(c.reason, name)
		return 0, "", false
	}
	return left, c.reason[name], true
}

// agentDispatchable is the routing gate: the static probe plus this router's
// recent-failure memory. execAgent and Route both go through it so a test
// prober cannot accidentally bypass a cooldown the last run just recorded.
func (r *Router) agentDispatchable(name string, ag ledger.Agent) bool {
	ok, _ := r.dispatchReadiness(name, ag)
	return ok
}

func (r *Router) dispatchReadiness(name string, ag ledger.Agent) (bool, string) {
	if r.probeAgent != nil {
		if _, _, cooling := r.agentCooldown(name); !cooling {
			if r.probeAgent(name, ag) {
				return true, ""
			}
			return false, "not dispatchable"
		}
	}
	return r.agentUsable(name, ag)
}

// AgentDispatchable reports whether an agent is ready to receive a task right
// now: statically viable (AgentViable) AND able to reach the model endpoint
// its run would actually use. The second check is what catches the
// "configured but cannot connect" case — a provider outage, a broken egress
// route, a dead relay host — before the task blocks inside the adapter.
func (r *Router) AgentDispatchable(name string, ag ledger.Agent) bool {
	ok, _ := r.AgentUsableReason(name, ag)
	return ok
}

// AgentUsableReason is AgentDispatchable with the first failure's reason
// attached — the diagnostic form (doctor, debug logs). An empty reason means
// usable.
func (r *Router) AgentUsableReason(name string, ag ledger.Agent) (bool, string) {
	ok, reason := r.agentUsable(name, ag)
	if !ok && r.canRescueEndpoint(name, ag, reason) {
		return true, ""
	}
	return ok, reason
}

// agentUsable is the canonical dispatchability check, carrying the first
// failure's reason so callers can explain a skipped candidate. The reason
// list intentionally mirrors AgentViable's order — runtime/runtime, binary,
// credentials/injection — then appends the live endpoint probe.
func (r *Router) agentUsable(name string, ag ledger.Agent) (usable bool, reason string) {
	if left, why, cooling := r.agentCooldown(name); cooling {
		if why == "" {
			why = "recent dispatch failure"
		}
		return false, fmt.Sprintf("recent dispatch failure (%s, %s left)", why, left.Round(time.Second))
	}
	// Same interpreter exemption as AgentViable: adapter "generic" (no .py)
	// is implemented natively.
	if ag.Adapter != agents.GenericNativeAdapter && !pyexec.Available() {
		return false, "no Python 3 interpreter"
	}
	if bin := agentBinary(name, ag); bin != "" {
		if _, err := exec.LookPath(bin); err != nil {
			return false, "cli " + bin + " not found on PATH"
		}
	}
	k, known := agents.Lookup(name, ag.Adapter)
	if !known {
		// Unknown adapters keep the legacy "let the adapter try" behavior:
		// their credential and endpoint contract is not in the registry.
		return true, ""
	}
	if !k.SelfContainedModel {
		if own, _ := probeAgentCredentials(name, ag.Adapter); !own {
			m := r.injectionModelFor(name, ag.Adapter)
			switch {
			case r.injectionModel == config.InjectionModelNever:
				return false, "no model configured (no own credentials; injection.model=never)"
			case !modelConfigured(m):
				return false, "no model configured (no own credentials; no panda model endpoint)"
			case m.APIKey == "":
				return false, "no model configured (no own credentials; no panda model key)"
			case injectionBlocker(name, ag.Adapter, m) != "":
				// Name the real cause (dialect mismatch, no env contract,
				// adapter unknown) instead of "injection unsupported" — the
				// old sentence read as "this adapter cannot be injected",
				// which sent a dialect problem to the wrong fix.
				return false, "no model configured (no own credentials; " +
					injectionBlocker(name, ag.Adapter, m) + ")"
			}
		}
	}
	if spec := r.agentTarget(name, ag); spec.Endpoint != "" {
		// A probe that drew no answer inside its deadline falls through to the
		// pass below. This gate exists to stop an agent that is configured but
		// broken from winning a plan and dying at exec — a refused connect or a
		// dead host proves exactly that, and still disqualifies. A timeout proves
		// nothing: it is what a healthy relay behind its own account-pool queue
		// looks like from here, and blocking on it hid a working Claude Code
		// while the very next request answered 200. The run keeps its own
		// deadline to fail on.
		if v := r.endpointProbe(spec); !v.OK && !v.Unknown {
			if v.Rejected {
				// The probe is a request panda built: its own User-Agent, headers
				// and model name. Relays that admit only the genuine client answer
				// it 401 while answering the harness 200, so a refusal of that
				// request is no verdict on a credential the harness carries itself.
				// Only a credential panda injected (the run sends exactly that key)
				// or one the harness's own state recorded as failed (RejectionHint)
				// is conclusive. Transport failures below stay disqualifying.
				if spec.RejectionHint == "" && !r.InjectionDecision(name, ag.Adapter).Inject {
					return true, ""
				}
				return false, "model credentials/quota rejected by " + spec.Endpoint + " (" + v.Detail + ")"
			}
			reason := "model endpoint unreachable: " + spec.Endpoint
			if v.Detail != "" {
				reason += " (" + v.Detail + ")"
			}
			return false, reason
		}
	}
	return true, ""
}

// agentEndpoint resolves the provider base URL the agent's run would
// actually hit — kept for callers that only need the URL.
func (r *Router) agentEndpoint(name string, ag ledger.Agent) string {
	return r.agentTarget(name, ag).Endpoint
}

// agentTarget resolves the model call the agent's run would actually make:
// the injected endpoint+key when PANDA's model wins, the agent's own env
// override when it set one (e.g. ANTHROPIC_BASE_URL), the base URL inside the
// harness's own config file when it points at a relay or custom provider
// (codex's config.toml, claude's settings.json, opencode's providers), else
// the registry's provider default. An empty Endpoint means the endpoint
// cannot be determined and the probe is skipped — never block an unknown
// adapter on a guess.
func (r *Router) agentTarget(name string, ag ledger.Agent) ProbeSpec {
	k, ok := agents.Lookup(name, ag.Adapter)
	if !ok {
		return ProbeSpec{}
	}
	apiType := config.APITypeOpenAI
	injModel := r.injectionModelFor(name, ag.Adapter)
	if k.ModelEnv != nil {
		apiType = k.ModelEnv.APIType
		if apiType == "" {
			if ag.Adapter == "antigravity.py" {
				apiType = config.APITypeGoogle
			} else {
				// Polyglot agent (pi): the probe speaks the dialect the run
				// actually uses — the resolved surface, which for an aggregator
				// is the route serving this model, not the row's default. A
				// dialect only panda's client speaks (Responses/Google) is not an
				// agent protocol, so the probe falls back to Chat Completions.
				switch mt := injectedDialect(name, ag.Adapter, injModel); mt {
				case config.APITypeAnthropic, config.APITypeOpenAI:
					apiType = mt
				default:
					apiType = config.APITypeOpenAI
				}
			}
		}
	}
	if dec := r.InjectionDecision(name, ag.Adapter); dec.Inject {
		if ag.Adapter == "codex.py" {
			apiType = config.APITypeResponses
		} else if ag.Adapter == "antigravity.py" {
			apiType = config.APITypeGoogle
		}
		ep := dec.BaseURL
		if ep == "" {
			ep = effectiveBaseURL(injModel)
		}
		return ProbeSpec{
			Endpoint: ep, APIType: apiType,
			APIKey: injModel.APIKey, Model: dec.Model,
			KeyDefinitive:  true, // the injected key is exactly what the run sends
			AllowPlaintext: injModel.AllowPlaintext,
		}
	}
	// The run would authenticate with whatever the env exposes — matching it
	// makes the probe's 2xx mean what it says, and a definitive rejection
	// means the run would fail identically.
	var key, model string
	keyDef := false
	if k.ModelEnv != nil {
		key = firstEnvValue(append([]string{k.ModelEnv.APIKey}, k.CredentialEnvVars...)...)
		model = firstEnvValue(k.ModelEnv.Model)
		keyDef = key != "" // env keys are the literal credential
	}
	// For non-Claude adapters retain their existing environment-override
	// semantics: an unrelated config credential or rejection hint must not be
	// applied to a different endpoint selected in the environment.
	cfg := agentConfiguredTarget(ag.Adapter)
	if cfg.NativeRoute {
		return ProbeSpec{Model: cfg.Model}
	}
	if ag.Adapter != "claude_code.py" && k.ModelEnv != nil && k.ModelEnv.BaseURL != "" {
		if v := strings.TrimSpace(os.Getenv(k.ModelEnv.BaseURL)); v != "" {
			return ProbeSpec{Endpoint: v, APIType: apiType, APIKey: key, Model: model, KeyDefinitive: keyDef}
		}
	}
	// The harness's own config file: relay stations and custom providers are
	// configured there, and the registry default would probe the wrong host.
	// The same files often carry the credential too (codex's env_key, claude's
	// settings env, auth.json tokens) — an authenticated probe answers 2xx and
	// proves the model serves, where an anonymous 401 only proves the host.
	if key == "" {
		key, keyDef = cfg.APIKey, cfg.KeyDef
	}
	if cfg.APIType != "" {
		apiType = cfg.APIType
	}
	if model == "" {
		model = cfg.Model
	}
	// An environment endpoint can coexist with a key and model in the CLI's
	// own settings; do not drop those before probing the selected endpoint.
	if ag.Adapter == "claude_code.py" && k.ModelEnv != nil && k.ModelEnv.BaseURL != "" {
		if v := strings.TrimSpace(os.Getenv(k.ModelEnv.BaseURL)); v != "" {
			return ProbeSpec{Endpoint: v, APIType: apiType, APIKey: key, Model: model, KeyDefinitive: keyDef}
		}
	}
	if cfg.Endpoint != "" {
		return ProbeSpec{Endpoint: cfg.Endpoint, APIType: apiType, APIKey: key, Model: model, KeyDefinitive: keyDef, RejectionHint: cfg.Hint}
	}
	return ProbeSpec{Endpoint: k.Endpoint, APIType: apiType, APIKey: key, Model: model, KeyDefinitive: keyDef}
}

// firstEnvValue returns the first non-empty env var among names.
func firstEnvValue(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// PlanUsable reports whether the plan can be dispatched for execution on this
// node right now. Native/manual plans have no agent dependency and always
// pass; an agent plan needs at least one candidate — primary or alternate —
// that is dispatchable (viable + endpoint reachable). localMatch and the run
// path gate on this so a node whose harnesses are all installed-but-dead
// declines the task fast and the scheduler fails over to a healthy peer.
func (r *Router) PlanUsable(p Plan) bool {
	if p.Kind != "agent" {
		return true
	}
	for _, name := range append([]string{p.Agent}, p.Alternates...) {
		if name == "" {
			continue
		}
		if ag, ok := r.card.Agents[name]; ok {
			if ok, why := r.dispatchReadiness(name, ag); ok || (r.probeAgent == nil && r.canRescueEndpoint(name, ag, why)) {
				return true
			}
		}
	}
	return false
}

// PlanUnusableReason explains why PlanUsable said no: one "name: reason" pair
// per rejected candidate. The gate used to fail with a generic "cli/
// credentials/endpoint check failed", which is useless to the operator when
// the real cause is a 429 from the provider behind the agent — the reason
// names the failing check (missing cli, no model, endpoint unreachable,
// quota/auth rejected) so the fix is obvious. "" means the plan is usable.
func (r *Router) PlanUnusableReason(p Plan) string {
	if p.Kind != "agent" {
		return ""
	}
	var parts []string
	for _, name := range append([]string{p.Agent}, p.Alternates...) {
		if name == "" {
			continue
		}
		ag, ok := r.card.Agents[name]
		if !ok {
			parts = append(parts, name+": not in the capability card")
			continue
		}
		if ok, why := r.dispatchReadiness(name, ag); ok || (r.probeAgent == nil && r.canRescueEndpoint(name, ag, why)) {
			return ""
		}
		_, reason := r.AgentUsableReason(name, ag)
		if reason == "" {
			reason = "not dispatchable"
		}
		parts = append(parts, name+": "+reason)
	}
	return strings.Join(parts, "; ")
}
