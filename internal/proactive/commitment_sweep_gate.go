// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import "time"

// dueCommitmentSweep throttles the deterministic commitment extraction and
// follow-up draft sweep to once per commitmentSweepInterval per process.
func (r *InnerMindRunner) dueCommitmentSweep(now time.Time) bool {
	if r == nil {
		return false
	}
	r.commitmentMu.Lock()
	defer r.commitmentMu.Unlock()
	return r.lastCommitmentSweep.IsZero() || now.Sub(r.lastCommitmentSweep) >= commitmentSweepInterval
}

func (r *InnerMindRunner) markCommitmentSweep(now time.Time) {
	if r == nil {
		return
	}
	r.commitmentMu.Lock()
	r.lastCommitmentSweep = now
	r.commitmentMu.Unlock()
}
