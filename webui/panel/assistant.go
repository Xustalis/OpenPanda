// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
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
	}
	files := []previewFile{}
	specRoot, _ := h.speculativeAndWorkRoots()
	if strings.TrimSpace(card.ArtifactPath) != "" && isConfinedUnder(card.ArtifactPath, specRoot) {
		if ents, derr := os.ReadDir(card.ArtifactPath); derr == nil {
			for _, ent := range ents {
				if ent.IsDir() || len(files) >= 8 {
					continue
				}
				info, ierr := ent.Info()
				if ierr != nil || info.Mode()&os.ModeSymlink != 0 {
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
	lease, ok, err := core.NewBrainLeaseManager(h.db).Status(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "initialized": ok, "lease": lease})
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
	if vr := h.vaultRoot(); vr != "" {
		watchDirs = append(watchDirs, vr)
	}
	var browserDriver work.BrowserDriver
	if ego, err := work.NewEgoDriver(""); err == nil {
		browserDriver = ego
	}
	runner := proactive.NewSensoryRunner(h.db, proactive.SensoryRunnerConfig{
		WatchDirs:       watchDirs,
		WatchURLs:       watchURLs,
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
