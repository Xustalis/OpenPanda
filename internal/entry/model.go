// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/auth"
	"github.com/Xustalis/OpenPanda/internal/ccswitch"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/providers"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
)

// anthropicVersion is the header required by Anthropic-compatible endpoints.
const anthropicVersion = "2023-06-01"

// absoluteMaxTokens bounds a config-declared completion cap for a route that
// has NO tuning entry at all (a self-hosted or unknown aggregator). A value
// like 125000 — often paired with an equally optimistic 1M context window —
// is sent verbatim and rejected with a 400 before any token is generated;
// the ask loop can then only report an interrupted turn. A provider present
// in the tuning table is trusted with its own cap, including one that has
// published no ceiling (kimi), whose verbatim value stays an explicit
// contract in TestNewClientMaxTokensCap.
const absoluteMaxTokens = 65536

// nonStreamingTimeout is the client ceiling for a whole non-streaming request.
// It used to be 30s, which a thinking model passes easily: Gemini gets a 4096
// token budget and Responses "high" effort, so the request timed out, the
// timeout classified as transient, and the same request was paid for again
// (up to six times) before the caller heard "unreachable". 120s matches the
// header budget the streaming transport already uses; a request that needs
// longer than that is streamed, not retried.
const nonStreamingTimeout = 120 * time.Second

// ErrNoModel is returned by NewClient when the config names neither a
// built-in provider nor an endpoint: there is no default vendor, so an
// unconfigured node must fail loudly instead of silently phoning one.
var ErrNoModel = errors.New("model not configured: set model.provider or model.base_url (run `panda init` or `panda model add`)")

// defaultModel is the model id used when the config names an endpoint but no
// model — a bare token the provider is free to reinterpret; without an
// endpoint there is no default at all (see ErrNoModel).
const defaultModel = "deepseek-flash"

// defaultMaxTokens is the completion cap when the config does not specify one.
// It is high enough that a normal answer is not silently truncated (the previous
// hardcoded 1024 was), while still bounding a runaway generation.
const defaultMaxTokens = 4096

// maxModelBodyBytes bounds a non-streaming provider response body. A chat
// completion is a few MB at most; the 30s client timeout otherwise lets a
// malfunctioning or hostile endpoint (operator-set base_url, a broken relay)
// stream unbounded memory into the process.
const maxModelBodyBytes = 64 << 20

// Client talks to one of four wire dialects, selected by the config's
// api_type: Anthropic Messages, OpenAI Chat Completions, OpenAI Responses, or
// Google Generative AI. Small and dependency-free so the core daemon does not
// pull in an SDK.
type Client struct {
	// Immutable construction input for short auxiliary calls. Rebuild from
	// config instead of copying Client's atomics or mutating a live client.
	sourceModel config.ModelConfig
	apiType     string
	baseURL     string
	apiKey      string
	// keyFn resolves a live credential per request (subscription OAuth).
	// When set it supersedes apiKey, and oauth marks that the credential
	// is a Bearer token rather than an API key — Anthropic then takes
	// `authorization: Bearer` + the oauth beta flag instead of x-api-key.
	keyFn func(ctx context.Context) (string, error)
	// tokenFn resolves the full credential for a subscription provider whose
	// request carries more than a bearer token — the Codex ChatGPT backend
	// routes by chatgpt-account-id. It supersedes keyFn when set.
	tokenFn func(ctx context.Context) (auth.Token, error)
	oauth   bool
	// keyScheme overrides the header a static key travels in ("bearer");
	// empty keeps the dialect default.
	keyScheme string
	model     string
	maxTokens int
	// maxTokensCap is the provider's hard ceiling on max_tokens (0 when
	// unknown); the thinking-budget lift may push the request past it, so
	// the send paths re-clamp per request.
	maxTokensCap int
	hc           *http.Client
	// hcStream serves streaming requests. It deliberately has no
	// http.Client.Timeout — that clock covers the whole response body, so any
	// value large enough for a long generation is useless as a liveness check,
	// and any value small enough to be useful truncates a legitimate stream
	// mid-token. Liveness comes from streamTransport's per-phase deadlines plus
	// the caller's context.
	hcStream *http.Client
	// maxRetry is the transport retry budget — retries past the first
	// attempt — backing off exponentially from retryBase and capped per
	// step at maxRetryDelay (see retryDelay). The default rides out a
	// 429/5xx burst; model.max_retries lets a flaky relay run a much
	// deeper budget without wrapping the duration into a busy-loop.
	maxRetry  int
	retryBase time.Duration
	// promptCache toggles provider-native prompt-cache markers on outgoing
	// requests (Anthropic cache_control breakpoints / OpenAI
	// prompt_cache_key). Default on: the markers are hints a provider is free
	// to ignore — DeepSeek's Anthropic endpoint silently drops cache_control —
	// so the flag only ever changes what the provider may reuse, never
	// correctness.
	promptCache atomic.Bool
	// passback records a provider that demands the thinking passback on
	// multi-turn assistant messages (DeepSeek in thinking mode rejects the
	// history with a 400 "must be passed back" otherwise). Once observed the
	// flag sticks for the client's lifetime, so later calls satisfy the
	// requirement up front instead of spending a rejected round-trip each.
	passback atomic.Bool
	// cache is the optional disk cache for entry-model decisions. Nil (the
	// default) disables it; the engine attaches one over the node database.
	cache atomic.Pointer[DiskCache]
	// egress wires v0.2.0 privacy redaction, egress_ledger recording, budget
	// accounting, and foreground 429 background silence. Nil disables hooks.
	egress atomic.Pointer[EgressHooks]
	// usageIn/usageOut accumulate the provider-reported token consumption of
	// every successful call, so callers (the metrics path) can bill the
	// commander model's own cost without threading usage through every
	// signature.
	usageIn         atomic.Int64
	usageOut        atomic.Int64
	usageCacheRead  atomic.Int64
	usageCacheWrite atomic.Int64

	// provider is the built-in catalogue id (internal/providers) when the
	// config named one; empty for a bare custom endpoint. It drives per-vendor
	// tuning at construction time.
	provider string
	// modelsURL is the list-models endpoint resolved at construction: an
	// absolute override when the provider carries one (DeepSeek's list lives
	// on its OpenAI surface), empty to derive from api_type at call time.
	modelsURL string
	// noAuth marks a provider that needs no API key (Ollama / local vLLM), so
	// ListModels does not refuse an empty key.
	noAuth bool
	// contextWindow is the advertised context length in tokens; 0 when unknown.
	contextWindow int
	// pricing is the cost structure per 1M tokens.
	pricing providers.Pricing

	// thinking is the user-selected reasoning mode: "on" | "off" | ""
	// (provider default — no thinking field is sent at all). Config's "auto"
	// is normalized to "" on the way in.
	thinking string
	// thinkingBudget caps the reasoning token budget where the dialect
	// supports it (Anthropic budget_tokens, DashScope thinking_budget).
	thinkingBudget int
	// thinkingStyle is the resolved wire shape for the thinking request:
	// "anthropic" | "object" | "flag" | "effort" | "" (providers.ThinkingStyleFor).
	thinkingStyle string
	// thinkingDenied is set when a provider rejects the thinking field with a
	// 400 ("unknown parameter"). Like passback it is sticky for the client's
	// lifetime: a wrong guess degrades to the provider default once instead
	// of spending a rejected round-trip on every call.
	thinkingDenied atomic.Bool
	// extraParams are user-supplied request-body fields merged into every
	// call underneath the struct's own fields (config.ModelConfig.Params).
	extraParams map[string]any
	// extraHeaders are user-supplied HTTP headers attached to every request
	// (config.ModelConfig.Headers); they never replace built-in auth headers.
	extraHeaders map[string]string
	// sessionHeader names the request header the provider routes and caches
	// by (OpenCode's x-opencode-session), and sessionID is the value minted
	// for this client. Both are empty for every provider that does not need
	// one. A caller that knows which conversation a turn belongs to overrides
	// sessionID per request through WithSessionID — one client can serve many
	// conversations (the console's engine is one client for the whole node),
	// and a single shared id makes the gateway treat every thread as one.
	sessionHeader string
	sessionID     string

	// offlineWait arms the offline gate (offline.go): a transport failure on
	// an endpoint that needs the internet waits for the link to come back
	// instead of spending the retry ladder on a dead route. model.offline_wait
	// turns it off.
	offlineWait bool
	// localEndpoint marks an endpoint that needs no internet (Ollama on
	// loopback, a LAN model box): waiting for the public network on its
	// behalf would be pointless, so the gate stays disarmed.
	localEndpoint bool
	// offlineTarget is the host:port the gate dials — the endpoint, or the
	// proxy in front of it (probeTargetFor).
	offlineTarget string
	// localProxy marks a client whose probe target is a proxy on this
	// machine or the LAN: dialing it proves only that the proxy is
	// listening, so it is no evidence about the endpoint (offline.go).
	localProxy bool
	// offlineEvery overrides the gate's poll cadence (tests shorten it).
	offlineEvery time.Duration
	// probe and anchor are the gate's two probes; nil means the real network
	// ones. Fields rather than package globals so a test can simulate an
	// outage without touching the machine's actual link.
	probe  func(ctx context.Context, addr string, timeout time.Duration) error
	anchor func(ctx context.Context) bool
}

// ResolveContextWindow resolves the advertised context window (tokens) a
// model config lands on: the declared context_window wins, then the
// provider/detected catalogue row — the same chain NewClient applies at
// build time. Exported so callers that never construct a client (replay
// budget sizing) can still scale to the model. 0 when nothing knows.
func ResolveContextWindow(model config.ModelConfig) int {
	if model.ContextWindow > 0 {
		return model.ContextWindow
	}
	p, hasProvider := providers.Lookup(model.Provider)
	base := model.BaseURL
	if base == "" && hasProvider {
		base = p.BaseURL
	}
	name := model.Model
	if name == "" {
		if hasProvider && p.DefaultModel != "" {
			name = p.DefaultModel
		} else {
			name = defaultModel
		}
	}
	tuning, hasTuning := p, hasProvider
	if !hasTuning || tuning.ID == "custom" {
		if d, ok := providers.Detect(base, name); ok && d.ID != "custom" {
			tuning, hasTuning = d, true
		}
	}
	if !hasTuning {
		return 0
	}
	return tuning.ContextFor(name)
}

// NewClient builds a client from the model config. An empty baseURL falls
// back to the named provider's catalogue endpoint; with neither provider nor
// base_url the config is unconfigured and NewClient fails with ErrNoModel —
// callers must not mistake a built-in default for the user's own choice.
// The endpoint must be HTTPS so the API key never travels cleartext (M2);
// loopback http stays allowed for a local dev model, matching the guard the
// commander applies to adapter endpoints (D7).
func NewClient(model config.ModelConfig) (*Client, error) {
	// A row may name an environment variable instead of carrying the secret.
	// Resolved here, at construction, so every surface (panel probe, REPL,
	// daemon, CLI) reads the same way and the value never lands in config.yaml.
	if model.APIKey == "" && model.KeyEnv != "" {
		model.APIKey = strings.TrimSpace(os.Getenv(model.KeyEnv))
	}
	// A row may also name a credential another app owns (CC Switch's store).
	// Same contract as KeyEnv: the reference is what config holds, the value
	// is read here and never written back. An unreadable store leaves the key
	// empty, and the client reports "no key" rather than dialing without one.
	if model.APIKey == "" && model.KeyRef != "" {
		home, _ := os.UserHomeDir()
		model.APIKey = ccswitch.ResolveKey(model.KeyRef, home)
	}
	p, hasProvider := providers.Lookup(model.Provider)
	name := model.Model
	if name == "" {
		if hasProvider && p.DefaultModel != "" {
			name = p.DefaultModel
		} else {
			name = defaultModel
		}
	}
	// routedBase/routedType name the surface this model is served on when
	// the provider is an aggregator (OpenCode's gateway answers open models
	// on its OpenAI-chat endpoint and Claude/Qwen on its Anthropic one).
	routedBase, routedType := "", ""
	if hasProvider {
		routedBase, routedType = p.EndpointFor(name)
	}
	base := model.BaseURL
	// routeSurface marks a base that came from the catalogue (or was left
	// empty): only there does the route's dialect describe the endpoint we
	// will actually call.
	routeSurface := base == ""
	// A retired endpoint was written by an older catalogue, so the dialect
	// stored beside it is stale too: rebase both, even when the config
	// names a dialect that differs from the row's current one.
	legacySurface := hasProvider && p.OwnsLegacyEndpoint(base)
	if base == "" || (hasProvider && p.OwnsEndpoint(base)) {
		// An empty base takes the catalogue's. A base that merely restated
		// one of the provider's own endpoints is rebased onto the surface
		// this model is actually served on; a base the user pointed at some
		// other relay is left alone.
		if routedBase != "" {
			base = routedBase
		}
		routeSurface = true
	}
	if base == "" {
		return nil, ErrNoModel
	}
	if err := security.CheckModelEndpoint(base, model.AllowPlaintext); err != nil {
		return nil, err
	}
	// With an egress proxy the dial guard sees the proxy, not the target. A
	// config that names a metadata service (directly or via DNS) would carry
	// the API key through the proxy to that service's answer page.
	if security.ProxyTargetMetadata(base) {
		return nil, fmt.Errorf("endpoint %s resolves to a cloud metadata address through the configured proxy", security.EndpointHost(base))
	}
	// tuning carries the catalogue row of the vendor actually behind the
	// endpoint: a "custom" entry (or no provider at all) holds none, so the
	// resolved endpoint/model pair gets one Detect pass — a hand-written
	// custom row points at a known vendor as often as a named provider.
	tuning, hasTuning := p, hasProvider
	if !hasTuning || tuning.ID == "custom" {
		if d, ok := providers.Detect(base, name); ok && d.ID != "custom" {
			tuning, hasTuning = d, true
		}
	}
	// A family served on a wire surface this client cannot speak (the System
	// One API behind jev-*) fails here with the reason, rather than on every
	// request with an opaque gateway 400. Responses and Gemini have their own
	// implementations, so they are not listed as unsupported.
	if hasTuning {
		if reason := tuning.UnsupportedReason(name); reason != "" {
			return nil, fmt.Errorf("entry: %s via %s: %s", name, tuning.ID, reason)
		}
	}
	// Per-model specs beat the provider row (a vendor's models may carry
	// different windows and ceilings); zeros fall back down the chain.
	contextWindow := ResolveContextWindow(model)
	maxTokensCap := 0
	maxTokens := model.MaxTokens
	{
		if hasTuning {
			_, maxTokensCap = tuning.TokenPolicy(name)
		}
		if maxTokens <= 0 {
			// No configured cap → load the model's capacity instead of a
			// flat floor: the catalogue default lifted to an eighth of the
			// context window (a 1M window lands on 128K, MiniMax's own
			// recommended value), never below the flat fallback. A
			// config-declared window widens it the same way for endpoints
			// the catalogue does not know.
			maxTokens = defaultMaxTokens
			if hasTuning {
				if d := tuning.AutoMaxTokens(name); d > 0 {
					maxTokens = d
				}
			}
			if contextWindow > 0 && contextWindow/8 > maxTokens {
				maxTokens = contextWindow / 8
			}
		}
		// A cap past the provider's hard ceiling can never succeed — the
		// API rejects it verbatim — so it is clamped, not failed.
		if maxTokensCap > 0 && maxTokens > maxTokensCap {
			maxTokens = maxTokensCap
		}
		// A route with no tuning entry at all has no known ceiling, so the
		// config's declared cap goes straight onto the wire. Bound just that
		// case (see absoluteMaxTokens); a known provider keeps its own cap —
		// or its deliberate lack of one.
		if !hasTuning && maxTokens > absoluteMaxTokens {
			maxTokens = absoluteMaxTokens
		}
	}
	apiType := strings.ToLower(strings.TrimSpace(model.APIType))
	if hasProvider {
		provType := strings.ToLower(strings.TrimSpace(p.APIType))
		// The route's dialect wins when the config named none or merely
		// restated the provider row's default: on an aggregator the model,
		// not the row, decides which wire surface serves it. That reasoning
		// only holds for the provider's own endpoint, which is why the same
		// routeSurface guard as base applies — on a relay the user pointed
		// elsewhere the route names a surface we are not calling, and
		// rewriting the dialect sent an Anthropic body to an
		// OpenAI-compatible gateway (a 400 whose text says nothing about the
		// config that caused it).
		if routeSurface && (legacySurface || apiType == "" || apiType == provType) {
			if routedType != "" {
				apiType = strings.ToLower(strings.TrimSpace(routedType))
			}
		}
		if apiType == "" {
			apiType = provType
		}
	}
	switch apiType {
	case config.APITypeOpenAI, config.APITypeResponses, config.APITypeGoogle:
		// each has its own request/response implementation
	default:
		apiType = config.APITypeAnthropic
	}
	extraHeaders := maps.Clone(model.Headers)
	// A provider that routes by conversation (OpenCode Go) needs a stable id
	// on every call. The header comes from the named provider row when there
	// is one, and from endpoint detection otherwise: a "custom" entry pointed
	// at https://opencode.ai/zen/go is still the Go gateway and answers 400
	// MissingSessionID without it. A user header of the same name wins
	// outright — it is an explicit pin, including across conversations.
	sessionHeader := ""
	if hasProvider {
		sessionHeader = p.SessionHeader
	}
	if sessionHeader == "" && hasTuning {
		sessionHeader = tuning.SessionHeader
	}
	sessionID := ""
	if sessionHeader != "" && !headerNamed(extraHeaders, sessionHeader) {
		if id, err := util.UUIDv7(); err == nil {
			sessionID = "ses_" + id
		}
		// The id also rides extraHeaders so a caller that never sets one
		// (a probe, a one-shot Complete) still sends it. applyExtraHeaders
		// yields to a header set on the request, which is how the
		// per-conversation override below reaches the wire.
		if sessionID != "" {
			if extraHeaders == nil {
				extraHeaders = map[string]string{}
			}
			extraHeaders[sessionHeader] = sessionID
		}
	}
	c := &Client{
		sourceModel:    model,
		apiType:        apiType,
		baseURL:        strings.TrimRight(base, "/"),
		apiKey:         model.APIKey,
		keyScheme:      strings.ToLower(strings.TrimSpace(model.KeyScheme)),
		model:          name,
		maxTokens:      maxTokens,
		maxTokensCap:   maxTokensCap,
		contextWindow:  contextWindow,
		hc:             &http.Client{Timeout: nonStreamingTimeout, Transport: modelTransport()},
		hcStream:       &http.Client{Transport: streamTransport()},
		maxRetry:       resolveMaxRetries(model.MaxRetries),
		retryBase:      500 * time.Millisecond,
		thinking:       normalizeThinking(model.Thinking),
		thinkingBudget: model.ThinkingBudget,
		thinkingStyle:  providers.ThinkingStyleFor(model),
		extraParams:    maps.Clone(model.Params),
		extraHeaders:   extraHeaders,
		sessionHeader:  sessionHeader,
		sessionID:      sessionID,
	}
	c.sourceModel.Headers = maps.Clone(model.Headers)
	c.sourceModel.Params = maps.Clone(model.Params)
	// Subscription OAuth (model.auth): the credential resolves per request
	// through the token store, so refreshes apply without a restart. The
	// store directory follows the CLI's state-dir convention so a token
	// written by `panda auth login` is the one found here.
	if provider := strings.TrimSpace(model.Auth); provider != "" {
		// Fail fast on a typoed provider id instead of silently sending a
		// Bearer header against whatever endpoint model.base_url names.
		if _, err := auth.Lookup(provider); err != nil {
			return nil, fmt.Errorf("entry: model.auth: %w (%s)", err, strings.Join(auth.ProviderIDs(), ", "))
		}
		store := auth.OpenStore(auth.DefaultStateDir())
		id := provider
		c.keyFn = func(ctx context.Context) (string, error) { return store.AccessToken(ctx, id) }
		c.tokenFn = func(ctx context.Context) (auth.Token, error) { return store.Token(ctx, id) }
		c.oauth = true
		// Anthropic OAuth needs the oauth beta flag on every call; merge it
		// with a caller-supplied beta list rather than clobbering it. Other
		// subscription providers have no such flag, and sending one would put
		// an Anthropic header on someone else's endpoint.
		if provider == "anthropic" {
			const oauthBeta = "oauth-2025-04-20"
			if c.extraHeaders == nil {
				c.extraHeaders = map[string]string{}
			}
			if cur := c.extraHeaders["anthropic-beta"]; !strings.Contains(cur, oauthBeta) {
				if cur != "" {
					c.extraHeaders["anthropic-beta"] = cur + "," + oauthBeta
				} else {
					c.extraHeaders["anthropic-beta"] = oauthBeta
				}
			}
		}
	}
	c.promptCache.Store(true)
	// The offline gate dials what the call actually has to reach: the
	// endpoint, or the proxy standing in front of it (offline.go).
	c.offlineTarget, c.localProxy = probeTargetFor(base)
	c.localEndpoint = IsLocalEndpoint(base)
	c.offlineWait = resolveOfflineWait(model.OfflineWait)
	if hasProvider {
		c.provider = p.ID
		c.noAuth = p.NoAuth
		if p.ModelsPath != "" {
			// Resolve against the *effective* base (the user's configured
			// base_url, not the provider's catalogue default): a provider
			// with a custom endpoint (Ollama on another port) must list
			// models on that endpoint, not the shipped one.
			c.modelsURL = resolveModelsURL(base, p.ModelsPath)
		}
		if !p.PromptCache {
			c.promptCache.Store(false)
		}
		if p.ThinkingPassback {
			c.passback.Store(true)
		}
	}
	if model.NoAuth {
		c.noAuth = true
	}
	// Legacy heuristics stay as a backstop for configs without a provider id.
	if isDeepSeekModel(name) || isDeepSeekEndpoint(base) {
		c.passback.Store(true)
	}
	c.pricing = providers.LookupPricing(model.Provider, name)
	return c, nil
}

// normalizeThinking reduces the configured thinking value to the vocabulary
// every dialect understands: "on" | "off" | "" (provider default). "auto"
// means the provider decides, so it is the same as leaving the field unset —
// the wizard, the web form and the CLI all present it that way, and sending
// an explicit auto object instead made "Auto" silently enable reasoning on
// Anthropic-compatible endpoints.
func normalizeThinking(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "enabled", "true", "yes", "1":
		return "on"
	case "off", "disabled", "false", "no", "0":
		return "off"
	}
	return ""
}

// marshalWithParams renders req to JSON and merges c.extraParams underneath
// the struct's own fields: a param adds a field the wire type does not model
// (temperature, top_p, enable_search…), but never replaces model/messages/
// tools — the top-level fields always win.
func (c *Client) marshalWithParams(req any) ([]byte, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("entry: marshal request: %w", err)
	}
	if len(c.extraParams) == 0 {
		return payload, nil
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload, nil
	}
	for k, v := range c.extraParams {
		if k == "" {
			continue
		}
		if _, exists := m[k]; !exists {
			m[k] = v
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return payload, nil
	}
	return out, nil
}

// headerNamed reports whether headers already carries a non-empty value for
// name, ignoring case — HTTP header names are case-insensitive and a config
// may spell them either way. An explicitly empty value is treated as unset,
// so the provider-minted session id still applies.
func headerNamed(headers map[string]string, name string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// applyExtraHeaders attaches user-supplied headers to httpReq. Headers the
// caller already set (content-type, authorization, x-api-key,
// anthropic-version, accept) are never replaced — a config typo must not
// break auth.
func (c *Client) applyExtraHeaders(ctx context.Context, httpReq *http.Request) {
	for k, v := range c.extraHeaders {
		if k == "" || httpReq.Header.Get(k) != "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	if c.sessionHeader == "" || c.sessionID == "" {
		// No managed session, or the user pinned one of their own: their
		// value is an explicit choice for every conversation.
		return
	}
	if v, ok := sessionIDFrom(ctx); ok && v != "" {
		// A conversation-scoped id replaces the client-wide one: the gateway
		// routes and caches by this header, so a node serving several threads
		// from one client must not put them all in one session.
		httpReq.Header.Set(c.sessionHeader, v)
	}
}

// sessionKey carries the conversation a request belongs to.
type sessionKey struct{}

// WithSessionID scopes one call's conversation. Callers that know the thread
// (the console's chat, the REPL's session) pass it so the provider sees one
// session per conversation; callers that do not leave it unset and the
// client's own id stands.
func WithSessionID(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionKey{}, "ses_"+sessionToken(id))
}

// sessionToken turns an arbitrary conversation id into a header-safe token.
// Provider ids are opaque strings (a console session id carries colons and
// slashes); the header carries a flat token derived deterministically from it,
// so the same conversation keeps the same provider-side session across calls
// and processes.
func sessionToken(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func sessionIDFrom(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(sessionKey{}).(string)
	return v, ok
}

// anthropicThinking returns the Messages API thinking object for the
// configured mode plus the budget it carries (0 when the mode sends none).
// Anthropic requires budget_tokens >= 1024 and max_tokens > budget_tokens;
// the caller lifts max_tokens when needed.
func (c *Client) anthropicThinking() (map[string]any, int) {
	if c.thinkingDenied.Load() {
		return nil, 0
	}
	switch c.thinking {
	case "on":
		budget := c.thinkingBudget
		if budget <= 0 {
			budget = 4096
		}
		if budget < 1024 {
			budget = 1024
		}
		return map[string]any{"type": "enabled", "budget_tokens": budget}, budget
	case "off":
		return map[string]any{"type": "disabled"}, 0
	}
	return nil, 0
}

// thinkingRejected reports whether err is a 400 that names the thinking field
// — "unrecognized/unknown/unsupported parameter: thinking", "enable_thinking",
// "reasoning_effort", "thinking_budget" — meaning the provider does not take
// the field and it should be dropped, once. passbackRequired is checked first
// in the retry loops, so a passback demand is never misread as a rejection.
func thinkingRejected(err error) bool {
	var se *statusError
	if !errors.As(err, &se) || se.status != http.StatusBadRequest {
		return false
	}
	body := strings.ToLower(se.body)
	if !strings.Contains(body, "thinking") && !strings.Contains(body, "reasoning_effort") && !strings.Contains(body, "reasoning") {
		return false
	}
	for _, marker := range []string{"unknown", "unrecognized", "unsupported", "unexpected", "invalid", "not supported", "extra fields", "extra_forbidden"} {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// resolveModelsURL turns a provider's list-models path into a concrete URL:
// an absolute http(s) path is used verbatim (DeepSeek's list lives on its
// OpenAI surface), a relative path is joined onto the endpoint base.
func resolveModelsURL(base, path string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return strings.TrimRight(strings.TrimSpace(path), "/")
	}
	return base + "/" + strings.TrimLeft(path, "/")
}

func isDeepSeekEndpoint(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "deepseek.com") || lower == ""
}

func isDeepSeekModel(model string) bool {
	lower := strings.ToLower(model)
	return strings.Contains(lower, "deepseek") || strings.Contains(lower, "reasoner")
}

// streamTransport bounds every phase of a streaming request that can hang
// *before* tokens start flowing, without bounding the stream itself: TCP connect,
// TLS handshake, and the wait for response headers. A model endpoint that
// blackholes the connection — a wrong host, a dropped route mid-flight on a
// multi-device network — used to hang the caller indefinitely whenever its
// context carried no deadline, and the entry model sits on the critical path of
// every classify/answer, so that hang stalls the node rather than one request.
// Once headers arrive, nothing here limits how long the body may take.
func streamTransport() *http.Transport {
	t := modelTransport()
	// The gap between "request sent" and "first header byte" is the
	// provider's queue + prefill. Generous, but finite.
	t.ResponseHeaderTimeout = 120 * time.Second
	return t
}

// modelTransport is the connection layer every model client shares. The dial
// guard refuses cloud metadata addresses at connect time: the config checks see
// a hostname as written, while a name that resolves to 169.254.169.254 — or a
// redirect to one — only shows up here. Private and loopback addresses stay
// dialable (a self-hosted model is a normal endpoint).
func modelTransport() *http.Transport {
	return &http.Transport{
		// Not http.ProxyFromEnvironment: a loopback proxy that has stopped
		// listening must not be dialled for the rest of the process lifetime.
		// See security.ProxyForRequest.
		Proxy: security.ProxyForRequest,
		DialContext: security.GuardedDialContext(&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}),
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		MaxIdleConnsPerHost:   10,
	}
}

// SetPromptCaching toggles provider-native prompt-cache markers on outgoing
// requests. Enabled by default; see Client.promptCache.
func (c *Client) SetPromptCaching(enabled bool) { c.promptCache.Store(enabled) }

// SetDiskCache attaches the disk cache used for entry-model decision reuse
// (classify / supervise). A nil cache disables it.
func (c *Client) SetDiskCache(dc *DiskCache) { c.cache.Store(dc) }

// diskCache returns the attached cache, or nil when none was attached.
func (c *Client) diskCache() *DiskCache { return c.cache.Load() }

// ModelName returns the configured model id, for metric labels.
func (c *Client) ModelName() string { return c.model }

// Provider returns the provider catalogue ID, or empty for a custom endpoint.
func (c *Client) Provider() string { return c.provider }

// Key identifies this client for health bookkeeping: wire dialect, endpoint
// and model. Two registry aliases of the same model id on different endpoints
// (or dialects) are different keys, so one provider's outage does not cool
// down the other. The provider label and the credential are deliberately
// absent: neither changes what the request does to the endpoint, and a rotated
// key must not alias or reset the record.
func (c *Client) Key() string {
	return c.apiType + "|" + c.baseURL + "|" + c.model
}

// ContextWindow returns the advertised context length in tokens, or 0 when unknown.
func (c *Client) ContextWindow() int { return c.contextWindow }

// Pricing returns the configured pricing structure.
func (c *Client) Pricing() providers.Pricing { return c.pricing }

// SetPricing updates the client's pricing model.
func (c *Client) SetPricing(p providers.Pricing) { c.pricing = p }

// EstimateCost calculates the estimated USD cost for the given input and output tokens.
func (c *Client) EstimateCost(in, out int64) float64 {
	return c.pricing.Cost(in, out)
}

// Usage is the provider-reported token consumption of one or more calls.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	// CachedInputTokens is included in InputTokens, never an extra charge count.
	CachedInputTokens   int64 `json:"cached_input_tokens,omitempty"`
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
}

// Total is the combined input+output token count.
func (u Usage) Total() int64 { return u.InputTokens + u.OutputTokens }

// Sub returns u minus other, clamped at zero per component — the consumption
// that happened between two Usage snapshots.
func (u Usage) Sub(other Usage) Usage {
	return Usage{
		InputTokens:         max(u.InputTokens-other.InputTokens, 0),
		OutputTokens:        max(u.OutputTokens-other.OutputTokens, 0),
		CachedInputTokens:   max(u.CachedInputTokens-other.CachedInputTokens, 0),
		CacheCreationTokens: max(u.CacheCreationTokens-other.CacheCreationTokens, 0),
	}
}

// Usage returns the client's cumulative token consumption across every
// successful call since construction. Providers that do not report usage
// contribute zero.
func (c *Client) Usage() Usage {
	return Usage{InputTokens: c.usageIn.Load(), OutputTokens: c.usageOut.Load(), CachedInputTokens: c.usageCacheRead.Load(), CacheCreationTokens: c.usageCacheWrite.Load()}
}

// addUsage accumulates one reported usage block.
func (c *Client) addUsage(in, out int64, cache ...int64) {
	if len(cache) > 0 && cache[0] > 0 {
		c.usageCacheRead.Add(cache[0])
	}
	if len(cache) > 1 && cache[1] > 0 {
		c.usageCacheWrite.Add(cache[1])
	}
	if in > 0 {
		c.usageIn.Add(in)
	}
	if out > 0 {
		c.usageOut.Add(out)
	}
}

// messagesRequest is the Anthropic Messages API request body. System is
// either a plain string or a []systemBlock when prompt-cache markers are on
// (see systemPayload).
type messagesRequest struct {
	Model     string         `json:"model"`
	MaxTokens int            `json:"max_tokens"`
	Stream    bool           `json:"stream,omitempty"`
	System    any            `json:"system,omitempty"`
	Messages  []message      `json:"messages"`
	Tools     []ToolSpec     `json:"tools,omitempty"`
	Thinking  map[string]any `json:"thinking,omitempty"` // extended-thinking object ({"type","budget_tokens"})
}

// systemBlock is one Anthropic system content block. cache_control marks a
// prompt-cache breakpoint: providers that support it cache everything up to
// and including the block; providers that do not (e.g. DeepSeek's Anthropic
// endpoint) ignore the marker without erroring.
type systemBlock struct {
	Type         string       `json:"type"`
	Text         string       `json:"text"`
	CacheControl *cacheMarker `json:"cache_control,omitempty"`
}

// cacheMarker is the Anthropic prompt-cache breakpoint directive.
type cacheMarker struct {
	Type string `json:"type"` // "ephemeral"
}

// systemPayload renders the system prompt for the Anthropic wire format.
// With prompt caching on, the prompt splits at the memory-section marker and
// the stable prefix (rules + devices) carries a cache_control breakpoint, so
// the provider reuses that prefix across the calls of one conversation
// instead of re-billing it every time. With caching off the system stays a
// plain string — the escape hatch for providers that reject block arrays.
func (c *Client) systemPayload(system string) any {
	if system == "" {
		return nil
	}
	if !c.promptCache.Load() {
		return system
	}
	stable, volatile := splitPromptSections(system)
	marked := systemBlock{Type: "text", Text: stable, CacheControl: &cacheMarker{Type: "ephemeral"}}
	if volatile == "" {
		return []systemBlock{marked}
	}
	return []systemBlock{marked, {Type: "text", Text: volatile}}
}

// oaiPromptCacheKey derives the OpenAI prompt_cache_key — a routing hint
// that keeps requests sharing a conversation skeleton on the same cache
// shard — from the stable prompt prefix (rules + devices). It is stable
// across the calls of one conversation and changes when the device snapshot
// changes.
func (c *Client) oaiPromptCacheKey(system string) string {
	stable, _ := splitPromptSections(system)
	return hashString(stable)[:32]
}

// message is one conversation message. Content is either a plain string (the
// common case) or a []ContentBlock when the turn carries tool_use/tool_result.
type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// ContentBlock is a structured content block in a message or response. It
// covers the Messages API vocabulary PANDA uses: text/thinking (responses) and
// tool_use/tool_result (both directions).
type ContentBlock struct {
	Type      string         `json:"type"`                  // text | thinking | tool_use | tool_result
	Text      string         `json:"text,omitempty"`        // text
	Thinking  string         `json:"thinking,omitempty"`    // thinking content (Anthropic wire format)
	Signature string         `json:"signature,omitempty"`   // thinking signature
	ID        string         `json:"id,omitempty"`          // tool_use id
	Name      string         `json:"name,omitempty"`        // tool_use name
	Input     map[string]any `json:"input,omitempty"`       // tool_use input
	ToolUseID string         `json:"tool_use_id,omitempty"` // tool_result linkage
	Content   string         `json:"content,omitempty"`     // tool_result content
}

// MarshalJSON emits only the fields each block type carries on the wire.
// Crucially, a tool_use block ALWAYS carries "input" (an empty object for a
// no-argument tool): the Anthropic Messages schema requires the field, and
// strict Anthropic-compatible providers (e.g. DeepSeek's /anthropic endpoint)
// reject the request with a 400 when map omitempty drops the empty input.
// Similarly, a thinking block ALWAYS carries "thinking" (not "text"), as
// strict Anthropic-compatible providers reject with "missing field `thinking`"
// otherwise.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	m := map[string]any{"type": b.Type}
	switch b.Type {
	case "tool_use":
		m["id"] = b.ID
		m["name"] = b.Name
		if b.Input == nil {
			m["input"] = map[string]any{}
		} else {
			m["input"] = b.Input
		}
	case "tool_result":
		m["tool_use_id"] = b.ToolUseID
		m["content"] = b.Content
	case "thinking":
		thinking := b.Thinking
		if thinking == "" {
			thinking = b.Text
		}
		if thinking == "" {
			thinking = " "
		}
		m["thinking"] = thinking
		if b.Signature != "" {
			m["signature"] = b.Signature
		}
	default: // text
		m["text"] = b.Text
	}
	return json.Marshal(m)
}

// ToolSpec describes one tool the model may call (Anthropic Messages API shape).
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

// ToolUse is one tool invocation the model emitted in a response.
type ToolUse struct {
	ID    string
	Name  string
	Input map[string]any
}

// Response is the parsed result of one completion call: the textual answer plus
// any tool_use blocks the model emitted (a model may return text alongside a
// tool call, or only a tool call). Truncated reports that the provider stopped
// at max_tokens, so the text is incomplete.
type Response struct {
	Text      string
	ToolUses  []ToolUse
	Truncated bool
	// Reasoning is the model's chain-of-thought captured from a SEPARATE wire
	// field — Anthropic thinking blocks, OpenAI-compat delta.reasoning_content —
	// never from inlined <think> tags in Text. It is display-only scratch: the
	// streaming path surfaces it live via a reasoning sink, and it is kept out
	// of Text and out of session history (D14). Callers must not persist it.
	Reasoning string
}

// messagesResponse is the Messages API response body.
type messagesResponse struct {
	Content    []ContentBlock  `json:"content"`
	StopReason string          `json:"stop_reason"`
	Usage      *anthropicUsage `json:"usage,omitempty"`
	Error      *apiError       `json:"error,omitempty"`
}

// anthropicUsage is the Messages API token-usage block.
type anthropicUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CacheRead    int64 `json:"cache_read_input_tokens"`
	CacheWrite   int64 `json:"cache_creation_input_tokens"`
}

type apiError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// ErrNoKey is returned when no API key is configured.
var ErrNoKey = errors.New("entry: no model api_key configured")

// credential resolves the per-request credential: a live OAuth token when
// model.auth is configured, else the static api_key. The error is nil when
// no credential exists (a no-auth endpoint), so callers pair it with the
// noCredential guard rather than trusting the token's shape.
func (c *Client) credential(ctx context.Context) (string, error) {
	if c.tokenFn != nil {
		tok, err := c.tokenFn(ctx)
		return tok.AccessToken, err
	}
	if c.keyFn != nil {
		return c.keyFn(ctx)
	}
	return c.apiKey, nil
}

// noCredential reports whether the client has no way to authenticate: no
// static key, no OAuth token source, and the endpoint is not marked no-auth.
func (c *Client) noCredential() bool {
	return c.apiKey == "" && c.keyFn == nil && c.tokenFn == nil && !c.noAuth
}

// applyAuth sets the authentication header for one request. An OAuth token
// goes out as Bearer on either dialect — the Anthropic OAuth path requires
// it *instead of* x-api-key — while a static api_key keeps its per-dialect
// header (Bearer for OpenAI, x-api-key for Anthropic).
func (c *Client) applyAuth(ctx context.Context, httpReq *http.Request) error {
	var meta auth.Token
	var tok string
	if c.tokenFn != nil {
		t, err := c.tokenFn(ctx)
		if err != nil {
			return err
		}
		tok, meta = t.AccessToken, t
	} else {
		var err error
		tok, err = c.credential(ctx)
		if err != nil {
			return err
		}
	}
	if tok == "" {
		return nil
	}
	switch {
	case c.oauth:
		// A subscription token is a Bearer credential on every dialect.
		httpReq.Header.Set("authorization", "Bearer "+tok)
		// The Codex ChatGPT backend routes a plan request by account, and
		// the CLI sends the same pair of protocol headers alongside it.
		if meta.AccountID != "" {
			httpReq.Header.Set("chatgpt-account-id", meta.AccountID)
			httpReq.Header.Set("OpenAI-Beta", "responses=experimental")
			httpReq.Header.Set("originator", "codex_cli_rs")
		}
	case c.keyScheme == "bearer":
		// The row says its credential is an OAuth-style token even though it
		// is stored (or read from the environment) like a key: Claude Code's
		// ANTHROPIC_AUTH_TOKEN is one, and the Anthropic default would send it
		// as x-api-key.
		httpReq.Header.Set("authorization", "Bearer "+tok)
	case c.apiType == config.APITypeGoogle:
		// Google's own API takes the key in x-goog-api-key. OpenCode's
		// gateway accepts that header too and additionally documents a
		// bearer token, so a non-Google host carries both.
		httpReq.Header.Set("x-goog-api-key", tok)
		if !isGoogleHost(c.baseURL) {
			httpReq.Header.Set("authorization", "Bearer "+tok)
		}
	case c.apiType == config.APITypeOpenAI || c.apiType == config.APITypeResponses:
		httpReq.Header.Set("authorization", "Bearer "+tok)
	default:
		httpReq.Header.Set("x-api-key", tok)
	}
	return nil
}

// Turn is one conversation turn for multi-turn classification.
type Turn struct {
	Role    string         // "user" | "assistant"
	Content string         // plain text (used when Blocks is empty)
	Blocks  []ContentBlock // structured blocks for tool_use/tool_result
}

// Complete runs one non-streaming call and returns the model's text.
func (c *Client) Complete(ctx context.Context, system, user string) (string, error) {
	return c.CompleteTurns(ctx, system, []Turn{{Role: "user", Content: user}})
}

// CompleteTurns runs one call with a conversation history and no tools,
// returning the model's text. It is the answer/fallback path; the tool path is
// CompleteTurnsWithTools.
func (c *Client) CompleteTurns(ctx context.Context, system string, turns []Turn) (string, error) {
	resp, err := c.CompleteTurnsWithTools(ctx, system, turns, nil)
	if err != nil {
		return "", err
	}
	return resp.Text, nil
}

// CompleteTurnsWithTools runs one call with a conversation history and an
// optional tool set, returning both text and any tool_use blocks. It dispatches
// on the configured api type; the Anthropic path leaves tool_choice unset: the
// Messages API defaults to "auto" when tools are present, and DeepSeek's
// Anthropic endpoint rejects the string "auto" (it wants the internally-tagged
// object form). Omitting it is simpler and correct.
func (c *Client) CompleteTurnsWithTools(ctx context.Context, system string, turns []Turn, tools []ToolSpec) (Response, error) {
	if err := c.checkEgress(ctx, classifyPayload(system, turns), c.willRedact()); err != nil {
		return Response{}, err
	}
	if c.noCredential() {
		// Same guard as the streaming and OpenAI paths: an empty key would
		// otherwise hit the provider and come back as a misleading 401
		// "invalid key" instead of "not configured".
		return Response{}, ErrNoKey
	}
	system, turns, mapping, meta := c.sanitizeOutboundRequest(system, turns)
	beforeUsage := c.Usage()
	var (
		resp Response
		err  error
	)
	switch c.apiType {
	case config.APITypeOpenAI:
		resp, err = c.completeOpenAI(ctx, system, turns, tools)
	case config.APITypeResponses:
		resp, err = c.completeResponses(ctx, system, turns, tools)
	case config.APITypeGoogle:
		resp, err = c.completeGoogle(ctx, system, turns, tools)
	default:
		req := messagesRequest{Model: c.model, MaxTokens: c.maxTokens, System: c.systemPayload(system), Messages: turnsToMessages(turns)}
		if len(tools) > 0 {
			req.Tools = tools
		}
		resp, err = c.completeWithRetry(ctx, req)
	}
	if err == nil {
		c.recordEgressCall(ctx, c.Usage().Sub(beforeUsage), meta)
		restoreResponsePlaceholders(&resp, mapping)
	}
	return resp, err
}

// turnsToMessages converts the internal Turn history into Messages API
// messages: a Turn with Blocks carries structured content, a plain Turn a
// string content.
func turnsToMessages(turns []Turn) []message {
	turns = normalizeTurns(turns)
	msgs := make([]message, len(turns))
	for i, t := range turns {
		if len(t.Blocks) > 0 {
			msgs[i] = message{Role: t.Role, Content: t.Blocks}
		} else {
			msgs[i] = message{Role: t.Role, Content: t.Content}
		}
	}
	return msgs
}

// normalizeTurns merges consecutive plain-text turns of the same role into
// one so the wire payload satisfies the role-alternation contract strict
// Messages-API providers enforce with a 400 (a session replay that doubles
// or dangles a user turn would otherwise poison the whole conversation).
// Block-bearing turns — the tool_use/tool_result contract — pass through
// untouched: their shape is exact by construction, and merging across block
// kinds would corrupt the linkage.
func normalizeTurns(turns []Turn) []Turn {
	out := make([]Turn, 0, len(turns))
	for _, t := range turns {
		if len(t.Blocks) == 0 && len(out) > 0 {
			last := &out[len(out)-1]
			if last.Role == t.Role && len(last.Blocks) == 0 {
				switch {
				case last.Content == "":
					last.Content = t.Content
				case t.Content != "":
					last.Content += "\n\n" + t.Content
				}
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

// completeOpenAI runs one non-streaming Chat Completions call with retry. The
// thinking-passback probe mirrors completeWithRetry: a rejection sets the
// sticky flag and retries the corrected payload off the transport budget.
func (c *Client) completeOpenAI(ctx context.Context, system string, turns []Turn, tools []ToolSpec) (Response, error) {
	if c.noCredential() {
		return Response{}, ErrNoKey
	}
	msgs := turnsToOpenAI(system, turns)
	if c.passback.Load() {
		msgs = injectReasoningPassback(msgs)
	}
	return c.completeWithRetryFn(ctx, func() (Response, error) {
		return c.completeOnceOpenAI(ctx, system, msgs, tools)
	}, func() { msgs = injectReasoningPassback(msgs) })
}

func (c *Client) completeOnceOpenAI(ctx context.Context, system string, msgs []oaiMessage, tools []ToolSpec) (Response, error) {
	req := buildOAIRequest(c.model, c.maxTokens, false, msgs, tools, "")
	if c.promptCache.Load() {
		req.PromptCacheKey = c.oaiPromptCacheKey(system)
	}
	c.applyThinking(&req)
	payload, err := c.marshalWithParams(req)
	if err != nil {
		return Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, openAIURL(c.baseURL), bytes.NewReader(payload))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	if err := c.applyAuth(ctx, httpReq); err != nil {
		return Response{}, err
	}
	c.applyExtraHeaders(ctx, httpReq)

	resp, err := c.hc.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, fmt.Errorf("entry: request: %w", err)
		}
		return Response{}, &transientError{err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelBodyBytes))
	if err != nil {
		return Response{}, &transientError{err: fmt.Errorf("read response: %w", err)}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return Response{}, &retryableError{status: resp.StatusCode, body: string(body)}
	}
	if resp.StatusCode != http.StatusOK {
		return Response{}, &statusError{status: resp.StatusCode, body: string(body)}
	}

	var or oaiResponse
	if err := json.Unmarshal(body, &or); err != nil {
		return Response{}, fmt.Errorf("entry: parse response: %w", err)
	}
	if or.Usage != nil {
		c.recordUsage(ctx, or.Usage.PromptTokens, or.Usage.CompletionTokens, or.Usage.PromptDetails.CachedTokens)
	}
	if or.Error != nil {
		// A 200 with an error body: classify by the type the provider named so
		// the retry/failover paths see the same verdict a status code would give.
		return Response{}, inBandError(or.Error.Type, or.Error.Message)
	}
	return parseOpenAIResponse(&or), nil
}

// openAIURL normalizes an OpenAI-compatible base URL into the full chat completions endpoint.
func openAIURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "https://api.openai.com/v1/chat/completions"
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v4") || strings.HasSuffix(base, "/v2") || strings.HasSuffix(base, "/v3") {
		return base + "/chat/completions"
	}
	return base + "/v1/chat/completions"
}

// anthropicVersionBase normalizes an Anthropic-compatible base URL down to the
// version root. Trailing slashes are dropped, a bare host gains /v1, and a base
// that already carries /v1 keeps it — so both routes hanging off it (messages,
// models) agree on the prefix. Deriving the two separately is how a base of
// "http://host/v1" once grew a second /v1.
//
// A pasted full messages URL names its own version segment: everything before
// /messages is the root, and no /v1 is appended. Relays that mount the endpoint
// somewhere other than /v1/messages (a gateway prefix, say) configured that
// exact URL before this normalizer existed, and the messages route rebuilds it
// byte-for-byte; only the models route gains the sibling path.
func anthropicVersionBase(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "https://api.deepseek.com/anthropic/v1"
	}
	if strings.HasSuffix(base, "/messages") {
		return strings.TrimSuffix(base, "/messages")
	}
	if strings.HasSuffix(base, "/v1") {
		return base
	}
	return base + "/v1"
}

// anthropicURL normalizes an Anthropic-compatible base URL into the full messages endpoint.
func anthropicURL(base string) string {
	return anthropicVersionBase(base) + "/messages"
}

// passbackRequired reports whether err is the provider's demand for the
// thinking passback: a definitive 400 whose body names the requirement.
// Two wording families are matched:
//
//   - Provider-native prose: Anthropic's "content[].thinking … must be
//     passed back to the API" and Chat Completions' "reasoning_content …
//     must be passed back".
//   - Strict-deserializer reports (Rust serde, typed relays):
//     "missing field `thinking`" (Messages wire, assistant block arrays
//     lack the thinking block) and "missing field `reasoning_content`"
//     (Chat Completions wire, assistant object lacks the passback field).
//
// Both shapes mean the same thing: the history must gain a thinking /
// reasoning_content placeholder on every assistant turn before retrying.
func passbackRequired(err error) bool {
	var se *statusError
	if !errors.As(err, &se) || se.status != http.StatusBadRequest {
		return false
	}
	body := se.body
	// Canonical provider wording (DeepSeek's documented rejection).
	if strings.Contains(body, "must be passed back") {
		return true
	}
	// Strict-deserializer variants — case-insensitive because backticks,
	// straight quotes and casing differ across relays.
	lower := strings.ToLower(body)
	return strings.Contains(lower, "missing field") &&
		(strings.Contains(lower, "thinking") || strings.Contains(lower, "reasoning_content"))
}

// injectThinkingPassback satisfies a thinking-passback provider: every
// assistant message gains a leading thinking block with a one-space
// placeholder. The genuine chain-of-thought is display-only scratch the
// engine never persists (D14), so a placeholder stands in; providers that
// demand the passback accept it and the history round-trips. Assistant turns
// that already carry a thinking block and every other role pass through
// untouched.
func injectThinkingPassback(msgs []message) []message {
	out := make([]message, len(msgs))
	for i, m := range msgs {
		if m.Role != "assistant" {
			out[i] = m
			continue
		}
		var blocks []ContentBlock
		switch c := m.Content.(type) {
		case string:
			blocks = []ContentBlock{{Type: "text", Text: c}}
		case []ContentBlock:
			blocks = c
		default:
			out[i] = m
			continue
		}
		if len(blocks) > 0 && blocks[0].Type == "thinking" {
			out[i] = m
			continue
		}
		injected := make([]ContentBlock, 0, len(blocks)+1)
		injected = append(injected, ContentBlock{Type: "thinking", Thinking: " ", Text: " "})
		out[i] = message{Role: m.Role, Content: append(injected, blocks...)}
	}
	return out
}

// completeWithRetry runs req with the configured retry/backoff and returns the
// parsed response. A thinking-passback rejection is probed once: the flag is
// set, the assistant history gains the placeholder passback, and the corrected
// payload retries immediately without consuming the transport retry budget.
func (c *Client) completeWithRetry(ctx context.Context, req messagesRequest) (Response, error) {
	if c.passback.Load() {
		req.Messages = injectThinkingPassback(req.Messages)
	}
	return c.completeWithRetryFn(ctx, func() (Response, error) {
		return c.completeOnce(ctx, req)
	}, func() { req.Messages = injectThinkingPassback(req.Messages) })
}

// completeWithRetryFn is the shared non-streaming ladder every dialect uses:
// transport backoff, one passback probe (when fixPassback is supplied), one
// thinking-rejection probe, and the offline gate. call sends one request and
// parses it; fixPassback rewrites the captured payload so the next call
// carries the placeholder history.
func (c *Client) completeWithRetryFn(ctx context.Context, call func() (Response, error), fixPassback func()) (Response, error) {
	var lastErr error
	probed := false
	thinkingProbed := false
	noBackoff := false
	for attempt := 0; attempt <= c.maxRetry; attempt++ {
		if attempt > 0 && !noBackoff {
			notifyRetry(ctx, attempt, c.maxRetry, c.retryDelay(attempt), lastErr)
			if err := sleepCtx(ctx, c.retryDelay(attempt)); err != nil {
				return Response{}, err
			}
		}
		noBackoff = false
		resp, err := call()
		if err == nil {
			return resp, nil
		}
		c.checkRateLimitError(ctx, err)
		lastErr = err
		if fixPassback != nil && !probed && passbackRequired(err) {
			probed = true
			c.passback.Store(true)
			fixPassback()
			attempt-- // the correction retries at once, off the transport budget
			continue
		}
		if !thinkingProbed && thinkingRejected(err) {
			thinkingProbed = true
			c.thinkingDenied.Store(true)
			attempt-- // drop the thinking field and retry off the transport budget
			continue
		}
		if requestTimedOut(err) {
			// The client's own ceiling elapsed with no response. A replay
			// spends the same budget on the same request and fails the same
			// way, so it is reported once instead of paid for repeatedly.
			return Response{}, err
		}
		if !retryable(err) {
			return Response{}, err
		}
		// A dead link is not a failed attempt: wait for it and replay at once
		// (offline.go). The caller's cancellation surfaces from here.
		waited, werr := c.awaitNetwork(ctx, err)
		if werr != nil {
			return Response{}, werr
		}
		if waited {
			attempt--        // the outage costs no retry attempt
			noBackoff = true // ...nor an extra backoff before the replay
		}
	}
	return Response{}, lastErr
}

// completeOnce performs a single request and parses the response.
func (c *Client) completeOnce(ctx context.Context, req messagesRequest) (Response, error) {
	if th, budget := c.anthropicThinking(); th != nil {
		req.Thinking = th
		if req.MaxTokens <= budget {
			// The Messages API requires max_tokens > budget_tokens; the
			// configured cap wins when it already clears the budget.
			req.MaxTokens = budget + 4096
		}
		if c.maxTokensCap > 0 && req.MaxTokens > c.maxTokensCap {
			req.MaxTokens = c.maxTokensCap
		}
	} else {
		req.Thinking = nil
	}
	payload, err := c.marshalWithParams(req)
	if err != nil {
		return Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicURL(c.baseURL), bytes.NewReader(payload))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	if err := c.applyAuth(ctx, httpReq); err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	c.applyExtraHeaders(ctx, httpReq)

	resp, err := c.hc.Do(httpReq)
	if err != nil {
		// A caller-cancelled context is not a transient network failure and must
		// not be retried. Anything else (DNS, connection reset, EOF) is.
		if ctx.Err() != nil {
			return Response{}, fmt.Errorf("entry: request: %w", err)
		}
		return Response{}, &transientError{err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelBodyBytes))
	if err != nil {
		// A mid-body truncation (unexpected EOF / connection reset) is a
		// transient transport failure like a failed Do: no complete response was
		// received, so it is safe to retry.
		return Response{}, &transientError{err: fmt.Errorf("read response: %w", err)}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return Response{}, &retryableError{status: resp.StatusCode, body: string(body)}
	}
	if resp.StatusCode != http.StatusOK {
		return Response{}, &statusError{status: resp.StatusCode, body: string(body)}
	}

	var mr messagesResponse
	if err := json.Unmarshal(body, &mr); err != nil {
		return Response{}, fmt.Errorf("entry: parse response: %w", err)
	}
	if mr.Usage != nil {
		c.recordUsage(ctx, mr.Usage.InputTokens+mr.Usage.CacheRead+mr.Usage.CacheWrite, mr.Usage.OutputTokens, mr.Usage.CacheRead, mr.Usage.CacheWrite)
	}
	if mr.Error != nil {
		return Response{}, inBandError(mr.Error.Type, mr.Error.Message)
	}
	return parseResponse(&mr), nil
}

// parseResponse reduces a response to its text (text blocks only) and its
// tool_use blocks. It records whether the provider stopped at max_tokens, so
// callers can surface a truncation rather than pass a silently cut answer
// through. Thinking blocks are deliberately not used as the answer: a
// thinking-only response carries no reply, and surfacing the model's private
// reasoning would leak it to the user (D14). Text blocks still pass
// stripThinkingBlock as a backstop for relays that inline reasoning into
// the text content itself.
func parseResponse(mr *messagesResponse) Response {
	var out Response
	var texts []string
	for _, b := range mr.Content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use":
			out.ToolUses = append(out.ToolUses, ToolUse{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	out.Text = stripThinkingBlock(strings.Join(texts, ""))
	out.Truncated = mr.StopReason == "max_tokens"
	return out
}

type retryableError struct {
	status int
	body   string
}

func (e *retryableError) HTTPStatusCode() int { return e.status }

func (e *retryableError) Error() string {
	return fmt.Sprintf("entry: retryable status %d: %s", e.status, truncate(e.body, 200))
}

// statusError marks a definitive non-OK, non-retryable API response: the
// provider answered and rejected the call (bad key, wrong endpoint, bad
// request). The carried code lets WrapAPIError turn it into an actionable
// user message instead of a generic "try again later".
type statusError struct {
	status int
	body   string
}

func (e *statusError) HTTPStatusCode() int { return e.status }

func (e *statusError) Error() string {
	return fmt.Sprintf("entry: api status %d: %s", e.status, truncate(e.body, 300))
}

// transientError marks a transport-level failure (connection reset, DNS, EOF,
// timeout) that is safe to retry because no definitive response was received.
type transientError struct{ err error }

func (e *transientError) Error() string { return fmt.Sprintf("entry: transient: %v", e.err) }
func (e *transientError) Unwrap() error { return e.err }

func retryable(err error) bool {
	var re *retryableError
	if errors.As(err, &re) {
		return true
	}
	var te *transientError
	if errors.As(err, &te) {
		return true
	}
	// A stream that ended before its completion marker is a transport drop:
	// replaying it is the right move whenever nothing has reached the user yet
	// (streamWithRetry still refuses once a delta was delivered).
	var tr *truncatedStreamError
	return errors.As(err, &tr)
}

// requestTimedOut reports that the client's own deadline elapsed (a whole
// request with no response) rather than that a connection was refused or reset.
func requestTimedOut(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// defaultMaxRetries is the transport retry budget when model.max_retries is
// unset: retries past the first attempt, so 5 runs at most 6 calls.
const defaultMaxRetries = 5

// maxRetryDelay caps one backoff step so a deep configured budget (say
// max_retries: 50) waits longer, never busier — without it the exponential
// shift would eventually wrap the int64 duration negative and "back off"
// into a busy-loop.
const maxRetryDelay = 30 * time.Second

// resolveMaxRetries maps model.max_retries onto the budget: 0 keeps the
// default, a negative disables retries entirely, anything else is the count.
func resolveMaxRetries(configured int) int {
	switch {
	case configured < 0:
		return 0
	case configured == 0:
		return defaultMaxRetries
	default:
		return configured
	}
}

// retryDelay is the backoff before retry attempt n (the loop counter where
// attempt > 0): retryBase doubled per step, with the shift clamped first so
// a configured budget in the dozens can never overflow the duration, then
// capped at maxRetryDelay.
func (c *Client) retryDelay(attempt int) time.Duration {
	shift := min(attempt-1, 20) // 500ms << 20 ≈ 6 days; further shifts risk int64 wrap
	d := c.retryBase << uint(shift)
	if d <= 0 || d > maxRetryDelay {
		return maxRetryDelay
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ModelInfo is one entry in a provider's model catalogue.
//
// OwnedBy is the vendor the provider itself attributes the id to. OpenAI's
// /v1/models ships it on every row and most OpenAI-compatible relays copy the
// field; Anthropic's and Google's catalogues carry no vendor at all. It is
// carried through rather than dropped because it is the only grouping signal a
// flat catalogue gives us — a 463-row roster is otherwise one undifferentiated
// list.
type ModelInfo struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}

// listModelsResponse is the OpenAI /models shape — { "data": [ { "id": … } ] }
// — which Anthropic-compatible relays emit as well. Google answers
// { "models": [ { "name": "models/gemini-…" } ] }, mapped onto Data by
// ListModels.
type listModelsResponse struct {
	Data   []ModelInfo `json:"data"`
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
}

// ListModels fetches the provider's model catalogue. The endpoint is derived
// from the provider override or the configured api type (see
// listModelsEndpoint); the response is the OpenAI "data":[{"id":…}] form. It
// needs an API key unless the provider is no-auth (a local Ollama).
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	if c.noCredential() {
		return nil, ErrNoKey
	}
	url, openAIStyle := c.listModelsEndpoint()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if !openAIStyle {
		req.Header.Set("anthropic-version", anthropicVersion)
	}
	if err := c.applyAuth(ctx, req); err != nil {
		return nil, err
	}
	c.applyExtraHeaders(ctx, req)

	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("entry: list models: %w", err)
		}
		return nil, &transientError{err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelBodyBytes))
	if err != nil {
		return nil, &transientError{err: fmt.Errorf("read models: %w", err)}
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, &retryableError{status: resp.StatusCode, body: string(body)}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &statusError{status: resp.StatusCode, body: string(body)}
	}

	var lr listModelsResponse
	if err := json.Unmarshal(body, &lr); err != nil {
		return nil, fmt.Errorf("entry: parse models: %w", err)
	}
	if len(lr.Data) == 0 && len(lr.Models) > 0 {
		// Google names each entry "models/<id>"; the id is what the config
		// and the generateContent path want.
		for _, m := range lr.Models {
			if id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/"); id != "" {
				lr.Data = append(lr.Data, ModelInfo{ID: id})
			}
		}
	}
	return lr.Data, nil
}

// listModelsEndpoint resolves the list-models URL and whether the surface is
// a non-Anthropic one (authentication itself is applyAuth's job — the flag
// only decides the anthropic-version header and the URL derivation).
func (c *Client) listModelsEndpoint() (string, bool) {
	// Chat Completions, Responses and Google are non-Anthropic surfaces, as is
	// DeepSeek whose list-models endpoint lives on its OpenAI surface even
	// when using the Anthropic Messages dialect for completions.
	openAIStyle := c.apiType != config.APITypeAnthropic || c.provider == "deepseek" || isDeepSeekEndpoint(c.baseURL)

	if c.modelsURL != "" {
		return c.modelsURL, openAIStyle
	}
	switch c.apiType {
	case config.APITypeOpenAI, config.APITypeResponses:
		// Mirror openAIURL's normalization: a base that already carries /vN
		// keeps it, a bare host gains /v1, and an explicit /chat/completions
		// tail is swapped for the models route.
		base := strings.TrimRight(c.baseURL, "/")
		base = strings.TrimSuffix(base, "/chat/completions")
		if strings.HasSuffix(base, "/v1") || strings.HasSuffix(base, "/v2") ||
			strings.HasSuffix(base, "/v3") || strings.HasSuffix(base, "/v4") {
			return base + "/models", true
		}
		return base + "/v1/models", true
	case config.APITypeGoogle:
		// Google's catalogue lives beside generateContent: <root>/models.
		base := strings.TrimRight(c.baseURL, "/")
		if strings.HasSuffix(base, "/models") {
			return base, true
		}
		return base + "/models", true
	}
	// Anthropic dialect. DeepSeek's Anthropic endpoint has no list route, so
	// fall through to its OpenAI surface even without a provider id.
	if isDeepSeekEndpoint(c.baseURL) {
		return "https://api.deepseek.com/models", true
	}
	// Same normalization the messages route uses: a relay configured with the
	// version already on the base keeps it instead of gaining a second /v1.
	return anthropicVersionBase(c.baseURL) + "/models", false
}
