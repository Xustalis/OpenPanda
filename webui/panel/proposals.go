// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/memory"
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
	col := memory.NewCollider(h.db, nil, nil, memory.ColliderOptions{})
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
		col := memory.NewCollider(h.db, nil, nil, memory.ColliderOptions{})
		if err := col.UpdateProposalStatus(r.Context(), id, status); err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "proposal_id": id, "status": status})
	}
}
