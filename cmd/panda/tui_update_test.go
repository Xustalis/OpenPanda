// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !lite

package main

import (
	"testing"
	"time"
)

func TestTUIInjectQueuedDoesNotQuitAndRespectsPendingMax(t *testing.T) {
	m := newTestTUI(t)
	m.mode = modeAsking
	cancelled := false
	m.stream = newTestStream(&cancelled)
	// Simulate a recent manual interrupt within interruptWindow.
	m.lastInterrupt = time.Now()

	nm, _ := m.injectQueued("urgent follow-up")
	tm := nm.(tuiModel)
	if tm.quitting {
		t.Fatal("injectQueued (Ctrl+X) must not trigger double-tap quit within interruptWindow")
	}
	if !cancelled {
		t.Fatal("injectQueued must cancel the in-flight stream")
	}

	// Respect pendingMax when queue is already full.
	m2 := newTestTUI(t)
	m2.mode = modeAsking
	cancelled2 := false
	m2.stream = newTestStream(&cancelled2)
	m2.pendingInputs = make([]string, pendingMax)
	nm2, _ := m2.injectQueued("overflow")
	tm2 := nm2.(tuiModel)
	if len(tm2.pendingInputs) != pendingMax {
		t.Fatalf("injectQueued grew queue past pendingMax: len=%d", len(tm2.pendingInputs))
	}
	if cancelled2 {
		t.Fatal("injectQueued must not cancel in-flight stream when refusing due to pendingMax")
	}
	if tm2.ta.Value() != "overflow" {
		t.Fatalf("refused injectQueued draft should return to textarea, got %q", tm2.ta.Value())
	}
}
