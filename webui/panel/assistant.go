// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/work"
)

func (h *handler) calendarsDir() string {
	if h.cfgMu != nil {
		h.cfgMu.RLock()
		defer h.cfgMu.RUnlock()
	}
	if h.cfg != nil && strings.TrimSpace(h.cfg.Storage.DBPath) != "" {
		return filepath.Join(filepath.Dir(h.cfg.Storage.DBPath), "calendars")
	}
	return ""
}

func (h *handler) memoryRoot() string {
	var memPath string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			memPath = strings.TrimSpace(c.Storage.MemoryPath)
		}
	})
	if memPath != "" {
		return memPath
	}
	return filepath.Join(".", "memory")
}

func (h *handler) vaultRoot() string {
	if h.cfgMu != nil {
		h.cfgMu.RLock()
		defer h.cfgMu.RUnlock()
	}
	if h.cfg != nil && strings.TrimSpace(h.cfg.Storage.MemoryPath) != "" {
		return filepath.Join(filepath.Dir(h.cfg.Storage.MemoryPath), "vault")
	}
	return filepath.Join(".", "vault")
}

func (h *handler) sharedSecret() string {
	var secret string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			secret = strings.TrimSpace(c.Network.SharedSecret)
		}
	})
	return secret
}

func (h *handler) localNodeName() string {
	var name string
	h.readCfg(func(c *config.Config) {
		if c != nil {
			name = strings.TrimSpace(c.Node.Name)
		}
	})
	return name
}

func (h *handler) vaultMounts() []memory.VaultMount {
	var mounts []memory.VaultMount
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		for _, vm := range c.Assistant.VaultMounts {
			if strings.TrimSpace(vm.Path) != "" {
				mounts = append(mounts, memory.VaultMount{
					Path:  vm.Path,
					Mode:  vm.Mode,
					Label: vm.Label,
					Sync:  vm.Sync,
				})
			}
		}
	})
	return mounts
}

func (h *handler) brainLoopConfig() core.BrainLeaseLoopConfig {
	cfg := core.BrainLeaseLoopConfig{
		NodeName:         h.localNodeName(),
		OfflineThreshold: core.DefaultBrainOfflineAfter,
		VaultRoot:        h.vaultRoot(),
		VaultMounts:      h.vaultMounts(),
		SharedSecret:     h.sharedSecret(),
	}
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		for _, p := range c.Assistant.EffectiveBrainPeers() {
			cfg.PeerTargets = append(cfg.PeerTargets, core.BrainPeerTarget{
				Name:  p.Name,
				URL:   p.URL,
				Token: p.Token,
			})
		}
	})
	return cfg
}

// assistantPulse serves GET /api/assistant/pulse — the unified Today's Pulse
// snapshot embedded natively into the Assistant-First primary view.
func (h *handler) assistantPulse(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	now := time.Now()
	loop := proactive.NewLoopStore(h.db)
	paused, _ := loop.IsGlobalPaused(ctx)
	cards, _ := loop.ListPendingCards(ctx, 12)
	if cards == nil {
		cards = []proactive.ProactiveCard{}
	}
	resolvedCards, _ := loop.ListResolvedCards(ctx, 10)
	if resolvedCards == nil {
		resolvedCards = []proactive.ProactiveCard{}
	}

	intents, _ := intent.NewStore(h.db).List(ctx, "", 20)
	if intents == nil {
		intents = []intent.Intent{}
	}
	var campaignTitles []string
	for _, it := range intents {
		if it.Kind == intent.KindCampaign && (it.Status == intent.StatusActive || it.Status == intent.StatusAdvancing || it.Status == intent.StatusReviewDue) {
			campaignTitles = append(campaignTitles, it.Title)
		}
	}

	twin := cognition.NewTwinStore(h.db)
	rhythm, _ := twin.GetEnergyRhythm(ctx)
	calEvents := proactive.LoadLocalCalendarEvents(h.calendarsDir())
	schedule := proactive.BuildDailySchedule(now, calEvents, rhythm, campaignTitles)
	if schedule == nil {
		schedule = []proactive.ScheduleBlock{}
	}

	lt := memory.NewLongTermStore(h.db)
	captures, _ := lt.RecentEpisodes(ctx, 8)
	if captures == nil {
		captures = []memory.Episode{}
	}

	var pulseAuto config.AutonomyConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			pulseAuto = c.Assistant.Autonomy
		}
	})
	bm := proactive.NewBudgetManagerForAutonomy(h.db, pulseAuto)
	orgSt, _ := bm.Status(ctx, proactive.BucketOrganize)
	workSt, _ := bm.Status(ctx, proactive.BucketWork)

	egress, _ := security.NewEgressLedger(h.db).SummaryLastDays(ctx, 30)
	if egress == nil {
		egress = []security.EgressProviderSummary{}
	}

	emotions, _ := innerlife.NewStore(h.db).Snapshot(ctx)
	if emotions == nil {
		emotions = []innerlife.EmotionLevel{}
	}

	weekly, _ := proactive.BuildWeeklyReview(ctx, h.db, now)
	lease, leaseOK, _ := core.NewBrainLeaseManager(h.db).Status(ctx)
	personality, _ := twin.GetPersonalitySliders(ctx)
	commitments, _ := defense.NewCommitmentLedger(h.db).ListOpen(ctx, 15)
	if commitments == nil {
		commitments = []defense.Commitment{}
	}
	var prefConflicts []memory.PreferenceConflict
	if pcs, perr := memory.NewPreferenceEngine(h.db).ListPendingConflicts(ctx, 20); perr == nil && pcs != nil {
		prefConflicts = pcs
	}
	if prefConflicts == nil {
		prefConflicts = []memory.PreferenceConflict{}
	}
	var colliderProps []memory.ColliderProposal
	if cols, cerr := memory.NewCollider(h.db, memory.NewUnresolvedStore(h.memoryRoot()), nil, memory.ColliderOptions{}).ListProposals(ctx, 12); cerr == nil && cols != nil {
		colliderProps = cols
	}
	if colliderProps == nil {
		colliderProps = []memory.ColliderProposal{}
	}
	var pendingSubplans []core.SubPlanProposal
	if sps, serr := core.NewSubPlanStore(h.db).ListPending(ctx, ""); serr == nil && sps != nil {
		pendingSubplans = sps
	}
	if pendingSubplans == nil {
		pendingSubplans = []core.SubPlanProposal{}
	}
	var weeklyNotice string
	_ = h.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'collider.weekly_notice'`).Scan(&weeklyNotice)
	var mindStage string
	var mindTurns int
	if mindSnap, merr := innerlife.NewEvolver(h.db, memory.NewVault(h.vaultRoot())).Snapshot(ctx); merr == nil {
		mindStage = string(mindSnap.Stage)
		mindTurns = mindSnap.TurnCount
	}
	routingStats := loadAgentRoutingStats(ctx, h.db)
	dueReminders := loadDueReminders(ctx, h.db)
	dueTodos := loadDueTodos(ctx, h.db)
	decSummary := decisionCalibrationSummary(ctx, h.db)

	writeJSON(w, map[string]any{
		"paused":               paused,
		"cards":                cards,
		"resolved_cards":       resolvedCards,
		"intents":              intents,
		"commitments":          commitments,
		"schedule":             schedule,
		"recent_captures":      captures,
		"budgets":              []proactive.BucketStatus{orgSt, workSt},
		"egress_summary":       egress,
		"innerlife":            emotions,
		"personality":          personality,
		"weekly_review":        weekly,
		"weekly_notice":        weeklyNotice,
		"brain_lease":          lease,
		"brain_initialized":    leaseOK,
		"preference_conflicts": prefConflicts,
		"collider_proposals":   colliderProps,
		"subplans":             pendingSubplans,
		"reminders":            dueReminders,
		"todos":                dueTodos,
		"relationship_stage":   mindStage,
		"turn_count":           mindTurns,
		"decision_calibration": decSummary,
		"agent_routing_stats":  routingStats,
	})
}

// autonomySlotView is one row of the schedule as the console sees it: what is
// configured, what it will actually run at, and which Grants it is missing.
type autonomySlotView struct {
	Pool             *config.ModelPool `json:"pool,omitempty"`
	Purpose          string            `json:"purpose"`
	Model            string            `json:"model"`
	Level            string            `json:"level"`
	AllowedActions   []string          `json:"allowed_actions"`
	Bucket           string            `json:"bucket"`
	DailyLimitTokens int64             `json:"daily_limit_tokens"`
	ActiveHours      string            `json:"active_hours"`
	EffectiveLevel   string            `json:"effective_level"`
	MissingGrants    []string          `json:"missing_grants"`
}

// autonomyPayload renders the schedule with the vocabulary the form needs:
// the purposes, levels, buckets and action classes a slot may name, the
// models the registry has, and the Grants in force. The effective level is
// computed the way the runtime computes it, so the console never shows a
// level the assistant will not run at.
func (h *handler) autonomyPayload(ctx context.Context, preferredLocale ...string) map[string]any {
	var auto config.AutonomyConfig
	var registeredModels []config.ModelConfig
	var locale string
	models := []string{}
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		auto = c.Assistant.Autonomy
		auto.NormalizeForModels(c.Models)
		registeredModels = append([]config.ModelConfig(nil), c.Models...)
		locale = c.UI.Locale
		for _, m := range c.Models {
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = strings.TrimSpace(m.Model)
			}
			if name != "" {
				models = append(models, name)
			}
		}
	})
	if strings.TrimSpace(locale) == "" && len(preferredLocale) > 0 {
		locale = strings.TrimSpace(preferredLocale[0])
	}

	classes := make([]string, 0, len(defense.BuiltinActionClasses))
	for name := range defense.BuiltinActionClasses {
		classes = append(classes, name)
	}
	sort.Strings(classes)
	granted := []string{}
	if h.db != nil {
		store := defense.NewGrantStore(h.db)
		for _, name := range classes {
			if ok, err := store.HasActiveGrant(ctx, name); err == nil && ok {
				granted = append(granted, name)
			}
		}
	}
	inForce := make(map[string]bool, len(granted))
	for _, name := range granted {
		inForce[name] = true
	}

	slots := make([]autonomySlotView, 0, len(auto.Slots))
	for _, s := range auto.Slots {
		missing := []string{}
		for _, action := range s.AllowedActions {
			if !inForce[strings.TrimSpace(action)] {
				missing = append(missing, action)
			}
		}
		actions := s.AllowedActions
		if actions == nil {
			actions = []string{}
		}
		slots = append(slots, autonomySlotView{
			Purpose: s.Purpose, Model: s.Model, Pool: s.Pool, Level: s.Level, AllowedActions: actions,
			Bucket: s.Bucket, DailyLimitTokens: s.DailyLimitTokens, ActiveHours: s.ActiveHours,
			EffectiveLevel: s.EffectiveLevel(len(missing) == 0, false), MissingGrants: missing,
		})
	}
	policy := config.InferAutonomyPolicy(auto, registeredModels)
	summary := config.SummarizeAutonomyPolicy(policy, auto.Slots, granted, registeredModels, locale)
	active := h.engineModel()
	pools := auto.ModelPools
	if pools == nil {
		pools = map[string]config.ModelPool{}
	}
	paused := false
	var grantsDetail []defense.Grant
	if h.db != nil {
		if p, perr := proactive.NewLoopStore(h.db).IsGlobalPaused(ctx); perr == nil {
			paused = p
		}
		if gs, gerr := defense.NewGrantStore(h.db).ListActive(ctx); gerr == nil {
			grantsDetail = gs
		}
	}
	if grantsDetail == nil {
		grantsDetail = []defense.Grant{}
	}
	var imBindings int
	var imPlatforms []string
	if h.db != nil {
		_ = h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel_bindings WHERE revoked_at = 0 AND external_chat_id != ''`).Scan(&imBindings)
		rows, rerr := h.db.QueryContext(ctx, `SELECT DISTINCT platform FROM channel_bindings WHERE revoked_at = 0 AND external_chat_id != '' ORDER BY platform`)
		if rerr == nil {
			for rows.Next() {
				var p string
				if rows.Scan(&p) == nil && strings.TrimSpace(p) != "" {
					imPlatforms = append(imPlatforms, p)
				}
			}
			_ = rows.Close()
		}
	}
	if imPlatforms == nil {
		imPlatforms = []string{}
	}
	var sources map[string]any
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		sources = map[string]any{
			"imap_count":      len(c.Assistant.IMAPAccounts),
			"calendar_dir":    strings.TrimSpace(c.Assistant.CalendarDir) != "",
			"rss_count":       len(c.Assistant.RSSFeeds),
			"watch_url_count": len(c.Assistant.WatchURLs),
			"vault_count":     len(c.Assistant.VaultMounts),
			"watch_dir_count": len(c.Assistant.EffectiveWatchDirs()),
			"im_bindings":     imBindings,
			"im_platforms":    imPlatforms,
		}
	})
	qs, qe := auto.Outreach.EffectiveQuietHours()
	imList := auto.Outreach.IMPlatforms
	if imList == nil {
		imList = []string{}
	}
	outreachView := map[string]any{
		"im_enabled":       auto.Outreach.IMEnabled,
		"im_min_urgency":   auto.Outreach.EffectiveIMMinUrgency(),
		"im_platforms":     imList,
		"morning_briefing": auto.Outreach.MorningEnabled(),
		"evening_review":   auto.Outreach.EveningEnabled(),
		"idle_check_in":    auto.Outreach.IdleCheckInEnabled(),
		"quiet_start_hour": qs,
		"quiet_end_hour":   qe,
	}
	return map[string]any{
		"ok":                true,
		"tempo":             string(auto.EffectiveTempo()),
		"enabled":           auto.IsEnabled(),
		"paused":            paused,
		"simple_mode":       len(registeredModels) <= 1,
		"model_pools":       pools,
		"model_slots":       config.ModelSlots,
		"slots":             slots,
		"purposes":          config.AutonomyPurposes,
		"levels":            []string{config.AutonomyLevelDraft, config.AutonomyLevelEnqueue, config.AutonomyLevelExecute},
		"buckets":           []string{"organize", "work"},
		"action_classes":    classes,
		"models":            models,
		"grants":            granted,
		"grants_detail":     grantsDetail,
		"policy":            policy,
		"summary":           summary,
		"outreach":          outreachView,
		"sources":           sources,
		"recommended_model": config.RecommendBackgroundModel(registeredModels, config.ModelStrategyAuto),
		"local_model":       config.RecommendBackgroundModel(registeredModels, config.ModelStrategyLocalOnly),
		"registered_models": registeredModelsView(registeredModels, active),
		"effective_models":  auto.EffectiveSlotModels(activeModelID(active)),
	}
}

// assistantInterpretAutonomy serves POST /api/assistant/autonomy/interpret —
// previews how a plain-language instruction updates the smart autonomy policy
// without saving until the user confirms.
func (h *handler) assistantInterpretAutonomy(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeErr(w, http.StatusBadRequest, errors.New("instruction text must not be empty"))
		return
	}
	var auto config.AutonomyConfig
	var registeredModels []config.ModelConfig
	var locale string
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		auto = c.Assistant.Autonomy
		auto.NormalizeForModels(c.Models)
		registeredModels = append([]config.ModelConfig(nil), c.Models...)
		locale = c.UI.Locale
	})
	if strings.TrimSpace(locale) == "" {
		locale = requestLangHint(r)
	}
	granted := h.activeGrantNames(r.Context())
	base := config.InferAutonomyPolicy(auto, registeredModels)
	next, changes := config.InterpretAutonomyNL(base, text, registeredModels)
	previewSlots := config.SynthesizeAutonomySlots(next, registeredModels, granted)
	summary := config.SummarizeAutonomyPolicy(next, previewSlots, granted, registeredModels, locale)
	writeJSON(w, map[string]any{
		"ok":         true,
		"policy":     next,
		"changes":    changes,
		"summary":    summary,
		"slot_count": len(previewSlots),
	})
}

func (h *handler) activeGrantNames(ctx context.Context) []string {
	if h.db == nil {
		return nil
	}
	store := defense.NewGrantStore(h.db)
	var out []string
	for name := range defense.BuiltinActionClasses {
		if ok, err := store.HasActiveGrant(ctx, name); err == nil && ok {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// assistantGetAutonomy serves GET /api/assistant/autonomy — the model schedule.
func (h *handler) assistantGetAutonomy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, h.autonomyPayload(r.Context(), requestLangHint(r)))
}

// assistantSaveAutonomy serves PUT /api/assistant/autonomy — validates the
// schedule, writes it to config.yaml (comments elsewhere survive) and applies
// it to the running config.
func (h *handler) assistantSaveAutonomy(w http.ResponseWriter, r *http.Request) {
	if !h.saveAutonomyPatch(w, r) {
		return
	}
	writeJSON(w, h.autonomyPayload(r.Context(), requestLangHint(r)))
}

func requestLangHint(r *http.Request) string {
	if r == nil {
		return ""
	}
	if q := strings.TrimSpace(r.URL.Query().Get("locale")); q != "" {
		return q
	}
	if al := strings.TrimSpace(r.Header.Get("Accept-Language")); al != "" {
		part, _, _ := strings.Cut(al, ",")
		return strings.TrimSpace(part)
	}
	return ""
}

// assistantGetModelPools serves GET /api/assistant/model-pools — returns the
// active tempo tier and 6-slot model pool bindings.
func (h *handler) assistantGetModelPools(w http.ResponseWriter, r *http.Request) {
	var auto config.AutonomyConfig
	var modelCount int
	var registeredModels []config.ModelConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			auto = c.Assistant.Autonomy
			auto.NormalizeForModels(c.Models)
			modelCount = len(c.Models)
			registeredModels = append([]config.ModelConfig(nil), c.Models...)
		}
	})
	pools := auto.ModelPools
	if pools == nil {
		pools = map[string]config.ModelPool{}
	}
	active := h.engineModel()
	writeJSON(w, map[string]any{
		"ok":                true,
		"tempo":             string(auto.EffectiveTempo()),
		"simple_mode":       modelCount <= 1,
		"model_slots":       config.ModelSlots,
		"model_pools":       pools,
		"registered_models": registeredModelsView(registeredModels, active),
		"effective_models":  auto.EffectiveSlotModels(activeModelID(active)),
	})
}

// assistantSaveModelPools serves PUT /api/assistant/model-pools — updates
// tempo and model_pools inside assistant.autonomy while preserving YAML comments.
func (h *handler) assistantSaveModelPools(w http.ResponseWriter, r *http.Request) {
	if h.saveAutonomyPatch(w, r) {
		h.assistantGetModelPools(w, r)
	}
}

// Keep changes from the two settings panels independent. A schedule-only save
// must never reset a tier, discard a pool, or re-enable a paused assistant.
func (h *handler) saveAutonomyPatch(w http.ResponseWriter, r *http.Request) bool {
	var req struct {
		Enabled    *bool                       `json:"enabled"`
		Slots      *[]config.AutonomySlot      `json:"slots"`
		Policy     *config.AutonomyPolicy      `json:"policy"`
		Tempo      config.Tempo                `json:"tempo"`
		ModelPools map[string]config.ModelPool `json:"model_pools"`
		Outreach   *config.OutreachConfig      `json:"outreach"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return false
	}
	h.autonomyMu.Lock()
	defer h.autonomyMu.Unlock()
	var updated config.AutonomyConfig
	var registeredModels []config.ModelConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			updated = c.Assistant.Autonomy
			registeredModels = append([]config.ModelConfig(nil), c.Models...)
		}
	})
	if req.Policy != nil {
		if config.LocalOnlyMissingModel(*req.Policy, registeredModels) {
			writeErr(w, http.StatusBadRequest, errors.New("local_only model strategy requires a local model (such as Ollama or LM Studio) registered in Models"))
			return false
		}
		prevPolicy := config.InferAutonomyPolicy(updated, registeredModels)
		granted := h.activeGrantNames(r.Context())
		updated.Tempo, updated.LegacyEnabled = req.Policy.Tempo, false
		updated.Slots = config.SynthesizeAutonomySlots(*req.Policy, registeredModels, granted)
		// When the user explicitly switches ModelStrategy in Autonomy Settings,
		// clear conflicting LLM model_pools (preserving embedding) so the new
		// strategy actually takes effect instead of being silently shadowed.
		if req.ModelPools == nil &&
			strings.TrimSpace(req.Policy.ModelStrategy) != "" &&
			strings.TrimSpace(req.Policy.ModelStrategy) != strings.TrimSpace(prevPolicy.ModelStrategy) &&
			len(updated.ModelPools) > 0 {
			kept := map[string]config.ModelPool{}
			if emb, ok := updated.ModelPools["embedding"]; ok {
				kept["embedding"] = emb
			}
			updated.ModelPools = kept
		}
	}
	if req.Slots != nil {
		updated.Slots = *req.Slots
	}
	if req.Tempo != "" {
		updated.Tempo, updated.LegacyEnabled = req.Tempo, false
	} else if req.Enabled != nil && *req.Enabled != updated.IsEnabled() {
		updated.Tempo, updated.LegacyEnabled = config.TempoOff, false
		if *req.Enabled {
			updated.Tempo = config.TempoBalanced
		}
	}
	if req.ModelPools != nil {
		updated.ModelPools = req.ModelPools
	}
	if req.Outreach != nil {
		if err := req.Outreach.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return false
		}
		updated.Outreach = *req.Outreach
	}
	explicitTempo := req.Tempo != "" || req.Policy != nil || req.Enabled != nil
	if explicitTempo && len(registeredModels) <= 1 && updated.EffectiveTempo() != config.TempoOff {
		if len(registeredModels) == 0 {
			writeErr(w, http.StatusBadRequest, errors.New("no models are registered: add a model before enabling autonomous work"))
			return false
		}
		if updated.EffectiveTempo() != config.TempoLight {
			writeErr(w, http.StatusBadRequest, errors.New("only one model is registered: choose the light cadence, or register a second model to use balanced or abundant"))
			return false
		}
	}
	updated.NormalizeForModels(registeredModels)
	if err := updated.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return false
	}
	if err := updated.ValidateModels(registeredModels); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return false
	}
	// Persist config.yaml inside mutateCfgErr so concurrent model edits and
	// autonomy/model-pool saves serialize under one lock without lost updates.
	var writeStatus = http.StatusInternalServerError
	if err := h.mutateCfgErr(func(c *config.Config) error {
		if h.configPath != "" {
			if err := config.UpdateAutonomySection(h.configPath, updated); err != nil {
				writeStatus = http.StatusBadRequest
				return err
			}
		}
		c.Assistant.Autonomy = updated
		return nil
	}); err != nil {
		writeErr(w, writeStatus, err)
		return false
	}
	return true
}

// assistantCapture serves POST /api/assistant/capture — 0.5s instant capture
// into immutable memory_events + memory_episodes (S0 secrets blocked) and
// checks 0-token OpportunityPatterns against active/dormant Intents.
func (h *handler) assistantCapture(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeErr(w, http.StatusBadRequest, errors.New("capture text must not be empty"))
		return
	}

	ctx := r.Context()
	// Single-brain writer guard: if this node is currently a read-only replica
	// for another active Brain, queue the capture into the idempotent sync outbox
	// so it flushes cleanly to the primary without creating a split-brain fork.
	localNode := h.localNodeName()
	if localNode != "" {
		if lease, ok, lerr := core.NewBrainLeaseManager(h.db).Status(ctx); lerr == nil && ok && lease.OwnerNode != "" && lease.OwnerNode != localNode {
			rep := memory.NewReplicator(h.db, h.vaultRoot(), h.vaultMounts())
			if qerr := rep.EnqueueOutboxCapture(ctx, "", text); qerr != nil {
				if errors.Is(qerr, security.ErrS0Blocked) {
					writeErr(w, http.StatusUnprocessableEntity, qerr)
					return
				}
				writeErr(w, http.StatusInternalServerError, qerr)
				return
			}
			writeJSON(w, map[string]any{
				"ok":                 true,
				"queued_for_primary": true,
				"primary_owner":      lease.OwnerNode,
				"pending_outbox":     rep.PendingOutboxCount(ctx),
			})
			return
		}
	}

	lt := memory.NewLongTermStore(h.db)
	payloadJSON, _ := json.Marshal(map[string]string{"text": text})
	ev, err := lt.AppendEvent(ctx, "quick_capture", "user", "user_direct", string(payloadJSON))
	if err != nil {
		if errors.Is(err, security.ErrS0Blocked) {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	matched, _, _ := intent.NewStore(h.db).MatchOpportunityHybrid(ctx, lt, text, time.Now())
	linkedIDs := make([]string, 0, len(matched))
	for _, m := range matched {
		linkedIDs = append(linkedIDs, m.ID)
	}
	linkedJSON, _ := json.Marshal(linkedIDs)

	ep, err := lt.RecordEpisode(ctx, memory.Episode{
		Granularity:     "capture",
		Summary:         text,
		LinkedIntentIDs: string(linkedJSON),
		SourceEventIDs:  `["` + ev.EventID + `"]`,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "event_id": ev.EventID, "episode": ep, "matched_intents": matched})
}

// assistantCreateIntent serves POST /api/assistant/intents.
func (h *handler) assistantCreateIntent(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Title               string   `json:"title"`
		Kind                string   `json:"kind"`
		Horizon             string   `json:"horizon"`
		NorthStarMD         string   `json:"north_star_md"`
		DoneCriteria        string   `json:"done_criteria"`
		OpportunityPatterns []string `json:"opportunity_patterns"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("intent title is required"))
		return
	}
	if body.Kind == "" {
		body.Kind = intent.KindCampaign
	}
	created, err := intent.NewStore(h.db).Create(r.Context(), intent.Intent{
		Kind:                body.Kind,
		Horizon:             body.Horizon,
		Title:               body.Title,
		NorthStarMD:         body.NorthStarMD,
		DoneCriteria:        body.DoneCriteria,
		OpportunityPatterns: body.OpportunityPatterns,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, created)
}

// assistantMemorySearch serves GET /api/assistant/memory/search?q=...&subject=...
func (h *handler) assistantMemorySearch(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var subjects []string
	if rawSub := strings.TrimSpace(r.URL.Query().Get("subject")); rawSub != "" {
		if !memory.ValidSubject(rawSub) {
			writeErr(w, http.StatusBadRequest, errors.New("invalid subject"))
			return
		}
		subjects = []string{rawSub}
	}
	lt := memory.NewLongTermStore(h.db)
	rawHits, err := lt.Search(r.Context(), memory.SearchOptions{
		Query:          q,
		TopK:           12,
		Subjects:       subjects,
		IncludePrivate: true,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	type enrichedHit struct {
		memory.SearchHit
		Category   string `json:"category,omitempty"`
		Visibility string `json:"visibility,omitempty"`
		Editable   bool   `json:"editable"`
		Deletable  bool   `json:"deletable"`
	}
	hits := make([]enrichedHit, 0, len(rawHits))
	for _, hit := range rawHits {
		eh := enrichedHit{SearchHit: hit}
		switch hit.Kind {
		case "entry":
			eh.Editable = true
			eh.Deletable = true
			if e, gerr := lt.GetEntry(r.Context(), hit.DocID); gerr == nil {
				eh.Visibility = string(e.Visibility)
				eh.Category = entryCategoryForUI(e)
				if eh.Subject == "" {
					eh.Subject = e.Subject
				}
			}
		case "fact":
			eh.Editable = true
			eh.Deletable = true
			if f, gerr := lt.GetFact(r.Context(), hit.DocID); gerr == nil {
				eh.Category = memory.FactCategory(f.Scope, f.AttrKey)
				if eh.Subject == "" {
					eh.Subject = f.Scope
				}
			}
		case "episode":
			eh.Category = "events"
			eh.Deletable = true
		}
		hits = append(hits, eh)
	}
	writeJSON(w, map[string]any{"query": q, "hits": hits})
}

type factResponse struct {
	memory.LongTermFact
	Category   string `json:"category"`
	Subject    string `json:"subject,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Lifecycle  string `json:"lifecycle,omitempty"`
}

func entryCategoryForUI(e memory.Entry) string {
	switch strings.ToLower(strings.TrimSpace(e.Category)) {
	case "preference", "taste", "style", "convention", "interest":
		return "preferences"
	case "project", "environment", "workflow", "tool":
		return "projects"
	case "milestone", "event", "schedule":
		return "events"
	}
	sub := strings.ToLower(strings.TrimSpace(e.Subject))
	switch {
	case strings.HasPrefix(sub, "project:"):
		return "projects"
	case sub == "self":
		return "preferences"
	}
	return memory.FactCategory(e.Subject, e.AttrKey)
}

func entryToFactResponse(e memory.Entry) factResponse {
	return factResponse{
		LongTermFact: memory.LongTermFact{
			FactID:            e.EntryID,
			Scope:             e.Subject,
			AttrKey:           e.AttrKey,
			Content:           e.Content,
			Confidence:        e.Confidence,
			ProvenanceTier:    e.OriginClass,
			ShareableToAgents: e.Shareable,
			ValidFrom:         e.ValidFrom,
			ValidTo:           e.ValidTo,
			UpdatedAt:         e.UpdatedAt,
		},
		Category:   entryCategoryForUI(e),
		Subject:    e.Subject,
		Visibility: string(e.Visibility),
		Lifecycle:  e.Lifecycle,
	}
}

// assistantListFacts serves GET /api/assistant/memory/facts — returns all active
// V92 curated memory_entries (including local owner private entries) merged
// with any legacy memory_facts, plus recent episodes so the unified Memory view
// renders one clean, editable source of truth.
func (h *handler) assistantListFacts(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	lt := memory.NewLongTermStore(h.db)
	entries, err := lt.ListEntries(ctx, memory.EntryFilter{
		Visibility: []memory.Visibility{memory.VisibilityPersonalCircle, memory.VisibilityShared, memory.VisibilityPrivate},
		Limit:      200,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]factResponse, 0, len(entries))
	seenContent := make(map[string]bool, len(entries))
	for _, e := range entries {
		out = append(out, entryToFactResponse(e))
		seenContent[strings.ToLower(strings.TrimSpace(e.Content))] = true
	}
	facts, err := lt.ListActiveFacts(ctx, "", 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, f := range facts {
		norm := strings.ToLower(strings.TrimSpace(f.Content))
		if seenContent[norm] {
			continue
		}
		seenContent[norm] = true
		out = append(out, factResponse{
			LongTermFact: f,
			Category:     memory.FactCategory(f.Scope, f.AttrKey),
			Subject:      f.Scope,
		})
	}
	episodes, err := lt.RecentEpisodes(ctx, 40)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if episodes == nil {
		episodes = []memory.Episode{}
	}
	writeJSON(w, map[string]any{"facts": out, "episodes": episodes})
}

// assistantCreateFact serves POST /api/assistant/memory/facts.
func (h *handler) assistantCreateFact(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	var body struct {
		Content    string `json:"content"`
		Category   string `json:"category"`
		Subject    string `json:"subject"`
		AttrKey    string `json:"attr_key"`
		Visibility string `json:"visibility"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	content := strings.TrimSpace(body.Content)
	if err := memory.ValidateEntryLineText(content); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	prefix := "user.note."
	entryCat := "fact"
	subject := "user"
	vaultFile := "profile/USER.md"
	shareable := false
	var projectKeys []string
	catLower := strings.ToLower(strings.TrimSpace(body.Category))
	switch catLower {
	case "interest":
		// Creating an interest is never consent to use it as a web query.
		// Sharing is a separate choice on the saved memory.
		if body.Subject != "" && body.Subject != "user" {
			writeErr(w, http.StatusBadRequest, errors.New("expected user interest"))
			return
		}
		prefix = "interest.note."
		entryCat = "interest"
		body.Visibility = string(memory.VisibilityPrivate)
	case "preferences":
		prefix = "preference.note."
		entryCat = "preference"
		vaultFile = "profile/USER.md"
		shareable = true
	case "projects":
		prefix = "project.note."
		entryCat = "project"
		subject = "world"
		vaultFile = "MEMORY.md"
		shareable = true
	case "events":
		prefix = "event.note."
		entryCat = "milestone"
		vaultFile = "profile/USER.md"
	}
	if rawSub := strings.ToLower(strings.TrimSpace(body.Subject)); rawSub != "" {
		if !memory.ValidSubject(rawSub) {
			writeErr(w, http.StatusBadRequest, errors.New("invalid subject"))
			return
		}
		subject = rawSub
		switch {
		case rawSub == "self":
			vaultFile = "profile/" + memory.SelfFileForCategory(entryCat)
			if catLower == "" || catLower == "about" {
				prefix = "self.note."
			}
		case rawSub == "world":
			vaultFile = "MEMORY.md"
			if catLower == "" || catLower == "about" {
				prefix = "world.note."
				entryCat = "world"
			}
		case strings.HasPrefix(rawSub, "project:"):
			pid := strings.TrimPrefix(rawSub, "project:")
			if strings.ContainsAny(pid, `/\`) || pid == "." || pid == ".." {
				writeErr(w, http.StatusBadRequest, errors.New("invalid project subject"))
				return
			}
			vaultFile = "projects/" + pid + "/MEMORY.md"
			entryCat = "project"
			prefix = "project.note."
			projectKeys = []string{pid}
		default:
			vaultFile = "profile/USER.md"
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(content)))
	attrKey := prefix + hex.EncodeToString(sum[:4])
	if rawKey := strings.TrimSpace(body.AttrKey); rawKey != "" {
		if strings.ContainsAny(rawKey, " \t\r\n") || strings.Contains(rawKey, "<!--") || strings.Contains(rawKey, "-->") {
			writeErr(w, http.StatusBadRequest, errors.New("invalid attr_key"))
			return
		}
		attrKey = rawKey
	}
	vis := memory.NormalizeVisibility(memory.Visibility(body.Visibility))
	if vis == memory.VisibilityPrivate {
		shareable = false
	}
	entry := memory.Entry{
		File:        vaultFile,
		Subject:     subject,
		Category:    entryCat,
		AttrKey:     attrKey,
		Content:     content,
		ProjectKeys: projectKeys,
		Confidence:  0.95,
		OriginClass: string(memory.OriginOwner),
		SessionKind: string(memory.SessionInteractive),
		Asserted:    true,
		Shareable:   shareable,
		Visibility:  vis,
		Lifecycle:   memory.LifecycleDurable,
	}
	lt := memory.NewLongTermStore(h.db)
	saved, err := lt.AppendEntryToVaultCAS(r.Context(), memory.NewVault(h.vaultRoot()), entry, "")
	if err != nil {
		if errors.Is(err, security.ErrS0Blocked) {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		if errors.Is(err, memory.ErrNotPrimaryBrain) {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	resp := entryToFactResponse(saved)
	if strings.TrimSpace(body.Category) != "" && catLower != "interest" {
		resp.Category = strings.ToLower(strings.TrimSpace(body.Category))
	}
	writeJSON(w, map[string]any{
		"ok":   true,
		"fact": resp,
	})
}

// assistantUpdateFact serves PUT /api/assistant/memory/facts/{id}.
func (h *handler) assistantUpdateFact(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Content    string `json:"content"`
		Visibility string `json:"visibility"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	content := strings.TrimSpace(body.Content)
	if err := memory.ValidateEntryLineText(content); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		writeErr(w, http.StatusUnprocessableEntity, security.ErrS0Blocked)
		return
	}
	lt := memory.NewLongTermStore(h.db)
	if existing, gerr := lt.GetEntry(r.Context(), id); gerr == nil && existing.EntryID != "" {
		if existing.Status != memory.EntryStatusActive {
			writeErr(w, http.StatusNotFound, sql.ErrNoRows)
			return
		}
		now := time.Now().Unix()
		updatedEntry := existing
		updatedEntry.Content = content
		updatedEntry.UpdatedAt = now
		if rawVis := strings.TrimSpace(body.Visibility); rawVis != "" {
			vis := memory.NormalizeVisibility(memory.Visibility(rawVis))
			updatedEntry.Visibility = vis
			if vis == memory.VisibilityPrivate {
				updatedEntry.Shareable = false
			}
		}
		updatedEntry.ContentSHA256 = memory.EntryLineHash(updatedEntry)
		shareableInt := 0
		if updatedEntry.Shareable {
			shareableInt = 1
		}
		tx, terr := h.db.BeginTx(r.Context(), nil)
		if terr != nil {
			writeErr(w, http.StatusInternalServerError, terr)
			return
		}
		defer tx.Rollback()
		res, uerr := tx.ExecContext(r.Context(),
			`UPDATE memory_entries SET content = ?, content_sha256 = ?, visibility = ?, shareable = ?, updated_at = ? WHERE entry_id = ? AND status = 'active'`,
			updatedEntry.Content, updatedEntry.ContentSHA256, string(updatedEntry.Visibility), shareableInt, now, id)
		if uerr != nil {
			writeErr(w, http.StatusInternalServerError, uerr)
			return
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			writeErr(w, http.StatusNotFound, sql.ErrNoRows)
			return
		}
		if _, ferr := tx.ExecContext(r.Context(), `DELETE FROM memory_fts WHERE doc_id = ?`, id); ferr != nil {
			slog.Warn("delete memory_fts failed on entry update", "entry_id", id, "err", ferr)
			writeErr(w, http.StatusInternalServerError, ferr)
			return
		}
		if _, ferr := tx.ExecContext(r.Context(),
			`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'entry', ?, ?)`,
			id, existing.Subject, memory.PreTokenizeFTS(existing.AttrKey+" "+content)); ferr != nil {
			slog.Warn("insert memory_fts failed on entry update", "entry_id", id, "err", ferr)
			writeErr(w, http.StatusInternalServerError, ferr)
			return
		}
		if cerr := tx.Commit(); cerr != nil {
			writeErr(w, http.StatusInternalServerError, cerr)
			return
		}
		if verr := memory.ReplaceEntryLineInVault(memory.NewVault(h.vaultRoot()), existing, updatedEntry); verr != nil {
			slog.Warn("vault update failed after memory_entries commit", "entry_id", id, "err", verr)
			writeErr(w, http.StatusInternalServerError, verr)
			return
		}
		lt.RefreshEntryVectors(r.Context(), id)
		writeJSON(w, map[string]any{
			"ok":   true,
			"fact": entryToFactResponse(updatedEntry),
		})
		return
	}
	updated, err := lt.UpdateFactContent(r.Context(), id, content)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		if errors.Is(err, security.ErrS0Blocked) {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{
		"ok": true,
		"fact": factResponse{
			LongTermFact: updated,
			Category:     memory.FactCategory(updated.Scope, updated.AttrKey),
		},
	})
}

// assistantDeleteFact serves DELETE /api/assistant/memory/facts/{id}.
func (h *handler) assistantDeleteFact(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	lt := memory.NewLongTermStore(h.db)
	if existing, gerr := lt.GetEntry(r.Context(), id); gerr == nil && existing.EntryID != "" {
		if existing.Status != memory.EntryStatusActive {
			writeErr(w, http.StatusNotFound, sql.ErrNoRows)
			return
		}
		now := time.Now().Unix()
		tx, terr := h.db.BeginTx(r.Context(), nil)
		if terr != nil {
			writeErr(w, http.StatusInternalServerError, terr)
			return
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(r.Context(),
			`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ? AND status = 'active'`,
			memory.EntryStatusSuperseded, now, now, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if aff, _ := res.RowsAffected(); aff == 0 {
			writeErr(w, http.StatusNotFound, sql.ErrNoRows)
			return
		}
		if _, ferr := tx.ExecContext(r.Context(), `DELETE FROM memory_fts WHERE doc_id = ?`, id); ferr != nil {
			writeErr(w, http.StatusInternalServerError, ferr)
			return
		}
		if _, verr := tx.ExecContext(r.Context(), `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, "trig:"+id); verr != nil {
			writeErr(w, http.StatusInternalServerError, verr)
			return
		}
		if _, terr := tx.ExecContext(r.Context(),
			`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('entry', ?, ?)
			 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
			id, now); terr != nil {
			writeErr(w, http.StatusInternalServerError, terr)
			return
		}
		if cerr := tx.Commit(); cerr != nil {
			writeErr(w, http.StatusInternalServerError, cerr)
			return
		}
		memory.RemoveEntryFromVault(memory.NewVault(h.vaultRoot()), existing)
		writeJSON(w, map[string]any{"ok": true, "deleted": id})
		return
	}
	if err := lt.ForgetFact(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "deleted": id})
}

// assistantDeleteEpisode serves DELETE /api/assistant/memory/episodes/{id}.
func (h *handler) assistantDeleteEpisode(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := memory.NewLongTermStore(h.db).ForgetEpisode(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "deleted": id})
}

func (h *handler) collectNarrativeInputs(r *http.Request) memory.NarrativeInputs {
	var in memory.NarrativeInputs
	ctx := r.Context()
	seen := map[string]bool{}
	appendUnique := func(dst *[]string, text string) {
		norm := strings.ToLower(strings.TrimSpace(text))
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		*dst = append(*dst, text)
	}

	// Prefer curated non-private memory_entries first (never leak private
	// entries into NARRATIVE.md since Vault files replicate across mesh).
	if h.db != nil {
		lt := memory.NewLongTermStore(h.db)
		if entries, err := lt.ListEntries(ctx, memory.EntryFilter{Limit: 200}); err == nil {
			for _, e := range entries {
				if e.Visibility == memory.VisibilityPrivate {
					continue
				}
				switch entryCategoryForUI(e) {
				case "about":
					appendUnique(&in.About, e.Content)
				case "preferences":
					appendUnique(&in.Preferences, e.Content)
				case "projects":
					appendUnique(&in.Projects, e.Content)
				default:
					appendUnique(&in.Recent, e.Content)
				}
			}
		}
		if facts, err := lt.ListActiveFacts(ctx, "", 200); err == nil {
			for _, f := range facts {
				switch memory.FactCategory(f.Scope, f.AttrKey) {
				case "about":
					appendUnique(&in.About, f.Content)
				case "preferences":
					appendUnique(&in.Preferences, f.Content)
				case "projects":
					appendUnique(&in.Projects, f.Content)
				default:
					appendUnique(&in.Recent, f.Content)
				}
			}
		}
		if eps, err := lt.RecentEpisodes(ctx, 20); err == nil {
			for _, ep := range eps {
				appendUnique(&in.Recent, ep.Summary)
			}
		}
		if intents, err := intent.NewStore(h.db).List(ctx, "", 12); err == nil {
			for _, it := range intents {
				if it.Kind == intent.KindCampaign && (it.Status == intent.StatusActive || it.Status == intent.StatusAdvancing) {
					in.Campaigns = append(in.Campaigns, it.Title)
				}
			}
		}
	}

	// Read legacy Hermes files for backwards compatibility, deduped behind Vault entries.
	if hermes := h.memoryHermes(); hermes != nil {
		skipPrivate := func(line string) bool {
			return strings.Contains(strings.ToLower(line), "visibility:private")
		}
		if u, err := hermes.LoadUser(); err == nil {
			for _, e := range u.Entries {
				if skipPrivate(e) {
					continue
				}
				if fact, ferr := memory.ClassifyFact(e, "", ""); ferr == nil && (fact.Category == "preference" || fact.Category == "convention") {
					appendUnique(&in.Preferences, fact.Text)
				} else {
					appendUnique(&in.About, e)
				}
			}
		}
		if m, err := hermes.LoadMemory(); err == nil {
			for _, e := range m.Entries {
				if skipPrivate(e) {
					continue
				}
				if fact, ferr := memory.ClassifyFact(e, "", ""); ferr == nil && (fact.Category == "project" || fact.Category == "environment") {
					appendUnique(&in.Projects, fact.Text)
				} else {
					appendUnique(&in.Preferences, e)
				}
			}
		}
		if names, err := hermes.ListTopics(); err == nil {
			for _, name := range names {
				if tp, err := hermes.LoadTopic(name); err == nil {
					for _, e := range tp.Entries {
						if !skipPrivate(e) {
							appendUnique(&in.Projects, e)
						}
					}
				}
			}
		}
	}
	return in
}

// assistantGetNarrative serves GET /api/assistant/memory/narrative — returns
// the user's living prose memory portrait (paragraphs rather than raw rows).
func (h *handler) assistantGetNarrative(w http.ResponseWriter, r *http.Request) {
	v := memory.NewVault(h.vaultRoot())
	doc, err := v.ReadNarrative()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	in := h.collectNarrativeInputs(r)
	sourceHash := in.ComputeSourceHash()
	locale := strings.TrimSpace(r.URL.Query().Get("locale"))

	if strings.TrimSpace(doc.Content) == "" && !doc.UserEdited && in.HasMeaningfulContent() {
		doc.Content = memory.ComposeFallbackNarrative(in, locale)
		doc.GeneratedBy = "auto"
		doc.SourceHash = sourceHash
		doc.Stale = doc.Content != ""
	} else if !doc.UserEdited && doc.Content != "" && !in.HasMeaningfulContent() {
		doc.Stale = true
	} else {
		doc.Stale = !doc.UserEdited && in.HasMeaningfulContent() && doc.SourceHash != sourceHash
	}
	writeJSON(w, map[string]any{
		"narrative":    doc,
		"has_material": in.HasMeaningfulContent(),
	})
}

// assistantSaveNarrative serves PUT /api/assistant/memory/narrative — saves
// direct paragraph edits by the user with SHA-256 CAS protection.
func (h *handler) assistantSaveNarrative(w http.ResponseWriter, r *http.Request) {
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	var body struct {
		Content        string `json:"content"`
		ExpectedSHA256 string `json:"expected_sha256"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	in := h.collectNarrativeInputs(r)
	sourceHash := in.ComputeSourceHash()
	v := memory.NewVault(h.vaultRoot())
	doc, err := v.WriteNarrativeCAS(body.ExpectedSHA256, body.Content, sourceHash, "user", true)
	if errors.Is(err, security.ErrS0Blocked) {
		writeErr(w, http.StatusUnprocessableEntity, err)
		return
	}
	if errors.Is(err, memory.ErrVaultConflict) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "conflict": true, "conflict_copy": filepath.Base(doc.Path)})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "narrative": doc})
}

// assistantSynthesizeNarrative serves POST /api/assistant/memory/narrative/synthesize —
// weaves accumulated memories into fresh, natural multi-paragraph prose using the
// configured model when available (under BucketOrganize) or clean fallback prose.
func (h *handler) assistantSynthesizeNarrative(w http.ResponseWriter, r *http.Request) {
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	var body struct {
		Locale string `json:"locale"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body)

	v := memory.NewVault(h.vaultRoot())
	existing, _ := v.ReadNarrative()
	in := h.collectNarrativeInputs(r)
	sourceHash := in.ComputeSourceHash()

	var completer memory.PromptCompleter
	var canBill bool
	if h.db != nil {
		if proactive.NewBudgetManager(h.db).CanSpend(r.Context(), proactive.BucketOrganize, 500) == nil {
			canBill = true
		}
	} else {
		canBill = true
	}
	if canBill {
		h.readCfg(func(c *config.Config) {
			if c != nil && strings.TrimSpace(c.Model.Model) != "" {
				if cl, err := entry.NewClient(c.Model); err == nil {
					if h.db != nil {
						cl.SetEgressHooks(&entry.EgressHooks{
							Ledger:   security.NewEgressLedger(h.db),
							Budgets:  proactive.NewBudgetManager(h.db),
							Bucket:   proactive.BucketOrganize,
							Source:   "narrative_synthesize",
							Purpose:  "organize",
							RedactS1: true,
						})
					}
					completer = cl
				}
			}
		})
	}

	keepProse := ""
	if existing.UserEdited {
		keepProse = existing.Content
	}
	prose, by, err := memory.SynthesizeNarrative(r.Context(), completer, in, keepProse, body.Locale)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// entry.EgressHooks already debits BucketOrganize when the LLM runs, so do
	// not double-debit here. Preserve CAS and user_edited when fallback keeps
	// the user's prose intact.
	nextUserEdited := existing.UserEdited && (by == "user" || strings.TrimSpace(prose) == strings.TrimSpace(existing.Content))
	saved, err := v.WriteNarrativeCAS(existing.SHA256, prose, sourceHash, by, nextUserEdited)
	if errors.Is(err, security.ErrS0Blocked) {
		writeErr(w, http.StatusUnprocessableEntity, err)
		return
	}
	if errors.Is(err, memory.ErrVaultConflict) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "conflict": true, "conflict_copy": filepath.Base(saved.Path)})
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "narrative": saved})
}

// assistantSetPaused serves POST /api/assistant/proactive/pause.
func (h *handler) assistantSetPaused(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := proactive.NewLoopStore(h.db).SetGlobalPaused(r.Context(), body.Paused); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "paused": body.Paused})
}

// assistantCorrect serves POST /api/assistant/proactive/correct (1-line NL correction).
func (h *handler) assistantCorrect(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msg, err := proactive.NewLoopStore(h.db).ApplyNLCorrection(r.Context(), body.Text)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": msg})
}

// assistantResolveCard serves POST /api/assistant/cards/{id}/accept|dismiss.
// Accepting a card with isolated draft files materializes them cleanly into
// <work_path>/deliverables/<slug>/ without mutating decision weights with
// synthetic scores (real deliberate outcomes flow through /decision/outcome).
func (h *handler) assistantResolveCard(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.db == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
			return
		}
		ctx := r.Context()
		id := strings.TrimSpace(r.PathValue("id"))
		loop := proactive.NewLoopStore(h.db)
		specRoot, workRoot := h.speculativeAndWorkRoots()
		appliedPath, appliedFiles, err := loop.ResolveDraft(ctx, id, status, specRoot, workRoot)
		if err != nil {
			if errors.Is(err, proactive.ErrDraftUnavailable) {
				writeErr(w, http.StatusConflict, err)
				return
			}
			if errors.Is(err, proactive.ErrCardNotFound) || errors.Is(err, sql.ErrNoRows) {
				writeErr(w, http.StatusNotFound, err)
				return
			}
			if errors.Is(err, proactive.ErrCardAlreadyResolved) {
				current, lookupErr := loop.GetCard(ctx, id)
				if lookupErr != nil || current.Status != status {
					writeErr(w, http.StatusConflict, err)
					return
				}
				writeJSON(w, map[string]any{
					"ok":               true,
					"card_id":          id,
					"status":           current.Status,
					"already_resolved": true,
				})
				return
			}
			writeErr(w, http.StatusInternalServerError, err)
			return
		}

		// Sync mirrored collider proposal when resolving "col-<id>" card.
		// Decision weights are deliberately NOT updated here with synthetic
		// scores; only real deliberate outcome telemetry (/decision/outcome)
		// should move anti-hijacking weights.
		if strings.HasPrefix(id, "col-") {
			propID := strings.TrimPrefix(id, "col-")
			col := memory.NewCollider(h.db, memory.NewUnresolvedStore(h.memoryRoot()), nil, memory.ColliderOptions{})
			_ = col.UpdateProposalStatus(ctx, propID, status)
		}

		writeJSON(w, map[string]any{
			"ok":            true,
			"card_id":       id,
			"status":        status,
			"applied_path":  appliedPath,
			"applied_files": appliedFiles,
		})
	}
}

// assistantPreviewCard serves GET /api/assistant/cards/{id}/preview — returns
// the isolated speculative draft files (PREP_DRAFT.md, SOURCE_SNAPSHOT.txt, etc.)
// confined strictly under the speculative workspace root.
func (h *handler) assistantPreviewCard(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	card, err := proactive.NewLoopStore(h.db).GetCard(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	type previewFile struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		Size    int64  `json:"size"`
		Binary  bool   `json:"binary,omitempty"`
	}
	files := []previewFile{}
	specRoot, _ := h.speculativeAndWorkRoots()
	if strings.TrimSpace(card.ArtifactPath) != "" && isConfinedUnder(card.ArtifactPath, specRoot) {
		if ents, derr := os.ReadDir(card.ArtifactPath); derr == nil {
			for _, ent := range ents {
				if ent.IsDir() || len(files) >= 12 {
					continue
				}
				info, ierr := ent.Info()
				if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if isBinaryDeliverableExt(ent.Name()) {
					files = append(files, previewFile{
						Name:    ent.Name(),
						Content: "[binary deliverable — click Accept to copy to deliverables folder]",
						Size:    info.Size(),
						Binary:  true,
					})
					continue
				}
				raw, rerr := os.ReadFile(filepath.Join(card.ArtifactPath, ent.Name()))
				if rerr != nil {
					continue
				}
				if len(raw) > 64<<10 {
					raw = raw[:64<<10]
				}
				files = append(files, previewFile{
					Name:    ent.Name(),
					Content: string(raw),
					Size:    info.Size(),
				})
			}
		}
	}
	writeJSON(w, map[string]any{"ok": true, "card": card, "files": files})
}

func isBinaryDeliverableExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".docx", ".xlsx", ".pptx", ".pdf", ".zip", ".gz", ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

// assistantEditCardDraft serves POST /api/assistant/cards/{id}/edit — saves a
// user's edited draft text inside the confined speculative directory and feeds
// the real edit-distance diff into LoopStore.RecordDraftEditFeedback (implicit
// learning without rating spam; strictly never widens ActionClass Grants).
func (h *handler) assistantEditCardDraft(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Filename string `json:"filename"`
		Content  string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(body.Filename)
	if name == "" {
		name = "PREP_DRAFT.md"
	}
	if filepath.Base(name) != name || name == "." || name == ".." || isBinaryDeliverableExt(name) {
		writeErr(w, http.StatusBadRequest, errors.New("invalid editable draft filename"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	loop := proactive.NewLoopStore(h.db)
	card, err := loop.GetCard(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if card.Status != "pending" {
		writeErr(w, http.StatusConflict, errors.New("only pending proactive cards can be edited"))
		return
	}
	specRoot, _ := h.speculativeAndWorkRoots()
	if strings.TrimSpace(card.ArtifactPath) == "" || !isConfinedUnder(card.ArtifactPath, specRoot) {
		writeErr(w, http.StatusForbidden, errors.New("card artifact path is outside speculative sandbox"))
		return
	}
	target := filepath.Join(card.ArtifactPath, name)
	info, lerr := os.Lstat(target)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			writeErr(w, http.StatusNotFound, errors.New("draft file not found"))
			return
		}
		writeErr(w, http.StatusInternalServerError, lerr)
		return
	}
	if !info.Mode().IsRegular() {
		writeErr(w, http.StatusForbidden, errors.New("only regular draft files can be edited"))
		return
	}
	origBytes, readErr := os.ReadFile(target)
	if readErr != nil {
		writeErr(w, http.StatusInternalServerError, readErr)
		return
	}
	tmp, err := os.CreateTemp(card.ArtifactPath, ".draft-*.tmp")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(body.Content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	outcome, err := loop.RecordDraftEditFeedback(r.Context(), id, string(origBytes), body.Content)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "filename": name, "feedback": outcome})
}

func (h *handler) speculativeAndWorkRoots() (specRoot, workRoot string) {
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		if dbp := strings.TrimSpace(c.Storage.DBPath); dbp != "" {
			specRoot = filepath.Join(filepath.Dir(dbp), "speculative")
		}
		workRoot = strings.TrimSpace(c.Storage.WorkPath)
	})
	return specRoot, workRoot
}

func isConfinedUnder(target, root string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	absTarget, err1 := filepath.Abs(filepath.Clean(target))
	absRoot, err2 := filepath.Abs(filepath.Clean(root))
	if err1 != nil || err2 != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return false
	}
	realTarget, err := evalSymlinksDeepestAncestor(absTarget)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// evalSymlinksDeepestAncestor resolves symlinks along the deepest existing
// ancestor of absPath and re-appends the non-existent suffix segments so
// callers checking not-yet-created paths still get symlink-safe confinement.
func evalSymlinksDeepestAncestor(absPath string) (string, error) {
	cur := absPath
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// assistantDecisionOutcome serves POST /api/assistant/decision/outcome —
// records a real user choice to update bounded decision_weights.
func (h *handler) assistantDecisionOutcome(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Dilemma       string             `json:"dilemma"`
		RecommendedID string             `json:"recommended_id"`
		Chosen        decision.Candidate `json:"chosen"`
		Rejected      decision.Candidate `json:"rejected"`
		Tainted       bool               `json:"tainted"`
		DwellMS       *int64             `json:"dwell_ms"`
		EditRatio     float64            `json:"edit_ratio"`
		Reversed      bool               `json:"reversed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Missing telemetry means non-deliberate: only an explicit dwell or edit
	// signal may move decision weights (rubber-stamp clicks must not).
	dwell := int64(0)
	if body.DwellMS != nil {
		dwell = *body.DwellMS
	}
	dilemma := strings.TrimSpace(body.Dilemma)
	if dilemma == "" {
		dilemma = strings.TrimSpace(body.Chosen.Title + " vs " + body.Rejected.Title)
	}
	recID := strings.TrimSpace(body.RecommendedID)
	if recID == "" {
		recID = body.Chosen.ID
	}
	eng := decision.NewEngine(h.db)
	learned, err := eng.LearnFromDeliberateOutcome(r.Context(), dilemma, recID, body.Chosen, body.Rejected, decision.AcceptanceSignal{
		DwellMS:   dwell,
		EditRatio: body.EditRatio,
		Reversed:  body.Reversed,
	}, body.Tainted)
	if err != nil {
		if errors.Is(err, decision.ErrTaintedWeightMutation) {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "learned": learned, "weights": eng.LoadWeights(r.Context())})
}

// assistantBrainStatus serves GET /api/assistant/brain for multi-device peer sync.
func (h *handler) assistantBrainStatus(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	lease, ok, err := core.NewBrainLeaseManager(h.db).Status(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	localNode := h.localNodeName()
	isPrimary := !ok || lease.OwnerNode == "" || localNode == "" || lease.OwnerNode == localNode
	rep := memory.NewReplicator(h.db, h.vaultRoot(), h.vaultMounts())
	summary := rep.LocalSummary(ctx)
	loopCfg := h.brainLoopConfig()
	writeJSON(w, map[string]any{
		"ok":               true,
		"initialized":      ok,
		"local_node":       localNode,
		"is_primary":       isPrimary,
		"lease":            lease,
		"sync_summary":     summary,
		"configured_peers": len(loopCfg.PeerTargets),
	})
}

// assistantBrainSync serves POST /api/assistant/brain/sync to replicate higher-epoch peer leases.
func (h *handler) assistantBrainSync(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var peer core.BrainLease
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&peer); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	merged, updated, err := core.NewBrainLeaseManager(h.db).SyncFromPeer(r.Context(), peer)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "updated": updated, "lease": merged})
}

// assistantBrainReplicatePull serves POST /api/assistant/brain/replicate/pull —
// streams one paged, hash-chain-verified incremental bundle of memory_events,
// memory_facts, memory_episodes, cognitive state, cascaded deletion receipts,
// tombstones, and Open Vault file diffs to an authenticated peer replica.
func (h *handler) assistantBrainReplicatePull(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req memory.SyncPullRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx := r.Context()
	mgr := core.NewBrainLeaseManager(h.db)
	lease, ok, err := mgr.Status(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !ok {
		nodeName := h.localNodeName()
		if nodeName == "" {
			nodeName = "primary"
		}
		lease, err = mgr.AcquireOrHeartbeat(ctx, nodeName, 0, mgr.LocalSyncSeq(ctx))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.RequesterEpoch > lease.Epoch {
		writeErr(w, http.StatusConflict, core.ErrStaleEpochDemoted)
		return
	}
	rep := memory.NewReplicator(h.db, h.vaultRoot(), h.vaultMounts())
	bundle, err := rep.ServePull(ctx, memory.SyncLeaseInfo{
		LeaseID:         lease.LeaseID,
		OwnerNode:       lease.OwnerNode,
		Epoch:           lease.Epoch,
		FailoverMode:    lease.FailoverMode,
		LastHeartbeatAt: lease.LastHeartbeatAt,
		LastSyncSeq:     lease.LastSyncSeq,
		LastChainHash:   lease.LastChainHash,
		UpdatedAt:       lease.UpdatedAt,
	}, req, true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, bundle)
}

// assistantBrainReplicateOutbox serves POST /api/assistant/brain/replicate/outbox —
// ingests idempotent offline captures queued on secondary devices while the primary
// Brain was asleep or unreachable across subnets.
func (h *handler) assistantBrainReplicateOutbox(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Items []memory.SyncOutboxItem `json:"items"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rep := memory.NewReplicator(h.db, h.vaultRoot(), h.vaultMounts())
	acked := rep.ApplyOutboxOnPrimary(r.Context(), body.Items)
	seq, hash := rep.LocalHead(r.Context())
	writeJSON(w, map[string]any{
		"ok":        true,
		"acked":     acked,
		"head_seq":  seq,
		"head_hash": hash,
	})
}

// assistantBrainSyncNow serves POST /api/assistant/brain/sync-now — triggers an
// immediate cross-subnet personal memory & Open Vault sync against configured
// HTTP peers (or an explicit peer_url in the request body) plus connected P2P mesh peers.
func (h *handler) assistantBrainSyncNow(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		PeerURL   string `json:"peer_url"`
		PeerToken string `json:"peer_token"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body)
	}
	ctx := r.Context()
	loopCfg := h.brainLoopConfig()
	if u := strings.TrimSpace(body.PeerURL); u != "" {
		loopCfg.PeerTargets = append([]core.BrainPeerTarget{{URL: u, Token: strings.TrimSpace(body.PeerToken)}}, loopCfg.PeerTargets...)
	}
	results, syncErr := core.NewBrainLeaseManager(h.db).SyncNow(ctx, loopCfg)
	if results == nil {
		results = []memory.SyncApplyResult{}
	}
	meshTriggered := 0
	if h.onMeshSync != nil {
		meshTriggered = h.onMeshSync(ctx)
	}
	rep := memory.NewReplicator(h.db, h.vaultRoot(), h.vaultMounts())
	resp := map[string]any{
		"ok":                   syncErr == nil,
		"results":              results,
		"mesh_peers_triggered": meshTriggered,
		"sync_summary":         rep.LocalSummary(ctx),
	}
	if syncErr != nil {
		resp["error"] = syncErr.Error()
	}
	writeJSON(w, resp)
}

// assistantBrainOrphans serves GET /api/assistant/brain/orphans — returns
// split-brain audit segments preserved without auto-merge.
func (h *handler) assistantBrainOrphans(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	orphans, err := core.NewBrainLeaseManager(h.db).ListOrphanSegments(r.Context(), 50)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if orphans == nil {
		orphans = []core.OrphanSegment{}
	}
	writeJSON(w, map[string]any{"ok": true, "orphans": orphans})
}

type vaultBrowseDoc struct {
	Name    string `json:"name"`
	RelPath string `json:"rel_path"`
	Group   string `json:"group"` // "profile" | "world" | "projects"
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

func readVaultBrowseDoc(root, rel, group string) (vaultBrowseDoc, bool) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return vaultBrowseDoc{}, false
	}
	full := filepath.Join(root, clean)
	if fi, err := os.Lstat(full); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return vaultBrowseDoc{}, false
	}
	raw, err := os.ReadFile(full)
	if err != nil {
		return vaultBrowseDoc{}, false
	}
	sum := sha256.Sum256(raw)
	label := filepath.Base(clean)
	if group == "projects" {
		parts := strings.Split(filepath.ToSlash(clean), "/")
		if len(parts) >= 2 {
			label = parts[1] + "/MEMORY.md"
		}
	}
	return vaultBrowseDoc{
		Name:    label,
		RelPath: filepath.ToSlash(clean),
		Group:   group,
		Path:    full,
		SHA256:  hex.EncodeToString(sum[:]),
		Content: string(raw),
	}, true
}

func isAllowedVaultRelPath(rel string) bool {
	slash := filepath.ToSlash(filepath.Clean(strings.TrimSpace(rel)))
	switch slash {
	case "MEMORY.md", "profile/NARRATIVE.md",
		"profile/USER.md", "profile/SOUL.md", "profile/WORLDVIEW.md",
		"profile/TASTE.md", "profile/RELATIONSHIP.md":
		return true
	}
	if strings.HasPrefix(slash, "projects/") && strings.HasSuffix(slash, "/MEMORY.md") {
		parts := strings.Split(slash, "/")
		return len(parts) == 3 && parts[1] != "" && parts[1] != "." && parts[1] != ".." && !strings.ContainsAny(parts[1], `/\`)
	}
	return false
}

// assistantVault serves GET /api/assistant/vault (lists the 5 open Vault profiles
// plus the curated world/narrative/project Markdown files in `docs`).
func (h *handler) assistantVault(w http.ResponseWriter, r *http.Request) {
	v := memory.NewVault(h.vaultRoot())
	profiles, err := v.ListProfiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	docs := make([]vaultBrowseDoc, 0, len(profiles)+4)
	for _, p := range profiles {
		docs = append(docs, vaultBrowseDoc{
			Name:    p.Name,
			RelPath: "profile/" + p.Name,
			Group:   "profile",
			Path:    p.Path,
			SHA256:  p.SHA256,
			Content: p.Content,
		})
	}
	if nar, ok := readVaultBrowseDoc(v.Root(), "profile/NARRATIVE.md", "profile"); ok {
		docs = append(docs, nar)
	}
	if world, ok := readVaultBrowseDoc(v.Root(), "MEMORY.md", "world"); ok {
		docs = append(docs, world)
	}
	if entries, rerr := os.ReadDir(filepath.Join(v.Root(), "projects")); rerr == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			rel := "projects/" + e.Name() + "/MEMORY.md"
			if doc, ok := readVaultBrowseDoc(v.Root(), rel, "projects"); ok {
				docs = append(docs, doc)
			}
		}
	}
	writeJSON(w, map[string]any{"root": v.Root(), "profiles": profiles, "docs": docs})
}

// assistantSaveVaultDoc serves PUT /api/assistant/vault-doc — CAS-protected
// save for any curated Vault file (profile/*, NARRATIVE.md, root MEMORY.md, or
// projects/<id>/MEMORY.md), keeping SQLite entry index in sync.
func (h *handler) assistantSaveVaultDoc(w http.ResponseWriter, r *http.Request) {
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	var body struct {
		RelPath        string `json:"rel_path"`
		ExpectedSHA256 string `json:"expected_sha256"`
		Content        string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(body.RelPath)))
	if !isAllowedVaultRelPath(rel) {
		writeErr(w, http.StatusBadRequest, errors.New("unsupported vault document path"))
		return
	}
	if security.ClassifySensitivity(body.Content) == security.SensitivityS0 {
		writeErr(w, http.StatusUnprocessableEntity, security.ErrS0Blocked)
		return
	}
	v := memory.NewVault(h.vaultRoot())
	saved, err := v.WriteDocCAS(rel, body.Content, body.ExpectedSHA256)
	if errors.Is(err, security.ErrS0Blocked) {
		writeErr(w, http.StatusUnprocessableEntity, err)
		return
	}
	if errors.Is(err, memory.ErrVaultSymlink) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if errors.Is(err, memory.ErrVaultConflict) {
		resp := map[string]any{"ok": false, "conflict": true}
		if saved.Name != "" {
			resp["conflict_copy"] = saved.Name
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if h.db != nil && rel != "profile/NARRATIVE.md" {
		_, _ = memory.NewLongTermStore(h.db).SyncEntriesFromVault(r.Context(), v)
	}
	group := "profile"
	if rel == "MEMORY.md" {
		group = "world"
	} else if strings.HasPrefix(rel, "projects/") {
		group = "projects"
	}
	doc, _ := readVaultBrowseDoc(v.Root(), rel, group)
	writeJSON(w, map[string]any{"ok": true, "doc": doc})
}

// assistantSaveVaultProfile serves POST /api/assistant/vault/{name} with CAS conflict preservation.
func (h *handler) assistantSaveVaultProfile(w http.ResponseWriter, r *http.Request) {
	if !memory.IsDefaultPrimary() {
		writeErr(w, http.StatusConflict, memory.ErrNotPrimaryBrain)
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	var body struct {
		ExpectedSHA256 string `json:"expected_sha256"`
		Content        string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if security.ClassifySensitivity(body.Content) == security.SensitivityS0 {
		writeErr(w, http.StatusUnprocessableEntity, security.ErrS0Blocked)
		return
	}
	v := memory.NewVault(h.vaultRoot())
	doc, err := v.WriteProfileCAS(name, body.ExpectedSHA256, body.Content)
	if errors.Is(err, memory.ErrVaultConflict) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "conflict": true, "conflict_copy": doc.Name})
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.db != nil && !strings.EqualFold(name, "NARRATIVE") {
		_, _ = memory.NewLongTermStore(h.db).SyncEntriesFromVault(r.Context(), v)
	}
	writeJSON(w, map[string]any{"ok": true, "profile": doc})
}

// assistantToggleInnerLife serves POST /api/assistant/innerlife/toggle.
func (h *handler) assistantToggleInnerLife(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := innerlife.NewStore(h.db).SetEnabled(r.Context(), body.Enabled); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "enabled": body.Enabled})
}

// assistantGetPersonality serves GET /api/assistant/personality.
func (h *handler) assistantGetPersonality(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	sliders, err := cognition.NewTwinStore(h.db).GetPersonalitySliders(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "personality": sliders})
}

// assistantSetPersonality serves POST /api/assistant/personality ("关于你 & 我们" 5-slider panel).
func (h *handler) assistantSetPersonality(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body cognition.PersonalitySliders
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	saved, err := cognition.NewTwinStore(h.db).SetPersonalitySliders(r.Context(), body)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "personality": saved})
}

// assistantSensoryScan serves POST /api/assistant/sensory/scan — runs one
// immediate passive sensory sweep over the configured workspace and vault
// directories, materializing isolated speculative drafts (optionally enriched
// via live LLM & ego-browser) and cards.
func (h *handler) assistantSensoryScan(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var watchDirs []string
	var prepLocale string
	var watchURLs []proactive.WatchURLTarget
	var rssFeeds []intake.RSSFeedTarget
	var vaultMounts []memory.VaultMount
	var imapAccounts []proactive.IMAPTarget
	var specRoot string
	var calDir string
	var embEndpoint, embModel string
	var completer memory.PromptCompleter
	var autoCfg config.AutonomyConfig
	var tempoOff bool
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		prepLocale = c.UI.Locale
		autoCfg = c.Assistant.Autonomy
		autoCfg.NormalizeForModels(c.Models)
		tempoOff = autoCfg.EffectiveTempo() == config.TempoOff
		if wp := strings.TrimSpace(c.Storage.WorkPath); wp != "" {
			watchDirs = append(watchDirs, wp)
		}
		watchDirs = append(watchDirs, c.Assistant.EffectiveWatchDirs()...)
		if dbp := strings.TrimSpace(c.Storage.DBPath); dbp != "" {
			specRoot = filepath.Join(filepath.Dir(dbp), "speculative")
		}
		calDir = strings.TrimSpace(c.Assistant.CalendarDir)
		for _, u := range c.Assistant.WatchURLs {
			if strings.TrimSpace(u.URL) != "" {
				watchURLs = append(watchURLs, proactive.WatchURLTarget{URL: u.URL, Label: u.Label})
			}
		}
		for _, rf := range c.Assistant.RSSFeeds {
			if strings.TrimSpace(rf.URL) != "" {
				rssFeeds = append(rssFeeds, intake.RSSFeedTarget{URL: rf.URL, Label: rf.Label, Topic: rf.Topic})
			}
		}
		for _, vm := range c.Assistant.VaultMounts {
			if strings.TrimSpace(vm.Path) != "" {
				vaultMounts = append(vaultMounts, memory.VaultMount{Path: vm.Path, Mode: vm.Mode, Label: vm.Label})
			}
		}
		for _, a := range c.Assistant.IMAPAccounts {
			if strings.TrimSpace(a.Host) != "" && strings.TrimSpace(a.Username) != "" {
				addr := strings.TrimSpace(a.Host)
				if a.Port > 0 {
					addr = fmt.Sprintf("%s:%d", addr, a.Port)
				} else if !strings.Contains(addr, ":") {
					addr += ":993"
				}
				imapAccounts = append(imapAccounts, proactive.IMAPTarget{
					Addr:        addr,
					Username:    a.Username,
					PasswordEnv: a.PasswordEnv,
					MaxMessages: 10,
				})
			}
		}
		embEndpoint, embModel = autoCfg.ResolveEmbeddingPool(c.Models)
		if !tempoOff {
			models := make(map[string]func() memory.PromptCompleter, len(c.Models))
			for _, m := range c.Models {
				mc := m
				alias := strings.TrimSpace(mc.Alias())
				if alias == "" || strings.TrimSpace(mc.Model) == "" {
					continue
				}
				models[alias] = func() memory.PromptCompleter {
					cl, err := entry.NewClient(mc)
					if err != nil {
						return nil
					}
					return cl
				}
			}
			var fb func() memory.PromptCompleter
			if mc := c.Model; strings.TrimSpace(mc.Model) != "" {
				fb = func() memory.PromptCompleter {
					cl, err := entry.NewClient(mc)
					if err != nil {
						return nil
					}
					return cl
				}
			}
			router := proactive.NewModelRouter(h.db, autoCfg, models, fb, time.Now).
				WithTempoGate(proactive.NewTempoGate(autoCfg))
			completer = router.PurposeClient("sensory")
		}
	})
	if tempoOff {
		writeErr(w, http.StatusConflict, errors.New("autonomy tempo is off; enable light, balanced, or abundant before running a sensory scan"))
		return
	}
	if calDir == "" {
		calDir = h.calendarsDir()
	}
	vaultRoot := h.vaultRoot()
	if vaultRoot != "" {
		watchDirs = append(watchDirs, vaultRoot)
	}
	var browserDriver work.BrowserDriver
	if ego, err := work.NewEgoDriver(""); err == nil {
		browserDriver = ego
	}
	runner := proactive.NewSensoryRunner(h.db, proactive.SensoryRunnerConfig{
		Locale:            prepLocale,
		WatchDirs:         watchDirs,
		WatchURLs:         watchURLs,
		RSSFeeds:          rssFeeds,
		VaultMounts:       vaultMounts,
		Vault:             memory.NewVault(vaultRoot),
		IMAPAccounts:      imapAccounts,
		SpeculativeRoot:   specRoot,
		CalendarDir:       calDir,
		EmbeddingEndpoint: embEndpoint,
		EmbeddingModel:    embModel,
		ResolveCompleter: func() memory.PromptCompleter {
			return completer
		},
		Browser: browserDriver,
	}).WithTempoGate(proactive.NewTempoGate(autoCfg))
	created, err := runner.RunOnce(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "cards_created": created})
}

type chainVerifyEntry struct {
	count      int64
	maxSeq     int64
	headHash   string
	verified   int
	verifiedAt time.Time
}

var chainVerifyCache struct {
	mu      sync.Mutex
	entries map[*sql.DB]chainVerifyEntry
}

func (h *handler) verifyMemoryChainCached(ctx context.Context, force bool) (int, error) {
	if h.db == nil {
		return 0, nil
	}
	var count, maxSeq int64
	var headHash string
	_ = h.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(seq), 0), COALESCE((SELECT chain_hash FROM memory_events ORDER BY seq DESC LIMIT 1), '') FROM memory_events`,
	).Scan(&count, &maxSeq, &headHash)

	if !force {
		chainVerifyCache.mu.Lock()
		ent, ok := chainVerifyCache.entries[h.db]
		chainVerifyCache.mu.Unlock()
		if ok && ent.count == count && ent.maxSeq == maxSeq && ent.headHash == headHash && time.Since(ent.verifiedAt) < 5*time.Minute {
			return ent.verified, nil
		}
	}

	verified, err := memory.NewLongTermStore(h.db).VerifyChain(ctx)
	if err == nil {
		chainVerifyCache.mu.Lock()
		if chainVerifyCache.entries == nil {
			chainVerifyCache.entries = make(map[*sql.DB]chainVerifyEntry)
		}
		chainVerifyCache.entries[h.db] = chainVerifyEntry{
			count:      count,
			maxSeq:     maxSeq,
			headHash:   headHash,
			verified:   verified,
			verifiedAt: time.Now(),
		}
		chainVerifyCache.mu.Unlock()
	}
	return verified, err
}

// assistantMind serves GET /api/assistant/mind — returns the living inner mind
// snapshot (worldview, taste, relationship stage & milestones), 10-year fractal
// episode counts by granularity, and memory hash-chain verification health.
func (h *handler) assistantMind(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	v := memory.NewVault(h.vaultRoot())
	snap, err := innerlife.NewEvolver(h.db, v).Snapshot(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}

	fractalCounts := map[string]int{}
	if rows, qerr := h.db.QueryContext(ctx, `SELECT granularity, COUNT(*) FROM memory_episodes GROUP BY granularity`); qerr == nil {
		for rows.Next() {
			var g string
			var cnt int
			if rows.Scan(&g, &cnt) == nil {
				fractalCounts[g] = cnt
			}
		}
		_ = rows.Close()
	}

	forceVerify := r.URL.Query().Get("verify") == "1"
	verified, verr := h.verifyMemoryChainCached(ctx, forceVerify)
	weekly, _ := proactive.BuildWeeklyReview(ctx, h.db, time.Now())
	egress, _ := security.NewEgressLedger(h.db).SummaryLastDays(ctx, 30)
	if egress == nil {
		egress = []security.EgressProviderSummary{}
	}
	twinSnap, _ := cognition.NewTwinStore(h.db).Snapshot(ctx)
	decWeights, decSamples, decLearned := decision.NewEngine(h.db).LoadEffectiveWeights(ctx)
	writeJSON(w, map[string]any{
		"ok":              true,
		"mind":            snap,
		"twin":            twinSnap,
		"decision":        map[string]any{"weights": decWeights, "samples": decSamples, "learned_active": decLearned},
		"fractal_counts":  fractalCounts,
		"chain_ok":        verr == nil,
		"events_verified": verified,
		"weekly_review":   weekly,
		"egress_summary":  egress,
	})
}

// assistantFractalCompact serves POST /api/assistant/fractal/compact — runs
// on-demand 10-year fractal memory compaction (daily -> weekly -> monthly ->
// yearly) and gzip archiving under BucketOrganize.
func (h *handler) assistantFractalCompact(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	var completer memory.PromptCompleter
	var modelTag string
	if proactive.NewBudgetManager(h.db).CanSpend(ctx, proactive.BucketOrganize, 1000) == nil {
		h.readCfg(func(c *config.Config) {
			if c == nil || strings.TrimSpace(c.Model.Model) == "" {
				return
			}
			auto := c.Assistant.Autonomy
			auto.NormalizeForModels(c.Models)
			if auto.EffectiveTempo() == config.TempoOff {
				return
			}
			if cl, err := entry.NewClient(c.Model); err == nil {
				cl.SetEgressHooks(&entry.EgressHooks{
					Ledger:   security.NewEgressLedger(h.db),
					Budgets:  proactive.NewBudgetManager(h.db),
					Bucket:   proactive.BucketOrganize,
					Source:   "fractal_compact",
					Purpose:  "organize",
					RedactS1: true,
				})
				completer = cl
				modelTag = c.Model.Model
			}
		})
	}
	fc := memory.NewFractalCompactor(h.db, memory.NewVault(h.vaultRoot()), completer, modelTag)
	rep, err := fc.Compact(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "report": rep})
}

// assistantVaultSync serves POST /api/assistant/vault/sync — incrementally scans
// configured external Obsidian vault mounts into FTS5 + semantic index.
func (h *handler) assistantVaultSync(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var mounts []memory.VaultMount
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		for _, vm := range c.Assistant.VaultMounts {
			if strings.TrimSpace(vm.Path) != "" {
				mounts = append(mounts, memory.VaultMount{Path: vm.Path, Mode: vm.Mode, Label: vm.Label})
			}
		}
	})
	if len(mounts) == 0 {
		writeJSON(w, map[string]any{"ok": true, "synced": 0, "notes": []string{}})
		return
	}
	changes, err := memory.NewVaultSyncer(h.db, mounts).SyncOnce(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	titles := make([]string, 0, len(changes))
	for _, c := range changes {
		titles = append(titles, c.Title)
	}
	writeJSON(w, map[string]any{"ok": true, "synced": len(changes), "notes": titles})
}

// assistantPrefConflicts serves GET /api/assistant/preferences/conflicts.
func (h *handler) assistantPrefConflicts(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	items, err := memory.NewPreferenceEngine(h.db).ListPendingConflicts(r.Context(), 30)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []memory.PreferenceConflict{}
	}
	writeJSON(w, map[string]any{"ok": true, "conflicts": items})
}

// assistantResolvePrefConflict serves POST /api/assistant/preferences/conflicts/{id}/resolve.
func (h *handler) assistantResolvePrefConflict(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		AcceptProposed bool `json:"accept_proposed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := memory.NewPreferenceEngine(h.db).ResolveConflict(r.Context(), id, body.AcceptProposed); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "conflict_id": id, "accept_proposed": body.AcceptProposed})
}

// assistantRateIdea serves POST /api/assistant/ideas/rate (weekly idea quality gate).
func (h *handler) assistantRateIdea(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		WeekKey       string `json:"week_key"`
		CardID        string `json:"card_id"`
		NoveltyRating int    `json:"novelty_rating"`
		Valuable      bool   `json:"valuable"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	qg := proactive.NewIdeaQualityGate(h.db)
	sample, err := qg.RecordRating(r.Context(), body.WeekKey, body.CardID, body.NoveltyRating, body.Valuable)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "sample": sample, "expression_bar": qg.CurrentExpressionThreshold(r.Context())})
}

// assistantBlindEvalSummary serves GET /api/assistant/eval/blind.
func (h *handler) assistantBlindEvalSummary(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	sum, err := eval.NewBlindEvalStore(h.db).Summary(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "summary": sum})
}

// assistantAdoptionSummary serves GET /api/assistant/eval/adoption — the
// 14-day adoption rate over proactive_feedback_events. Rate is never shown
// without its denominator; an unmeasured gate says so instead of claiming a
// pass, which is the same contract the CLI's `panda eval` prints.
func (h *handler) assistantAdoptionSummary(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	sum, err := eval.NewAdoptionStore(h.db).Summary(r.Context(), eval.DefaultAdoptionWindow)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "summary": sum})
}

// assistantRecordBlindEval serves POST /api/assistant/eval/blind.
func (h *handler) assistantRecordBlindEval(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		TaskSummary string `json:"task_summary"`
		Winner      string `json:"winner"`
		Notes       string `json:"notes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	run, err := eval.NewBlindEvalStore(h.db).Record(r.Context(), body.TaskSummary, body.Winner, body.Notes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "run": run})
}

// assistantProtectedRelationships serves GET /api/assistant/relationships.
func (h *handler) assistantProtectedRelationships(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	items, err := decision.NewEngine(h.db).ListProtectedRelationships(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []decision.ProtectedRelationship{}
	}
	writeJSON(w, map[string]any{"ok": true, "relationships": items})
}

// assistantConfirmProtectedRelationship serves POST /api/assistant/relationships/{id}/confirm.
func (h *handler) assistantConfirmProtectedRelationship(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("person id is required"))
		return
	}
	if err := decision.NewEngine(h.db).ConfirmProtectedRelationship(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "person_id": id})
}

// assistantSnoozeCard serves POST /api/assistant/cards/{id}/snooze — defers a
// pending card without applying negative policy feedback.
func (h *handler) assistantSnoozeCard(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("card id is required"))
		return
	}
	var body struct {
		Seconds int64 `json:"seconds"`
		Until   int64 `json:"until"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	until := body.Until
	now := time.Now().Unix()
	maxUntil := now + 30*24*3600
	if until <= 0 {
		secs := body.Seconds
		if secs <= 0 {
			secs = 3600
		}
		if secs > 30*24*3600 {
			secs = 30 * 24 * 3600
		}
		until = now + secs
	} else {
		if until <= now {
			until = now + 1
		}
		if until > maxUntil {
			until = maxUntil
		}
	}
	if err := proactive.NewLoopStore(h.db).SnoozeCard(r.Context(), id, until); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, proactive.ErrCardNotFound) {
			code = http.StatusNotFound
		} else if errors.Is(err, proactive.ErrCardAlreadyResolved) {
			code = http.StatusConflict
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "card_id": id, "snoozed_until": until})
}

// assistantResolveTension serves POST /api/assistant/tensions/{key}/resolve.
func (h *handler) assistantResolveTension(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "" {
		writeErr(w, http.StatusBadRequest, errors.New("tension key is required"))
		return
	}
	if err := cognition.NewTwinStore(h.db).ResolvePreferenceTension(r.Context(), key); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "key": key})
}

type agentRoutingStat struct {
	Agent        string  `json:"agent"`
	Runs         int     `json:"runs"`
	SuccessRate  float64 `json:"success_rate"`
	AvgLatencyMS int64   `json:"avg_latency_ms"`
}

func loadAgentRoutingStats(ctx context.Context, db *sql.DB) []agentRoutingStat {
	if db == nil {
		return []agentRoutingStat{}
	}
	// Read the same harness_attempt_result stream empiricalAgentMultiplier uses
	// so the Console and router always agree on per-agent win rates.
	rows, err := db.QueryContext(ctx, `
		SELECT agent, COUNT(*),
		       SUM(CASE WHEN ok = 1 THEN 1 ELSE 0 END) * 1.0 / COUNT(*),
		       0
		FROM (
		  SELECT json_extract(data_json, '$.agent') AS agent,
		         json_extract(data_json, '$.ok') AS ok
		  FROM task_events
		  WHERE type = 'harness_attempt_result'
		    AND ts >= ?
		    AND (COALESCE(json_extract(data_json, '$.ok'), 0) = 1
		      OR (COALESCE(json_extract(data_json, '$.cancelled'), 0) != 1
		        AND NOT (COALESCE(json_extract(data_json, '$.exit_code'), 0) = 124
		          AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%agent tool-call budget exhausted%'
		          AND COALESCE(json_extract(data_json, '$.fuse_tripped'), 0) != 1)
		        AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%error_max_turns%'
		        AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%turn cap%'
		        AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%max_turns%'
		        AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%context canceled%'
		        AND LOWER(COALESCE(json_extract(data_json, '$.reason'), '')) NOT LIKE '%context deadline exceeded%'))
		  ORDER BY id DESC
		  LIMIT 500
		)
		WHERE agent IS NOT NULL AND agent != ''
		GROUP BY agent
		ORDER BY COUNT(*) DESC
		LIMIT 12`,
		time.Now().AddDate(0, 0, -30).Unix(),
	)
	if err != nil {
		return []agentRoutingStat{}
	}
	defer rows.Close()
	out := make([]agentRoutingStat, 0)
	for rows.Next() {
		var s agentRoutingStat
		if rows.Scan(&s.Agent, &s.Runs, &s.SuccessRate, &s.AvgLatencyMS) == nil {
			out = append(out, s)
		}
	}
	if err := rows.Err(); err != nil {
		return []agentRoutingStat{}
	}
	return out
}

// assistantRoutingInsights serves GET /api/assistant/routing-insights.
func (h *handler) assistantRoutingInsights(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	briefPrefs := commander.PreferenceEffectiveness(ctx, h.db)
	if briefPrefs == nil {
		briefPrefs = []commander.PrefEffectiveness{}
	}
	writeJSON(w, map[string]any{
		"ok":                   true,
		"agents":               loadAgentRoutingStats(ctx, h.db),
		"brief_prefs":          briefPrefs,
		"decision_calibration": decisionCalibrationSummary(ctx, h.db),
	})
}

func loadDueReminders(ctx context.Context, db *sql.DB) []map[string]any {
	out := []map[string]any{}
	if db == nil {
		return out
	}
	rows, err := db.QueryContext(ctx, `SELECT id, message, due_at FROM reminders WHERE fired_at IS NULL AND due_at <= ? ORDER BY due_at ASC LIMIT 8`, time.Now().Unix())
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, text string
		var fireAt int64
		if rows.Scan(&id, &text, &fireAt) == nil {
			out = append(out, map[string]any{"id": id, "text": text, "fire_at": fireAt})
		}
	}
	return out
}

func loadDueTodos(ctx context.Context, db *sql.DB) []map[string]any {
	out := []map[string]any{}
	if db == nil {
		return out
	}
	rows, err := db.QueryContext(ctx, `SELECT id, title, status, due_at FROM todos WHERE status IN ('pending','paused','running') ORDER BY CASE WHEN due_at > 0 THEN due_at ELSE 9999999999 END ASC LIMIT 8`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, title, status string
		var dueAt int64
		if rows.Scan(&id, &title, &status, &dueAt) == nil {
			out = append(out, map[string]any{"id": id, "title": title, "status": status, "due_at": dueAt})
		}
	}
	return out
}

func decisionCalibrationSummary(ctx context.Context, db *sql.DB) map[string]any {
	_, samples, learned := decision.NewEngine(db).LoadEffectiveWeights(ctx)
	return map[string]any{
		"samples":        samples,
		"learned_active": learned,
		"min_samples":    decision.MinSamplesForLearnedWeights,
	}
}
