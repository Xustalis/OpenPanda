// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"errors"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/config"
)

// ErrTempoOff is returned when a background entry is invoked while
// assistant.autonomy.tempo is off (or does not allow the requested purpose).
var ErrTempoOff = errors.New("proactive: tempo is off")

// TempoGate wraps every background proactive entry point so that tempo=off
// structurally guarantees zero background LLM calls.
type TempoGate struct {
	cfg     config.AutonomyConfig
	current func() config.AutonomyConfig
}

// NewTempoGate creates a gate bound to the given autonomy config.
func NewTempoGate(cfg config.AutonomyConfig) *TempoGate {
	cfg.Normalize()
	return &TempoGate{cfg: cfg}
}

// NewLiveTempoGate checks the latest policy even when a worker outlives a config change.
func NewLiveTempoGate(current func() config.AutonomyConfig) *TempoGate {
	return &TempoGate{current: current}
}

// Allow reports whether purpose is permitted under the active tempo tier.
// Foreground ("primary") is never blocked by the background tempo gate.
func (g *TempoGate) Allow(purpose string) bool {
	if strings.EqualFold(strings.TrimSpace(purpose), "primary") {
		return true
	}
	if g == nil {
		return false
	}
	if g.current != nil {
		return g.current().TempoAllows(purpose)
	}
	return g.cfg.TempoAllows(purpose)
}

// Wrap executes fn only when Allow(purpose) is true; otherwise it returns
// ErrTempoOff without calling fn.
func (g *TempoGate) Wrap(purpose string, fn func() error) error {
	if !g.Allow(purpose) {
		return ErrTempoOff
	}
	if fn == nil {
		return nil
	}
	return fn()
}
