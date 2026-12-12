// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"testing"
)

// TestEveryBackgroundEntryIsTempoGated locks the wiring behind the
// living-partner red line "tempo = off 时产生任何后台自主 LLM 调用". The gate
// itself is unit-tested in internal/proactive; what broke in practice was a
// background entry built without one — the dream scheduler and `panda web`'s
// sensory runner both shipped that way, so the node kept calling a model at
// the default tempo.
//
// This is a guard on the wiring, not a proof of zero calls: it fails when a
// daemon entry loses its gate, and the unit tests in internal/memory and
// internal/proactive cover what the gate does once attached.
func TestEveryBackgroundEntryIsTempoGated(t *testing.T) {
	cases := []struct {
		file    string
		needles []string
	}{
		{"main.go", []string{
			"NewTempoGate(cfg.Assistant.Autonomy)",
			"dreamSched.WithTempoAllow(tempoGate.Allow)",
			"WithTempoGate(tempoGate)",
			`tempoGate.Allow("collision")`,
		}},
		{"web.go", []string{
			"WithTempoGate(proactive.NewTempoGate(cfg.Assistant.Autonomy))",
		}},
	}
	for _, tc := range cases {
		raw, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		for _, needle := range tc.needles {
			if !bytes.Contains(raw, []byte(needle)) {
				t.Fatalf("%s no longer gates a background entry: %q is missing — a model-backed background loop must be built behind a tempo gate", tc.file, needle)
			}
		}
	}
}
