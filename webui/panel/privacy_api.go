// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// privacySummaryDays is the window the console's egress page reads. Thirty
// days is what the design asks for; the policy accepts any window, this is
// simply the one the endpoint pins.
const privacySummaryDays = 30

func (h *handler) privacyPolicy() *security.EgressPolicy {
	return security.NewEgressPolicy(h.db, security.NewAudit(h.db))
}

type privacySummaryView struct {
	Days         int                           `json:"days"`
	Since        int64                         `json:"since"`
	Providers    []security.EgressScopeSummary `json:"providers"`
	Sources      []security.EgressScopeSummary `json:"sources"`
	Pauses       []security.EgressPause        `json:"pauses"`
	Tiers        map[string]string             `json:"tiers"`
	TierValues   []string                      `json:"tier_values"`
	GlobalPaused bool                          `json:"global_paused"`
}

// privacySummary serves GET /api/privacy/egress — the 30-day per-provider and
// per-source view over egress_ledger, plus the live pause list and tiers.
func (h *handler) privacySummary(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	p := h.privacyPolicy()
	sum, err := p.Summary(r.Context(), privacySummaryDays)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("egress summary failed"))
		return
	}
	pauses, err := p.Pauses(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("egress pause list failed"))
		return
	}
	tiers, err := p.Tiers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("privacy tier list failed"))
		return
	}
	view := privacySummaryView{
		Days:       sum.Days,
		Since:      sum.Since,
		Providers:  sum.Providers,
		Sources:    sum.Sources,
		Pauses:     pauses,
		Tiers:      tiers,
		TierValues: security.AllPrivacyTiers(),
	}
	for _, pause := range pauses {
		if pause.Paused && pause.ScopeKind == security.ScopeGlobal {
			view.GlobalPaused = true
		}
	}
	writeJSON(w, view)
}

type privacyPauseRequest struct {
	ScopeKind  string `json:"scope_kind"`
	ScopeValue string `json:"scope_value"`
	Paused     *bool  `json:"paused"`
	Reason     string `json:"reason"`
}

// privacySetPause serves POST /api/privacy/pause — the one-click switch by
// source, by provider, or globally. An absent "paused" means "pause now",
// which is what a one-click control means; resuming must say so explicitly.
func (h *handler) privacySetPause(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req privacyPauseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	kind, value, err := config.NormalizePauseScope(req.ScopeKind, req.ScopeValue)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	paused := true
	if req.Paused != nil {
		paused = *req.Paused
	}
	if err := h.privacyPolicy().SetPause(r.Context(), kind, value, paused, req.Reason); err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("write pause failed"))
		return
	}
	writeJSON(w, map[string]any{
		"scope_kind":  kind,
		"scope_value": value,
		"paused":      paused,
		"reason":      strings.TrimSpace(req.Reason),
	})
}

type privacyTierRequest struct {
	Source string `json:"source"`
	Tier   string `json:"tier"`
}

// privacySetTier serves POST /api/privacy/tier — the per-source privacy tier.
// Raising a source to local_only answers with the capability-downgrade note,
// because the cloud capability really is gone for that source.
func (h *handler) privacySetTier(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req privacyTierRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		writeErr(w, http.StatusBadRequest, errors.New("source is required"))
		return
	}
	if !config.ValidPrivacyTier(req.Tier) {
		writeErr(w, http.StatusBadRequest, errors.New("unknown privacy tier"))
		return
	}
	tier := config.NormalizePrivacyTier(req.Tier)
	if err := h.privacyPolicy().SetTier(r.Context(), source, tier); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{
		"source": source,
		"tier":   tier,
		"note":   config.TierCapabilityNote(tier),
	})
}
