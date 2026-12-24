// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/trust"
)

// TestRelayDefaultsForMesh pins the relay posture a three-node deployment
// relies on: a mesh-tier node hands frames to the relay and routes its own
// frames through it, with no trust table written. The scoped opt-ins exist
// for the sub-mesh tiers, not for the baseline.
func TestRelayDefaultsForMesh(t *testing.T) {
	tr := TrustConfig{}
	if !tr.RelayAcceptFor(trust.Mesh) {
		t.Fatal("mesh tier must be allowed to hand frames to the relay by default")
	}
	if !tr.RelayServeFor(trust.Mesh) {
		t.Fatal("mesh tier must be allowed to route its own frames through a relay by default")
	}
}

func TestUpdateNetworkSectionPreservesRelayPriority(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	peers := []PeerEntry{
		{Addr: "plain:7836"},
		{Addr: "relay-only:7836", RelayPriority: RelayPriorityFallback},
		{Addr: "guarded-relay:7836", Trust: "guarded", RelayPriority: RelayPriorityFallback},
		{Addr: "guarded-only:7836", Trust: "guarded"},
	}
	if err := UpdateNetworkSection(path, NetworkConfig{Peers: peers}); err != nil {
		t.Fatalf("UpdateNetworkSection: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Network.Peers) != len(peers) {
		t.Fatalf("peers = %+v, want %d entries", cfg.Network.Peers, len(peers))
	}
	for i, want := range peers {
		got := cfg.Network.Peers[i]
		if got != want {
			t.Errorf("peers[%d] = %+v, want %+v", i, got, want)
		}
	}
}

func TestUpdateSectionsCreateMissingParentDir(t *testing.T) {
	base := t.TempDir()
	modelsPath := filepath.Join(base, "models-dir", "config.yaml")
	if err := UpdateModelsSection(modelsPath, []ModelConfig{{Name: "m1", Model: "m1"}}); err != nil {
		t.Fatalf("UpdateModelsSection missing dir: %v", err)
	}
	mcpPath := filepath.Join(base, "mcp-dir", "config.yaml")
	if err := UpdateMCPSection(mcpPath, "echo hi"); err != nil {
		t.Fatalf("UpdateMCPSection missing dir: %v", err)
	}
	chPath := filepath.Join(base, "ch-dir", "config.yaml")
	if err := UpdateChannelsSection(chPath, ChannelsConfig{Enabled: false}); err != nil {
		t.Fatalf("UpdateChannelsSection missing dir: %v", err)
	}
	for _, p := range []string{modelsPath, mcpPath, chPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected config file at %s: %v", p, err)
		}
	}
}

func TestHardenSecretPermsCoversExtendedSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are best-effort on Windows")
	}
	cases := []struct {
		name string
		body string
	}{
		{"asr.api_key", "node:\n  name: n\nasr:\n  api_key: s\n"},
		{"search.api_key", "node:\n  name: n\nsearch:\n  api_key: s\n"},
		{"intake.github.secret", "node:\n  name: n\nintake:\n  github:\n    secret: s\n"},
		{"injection.agents", "node:\n  name: n\ninjection:\n  agents:\n    codex:\n      api_key: s\n"},
		{"channels.telegram", "node:\n  name: n\nchannels:\n  telegram:\n    bot_token: s\n"},
		{"model.headers.auth", "node:\n  name: n\nmodel:\n  headers:\n    X-API-Key: s\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			hardenSecretPerms(path, []byte(tc.body))
			st, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm()&0o077 != 0 {
				t.Fatalf("%s did not tighten perms: %o", tc.name, st.Mode().Perm())
			}
		})
	}
}
