// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"gopkg.in/yaml.v3"
)

// Tempo governs the global autonomous background cadence. Default is
// TempoLight (light initiative: speculative prep, sense summarization and
// ephemeral state rechecks only); an explicit "off" still means zero
// background LLM calls.
type Tempo string

const (
	TempoOff      Tempo = "off"
	TempoLight    Tempo = "light"
	TempoBalanced Tempo = "balanced"
	TempoAbundant Tempo = "abundant"
)

// ModelSlots is the closed set of 6 semantic model pool slots.
var ModelSlots = []string{
	"primary",
	"fast",
	"background",
	"consolidator",
	"embedding",
	"multimodal",
}

// AutonomyTempoPurposes defines the background purpose allowlist for each tempo
// tier. TempoOff allows nothing; TempoAbundant allows every purpose.
//
// The light tier follows the living-partner cadence table exactly: key schedule preparation
// and ephemeral state rechecks only. Dream consolidation is model-backed
// background work and starts at balanced, never at light.
var AutonomyTempoPurposes = map[Tempo][]string{
	TempoOff: nil,
	TempoLight: {
		"speculative_prep",
		"sense_summarize",
		"ephemeral_recheck",
	},
	TempoBalanced: {
		"speculative_prep",
		"sense_summarize",
		"ephemeral_recheck",
		"weekly_review",
		"research",
		"collision",
		"curiosity",
		"journal",
		"dream",
	},
	TempoAbundant: {
		"sense_summarize",
		"speculative_prep",
		"ephemeral_recheck",
		"campaign_pave",
		"collision",
		"code_fix",
		"research",
		"weekly_review",
		"journal",
		"curiosity",
		"dream",
	},
}

// PoolMember is one candidate model inside a semantic ModelPool.
type PoolMember struct {
	Model        string   `yaml:"model" json:"model"`
	Weight       int      `yaml:"weight,omitempty" json:"weight,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
}

// ModelPool routes calls for one semantic slot across a group of models using
// priority, weighted, or capability_match strategy with a pool-level daily cap.
type ModelPool struct {
	Members          []PoolMember `yaml:"members,omitempty" json:"members,omitempty"`
	Strategy         string       `yaml:"strategy,omitempty" json:"strategy,omitempty"` // priority | weighted | capability_match
	DailyLimitTokens int64        `yaml:"daily_limit_tokens,omitempty" json:"daily_limit_tokens,omitempty"`
}

// Pick selects one available model from the pool according to its strategy.
// now provides a deterministic seed for weighted selection in tests; when nil,
// time.Now().UnixNano() is used.
func (p ModelPool) Pick(available []string, now func() int64) (string, bool) {
	return p.PickWithCapabilities(available, nil, now)
}

// PickWithCapabilities filters pool members by availability and required
// capabilities, then applies priority or weighted selection.
func (p ModelPool) PickWithCapabilities(available []string, requiredCaps []string, now func() int64) (string, bool) {
	return p.PickWithQuota(available, requiredCaps, nil, now)
}

// PickWithQuota is PickWithCapabilities with optional per-member remaining
// quota weights for the quota_aware strategy. When quotaWeights is non-nil and
// strategy == "quota_aware", members with higher remaining quota are preferred
// proportionally instead of falling back to static weights.
func (p ModelPool) PickWithQuota(available []string, requiredCaps []string, quotaWeights map[string]int, now func() int64) (string, bool) {
	availSet := make(map[string]bool, len(available))
	for _, m := range available {
		availSet[strings.TrimSpace(m)] = true
	}
	var candidates []PoolMember
	for _, mem := range p.Members {
		name := strings.TrimSpace(mem.Model)
		if name == "" || !availSet[name] {
			continue
		}
		if len(requiredCaps) > 0 && !memberHasCaps(mem, requiredCaps) {
			continue
		}
		candidates = append(candidates, mem)
	}
	if len(candidates) == 0 {
		return "", false
	}
	strat := strings.ToLower(strings.TrimSpace(p.Strategy))
	if strat == "" || strat == "priority" || strat == "capability_match" {
		return strings.TrimSpace(candidates[0].Model), true
	}
	if strat == "weighted" || strat == "quota_aware" {
		total := 0
		weights := make([]int, len(candidates))
		for i, c := range candidates {
			w := c.Weight
			if strat == "quota_aware" && len(quotaWeights) > 0 {
				if qw, ok := quotaWeights[strings.TrimSpace(c.Model)]; ok && qw > 0 {
					w = qw
				}
			}
			if w <= 0 {
				w = 1
			}
			weights[i] = w
			total += w
		}
		seed := int64(0)
		if now != nil {
			seed = now()
		} else {
			seed = time.Now().UnixNano()
		}
		r := rand.New(rand.NewSource(seed)).Intn(total)
		acc := 0
		for i, c := range candidates {
			acc += weights[i]
			if r < acc {
				return strings.TrimSpace(c.Model), true
			}
		}
		return strings.TrimSpace(candidates[0].Model), true
	}
	return strings.TrimSpace(candidates[0].Model), true
}

// ResolveEmbeddingPool returns the first registered loopback embedding endpoint
// and model configured in ModelPools["embedding"], if any. This connects the
// 6-slot "embedding" pool to the memory embedder instead of leaving it unused.
func (a AutonomyConfig) ResolveEmbeddingPool(models []ModelConfig) (endpoint, model string) {
	pool, ok := a.ModelPools["embedding"]
	if !ok || len(pool.Members) == 0 {
		return "", ""
	}
	for _, mem := range pool.Members {
		want := strings.TrimSpace(mem.Model)
		if want == "" {
			continue
		}
		for _, m := range models {
			if strings.EqualFold(strings.TrimSpace(m.Name), want) || strings.EqualFold(strings.TrimSpace(m.Model), want) {
				ep := strings.TrimSpace(m.BaseURL)
				mod := strings.TrimSpace(m.Model)
				if ep != "" && mod != "" {
					return ep, mod
				}
			}
		}
	}
	return "", ""
}

func memberHasCaps(m PoolMember, req []string) bool {
	have := make(map[string]bool, len(m.Capabilities))
	for _, c := range m.Capabilities {
		have[strings.ToLower(strings.TrimSpace(c))] = true
	}
	for _, r := range req {
		if !have[strings.ToLower(strings.TrimSpace(r))] {
			return false
		}
	}
	return true
}

// SlotForPurpose maps every autonomous purpose onto its canonical semantic
// model slot.
func SlotForPurpose(purpose string) string {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case "sense_summarize", "speculative_prep", "ephemeral_recheck":
		return "fast"
	case "campaign_pave", "collision", "research", "journal", "curiosity":
		return "background"
	case "code_fix", "primary":
		return "primary"
	case "weekly_review", "dream", "consolidate":
		return "consolidator"
	case "embedding":
		return "embedding"
	case "multimodal":
		return "multimodal"
	default:
		return "background"
	}
}

// AutonomyPurposes are the kinds of work the assistant may do on its own
// initiative (memory-and-autonomy-redesign.md, "模型调度表"). A slot names one of them; everything else the
// assistant does is a response to a person.
var AutonomyPurposes = []string{
	"sense_summarize",
	"speculative_prep",
	"campaign_pave",
	"collision",
	"code_fix",
	"research",
	"weekly_review", "dream", "ephemeral_recheck", "journal", "curiosity",
}

// The levels a slot may be configured at. sandbox is not one of them: it is
// what a tainted source is capped to at runtime, never something to ask for.
const (
	AutonomyLevelDraft   = "draft"
	AutonomyLevelEnqueue = "enqueue"
	AutonomyLevelExecute = "execute"
	AutonomyLevelSandbox = "sandbox"
)

// autonomyBuckets are the budget buckets autonomous work may spend from. The
// foreground bucket belongs to the person typing; autonomous work never
// competes with that.
var autonomyBuckets = map[string]bool{"organize": true, "work": true}

var activeHoursRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)-([01]\d|2[0-3]):([0-5]\d)$`)

// OutreachConfig controls how and when Panda gently reaches out across the
// console, desktop notifications, and paired external IM channels.
type OutreachConfig struct {
	IMEnabled       bool     `yaml:"im_enabled,omitempty" json:"im_enabled"`
	IMMinUrgency    string   `yaml:"im_min_urgency,omitempty" json:"im_min_urgency,omitempty"` // "urgent" | "gentle" | "all"
	IMPlatforms     []string `yaml:"im_platforms,omitempty" json:"im_platforms,omitempty"`
	MorningBriefing *bool    `yaml:"morning_briefing,omitempty" json:"morning_briefing,omitempty"`
	EveningReview   *bool    `yaml:"evening_review,omitempty" json:"evening_review,omitempty"`
	IdleCheckIn     *bool    `yaml:"idle_check_in,omitempty" json:"idle_check_in,omitempty"`
	QuietStartHour  *int     `yaml:"quiet_start_hour,omitempty" json:"quiet_start_hour,omitempty"`
	QuietEndHour    *int     `yaml:"quiet_end_hour,omitempty" json:"quiet_end_hour,omitempty"`
}

func (o OutreachConfig) EffectiveIMMinUrgency() string {
	switch strings.ToLower(strings.TrimSpace(o.IMMinUrgency)) {
	case "urgent", "gentle", "all":
		return strings.ToLower(strings.TrimSpace(o.IMMinUrgency))
	default:
		return "gentle"
	}
}

// AllowsIM reports whether an outreach urgency meets the configured IM floor.
func (o OutreachConfig) AllowsIM(urgency string) bool {
	if !o.IMEnabled {
		return false
	}
	u := strings.ToLower(strings.TrimSpace(urgency))
	if u == "" {
		u = "gentle"
	}
	switch o.EffectiveIMMinUrgency() {
	case "all":
		return true
	case "urgent":
		return u == "urgent"
	default: // "gentle"
		return u == "gentle" || u == "urgent"
	}
}

func (o OutreachConfig) MorningEnabled() bool {
	return o.MorningBriefing == nil || *o.MorningBriefing
}

func (o OutreachConfig) EveningEnabled() bool {
	return o.EveningReview == nil || *o.EveningReview
}

func (o OutreachConfig) IdleCheckInEnabled() bool {
	return o.IdleCheckIn == nil || *o.IdleCheckIn
}

func (o OutreachConfig) EffectiveQuietHours() (start, end int) {
	start, end = 23, 7
	if o.QuietStartHour != nil {
		start = *o.QuietStartHour
	}
	if o.QuietEndHour != nil {
		end = *o.QuietEndHour
	}
	return start, end
}

func (o OutreachConfig) Validate() error {
	if raw := strings.ToLower(strings.TrimSpace(o.IMMinUrgency)); raw != "" {
		switch raw {
		case "urgent", "gentle", "all":
		default:
			return fmt.Errorf("assistant.autonomy.outreach.im_min_urgency: unknown level %q (want urgent, gentle, or all)", o.IMMinUrgency)
		}
	}
	if o.QuietStartHour != nil && (*o.QuietStartHour < 0 || *o.QuietStartHour > 23) {
		return fmt.Errorf("assistant.autonomy.outreach.quiet_start_hour: %d out of range [0,23]", *o.QuietStartHour)
	}
	if o.QuietEndHour != nil && (*o.QuietEndHour < 0 || *o.QuietEndHour > 23) {
		return fmt.Errorf("assistant.autonomy.outreach.quiet_end_hour: %d out of range [0,23]", *o.QuietEndHour)
	}
	return nil
}

// AutonomyConfig is the model schedule of autonomous work: global tempo tier
// (default light = light initiative; explicit off = 0 tokens), optional 6-slot
// model pools, and per-purpose slots.
// Enabled is retained as a read-only derived field for backwards compatibility;
// legacy configs with enabled: true and no tempo map to TempoBalanced.
type AutonomyConfig struct {
	Tempo         Tempo                `yaml:"tempo,omitempty" json:"tempo,omitempty"`
	Enabled       bool                 `yaml:"enabled,omitempty" json:"enabled"`
	ModelPools    map[string]ModelPool `yaml:"model_pools,omitempty" json:"model_pools,omitempty"`
	Slots         []AutonomySlot       `yaml:"slots,omitempty" json:"slots,omitempty"`
	Outreach      OutreachConfig       `yaml:"outreach,omitempty" json:"outreach,omitempty"`
	LegacyEnabled bool                 `yaml:"-" json:"-"`
}

// EffectiveTempo resolves the active Tempo tier, mapping legacy enabled:true
// (with empty tempo) to TempoBalanced and an empty default to TempoLight.
func (a AutonomyConfig) EffectiveTempo() Tempo {
	t := Tempo(strings.ToLower(strings.TrimSpace(string(a.Tempo))))
	if t == "" {
		if a.Enabled {
			return TempoBalanced
		}
		return TempoLight
	}
	return t
}

// IsEnabled reports whether autonomous background work is active (tempo != off).
func (a AutonomyConfig) IsEnabled() bool {
	return a.EffectiveTempo() != TempoOff
}

// Normalize reconciles Tempo and legacy Enabled after unmarshaling.
func (a *AutonomyConfig) Normalize() {
	if a == nil {
		return
	}
	raw := Tempo(strings.ToLower(strings.TrimSpace(string(a.Tempo))))
	if raw == "" && a.Enabled {
		a.Tempo = TempoBalanced
		a.LegacyEnabled = true
	} else if raw == "" {
		a.Tempo = TempoLight
	} else {
		a.Tempo = raw
	}
	a.Enabled = a.Tempo != TempoOff
}

// NormalizeForModels keeps simple mode honest: a node with one registered
// model may run light-tier initiative (deterministic phrasing or the primary
// model), while balanced and abundant still need a second model so background
// work stays bounded. With no registered model only off is valid.
func (a *AutonomyConfig) NormalizeForModels(models []ModelConfig) {
	if a == nil {
		return
	}
	a.Normalize()
	if len(models) == 0 {
		a.Tempo = TempoOff
		a.Enabled = false
		return
	}
	if len(models) == 1 {
		switch a.Tempo {
		case TempoBalanced, TempoAbundant:
			a.Tempo = TempoLight
		}
		a.Enabled = a.Tempo != TempoOff
	}
}

// TempoAllows reports whether the configured tempo tier permits purpose to run
// in the background.
func (a AutonomyConfig) TempoAllows(purpose string) bool {
	t := a.EffectiveTempo()
	if t == TempoOff {
		return false
	}
	allowed := AutonomyTempoPurposes[t]
	p := strings.ToLower(strings.TrimSpace(purpose))
	for _, cand := range allowed {
		if cand == p {
			return true
		}
	}
	return false
}

// SweepInterval returns the minimum background sensory sweep cadence for the
// active tempo tier so switching tempo genuinely controls background frequency,
// not just the purpose allowlist.
func (a AutonomyConfig) SweepInterval() time.Duration {
	switch a.EffectiveTempo() {
	case TempoLight:
		return 10 * time.Minute
	case TempoBalanced:
		return 3 * time.Minute
	case TempoAbundant:
		return 90 * time.Second
	default:
		return 0
	}
}

// DailyContactBudget returns the default daily proactive outreach cap for the
// active tempo tier.
func (a AutonomyConfig) DailyContactBudget() int {
	switch a.EffectiveTempo() {
	case TempoLight:
		return 2
	case TempoBalanced:
		return 3
	case TempoAbundant:
		return 6
	default:
		return 0
	}
}

// AutonomySlot is one row of the schedule.
type AutonomySlot struct {
	Purpose          string     `yaml:"purpose" json:"purpose"`
	Model            string     `yaml:"model,omitempty" json:"model,omitempty"`
	Pool             *ModelPool `yaml:"pool,omitempty" json:"pool,omitempty"`
	Level            string     `yaml:"level" json:"level"`
	AllowedActions   []string   `yaml:"allowed_actions,omitempty" json:"allowed_actions,omitempty"`
	Bucket           string     `yaml:"bucket" json:"bucket"`
	DailyLimitTokens int64      `yaml:"daily_limit_tokens,omitempty" json:"daily_limit_tokens,omitempty"`
	ActiveHours      string     `yaml:"active_hours,omitempty" json:"active_hours,omitempty"`
}

// Validate checks tempo, model pools, and every slot against the closed sets.
func (a AutonomyConfig) Validate() error {
	if raw := Tempo(strings.ToLower(strings.TrimSpace(string(a.Tempo)))); raw != "" {
		switch raw {
		case TempoOff, TempoLight, TempoBalanced, TempoAbundant:
		default:
			return fmt.Errorf("assistant.autonomy.tempo: unknown tempo %q (want off, light, balanced, or abundant)", a.Tempo)
		}
	}
	for slotName, pool := range a.ModelPools {
		if !isKnownModelSlot(slotName) {
			return fmt.Errorf("assistant.autonomy.model_pools: unknown slot %q", slotName)
		}
		if err := pool.validate(); err != nil {
			return fmt.Errorf("assistant.autonomy.model_pools[%s]: %w", slotName, err)
		}
	}
	seen := make(map[string]bool, len(a.Slots))
	for i, s := range a.Slots {
		purpose := strings.TrimSpace(s.Purpose)
		if seen[purpose] {
			return fmt.Errorf("assistant.autonomy.slots[%d]: duplicate purpose %q", i, purpose)
		}
		seen[purpose] = true
		if err := s.validate(); err != nil {
			return fmt.Errorf("assistant.autonomy.slots[%d] (%s): %w", i, s.Purpose, err)
		}
	}
	if err := a.Outreach.Validate(); err != nil {
		return err
	}
	return nil
}

func isKnownModelSlot(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, s := range ModelSlots {
		if s == name {
			return true
		}
	}
	return false
}

func (p ModelPool) validate() error {
	if p.DailyLimitTokens < 0 {
		return fmt.Errorf("daily_limit_tokens must not be negative")
	}
	switch strings.ToLower(strings.TrimSpace(p.Strategy)) {
	case "", "priority", "weighted", "quota_aware", "capability_match":
	default:
		return fmt.Errorf("unknown pool strategy %q", p.Strategy)
	}
	return nil
}

func (s AutonomySlot) validate() error {
	purpose := strings.TrimSpace(s.Purpose)
	known := false
	for _, p := range AutonomyPurposes {
		if p == purpose {
			known = true
			break
		}
	}
	if !known {
		return fmt.Errorf("unknown purpose %q (want one of %s)", s.Purpose, strings.Join(AutonomyPurposes, ", "))
	}
	if strings.TrimSpace(s.Model) != "" && s.Pool != nil {
		return fmt.Errorf("model and pool are mutually exclusive")
	}
	if s.Pool != nil {
		if err := s.Pool.validate(); err != nil {
			return err
		}
	}
	switch strings.ToLower(strings.TrimSpace(s.Level)) {
	case "", AutonomyLevelDraft, AutonomyLevelEnqueue, AutonomyLevelExecute:
	default:
		return fmt.Errorf("unknown level %q (want %s, %s or %s; %s is derived at runtime)",
			s.Level, AutonomyLevelDraft, AutonomyLevelEnqueue, AutonomyLevelExecute, AutonomyLevelSandbox)
	}
	if !autonomyBuckets[strings.TrimSpace(s.Bucket)] {
		return fmt.Errorf("unknown bucket %q (want organize or work)", s.Bucket)
	}
	for _, action := range s.AllowedActions {
		if _, ok := defense.BuiltinActionClasses[strings.TrimSpace(action)]; !ok {
			return fmt.Errorf("allowed_actions: %q is not a registered action class", action)
		}
	}
	if s.DailyLimitTokens < 0 {
		return fmt.Errorf("daily_limit_tokens must not be negative")
	}
	// No window means always; a window that is present must parse.
	if strings.TrimSpace(s.ActiveHours) != "" {
		if _, _, ok := s.activeMinutes(); !ok {
			return fmt.Errorf("active_hours %q is not HH:MM-HH:MM", s.ActiveHours)
		}
	}
	return nil
}

// Slot returns the slot configured for a purpose.
func (a AutonomyConfig) Slot(purpose string) (AutonomySlot, bool) {
	purpose = strings.TrimSpace(purpose)
	for _, s := range a.Slots {
		if strings.TrimSpace(s.Purpose) == purpose {
			return s, true
		}
	}
	return AutonomySlot{}, false
}

// EffectiveLevel is the level a slot actually runs at. A tainted source is
// capped at sandboxed execution whatever the slot asks for; execute without
// every Grant it needs falls back to a draft. Enqueue needs no Grant of its
// own: the task pipeline applies its own authorization to what is queued.
func (s AutonomySlot) EffectiveLevel(hasGrant bool, tainted bool) string {
	level := strings.ToLower(strings.TrimSpace(s.Level))
	if level == "" || level == AutonomyLevelDraft {
		return AutonomyLevelDraft
	}
	if tainted {
		return AutonomyLevelSandbox
	}
	if level == AutonomyLevelExecute && !hasGrant {
		return AutonomyLevelDraft
	}
	return level
}

// WithinActiveHours reports whether now falls in the slot's window. A window
// whose end is before its start wraps past midnight. A slot without a window
// is always active.
func (s AutonomySlot) WithinActiveHours(now time.Time) bool {
	start, end, ok := s.activeMinutes()
	if !ok {
		return true
	}
	minute := now.Hour()*60 + now.Minute()
	if start <= end {
		return minute >= start && minute < end
	}
	return minute >= start || minute < end
}

func (s AutonomySlot) activeMinutes() (start, end int, ok bool) {
	m := activeHoursRe.FindStringSubmatch(strings.TrimSpace(s.ActiveHours))
	if m == nil {
		return 0, 0, false
	}
	return atoiMinutes(m[1], m[2]), atoiMinutes(m[3], m[4]), true
}

func atoiMinutes(hour, minute string) int {
	h, m := 0, 0
	for _, r := range hour {
		h = h*10 + int(r-'0')
	}
	for _, r := range minute {
		m = m*10 + int(r-'0')
	}
	return h*60 + m
}

// ModelKnown reports whether the slot's model reference resolves: empty or
// "primary" is the primary model; anything else must be a row of the models
// registry, by alias or by model id.
func (s AutonomySlot) ModelKnown(models []ModelConfig) bool {
	return ModelNameKnown(models, s.Model)
}

// MarshalYAML accepts legacy enabled on input but persists only the canonical tempo.
func (a AutonomyConfig) MarshalYAML() (any, error) {
	type plain AutonomyConfig
	a.Normalize()
	a.Enabled = false
	return plain(a), nil
}

// UpdateAutonomySection persists assistant.autonomy in the config file at
// path while preserving every other section and its comments: the document is
// round-tripped as a YAML node and only that one key is replaced. A missing
// file is materialized from the defaults first, as the other section updaters
// do. The schedule is validated before anything is written.
func UpdateAutonomySection(path string, a AutonomyConfig) error {
	if err := a.Validate(); err != nil {
		return err
	}
	root, top, err := loadDocForUpdate(path)
	if err != nil {
		return err
	}
	assistant, err := sectionMapping(path, top, []string{"assistant"})
	if err != nil {
		return err
	}
	var node yaml.Node
	if err := node.Encode(a); err != nil {
		return fmt.Errorf("encode autonomy config: %w", err)
	}
	for i := 0; i+1 < len(assistant.Content); i += 2 {
		if assistant.Content[i].Value == "autonomy" {
			assistant.Content[i+1] = &node
			return writeDoc(path, root)
		}
	}
	assistant.Content = append(assistant.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "autonomy"},
		&node,
	)
	return writeDoc(path, root)
}

// IsLocalModel reports whether a registered model runs on this machine
// (Ollama, a local source tag, or a loopback endpoint).
func IsLocalModel(m ModelConfig) bool {
	return isLocalModel(m)
}

// ModelNameKnown reports whether name names a registered model (by alias or
// model id) or the primary fallback. Matching is case-insensitive so config
// validation and doctor diagnostics agree.
func ModelNameKnown(models []ModelConfig, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "primary") {
		return true
	}
	for _, m := range models {
		if strings.EqualFold(strings.TrimSpace(m.Name), name) ||
			strings.EqualFold(strings.TrimSpace(m.Model), name) ||
			strings.EqualFold(strings.TrimSpace(m.Alias()), name) {
			return true
		}
	}
	return false
}

// ValidateModels rejects slot and pool references to models the registry does
// not contain, so a typo cannot silently route background work to nothing.
func (a AutonomyConfig) ValidateModels(models []ModelConfig) error {
	for slotName, pool := range a.ModelPools {
		for _, mem := range pool.Members {
			if !ModelNameKnown(models, mem.Model) {
				return fmt.Errorf("assistant.autonomy.model_pools[%s] names model %q, which is not registered", slotName, mem.Model)
			}
		}
	}
	for _, s := range a.Slots {
		if !ModelNameKnown(models, s.Model) {
			return fmt.Errorf("assistant.autonomy.slots (%s) names model %q, which is not registered", s.Purpose, s.Model)
		}
		if s.Pool != nil {
			for _, mem := range s.Pool.Members {
				if !ModelNameKnown(models, mem.Model) {
					return fmt.Errorf("assistant.autonomy.slots (%s) pool names model %q, which is not registered", s.Purpose, mem.Model)
				}
			}
		}
	}
	return nil
}

// EffectiveSlotModels resolves each semantic slot to the model the router
// picks first, following ModelRouter's priority: a slot-scoped pool, the
// global pool for the slot, an explicit slot model, then the fallback (the
// active model). An empty model in a slot never overrides the fallback.
func (a AutonomyConfig) EffectiveSlotModels(fallback string) map[string]string {
	out := make(map[string]string, len(ModelSlots))
	for _, slotName := range ModelSlots {
		var matched *AutonomySlot
		for i := range a.Slots {
			if SlotForPurpose(a.Slots[i].Purpose) == slotName {
				matched = &a.Slots[i]
				break
			}
		}
		picked := ""
		if matched != nil && matched.Pool != nil && len(matched.Pool.Members) > 0 {
			picked = strings.TrimSpace(matched.Pool.Members[0].Model)
		}
		if picked == "" {
			if p, ok := a.ModelPools[slotName]; ok && len(p.Members) > 0 {
				picked = strings.TrimSpace(p.Members[0].Model)
			}
		}
		if picked == "" && matched != nil {
			picked = strings.TrimSpace(matched.Model)
		}
		if picked == "" {
			picked = strings.TrimSpace(fallback)
		}
		out[slotName] = picked
	}
	return out
}
