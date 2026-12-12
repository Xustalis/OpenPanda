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
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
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

	intents, _ := intent.NewStore(h.db).List(ctx, "", 20)
	if intents == nil {
		intents = []intent.Intent{}
	}
	var campaignTitles []string
	for _, it := range intents {
		if it.Kind == intent.KindCampaign && (it.Status == intent.StatusActive || it.Status == intent.StatusAdvancing) {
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

	bm := proactive.NewBudgetManager(h.db)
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

	writeJSON(w, map[string]any{
		"paused":            paused,
		"cards":             cards,
		"intents":           intents,
		"commitments":       commitments,
		"schedule":          schedule,
		"recent_captures":   captures,
		"budgets":           []proactive.BucketStatus{orgSt, workSt},
		"egress_summary":    egress,
		"innerlife":         emotions,
		"personality":       personality,
		"weekly_review":     weekly,
		"brain_lease":       lease,
		"brain_initialized": leaseOK,
	})
}

// autonomySlotView is one row of the schedule as the console sees it: what is
// configured, what it will actually run at, and which Grants it is missing.
type autonomySlotView struct {
	Purpose          string   `json:"purpose"`
	Model            string   `json:"model"`
	Level            string   `json:"level"`
	AllowedActions   []string `json:"allowed_actions"`
	Bucket           string   `json:"bucket"`
	DailyLimitTokens int64    `json:"daily_limit_tokens"`
	ActiveHours      string   `json:"active_hours"`
	EffectiveLevel   string   `json:"effective_level"`
	MissingGrants    []string `json:"missing_grants"`
}

// autonomyPayload renders the schedule with the vocabulary the form needs:
// the purposes, levels, buckets and action classes a slot may name, the
// models the registry has, and the Grants in force. The effective level is
// computed the way the runtime computes it, so the console never shows a
// level the assistant will not run at.
func (h *handler) autonomyPayload(ctx context.Context) map[string]any {
	var auto config.AutonomyConfig
	models := []string{}
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
		auto = c.Assistant.Autonomy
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
			Purpose: s.Purpose, Model: s.Model, Level: s.Level, AllowedActions: actions,
			Bucket: s.Bucket, DailyLimitTokens: s.DailyLimitTokens, ActiveHours: s.ActiveHours,
			EffectiveLevel: s.EffectiveLevel(len(missing) == 0, false), MissingGrants: missing,
		})
	}
	return map[string]any{
		"ok":             true,
		"tempo":          string(auto.EffectiveTempo()),
		"enabled":        auto.IsEnabled(),
		"model_pools":    auto.ModelPools,
		"model_slots":    config.ModelSlots,
		"slots":          slots,
		"purposes":       config.AutonomyPurposes,
		"levels":         []string{config.AutonomyLevelDraft, config.AutonomyLevelEnqueue, config.AutonomyLevelExecute},
		"buckets":        []string{"organize", "work"},
		"action_classes": classes,
		"models":         models,
		"grants":         granted,
	}
}

// assistantGetAutonomy serves GET /api/assistant/autonomy — the model schedule.
func (h *handler) assistantGetAutonomy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, h.autonomyPayload(r.Context()))
}

// assistantSaveAutonomy serves PUT /api/assistant/autonomy — validates the
// schedule, writes it to config.yaml (comments elsewhere survive) and applies
// it to the running config.
func (h *handler) assistantSaveAutonomy(w http.ResponseWriter, r *http.Request) {
	var req config.AutonomyConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.configPath != "" {
		if err := config.UpdateAutonomySection(h.configPath, req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	if err := h.mutateCfgErr(func(c *config.Config) error {
		c.Assistant.Autonomy = req
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, h.autonomyPayload(r.Context()))
}

// assistantGetModelPools serves GET /api/assistant/model-pools — returns the
// active tempo tier and 6-slot model pool bindings.
func (h *handler) assistantGetModelPools(w http.ResponseWriter, r *http.Request) {
	var auto config.AutonomyConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			auto = c.Assistant.Autonomy
			auto.Normalize()
		}
	})
	pools := auto.ModelPools
	if pools == nil {
		pools = map[string]config.ModelPool{}
	}
	writeJSON(w, map[string]any{
		"ok":          true,
		"tempo":       string(auto.EffectiveTempo()),
		"model_slots": config.ModelSlots,
		"model_pools": pools,
	})
}

// assistantSaveModelPools serves PUT /api/assistant/model-pools — updates
// tempo and model_pools inside assistant.autonomy while preserving YAML comments.
func (h *handler) assistantSaveModelPools(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tempo      config.Tempo                `json:"tempo"`
		ModelPools map[string]config.ModelPool `json:"model_pools"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	var updated config.AutonomyConfig
	h.readCfg(func(c *config.Config) {
		if c != nil {
			updated = c.Assistant.Autonomy
		}
	})
	if req.Tempo != "" {
		updated.Tempo = req.Tempo
	}
	if req.ModelPools != nil {
		updated.ModelPools = req.ModelPools
	}
	updated.Normalize()
	if err := updated.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if h.configPath != "" {
		if err := config.UpdateAutonomySection(h.configPath, updated); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	if err := h.mutateCfgErr(func(c *config.Config) error {
		c.Assistant.Autonomy = updated
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	h.assistantGetModelPools(w, r)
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

	matched, _ := intent.NewStore(h.db).MatchOpportunity(ctx, text)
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

// assistantMemorySearch serves GET /api/assistant/memory/search?q=...
func (h *handler) assistantMemorySearch(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	hits, err := memory.NewLongTermStore(h.db).SearchHybrid(r.Context(), q, nil, 10)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if hits == nil {
		hits = []memory.SearchHit{}
	}
	writeJSON(w, map[string]any{"query": q, "hits": hits})
}

type factResponse struct {
	memory.LongTermFact
	Category string `json:"category"`
}

// assistantListFacts serves GET /api/assistant/memory/facts — returns all active
// organized long-term facts (with computed category) plus recent episodes so the
// unified Memory view renders one clean, editable source of truth.
func (h *handler) assistantListFacts(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	ctx := r.Context()
	lt := memory.NewLongTermStore(h.db)
	facts, err := lt.ListActiveFacts(ctx, "", 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]factResponse, 0, len(facts))
	for _, f := range facts {
		out = append(out, factResponse{
			LongTermFact: f,
			Category:     memory.FactCategory(f.Scope, f.AttrKey),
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
	var body struct {
		Content  string `json:"content"`
		Category string `json:"category"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" {
		writeErr(w, http.StatusBadRequest, errors.New("content is required"))
		return
	}
	prefix := "user.note."
	shareable := false
	switch strings.ToLower(strings.TrimSpace(body.Category)) {
	case "preferences":
		prefix = "preference.note."
		shareable = true
	case "projects":
		prefix = "project.note."
		shareable = true
	case "events":
		prefix = "event.note."
	}
	sum := sha256.Sum256([]byte(strings.ToLower(content)))
	attrKey := prefix + hex.EncodeToString(sum[:4])
	if fact, err := memory.ClassifyFact(content, "", ""); err == nil {
		attrKey = fact.ID()
	}
	saved, err := memory.NewLongTermStore(h.db).UpsertFact(r.Context(), memory.LongTermFact{
		Scope:             "user",
		AttrKey:           attrKey,
		Content:           content,
		Confidence:        0.95,
		ProvenanceTier:    "user_direct",
		ShareableToAgents: shareable,
	})
	if err != nil {
		if errors.Is(err, security.ErrS0Blocked) {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{
		"ok": true,
		"fact": factResponse{
			LongTermFact: saved,
			Category:     memory.FactCategory(saved.Scope, saved.AttrKey),
		},
	})
}

// assistantUpdateFact serves PUT /api/assistant/memory/facts/{id}.
func (h *handler) assistantUpdateFact(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	updated, err := memory.NewLongTermStore(h.db).UpdateFactContent(r.Context(), id, body.Content)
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
	id := strings.TrimSpace(r.PathValue("id"))
	if err := memory.NewLongTermStore(h.db).ForgetFact(r.Context(), id); err != nil {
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

	if hermes := h.memoryHermes(); hermes != nil {
		if u, err := hermes.LoadUser(); err == nil {
			for _, e := range u.Entries {
				if fact, ferr := memory.ClassifyFact(e, "", ""); ferr == nil && (fact.Category == "preference" || fact.Category == "convention") {
					in.Preferences = append(in.Preferences, fact.Text)
				} else {
					in.About = append(in.About, e)
				}
			}
		}
		if m, err := hermes.LoadMemory(); err == nil {
			for _, e := range m.Entries {
				if fact, ferr := memory.ClassifyFact(e, "", ""); ferr == nil && (fact.Category == "project" || fact.Category == "environment") {
					in.Projects = append(in.Projects, fact.Text)
				} else {
					in.Preferences = append(in.Preferences, e)
				}
			}
		}
		if names, err := hermes.ListTopics(); err == nil {
			for _, name := range names {
				if tp, err := hermes.LoadTopic(name); err == nil {
					in.Projects = append(in.Projects, tp.Entries...)
				}
			}
		}
	}

	if h.db != nil {
		lt := memory.NewLongTermStore(h.db)
		if facts, err := lt.ListActiveFacts(ctx, "", 200); err == nil {
			for _, f := range facts {
				switch memory.FactCategory(f.Scope, f.AttrKey) {
				case "about":
					in.About = append(in.About, f.Content)
				case "preferences":
					in.Preferences = append(in.Preferences, f.Content)
				case "projects":
					in.Projects = append(in.Projects, f.Content)
				default:
					in.Recent = append(in.Recent, f.Content)
				}
			}
		}
		if eps, err := lt.RecentEpisodes(ctx, 20); err == nil {
			for _, ep := range eps {
				in.Recent = append(in.Recent, ep.Summary)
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

	if strings.TrimSpace(doc.Content) == "" && in.HasMeaningfulContent() {
		doc.Content = memory.ComposeFallbackNarrative(in, locale)
		doc.GeneratedBy = "auto"
		doc.SourceHash = sourceHash
		doc.Stale = doc.Content != ""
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
	if by == "llm" && h.db != nil {
		_ = proactive.NewBudgetManager(h.db).Consume(r.Context(), proactive.BucketOrganize, int64(len(prose)/3+250))
	}
	saved, err := v.WriteNarrativeCAS("", prose, sourceHash, by, false)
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
// <work_path>/deliverables/<slug>/ and feeds a bounded outcome signal into the
// anti-hijacking decision weights.
func (h *handler) assistantResolveCard(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.db == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
			return
		}
		ctx := r.Context()
		id := strings.TrimSpace(r.PathValue("id"))
		loop := proactive.NewLoopStore(h.db)
		card, cardErr := loop.GetCard(ctx, id)
		if err := loop.ResolveCard(ctx, id, status); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}

		// Bounded decision weight evolution from real user card acceptance/dismissal.
		decEng := decision.NewEngine(h.db)
		if status == "accepted" {
			_ = decEng.LearnFromOutcome(ctx,
				decision.Candidate{ID: id, Title: card.Title, CampaignProgress: 0.85, AsymmetricOptionValue: 0.70, SocialCapitalImpact: 0.40},
				decision.Candidate{ID: "defer", Title: "Defer", CampaignProgress: 0.25, AsymmetricOptionValue: 0.20, SocialCapitalImpact: 0.30},
				false,
			)
		} else {
			_ = decEng.LearnFromOutcome(ctx,
				decision.Candidate{ID: "defer", Title: "Defer", Efficiency: 0.75, EnergyFriction: 0.10, SocialCapitalImpact: 0.40},
				decision.Candidate{ID: id, Title: card.Title, Efficiency: 0.40, EnergyFriction: 0.55, SocialCapitalImpact: 0.30},
				false,
			)
		}

		appliedPath := ""
		var appliedFiles []string
		if status == "accepted" && cardErr == nil && strings.TrimSpace(card.ArtifactPath) != "" {
			specRoot, workRoot := h.speculativeAndWorkRoots()
			if workRoot != "" && isConfinedUnder(card.ArtifactPath, specRoot) {
				slug := filepath.Base(filepath.Clean(card.ArtifactPath))
				if slug != "" && slug != "." && slug != ".." {
					destDir := filepath.Join(workRoot, "deliverables", slug)
					if files, cerr := copyRegularFilesFlat(card.ArtifactPath, destDir); cerr == nil && len(files) > 0 {
						appliedPath = destDir
						appliedFiles = files
					}
				}
			}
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
	specRoot, _ := h.speculativeAndWorkRoots()
	if strings.TrimSpace(card.ArtifactPath) == "" || !isConfinedUnder(card.ArtifactPath, specRoot) {
		writeErr(w, http.StatusForbidden, errors.New("card artifact path is outside speculative sandbox"))
		return
	}
	target := filepath.Join(card.ArtifactPath, name)
	origBytes, _ := os.ReadFile(target)
	if err := os.WriteFile(target, []byte(body.Content), 0o600); err != nil {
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
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func copyRegularFilesFlat(srcDir, dstDir string) ([]string, error) {
	ents, err := os.ReadDir(srcDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return nil, err
	}
	var copied []string
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		info, ierr := ent.Info()
		if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(srcDir, ent.Name()))
		if rerr != nil {
			continue
		}
		dstPath := filepath.Join(dstDir, ent.Name())
		if err := os.WriteFile(dstPath, raw, 0o644); err != nil {
			return copied, err
		}
		copied = append(copied, ent.Name())
	}
	return copied, nil
}

// assistantDecisionOutcome serves POST /api/assistant/decision/outcome —
// records a real user choice to update bounded decision_weights.
func (h *handler) assistantDecisionOutcome(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var body struct {
		Chosen   decision.Candidate `json:"chosen"`
		Rejected decision.Candidate `json:"rejected"`
		Tainted  bool               `json:"tainted"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	eng := decision.NewEngine(h.db)
	if err := eng.LearnFromOutcome(r.Context(), body.Chosen, body.Rejected, body.Tainted); err != nil {
		if errors.Is(err, decision.ErrTaintedWeightMutation) {
			writeErr(w, http.StatusForbidden, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "weights": eng.LoadWeights(r.Context())})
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

// assistantVault serves GET /api/assistant/vault (lists the 5 open Vault profiles).
func (h *handler) assistantVault(w http.ResponseWriter, r *http.Request) {
	v := memory.NewVault(h.vaultRoot())
	profiles, err := v.ListProfiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"root": v.Root(), "profiles": profiles})
}

// assistantSaveVaultProfile serves POST /api/assistant/vault/{name} with CAS conflict preservation.
func (h *handler) assistantSaveVaultProfile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	var body struct {
		ExpectedSHA256 string `json:"expected_sha256"`
		Content        string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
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
	var watchURLs []proactive.WatchURLTarget
	var rssFeeds []intake.RSSFeedTarget
	var vaultMounts []memory.VaultMount
	var imapAccounts []proactive.IMAPTarget
	var specRoot string
	var calDir string
	var completer memory.PromptCompleter
	h.readCfg(func(c *config.Config) {
		if c == nil {
			return
		}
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
		if mc := c.Model; strings.TrimSpace(mc.Model) != "" {
			if cl, err := entry.NewClient(mc); err == nil {
				completer = cl
			}
		}
	})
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
		WatchDirs:       watchDirs,
		WatchURLs:       watchURLs,
		RSSFeeds:        rssFeeds,
		VaultMounts:     vaultMounts,
		Vault:           memory.NewVault(vaultRoot),
		IMAPAccounts:    imapAccounts,
		SpeculativeRoot: specRoot,
		CalendarDir:     calDir,
		ResolveCompleter: func() memory.PromptCompleter {
			return completer
		},
		Browser: browserDriver,
	})
	created, err := runner.RunOnce(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "cards_created": created})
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

	verified, verr := memory.NewLongTermStore(h.db).VerifyChain(ctx)
	weekly, _ := proactive.BuildWeeklyReview(ctx, h.db, time.Now())
	egress, _ := security.NewEgressLedger(h.db).SummaryLastDays(ctx, 30)
	if egress == nil {
		egress = []security.EgressProviderSummary{}
	}
	writeJSON(w, map[string]any{
		"ok":              true,
		"mind":            snap,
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
			if c != nil && strings.TrimSpace(c.Model.Model) != "" {
				if cl, err := entry.NewClient(c.Model); err == nil {
					completer = cl
					modelTag = c.Model.Model
				}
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
	items, err := decision.NewEngine(h.db).ListConfirmedProtectedRelationships(r.Context())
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
	if err := decision.NewEngine(h.db).ConfirmProtectedRelationship(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "person_id": id})
}
