// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/core"
)

// Read the persisted execution identity. A quiet task is not necessarily stuck.
func (h *handler) taskHealth(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, err := h.store.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 404, errors.New("task not found"))
		return
	}
	writeJSON(w, map[string]any{"task_id": id, "attempt_id": task.AttemptID, "version": task.StateVersion, "owner": task.OwnerNode, "state": task.State, "updated_at": task.UpdatedAt})
}

// Only expose a checkpoint recorded by the handoff transaction for this lease.
// Changed files are observations, never proof of acceptance.
func (h *handler) taskCheckpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, err := h.store.Get(r.Context(), id)
	if err != nil {
		writeErr(w, 404, errors.New("task not found"))
		return
	}
	checkpoint, err := h.store.LatestHandoff(r.Context(), id, task.AttemptID, task.OwnerNode)
	if err != nil {
		writeErr(w, 500, errors.New("cannot read checkpoint"))
		return
	}
	writeJSON(w, map[string]any{"task_id": id, "attempt_id": task.AttemptID, "handoff": checkpoint})
}

func (h *handler) taskHandoff(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Agent   string `json:"agent"`
		Device  bool   `json:"device"`
		Attempt string `json:"attempt_id"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&req) != nil {
		writeErr(w, 400, errors.New("invalid handoff"))
		return
	}
	command := strings.TrimSpace("/switch " + strings.TrimSpace(req.Agent))
	if req.Device && req.Agent == "" {
		command = "/switch-device"
	}
	if core.HandoffTarget(command) == "" || req.Attempt == "" || (req.Device && req.Agent != "") {
		writeErr(w, 400, errors.New("invalid target or missing execution identity"))
		return
	}
	id := r.PathValue("id")
	eng := h.currentEngine()
	if eng == nil {
		writeErr(w, 503, errors.New("scheduler unavailable"))
		return
	}
	result, err := eng.SendTaskNote(core.WithHandoffAttempt(r.Context(), req.Attempt), id, command, nil, true)
	if err != nil {
		writeTaskMessageErr(w, err)
		return
	}
	writeJSON(w, map[string]string{"task_id": id, "status": result.Status})
}
