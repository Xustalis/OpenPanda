// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
)

// listPendingSubPlans serves GET /api/subplans/pending.
func (h *handler) listPendingSubPlans(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	planID := strings.TrimSpace(r.URL.Query().Get("plan_id"))
	list, err := core.NewSubPlanStore(h.db).ListPending(r.Context(), planID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if list == nil {
		list = []core.SubPlanProposal{}
	}
	writeJSON(w, list)
}

// rejectSubPlan serves POST /api/subplans/{id}/reject.
func (h *handler) rejectSubPlan(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := core.NewSubPlanStore(h.db).Reject(r.Context(), id); err != nil {
		if errors.Is(err, core.ErrSubPlanNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "proposal_id": id})
}

// listColliderProposals serves GET /api/collider/proposals (non-silent only).
func (h *handler) listColliderProposals(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	col := memory.NewCollider(h.db, memory.NewUnresolvedStore(h.memoryRoot()), nil, memory.ColliderOptions{})
	list, err := col.ListProposals(r.Context(), 30)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if list == nil {
		list = []memory.ColliderProposal{}
	}
	writeJSON(w, list)
}

// resolveColliderProposal serves POST /api/collider/proposals/{id}/accept or /dismiss.
func (h *handler) resolveColliderProposal(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.db == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		col := memory.NewCollider(h.db, memory.NewUnresolvedStore(h.memoryRoot()), nil, memory.ColliderOptions{})
		if err := col.UpdateProposalStatus(r.Context(), id, status); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		// Keep the mirrored proactive card ("col-" + id) in sync, and still
		// record implicit feedback when no mirrored card row existed.
		loop := proactive.NewLoopStore(h.db)
		if rerr := loop.ResolveCard(r.Context(), "col-"+id, status); errors.Is(rerr, proactive.ErrCardNotFound) {
			delta := -0.08
			if status == "accepted" {
				delta = 0.05
			}
			_ = loop.RecordImplicitFeedback(r.Context(), "kind:collider", "kind", delta)
		}
		writeJSON(w, map[string]any{"ok": true, "proposal_id": id, "status": status})
	}
}

// assistantUpdateIntent serves POST /api/assistant/intents/{id} — updates status
// or promotes a Concern into a multi-month Campaign with sensitive-domain guardrails.
func (h *handler) assistantUpdateIntent(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("intent id is required"))
		return
	}
	var req struct {
		Action       string `json:"action"` // promote | status | archive | block
		Status       string `json:"status"`
		Horizon      string `json:"horizon"`
		NorthStarMD  string `json:"north_star_md"`
		DoneCriteria string `json:"done_criteria"`
		Bottleneck   string `json:"key_bottleneck"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	st := intent.NewStore(h.db)
	current, found, err := st.Get(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, errors.New("intent not found"))
		return
	}
	if err := intent.CheckDomainGuardrail(current, req.NorthStarMD+" "+req.DoneCriteria+" "+req.Bottleneck); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "promote":
		if err := st.PromoteToCampaign(r.Context(), id, req.Horizon, req.NorthStarMD, req.DoneCriteria); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	case "archive":
		if err := st.UpdateStatus(r.Context(), id, intent.StatusArchived); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	case "block":
		if err := st.MarkBlocked(r.Context(), id, req.Bottleneck); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	default:
		status := strings.ToLower(strings.TrimSpace(req.Status))
		if status == "" {
			writeErr(w, http.StatusBadRequest, errors.New("action or status is required"))
			return
		}
		if err := st.UpdateStatus(r.Context(), id, status); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "intent_id": id})
}

// assistantListGrants serves GET /api/assistant/grants — returns all active
// action grants alongside the registered action class catalog.
func (h *handler) assistantListGrants(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	grants, err := defense.NewGrantStore(h.db).ListActive(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if grants == nil {
		grants = []defense.Grant{}
	}
	writeJSON(w, map[string]any{
		"ok":             true,
		"grants":         grants,
		"action_classes": defense.BuiltinActionClasses,
	})
}

// assistantCreateGrant serves POST /api/assistant/grants — creates a user-confirmed
// grant for a registered action class.
func (h *handler) assistantCreateGrant(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	var req struct {
		ActionClass string `json:"action_class"`
		ScopeJSON   string `json:"scope_json"`
		TTLHours    int    `json:"ttl_hours"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	className := strings.TrimSpace(req.ActionClass)
	if _, ok := defense.BuiltinActionClasses[className]; !ok {
		writeErr(w, http.StatusBadRequest, errors.New("unknown action_class"))
		return
	}
	scopeJSON := strings.TrimSpace(req.ScopeJSON)
	if scopeJSON == "" {
		scopeJSON = "{}"
	}
	if !json.Valid([]byte(scopeJSON)) {
		writeErr(w, http.StatusBadRequest, errors.New("scope_json must be valid JSON"))
		return
	}
	var ttl time.Duration
	if req.TTLHours < 0 {
		writeErr(w, http.StatusBadRequest, errors.New("ttl_hours must not be negative"))
		return
	}
	if req.TTLHours > 0 {
		ttl = time.Duration(req.TTLHours) * time.Hour
	}
	grant, err := defense.NewGrantStore(h.db).CreateUserGrant(r.Context(), className, scopeJSON, ttl, "user_confirmed")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "grant": grant})
}

// assistantRevokeGrant serves DELETE /api/assistant/grants/{id}.
func (h *handler) assistantRevokeGrant(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("database not attached"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeErr(w, http.StatusBadRequest, errors.New("grant id is required"))
		return
	}
	if err := defense.NewGrantStore(h.db).Revoke(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "revoked": id})
}
