// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// Only an endpoint on this machine counts as a local model. A LAN address is
// somebody else's machine.
func TestLoopbackEndpoint(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:11434/v1": true,
		"http://localhost:8080":     true,
		"http://[::1]:1234":         true,
		"https://api.anthropic.com": false,
		"http://192.168.1.5:11434":  false,
		"127.0.0.1:11434":           false,
		"":                          false,
	}
	for raw, want := range cases {
		if got := loopbackEndpoint(raw); got != want {
			t.Errorf("loopbackEndpoint(%q) = %v, want %v", raw, got, want)
		}
	}
}

// Tainted autonomous work has no boundary other than the node's sandbox, so
// the daemon may claim isolation only when that sandbox is on and the network
// is off.
func TestAutonomySubmitterEnforcesIsolation(t *testing.T) {
	original := security.BasePolicy()
	t.Cleanup(func() { security.SetBasePolicy(original) })

	cases := []struct {
		name string
		p    security.Policy
		want bool
	}{
		{"sandbox off", security.Policy{Mode: security.ModeOff, AllowNetwork: true}, false},
		{"standard with network", security.Policy{Mode: security.ModeStandard, AllowNetwork: true}, false},
		{"standard without network", security.Policy{Mode: security.ModeStandard}, true},
		{"strict without network", security.Policy{Mode: security.ModeStrict}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			security.SetBasePolicy(tc.p)
			if got := (autonomySubmitter{}).EnforcesIsolation(); got != tc.want {
				t.Fatalf("EnforcesIsolation() = %v, want %v", got, tc.want)
			}
		})
	}
}
