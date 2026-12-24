// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"os"
	"path/filepath"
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
			"NewLiveTempoGate(current)",
			"dreamSched.WithTempoAllow(tempoGate.Allow)",
			"WithTempoGate(tempoGate)",
			`tempoGate.Allow("collision")`,
			"NewInnerMindRunner(",
		}},
		{"web.go", []string{
			"NewLiveTempoGate(currentAutonomy)", "WithTempoGate(webGate)",
			"NewInnerMindRunner(",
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

func TestDaemonTempoFollowsSavedPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	// Simple mode (at most one registered model) is intentionally forced to
	// tempo=off. This test exercises saved-policy propagation, so give the
	// runtime the multi-model registry that makes a non-off tier meaningful.
	cfg.Models = []config.ModelConfig{{Name: "fast", Model: "fast-model"}, {Name: "primary", Model: "primary-model"}}
	if err := os.WriteFile(path, []byte("models:\n  - name: fast\n    model: fast-model\n  - name: primary\n    model: primary-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := newAutonomyRuntime(cfg, testdb.Open(t), nil, path)
	for _, tempo := range []config.Tempo{config.TempoBalanced, config.TempoOff, config.TempoLight} {
		if err := config.UpdateAutonomySection(path, config.AutonomyConfig{Tempo: tempo}); err != nil {
			t.Fatal(err)
		}
		if got := runtime.gate.Allow("speculative_prep"); got != (tempo != config.TempoOff) {
			t.Fatalf("tempo %q, allowed=%v", tempo, got)
		}
		if got := runtime.gate.Allow("research"); got != (tempo == config.TempoBalanced) {
			t.Fatalf("research %q, allowed=%v", tempo, got)
		}
	}
	if err := os.WriteFile(path, []byte("assistant: {autonomy: {tempo: typo}}"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.gate.Allow("speculative_prep") {
		t.Fatal("malformed config retained earlier spend permission")
	}
}
