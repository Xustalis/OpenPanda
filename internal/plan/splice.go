// SPDX-License-Identifier: AGPL-3.0-or-later

package plan

import (
	"fmt"
	"strings"
)

// SpliceSubPlan dynamically splices a sub-main node's proposed sub-plan into
// parent right after afterStageID.
//
// Rules (thin constitution):
//   - Every stage in sub is namespaced as "<afterStageID>__<subStageID>" so
//     sub-stage IDs stay valid under ValidID ([A-Za-z0-9_-]) and cannot collide
//     with sibling branches.
//   - Root stages of sub (empty Needs) automatically depend on afterStageID.
//   - Any stage in parent that originally depended on afterStageID is rewired
//     to depend on the leaf stages of sub, preserving causal ordering.
//   - The merged plan is validated through Validate (MaxStages, ValidID,
//     acyclic DAG) before returning.
func SpliceSubPlan(parent Plan, afterStageID string, sub Plan) (Plan, error) {
	if err := Validate(parent); err != nil {
		return Plan{}, fmt.Errorf("splice: invalid parent plan: %w", err)
	}
	if len(sub.Stages) == 0 {
		return Plan{}, fmt.Errorf("splice: sub-plan has no stages")
	}
	if strings.TrimSpace(sub.Goal) == "" {
		sub.Goal = parent.Goal
	}
	if err := Validate(sub); err != nil {
		return Plan{}, fmt.Errorf("splice: invalid sub-plan: %w", err)
	}

	foundAnchor := false
	existing := make(map[string]bool, len(parent.Stages))
	for _, s := range parent.Stages {
		existing[s.ID] = true
		if s.ID == afterStageID {
			foundAnchor = true
		}
	}
	if !foundAnchor {
		return Plan{}, fmt.Errorf("splice: anchor stage %q not found in parent plan", afterStageID)
	}

	// Build namespaced ID map and find sub-plan leaves (stages nobody in sub depends on).
	idMap := make(map[string]string, len(sub.Stages))
	dependedOn := make(map[string]bool, len(sub.Stages))
	for _, s := range sub.Stages {
		nsID := afterStageID + "__" + s.ID
		if !ValidID(nsID) {
			return Plan{}, fmt.Errorf("splice: namespaced stage id %q is invalid or exceeds 64 chars", nsID)
		}
		if existing[nsID] {
			return Plan{}, fmt.Errorf("splice: namespaced stage id %q already exists in parent plan", nsID)
		}
		idMap[s.ID] = nsID
		for _, dep := range s.Needs {
			dependedOn[dep] = true
		}
	}

	var leafIDs []string
	for _, s := range sub.Stages {
		if !dependedOn[s.ID] {
			leafIDs = append(leafIDs, idMap[s.ID])
		}
	}

	merged := Plan{
		Objectives: parent.Objectives,
		Goal:       parent.Goal,
		Stages:     make([]Stage, 0, len(parent.Stages)+len(sub.Stages)),
	}

	for _, ps := range parent.Stages {
		cp := ps
		if len(ps.Needs) > 0 {
			var newNeeds []string
			for _, dep := range ps.Needs {
				if dep == afterStageID {
					newNeeds = append(newNeeds, leafIDs...)
				} else {
					newNeeds = append(newNeeds, dep)
				}
			}
			cp.Needs = newNeeds
		}
		merged.Stages = append(merged.Stages, cp)

		// Insert spliced sub-stages immediately after the anchor for readability.
		if ps.ID == afterStageID {
			for _, ss := range sub.Stages {
				sc := ss
				sc.ID = idMap[ss.ID]
				if len(ss.Needs) == 0 {
					sc.Needs = []string{afterStageID}
				} else {
					rewired := make([]string, len(ss.Needs))
					for i, dep := range ss.Needs {
						rewired[i] = idMap[dep]
					}
					sc.Needs = rewired
				}
				merged.Stages = append(merged.Stages, sc)
			}
		}
	}

	if err := Validate(merged); err != nil {
		return Plan{}, fmt.Errorf("splice: merged plan invalid: %w", err)
	}
	return merged, nil
}
