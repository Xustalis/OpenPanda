// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// AutonomyCapabilities groups the 11 low-level autonomy purposes into 4
// human-understandable capability switches so users declare intent instead of
// hand-editing scheduler rows.
type AutonomyCapabilities struct {
	Sensing  bool `json:"sensing"`  // sense_summarize, speculative_prep, ephemeral_recheck
	Thinking bool `json:"thinking"` // dream, collision, curiosity, journal, weekly_review
	Sandbox  bool `json:"sandbox"`  // code_fix, campaign_pave
	Research bool `json:"research"` // research
}

// AutonomyPolicy is the high-level, human-centric autonomy policy that the
// smart synthesizer compiles into optimal low-level AutonomySlot rows.
type AutonomyPolicy struct {
	Tempo           Tempo                `json:"tempo"`
	Capabilities    AutonomyCapabilities `json:"capabilities"`
	ActiveHours     string               `json:"active_hours"`
	DailyBudgetTier string               `json:"daily_budget_tier"` // low | standard | high | custom
	DailyBudget     int64                `json:"daily_budget"`
	ModelStrategy   string               `json:"model_strategy"` // auto | local_only | custom:<name>
	ExternalActions bool                 `json:"external_actions"`
	// AutoEnqueue lets synthesized non-execute purposes enter the task queue
	// directly instead of stopping as draft-only cards. Explicit sandbox slots
	// with all Grants keep execute; missing Grants still downgrade in Executor.
	AutoEnqueue bool `json:"auto_enqueue"`
}

const (
	BudgetTierLow      = "low"
	BudgetTierStandard = "standard"
	BudgetTierHigh     = "high"
	BudgetTierCustom   = "custom"

	ModelStrategyAuto      = "auto"
	ModelStrategyLocalOnly = "local_only"
)

func budgetForTier(tier string, tempo Tempo) int64 {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case BudgetTierLow:
		return 50_000
	case BudgetTierStandard:
		return 200_000
	case BudgetTierHigh:
		return 800_000
	default:
		switch tempo {
		case TempoLight:
			return 60_000
		case TempoAbundant:
			return 600_000
		default:
			return 200_000
		}
	}
}

func tierForBudget(total int64) string {
	switch {
	case total <= 0:
		return BudgetTierStandard
	case total <= 80_000:
		return BudgetTierLow
	case total <= 350_000:
		return BudgetTierStandard
	case total >= 600_000 && total <= 1_000_000:
		return BudgetTierHigh
	default:
		return BudgetTierCustom
	}
}

func modelDisplayID(m ModelConfig) string {
	if n := strings.TrimSpace(m.Name); n != "" {
		return n
	}
	return strings.TrimSpace(m.Model)
}

func isLocalModel(m ModelConfig) bool {
	if strings.EqualFold(strings.TrimSpace(m.Provider), "ollama") || strings.EqualFold(strings.TrimSpace(m.Source), "local") {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(m.BaseURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// RecommendBackgroundModel selects the best registered model for unattended
// background work according to strategy ("auto", "local_only", or "custom:<id>").
func RecommendBackgroundModel(models []ModelConfig, strategy string) string {
	strat := strings.TrimSpace(strategy)
	if custom, ok := strings.CutPrefix(strat, "custom:"); ok {
		return strings.TrimSpace(custom)
	}
	if strat != "" && strat != ModelStrategyAuto && strat != ModelStrategyLocalOnly {
		return strat
	}
	if len(models) == 0 {
		return ""
	}
	if strat == ModelStrategyLocalOnly {
		for _, m := range models {
			if isLocalModel(m) {
				if id := modelDisplayID(m); id != "" {
					return id
				}
			}
		}
		return ""
	}

	fastHints := []string{"flash", "mini", "lite", "fast", "haiku", "speed", "nano", "small", "free"}
	bestID := ""
	bestScore := -1
	for _, m := range models {
		id := modelDisplayID(m)
		if id == "" {
			continue
		}
		score := 10
		if isLocalModel(m) {
			score += 35
		}
		low := strings.ToLower(id + " " + m.Model)
		for _, h := range fastHints {
			if strings.Contains(low, h) {
				score += 30
				break
			}
		}
		if score > bestScore {
			bestScore = score
			bestID = id
		}
	}
	return bestID
}

type purposeSpec struct {
	purpose string
	bucket  string
	weight  int64
	actions []string
	sandbox bool
}

// SynthesizeAutonomySlots compiles a high-level AutonomyPolicy into valid,
// balanced AutonomySlot rows tailored to the user's registered models and
// active Grants.
func SynthesizeAutonomySlots(policy AutonomyPolicy, models []ModelConfig, grants []string) []AutonomySlot {
	tempo := Tempo(strings.ToLower(strings.TrimSpace(string(policy.Tempo))))
	switch tempo {
	case TempoOff, TempoLight, TempoBalanced, TempoAbundant:
	default:
		tempo = TempoBalanced
	}

	var specs []purposeSpec
	if policy.Capabilities.Sensing {
		specs = append(specs,
			purposeSpec{purpose: "sense_summarize", bucket: "organize", weight: 2, actions: []string{"browser.read"}},
			purposeSpec{purpose: "speculative_prep", bucket: "work", weight: 3, actions: []string{"browser.read"}},
			purposeSpec{purpose: "ephemeral_recheck", bucket: "organize", weight: 1},
		)
	}
	if policy.Capabilities.Thinking {
		specs = append(specs,
			purposeSpec{purpose: "dream", bucket: "organize", weight: 2},
			purposeSpec{purpose: "collision", bucket: "organize", weight: 2},
			purposeSpec{purpose: "curiosity", bucket: "organize", weight: 2, actions: []string{"browser.read"}},
			purposeSpec{purpose: "journal", bucket: "organize", weight: 1},
			purposeSpec{purpose: "weekly_review", bucket: "organize", weight: 1},
		)
	}
	if policy.Capabilities.Sandbox {
		specs = append(specs,
			purposeSpec{purpose: "code_fix", bucket: "work", weight: 4, actions: []string{"fs.write.worktree", "test.run"}, sandbox: true},
			purposeSpec{purpose: "campaign_pave", bucket: "work", weight: 2},
		)
	}
	if policy.Capabilities.Research {
		specs = append(specs,
			purposeSpec{purpose: "research", bucket: "organize", weight: 3, actions: []string{"browser.read"}},
		)
	}
	if len(specs) == 0 {
		return []AutonomySlot{}
	}

	totalBudget := policy.DailyBudget
	if totalBudget <= 0 {
		totalBudget = budgetForTier(policy.DailyBudgetTier, tempo)
	}
	limits := allocateAutonomyBudget(totalBudget, specs)

	grantSet := make(map[string]bool, len(grants))
	for _, g := range grants {
		grantSet[strings.TrimSpace(g)] = true
	}

	chosenModel := RecommendBackgroundModel(models, policy.ModelStrategy)
	hours := strings.TrimSpace(policy.ActiveHours)
	if hours != "" && !activeHoursRe.MatchString(hours) {
		hours = ""
	}

	slots := make([]AutonomySlot, 0, len(specs))
	for i, sp := range specs {
		limit := limits[i]
		level := AutonomyLevelDraft
		if sp.sandbox && len(sp.actions) > 0 {
			allGranted := true
			for _, a := range sp.actions {
				if !grantSet[a] {
					allGranted = false
					break
				}
			}
			if allGranted {
				level = AutonomyLevelExecute
			}
		}
		if policy.AutoEnqueue && level == AutonomyLevelDraft {
			level = AutonomyLevelEnqueue
		}
		actions := make([]string, len(sp.actions))
		copy(actions, sp.actions)
		slots = append(slots, AutonomySlot{
			Purpose:          sp.purpose,
			Model:            chosenModel,
			Level:            level,
			AllowedActions:   actions,
			Bucket:           sp.bucket,
			DailyLimitTokens: limit,
			ActiveHours:      hours,
		})
	}
	return slots
}

// allocateAutonomyBudget spreads the total daily token budget across the
// synthesized purposes so their ceilings add up to what the user configured.
// Limits use readable 1,000-token units when possible, dropping to token
// precision for budgets too small to give every purpose a positive ceiling.
// Zero means "uncapped" in BudgetManager, so every purpose gets at least one
// unit whenever the total allows it.
func allocateAutonomyBudget(total int64, specs []purposeSpec) []int64 {
	limits := make([]int64, len(specs))
	if len(specs) == 0 || total <= 0 {
		return limits
	}
	unit := int64(1000)
	if total < int64(len(specs))*unit || total%unit != 0 {
		unit = 1
	}
	totalUnits := total / unit
	if totalUnits <= 0 {
		return limits
	}
	var totalWeight int64
	for _, sp := range specs {
		totalWeight += sp.weight
	}
	if totalWeight <= 0 {
		return limits
	}
	if totalUnits >= int64(len(specs)) {
		for i := range limits {
			limits[i] = 1
		}
		totalUnits -= int64(len(specs))
	}
	extra := make([]int64, len(specs))
	remainders := make([]float64, len(specs))
	var assigned int64
	for i, sp := range specs {
		exact := float64(totalUnits) * float64(sp.weight) / float64(totalWeight)
		whole := int64(exact)
		extra[i] = whole
		remainders[i] = exact - float64(whole)
		assigned += whole
	}
	for left := totalUnits - assigned; left > 0; left-- {
		best := -1
		for i := range specs {
			if remainders[i] < 0 {
				continue
			}
			if best == -1 || remainders[i] > remainders[best] {
				best = i
			}
		}
		if best == -1 {
			break
		}
		extra[best]++
		remainders[best] = -1
	}
	for i := range limits {
		limits[i] = (limits[i] + extra[i]) * unit
	}
	return limits
}

// DefaultCapabilitiesForTempo returns smart default capability groups when no
// explicit slots have been configured yet.
func DefaultCapabilitiesForTempo(tempo Tempo) AutonomyCapabilities {
	switch tempo {
	case TempoLight:
		return AutonomyCapabilities{Sensing: true}
	case TempoBalanced:
		return AutonomyCapabilities{Sensing: true, Thinking: true, Research: true}
	case TempoAbundant:
		return AutonomyCapabilities{Sensing: true, Thinking: true, Sandbox: true, Research: true}
	default:
		return AutonomyCapabilities{Sensing: true, Thinking: true}
	}
}

// InferAutonomyPolicy reconstructs the high-level AutonomyPolicy from an
// existing AutonomyConfig so legacy or manually edited schedules stay coherent.
func InferAutonomyPolicy(cfg AutonomyConfig, models []ModelConfig) AutonomyPolicy {
	tempo := cfg.EffectiveTempo()
	pol := AutonomyPolicy{
		Tempo:           tempo,
		ModelStrategy:   ModelStrategyAuto,
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     budgetForTier(BudgetTierStandard, tempo),
	}
	if len(cfg.Slots) == 0 {
		pol.Capabilities = DefaultCapabilitiesForTempo(tempo)
		pol.DailyBudgetTier = tierForBudget(pol.DailyBudget)
		return pol
	}

	var totalBudget int64
	hoursCount := map[string]int{}
	modelCount := map[string]int{}
	externalActions := map[string]bool{
		"mail.send": true, "money.pay": true, "social.post": true,
		"browser.submit": true, "fs.delete": true, "desktop.control": true,
	}

	for _, s := range cfg.Slots {
		switch strings.ToLower(strings.TrimSpace(s.Purpose)) {
		case "sense_summarize", "speculative_prep", "ephemeral_recheck":
			pol.Capabilities.Sensing = true
		case "dream", "collision", "curiosity", "journal", "weekly_review":
			pol.Capabilities.Thinking = true
		case "code_fix", "campaign_pave":
			pol.Capabilities.Sandbox = true
		case "research":
			pol.Capabilities.Research = true
		}
		if s.DailyLimitTokens > 0 {
			totalBudget += s.DailyLimitTokens
		}
		if h := strings.TrimSpace(s.ActiveHours); h != "" {
			hoursCount[h]++
		}
		if m := strings.TrimSpace(s.Model); m != "" {
			modelCount[m]++
		}
		for _, a := range s.AllowedActions {
			if externalActions[strings.TrimSpace(a)] {
				pol.ExternalActions = true
			}
		}
		if strings.EqualFold(strings.TrimSpace(s.Level), AutonomyLevelEnqueue) {
			pol.AutoEnqueue = true
		}
	}

	if totalBudget > 0 {
		pol.DailyBudget = totalBudget
		pol.DailyBudgetTier = tierForBudget(totalBudget)
	}
	bestHours, bestHoursN := "", 0
	for h, n := range hoursCount {
		if n > bestHoursN {
			bestHours, bestHoursN = h, n
		}
	}
	pol.ActiveHours = bestHours

	bestModel, bestModelN := "", 0
	for m, n := range modelCount {
		if n > bestModelN {
			bestModel, bestModelN = m, n
		}
	}
	recAuto := RecommendBackgroundModel(models, ModelStrategyAuto)
	recLocal := RecommendBackgroundModel(models, ModelStrategyLocalOnly)
	switch {
	case bestModel == "" || bestModel == recAuto:
		pol.ModelStrategy = ModelStrategyAuto
	case recLocal != "" && bestModel == recLocal:
		pol.ModelStrategy = ModelStrategyLocalOnly
	default:
		pol.ModelStrategy = "custom:" + bestModel
	}
	return pol
}

// LocalOnlyMissingModel reports whether policy requires local-only models but
// no local/Ollama/loopback model exists in models.
func LocalOnlyMissingModel(policy AutonomyPolicy, models []ModelConfig) bool {
	return strings.EqualFold(strings.TrimSpace(policy.ModelStrategy), ModelStrategyLocalOnly) &&
		RecommendBackgroundModel(models, ModelStrategyLocalOnly) == ""
}

// SummarizeAutonomyPolicy returns 3 concise human-readable lines explaining
// what the current autonomy setup will and will not do.
func SummarizeAutonomyPolicy(policy AutonomyPolicy, slots []AutonomySlot, grants []string, models []ModelConfig, locale string) []string {
	zh := strings.HasPrefix(strings.ToLower(strings.TrimSpace(locale)), "zh")
	if policy.Tempo == TempoOff {
		if zh {
			return []string{
				"自主工作已关闭：后台 0 次模型调用、0 Token 消耗，仅响应你的主动对话。",
				"选择上方「轻度 / 均衡 / 充裕」或直接用一句话描述需求，系统会自动配好全部参数。",
			}
		}
		return []string{
			"Autonomous work is off: 0 background model calls and 0 token spend.",
			"Pick a cadence above or describe what you want in plain language to auto-configure.",
		}
	}

	chosenModel := RecommendBackgroundModel(models, policy.ModelStrategy)
	if chosenModel == "" {
		if zh {
			chosenModel = "主力模型"
		} else {
			chosenModel = "primary model"
		}
	}
	hoursDesc := strings.TrimSpace(policy.ActiveHours)
	if hoursDesc == "" {
		if zh {
			hoursDesc = "全天"
		} else {
			hoursDesc = "all day"
		}
	}
	budget := policy.DailyBudget
	if budget <= 0 {
		budget = budgetForTier(policy.DailyBudgetTier, policy.Tempo)
	}

	grantSet := make(map[string]bool, len(grants))
	for _, g := range grants {
		grantSet[strings.TrimSpace(g)] = true
	}

	var enabledCaps []string
	var blockedCaps []string
	tempoAllows := func(purposes ...string) bool {
		allowed := AutonomyTempoPurposes[policy.Tempo]
		if len(allowed) == 0 {
			return false
		}
		for _, p := range purposes {
			for _, a := range allowed {
				if a == p {
					return true
				}
			}
		}
		return false
	}
	if zh {
		if policy.Capabilities.Sensing {
			if tempoAllows("speculative_prep", "sense_summarize", "ephemeral_recheck") {
				enabledCaps = append(enabledCaps, "感知与行前准备")
			} else {
				blockedCaps = append(blockedCaps, "感知与行前准备（当前节奏暂停）")
			}
		}
		if policy.Capabilities.Thinking {
			if tempoAllows("dream", "collision", "journal", "curiosity", "weekly_review") {
				enabledCaps = append(enabledCaps, "记忆整合与发散思考")
			} else {
				blockedCaps = append(blockedCaps, "记忆整合与发散思考（需均衡档或以上）")
			}
		}
		if policy.Capabilities.Research {
			if tempoAllows("research") {
				enabledCaps = append(enabledCaps, "主动调研")
			} else {
				blockedCaps = append(blockedCaps, "主动调研（需均衡档或以上）")
			}
		}
		if policy.Capabilities.Sandbox {
			if !tempoAllows("code_fix", "campaign_pave") {
				blockedCaps = append(blockedCaps, "隔离区修代码（需充裕档）")
			} else if grantSet["fs.write.worktree"] && grantSet["test.run"] {
				enabledCaps = append(enabledCaps, "隔离区修代码与跑测试（可执行）")
			} else {
				enabledCaps = append(enabledCaps, "隔离区修代码（缺授权，仅出草稿）")
			}
		}
		capLine := "当前未开启任何后台能力。"
		if len(enabledCaps) > 0 {
			capLine = "已开启：" + strings.Join(enabledCaps, "、") + "。"
		}
		if len(blockedCaps) > 0 {
			capLine += " 受档位限制暂未生效：" + strings.Join(blockedCaps, "、") + "。"
		}
		line1 := fmt.Sprintf("运行节奏：%s，每 %v 扫描一次；活跃时段 %s；日预算约 %s Token；后台模型：%s。",
			tempoLabelZH(policy.Tempo), policy.Tempo.sweepIntervalDesc(), hoursDesc, formatTokensZH(budget), chosenModel)
		line3 := "安全护栏：默认禁止对外动作（发邮件、提交网页、付款、发动态、删除文件），所有草稿均需你确认。"
		if policy.ExternalActions {
			line3 = "提示：底层槽位包含对外动作类，仍受显式 Grant 授权内核约束。"
		}
		return []string{line1, capLine, line3}
	}

	if policy.Capabilities.Sensing {
		if tempoAllows("speculative_prep", "sense_summarize", "ephemeral_recheck") {
			enabledCaps = append(enabledCaps, "Sensing & prep")
		} else {
			blockedCaps = append(blockedCaps, "Sensing & prep (paused by cadence)")
		}
	}
	if policy.Capabilities.Thinking {
		if tempoAllows("dream", "collision", "journal", "curiosity", "weekly_review") {
			enabledCaps = append(enabledCaps, "Memory & divergent thinking")
		} else {
			blockedCaps = append(blockedCaps, "Memory & divergent thinking (needs Balanced)")
		}
	}
	if policy.Capabilities.Research {
		if tempoAllows("research") {
			enabledCaps = append(enabledCaps, "Proactive research")
		} else {
			blockedCaps = append(blockedCaps, "Proactive research (needs Balanced)")
		}
	}
	if policy.Capabilities.Sandbox {
		if !tempoAllows("code_fix", "campaign_pave") {
			blockedCaps = append(blockedCaps, "Isolated code fix (needs Abundant)")
		} else if grantSet["fs.write.worktree"] && grantSet["test.run"] {
			enabledCaps = append(enabledCaps, "Isolated code fix & tests (execute)")
		} else {
			enabledCaps = append(enabledCaps, "Isolated code fix (draft until granted)")
		}
	}
	capLine := "No background capabilities enabled."
	if len(enabledCaps) > 0 {
		capLine = "Active capabilities: " + strings.Join(enabledCaps, ", ") + "."
	}
	if len(blockedCaps) > 0 {
		capLine += " Paused by cadence: " + strings.Join(blockedCaps, ", ") + "."
	}
	line1 := fmt.Sprintf("Cadence: %s (%v); active hours: %s; daily budget: %dk tokens; model: %s.",
		policy.Tempo, policy.Tempo.sweepIntervalDesc(), hoursDesc, budget/1000, chosenModel)
	line3 := "Guardrails: external actions (email, web submit, payment, posting, file deletion) are blocked by default."
	return []string{line1, capLine, line3}
}

func (t Tempo) sweepIntervalDesc() string {
	return (AutonomyConfig{Tempo: t}).SweepInterval().String()
}

func tempoLabelZH(t Tempo) string {
	switch t {
	case TempoLight:
		return "轻度"
	case TempoBalanced:
		return "均衡"
	case TempoAbundant:
		return "充裕"
	default:
		return "关闭"
	}
}

func formatTokensZH(n int64) string {
	if n >= 10_000 && n%10_000 == 0 {
		return fmt.Sprintf("%d万", n/10_000)
	}
	if n >= 10_000 {
		return fmt.Sprintf("%.1f万", float64(n)/10_000)
	}
	return fmt.Sprintf("%d", n)
}

var (
	nlExplicitHoursRe = regexp.MustCompile(`([01]?\d|2[0-3]):([0-5]\d)\s*[-~到至]\s*([01]?\d|2[0-3]):([0-5]\d)`)
	nlCNHourRangeRe   = regexp.MustCompile(`(早[上晨]?|上午|晚[上间]?|下午|凌晨|中午)?\s*(\d{1,2})\s*[点时]\s*[-~到至]\s*(早[上晨]?|上午|晚[上间]?|下午|凌晨|中午)?\s*(\d{1,2})\s*[点时]`)
	nlQuietAfterRe    = regexp.MustCompile(`(晚[上间]?|夜里)?\s*(\d{1,2})\s*[点时](?:以?后|之后).{0,8}(?:别|不|停|勿|静音|安静)`)
	nlBudgetWanRe     = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*万\s*(?:token|tokens|字)?`)
	nlBudgetKRe       = regexp.MustCompile(`(\d+)\s*[kK]\s*(?:token|tokens)?`)
	nlBudgetRawRe     = regexp.MustCompile(`(\d{4,7})\s*(?:token|tokens)`)
)

// InterpretAutonomyNL deterministically parses a Chinese or English sentence
// into an updated AutonomyPolicy and a list of human-readable change notes.
func InterpretAutonomyNL(base AutonomyPolicy, raw string, models []ModelConfig) (AutonomyPolicy, []string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return base, []string{}
	}
	low := strings.ToLower(text)
	next := base
	var changes []string

	// 1. Tempo / on-off
	explicitOff := false
	switch {
	case containsAny(low, "关闭自主", "关掉自主", "完全关闭", "全部关闭", "turn off autonomy", "disable autonomy"):
		next.Tempo = TempoOff
		explicitOff = true
		changes = append(changes, "全局自主节奏 → 关闭（0 Token）")
	case containsAny(low, "充裕", "深度探索", "积极", "abundant"):
		next.Tempo = TempoAbundant
		changes = append(changes, "全局自主节奏 → 充裕（高频意识流与深度探索）")
	case containsAny(low, "均衡", "balanced"):
		next.Tempo = TempoBalanced
		changes = append(changes, "全局自主节奏 → 均衡")
	case containsAny(low, "轻度", "轻量", "低频", "light"):
		next.Tempo = TempoLight
		changes = append(changes, "全局自主节奏 → 轻度")
	default:
		if next.Tempo == TempoOff && nlHasPositiveEnable(text) {
			next.Tempo = TempoBalanced
			changes = append(changes, "全局自主节奏 → 均衡（自动启用）")
		}
	}

	// 2. Active hours / quiet hours
	if containsAny(low, "全天", "24小时", "24 小时", "all day", "anytime") {
		next.ActiveHours = ""
		changes = append(changes, "活跃时段 → 全天")
	} else if m := nlExplicitHoursRe.FindStringSubmatch(text); m != nil {
		h1, _ := strconv.Atoi(m[1])
		m1, _ := strconv.Atoi(m[2])
		h2, _ := strconv.Atoi(m[3])
		m2, _ := strconv.Atoi(m[4])
		next.ActiveHours = fmt.Sprintf("%02d:%02d-%02d:%02d", h1, m1, h2, m2)
		changes = append(changes, "活跃时段 → "+next.ActiveHours)
	} else if m := nlCNHourRangeRe.FindStringSubmatch(text); m != nil {
		if h1, h2, ok := parseCNHourRange(m[1], m[2], m[3], m[4]); ok {
			next.ActiveHours = fmt.Sprintf("%02d:00-%02d:00", h1, h2)
			changes = append(changes, "活跃时段 → "+next.ActiveHours)
		}
	} else if m := nlENHourRangeRe.FindStringSubmatch(low); m != nil {
		h1 := parse12Or24Hour(m[1], m[2])
		h2 := parse12Or24Hour(m[3], m[4])
		if h1 >= 0 && h1 <= 23 && h2 >= 0 && h2 <= 23 {
			next.ActiveHours = fmt.Sprintf("%02d:00-%02d:00", h1, h2)
			changes = append(changes, "活跃时段 → "+next.ActiveHours)
		}
	} else if m := nlQuietAfterRe.FindStringSubmatch(text); m != nil {
		endH := parseCNHour(m[1], m[2])
		if endH >= 0 && endH <= 23 {
			startH := 8
			if next.ActiveHours != "" && len(next.ActiveHours) >= 2 {
				if parsed, err := strconv.Atoi(next.ActiveHours[:2]); err == nil && parsed >= 0 && parsed <= 23 {
					startH = parsed
				}
			}
			next.ActiveHours = fmt.Sprintf("%02d:00-%02d:00", startH, endH)
			changes = append(changes, "活跃时段 → "+next.ActiveHours+"（其余时段静默）")
		}
	}

	// 3. Daily token budget
	if m := nlBudgetWanRe.FindStringSubmatch(low); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > 0 {
			next.DailyBudget = int64(v * 10_000)
			next.DailyBudgetTier = tierForBudget(next.DailyBudget)
			changes = append(changes, "每日后台预算 → "+formatTokensZH(next.DailyBudget)+" Token")
		}
	} else if m := nlBudgetKRe.FindStringSubmatch(low); m != nil {
		if v, err := strconv.ParseInt(m[1], 10, 64); err == nil && v > 0 {
			next.DailyBudget = v * 1000
			next.DailyBudgetTier = tierForBudget(next.DailyBudget)
			changes = append(changes, "每日后台预算 → "+formatTokensZH(next.DailyBudget)+" Token")
		}
	} else if m := nlBudgetRawRe.FindStringSubmatch(low); m != nil {
		if v, err := strconv.ParseInt(m[1], 10, 64); err == nil && v > 0 {
			next.DailyBudget = v
			next.DailyBudgetTier = tierForBudget(next.DailyBudget)
			changes = append(changes, "每日后台预算 → "+formatTokensZH(next.DailyBudget)+" Token")
		}
	} else if containsAny(low, "省流", "省钱", "低预算", "low budget") {
		next.DailyBudgetTier = BudgetTierLow
		next.DailyBudget = budgetForTier(BudgetTierLow, next.Tempo)
		changes = append(changes, "每日后台预算 → 省流（5万 Token）")
	}

	// 4. Capabilities (split clauses on punctuation AND contrastive conjunctions
	// so "允许修代码但别发邮件" or "allow thinking but disable code fix" never
	// applies negation to the preceding positive clause).
	clauses := nlClauseSplitRe.Split(text, -1)
	capabilityEnabled := false
	localOnly := false
	rejectLocal := false
	autoStrategy := false
	rejectAuto := false
	for _, cl := range clauses {
		clLow := strings.ToLower(strings.TrimSpace(cl))
		if clLow == "" {
			continue
		}
		neg := nlClauseNegated(clLow)
		pos := !neg && (containsAny(clLow, "允许", "开启", "打开", "启用", "可以", "帮我", "支持", "可跑", "可修", "可执行", "可做", "可进行", "能用", "能跑", "能修", "能执行", "能做", "allow", "enable", "turn on") ||
			(!strings.HasPrefix(clLow, "可能") && strings.HasPrefix(clLow, "可")))

		if containsAny(clLow, "发散", "好奇", "碰撞", "记忆", "日记", "thinking", "curiosity", "dream") {
			if neg {
				next.Capabilities.Thinking = false
				changes = append(changes, "记忆整合与发散思考 → 关闭")
			} else if pos {
				next.Capabilities.Thinking = true
				capabilityEnabled = true
				changes = append(changes, "记忆整合与发散思考 → 开启")
			}
		}
		if containsAny(clLow, "感知", "摘要", "行前", "日程准备", "sensing") {
			if neg {
				next.Capabilities.Sensing = false
				changes = append(changes, "感知与行前准备 → 关闭")
			} else if pos {
				next.Capabilities.Sensing = true
				capabilityEnabled = true
				changes = append(changes, "感知与行前准备 → 开启")
			}
		}
		if containsAny(clLow, "修代码", "代码", "跑测试", "测试", "沙箱", "隔离区", "code", "test", "sandbox") {
			if neg {
				next.Capabilities.Sandbox = false
				changes = append(changes, "隔离区实干（修代码/跑测试） → 关闭")
			} else if pos {
				next.Capabilities.Sandbox = true
				capabilityEnabled = true
				changes = append(changes, "隔离区实干（修代码/跑测试） → 开启")
			}
		}
		if containsAny(clLow, "调研", "研究", "research") {
			if neg {
				next.Capabilities.Research = false
				changes = append(changes, "主动调研 → 关闭")
			} else if pos {
				next.Capabilities.Research = true
				capabilityEnabled = true
				changes = append(changes, "主动调研 → 开启")
			}
		}
		if neg && containsAny(clLow, "邮件", "对外", "提交网页", "付款", "发帖", "发动态", "删文件", "email", "external", "submit", "pay") {
			next.ExternalActions = false
			changes = append(changes, "安全护栏 → 已锁定禁止对外动作")
		}
		if containsAny(clLow, "仅本地", "本地模型", "只用本地", "local only", "ollama") {
			if neg {
				rejectLocal = true
			} else {
				localOnly = true
			}
		}
		if containsAny(clLow, "自动选", "自动路由", "最便宜", "最快模型", "auto model") {
			if neg {
				rejectAuto = true
			} else {
				autoStrategy = true
			}
		}
	}

	// Enabling a capability while autonomy is off should turn the cadence on:
	// otherwise a preview that visibly enables sandbox/testing/thinking would
	// still save with tempo=off and do nothing. An explicit "关闭自主" always
	// wins, and a zero-model node stays off until a model is registered.
	baseTempo := Tempo(strings.ToLower(strings.TrimSpace(string(base.Tempo))))
	if !explicitOff && (baseTempo == TempoOff || baseTempo == "") && next.Tempo == TempoOff && capabilityEnabled {
		switch {
		case len(models) == 1:
			next.Tempo = TempoLight
			changes = append([]string{"全局自主节奏 → 轻度（自动启用）"}, changes...)
		case len(models) > 1:
			next.Tempo = TempoBalanced
			changes = append([]string{"全局自主节奏 → 均衡（自动启用）"}, changes...)
		}
	}

	// 5. Model strategy
	switch {
	case localOnly && !rejectLocal:
		next.ModelStrategy = ModelStrategyLocalOnly
		changes = append(changes, "后台模型策略 → 仅使用本地模型")
	case rejectLocal || (autoStrategy && !rejectAuto):
		next.ModelStrategy = ModelStrategyAuto
		changes = append(changes, "后台模型策略 → 自动选择最合适的快/廉价模型")
	case !rejectAuto:
		for _, m := range models {
			id := modelDisplayID(m)
			if id == "" || !strings.Contains(low, strings.ToLower(id)) {
				continue
			}
			negated := false
			for _, cl := range clauses {
				clLow := strings.ToLower(strings.TrimSpace(cl))
				if clLow != "" && strings.Contains(clLow, strings.ToLower(id)) && nlClauseNegated(clLow) {
					negated = true
					break
				}
			}
			if negated {
				continue
			}
			next.ModelStrategy = "custom:" + id
			changes = append(changes, "后台模型策略 → 指定 "+id)
			break
		}
	}

	return next, dedupeStrings(changes)
}

var (
	nlClauseSplitRe = regexp.MustCompile(`[，,。；;、\n]+|(?:\s*(?:但是|不过|但|而)\s*)|(?i:\s+\b(?:but|except|however)\b\s+)`)
	nlWordNoRe      = regexp.MustCompile(`\bno\s+`)
	nlENHourRangeRe = regexp.MustCompile(`(?i)\b(\d{1,2})\s*(am|pm)?\s*(?:to|-|–)\s*(\d{1,2})\s*(am|pm)\b`)
)

// parseCNHour resolves a Chinese clock time such as "晚上11点" or "早上7点"
// into a 0-23 hour. Midnight expressed as 晚上12点 / 凌晨12点 / 24点 maps to 0.
func parseCNHour(prefix, numStr string) int {
	h, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || h < 0 || h > 24 {
		return -1
	}
	if h == 24 {
		h = 0
	}
	p := strings.TrimSpace(prefix)
	if p == "" {
		return h
	}
	late := strings.Contains(p, "下午") || strings.Contains(p, "晚") || strings.Contains(p, "夜")
	midnight := strings.Contains(p, "晚") || strings.Contains(p, "夜")
	noon := strings.Contains(p, "中午")
	dawn := strings.Contains(p, "凌晨")
	switch {
	case h == 12 && midnight:
		return 0
	case (late || noon) && h < 12:
		return h + 12
	case dawn && h == 12:
		return 0
	default:
		return h
	}
}

// parseCNHourRange resolves a Chinese range such as "下午2点到5点" or
// "晚上11点到1点". When the end has no prefix it inherits the start's day-part
// with a rollover heuristic, so 下午2点到5点 becomes 14:00-17:00 while
// 晚上11点到1点 becomes 23:00-01:00.
func parseCNHourRange(prefix1, hour1, prefix2, hour2 string) (int, int, bool) {
	h1 := parseCNHour(prefix1, hour1)
	if h1 < 0 || h1 > 23 {
		return 0, 0, false
	}
	var h2 int
	if strings.TrimSpace(prefix2) != "" {
		h2 = parseCNHour(prefix2, hour2)
	} else {
		p1 := strings.TrimSpace(prefix1)
		raw1, _ := strconv.Atoi(strings.TrimSpace(hour1))
		raw2, _ := strconv.Atoi(strings.TrimSpace(hour2))
		evening := strings.Contains(p1, "晚") || strings.Contains(p1, "夜")
		afternoon := strings.Contains(p1, "下午") || strings.Contains(p1, "中午")
		morning := strings.Contains(p1, "上午") || strings.Contains(p1, "早上")
		switch {
		case evening && raw2 <= raw1:
			if raw2 == 12 {
				h2 = 0
			} else {
				h2 = raw2
			}
		case evening || afternoon:
			h2 = parseCNHour(p1, hour2)
		case morning && raw2 < raw1:
			h2 = parseCNHour(p1, hour2)
			if h2 >= 0 && h2 < 12 {
				h2 += 12
			}
		default:
			h2 = parseCNHour("", hour2)
		}
	}
	if h2 < 0 || h2 > 23 {
		return 0, 0, false
	}
	return h1, h2, true
}

// nlHasPositiveEnable reports whether any non-negated clause asks to turn
// something on, so "don't allow tests" never auto-enables autonomy.
func nlHasPositiveEnable(text string) bool {
	for _, cl := range nlClauseSplitRe.Split(text, -1) {
		clLow := strings.ToLower(strings.TrimSpace(cl))
		if clLow == "" || nlClauseNegated(clLow) {
			continue
		}
		if containsAny(clLow, "开启", "允许", "打开", "启用", "enable", "allow") {
			return true
		}
	}
	return false
}

func nlClauseNegated(clLow string) bool {
	// Strip benign compounds containing "别" ("特别"/"区别"/"分别") and require
	// a word boundary before English "no " so phrases like "特别想开启调研" or
	// "piano " never flip into negation.
	negCheck := strings.NewReplacer("特别", "", "区别", "", "分别", "", "识别", "", "类别", "", "级别", "").Replace(clLow)
	return containsAny(negCheck, "别", "不要", "不能", "不可以", "不可", "不用", "无需", "勿", "禁止", "关闭", "关掉", "停用", "不许", "禁用", "don't", "disable", "block", "never") ||
		nlWordNoRe.MatchString(clLow)
}

func parse12Or24Hour(numStr, ampm string) int {
	h, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil {
		return -1
	}
	ap := strings.ToLower(strings.TrimSpace(ampm))
	if ap == "pm" && h >= 1 && h <= 11 {
		h += 12
	} else if ap == "am" && h == 12 {
		h = 0
	}
	return h
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
