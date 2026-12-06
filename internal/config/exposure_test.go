// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadExposureYAML(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// TestFreshInstallIsLANExposed pins the default a person meets on the second
// device: no config file means a node the LAN can reach and discover, with
// the console still on this machine.
func TestFreshInstallIsLANExposed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Network.Exposure(); got != ExposureLAN {
		t.Fatalf("exposure = %q, want lan", got)
	}
	if cfg.Network.ListenAddr != "0.0.0.0:7836" {
		t.Errorf("listen_addr = %q, want the wildcard bind", cfg.Network.ListenAddr)
	}
	if cfg.Network.PanelAddr != "127.0.0.1:7840" {
		t.Errorf("panel_addr = %q, the console must stay on loopback in lan mode", cfg.Network.PanelAddr)
	}
	if cfg.Network.UDPListen != "" {
		t.Errorf("udp_listen = %q, want empty (follows the bus port on every interface)", cfg.Network.UDPListen)
	}
	if !cfg.Network.DiscoveryEnabled() || cfg.Network.DiscoveryAddrOrDefault() != ":7837" || !cfg.Network.DiscoveryAutoDial {
		t.Errorf("discovery = %q/%v, want the default :7837 listener with auto-dial", cfg.Network.DiscoveryAddr, cfg.Network.DiscoveryAutoDial)
	}
}

// TestExplicitLoopbackRewritesEveryBind is also the shape every 0.1.5–0.1.7
// install has on disk: `panda init` wrote loopback next to the legacy binds.
// The lan default is what an absent mode means — it must leave that file a
// loopback node until the operator edits the line.
func TestExplicitLoopbackRewritesEveryBind(t *testing.T) {
	cfg := loadExposureYAML(t, `
network:
  exposure_mode: loopback
  listen_addr: "0.0.0.0:9001"
  panel_addr: "0.0.0.0:9002"
  udp_listen: ":9003"
  discovery_addr: ":9004"
  discovery_auto_dial: true
`)
	if cfg.Network.ListenAddr != "127.0.0.1:9001" {
		t.Errorf("listen_addr = %q", cfg.Network.ListenAddr)
	}
	if cfg.Network.PanelAddr != "127.0.0.1:9002" {
		t.Errorf("panel_addr = %q", cfg.Network.PanelAddr)
	}
	if cfg.Network.UDPListen != "127.0.0.1:9001" {
		t.Errorf("udp_listen = %q, want the WS port on loopback", cfg.Network.UDPListen)
	}
	if cfg.Network.DiscoveryAddr != "off" || cfg.Network.DiscoveryAutoDial {
		t.Errorf("discovery not disabled: %q/%v", cfg.Network.DiscoveryAddr, cfg.Network.DiscoveryAutoDial)
	}
}

func TestExistingExplicitBindStaysLegacy(t *testing.T) {
	cfg := loadExposureYAML(t, `
network:
  listen_addr: "0.0.0.0:7836"
  discovery_auto_dial: true
`)
	if got := cfg.Network.Exposure(); got != ExposureLegacy {
		t.Fatalf("exposure = %q, want legacy", got)
	}
	if cfg.Network.ListenAddr != "0.0.0.0:7836" {
		t.Errorf("legacy bind was rewritten to %q", cfg.Network.ListenAddr)
	}
	if cfg.Network.DiscoveryAddr != "" || !cfg.Network.DiscoveryAutoDial {
		t.Errorf("legacy discovery defaults changed: %q/%v", cfg.Network.DiscoveryAddr, cfg.Network.DiscoveryAutoDial)
	}
}

// TestDiscoveryEnabledAgreesWithExposure pins the one rule the pairing
// surfaces read: a loopback or public node never reports discovery on, even
// when its file still spells the discovery defaults out, while lan and legacy
// follow discovery_addr. The cause is what an empty device list prints, so it
// is asserted with it.
func TestDiscoveryEnabledAgreesWithExposure(t *testing.T) {
	const addrOff = `network.discovery_addr: "off"`
	const loopbackCause = "network.exposure_mode: loopback"
	cases := []struct {
		name  string
		net   NetworkConfig
		on    bool
		cause string
	}{
		{"fresh install file", NetworkConfig{ExposureMode: ExposureLAN, ListenAddr: "0.0.0.0:7836", DiscoveryAutoDial: true}, true, ""},
		// `panda init` wrote this shape for every 0.1.5–0.1.7 install.
		{"explicit loopback beside the legacy binds", NetworkConfig{ExposureMode: ExposureLoopback, ListenAddr: "0.0.0.0:7836", DiscoveryAutoDial: true}, false, loopbackCause},
		{"loopback with a discovery bind", NetworkConfig{ExposureMode: ExposureLoopback, DiscoveryAddr: ":7837"}, false, loopbackCause},
		{"unnormalised default", Default().Network, true, ""},
		{"blank mode is the default", NetworkConfig{}, true, ""},
		{"public", NetworkConfig{ExposureMode: ExposurePublic}, false, "network.exposure_mode: public"},
		{"lan switched off", NetworkConfig{ExposureMode: ExposureLAN, DiscoveryAddr: "off"}, false, addrOff},
		{"legacy default", NetworkConfig{ExposureMode: ExposureLegacy}, true, ""},
		{"legacy switched off", NetworkConfig{ExposureMode: ExposureLegacy, DiscoveryAddr: "off"}, false, addrOff},
	}
	for _, tc := range cases {
		if got := tc.net.DiscoveryEnabled(); got != tc.on {
			t.Errorf("%s: DiscoveryEnabled() = %v, want %v", tc.name, got, tc.on)
		}
		if got := tc.net.DiscoveryOffCause(); got != tc.cause {
			t.Errorf("%s: DiscoveryOffCause() = %q, want %q", tc.name, got, tc.cause)
		}
	}
}

func TestLANExposureRefusesPublicListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "network:\n  exposure_mode: lan\n  listen_addr: \"203.0.113.7:7836\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("lan exposure accepted a public listen_addr")
	}
}

func TestLANExposureKeepsPrivateBind(t *testing.T) {
	cfg := loadExposureYAML(t, `
network:
  exposure_mode: lan
  listen_addr: "192.168.1.10:7836"
`)
	if cfg.Network.ListenAddr != "192.168.1.10:7836" {
		t.Errorf("private bind rewritten: %q", cfg.Network.ListenAddr)
	}
	if cfg.Network.PanelAddr != "127.0.0.1:7840" {
		t.Errorf("lan widened the console: %q", cfg.Network.PanelAddr)
	}
}

func TestPublicExposureFailsClosed(t *testing.T) {
	cases := map[string]string{
		"no secret": `
network:
  exposure_mode: public
  listen_addr: "0.0.0.0:7836"
`,
		"cleartext": `
network:
  exposure_mode: public
  shared_secret: "s"
  allow_cleartext: true
`,
		"wide console without token": `
network:
  exposure_mode: public
  shared_secret: "s"
  panel_addr: "0.0.0.0:7840"
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatal("public exposure accepted an unsafe config")
			}
		})
	}
}

func TestPublicExposureHardensDefaults(t *testing.T) {
	cfg := loadExposureYAML(t, `
network:
  exposure_mode: public
  shared_secret: "s"
  discovery_addr: ":7837"
  discovery_auto_dial: true
`)
	if cfg.Network.DiscoveryAddr != "off" || cfg.Network.DiscoveryAutoDial {
		t.Errorf("public discovery not disabled: %q/%v", cfg.Network.DiscoveryAddr, cfg.Network.DiscoveryAutoDial)
	}
	if cfg.Network.MaxConnectionsPerIP <= 0 {
		t.Error("public exposure left the per-IP connection limit unlimited")
	}
}

func TestInvalidExposureModeRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("network:\n  exposure_mode: everywhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("unknown exposure mode accepted")
	}
}

func TestExposureEnvOverridesOnDiskMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("network:\n  exposure_mode: legacy\n  listen_addr: \"0.0.0.0:7836\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENPANDA_EXPOSURE_MODE", "loopback")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Network.Exposure() != ExposureLoopback || cfg.Network.ListenAddr != "127.0.0.1:7836" {
		t.Errorf("env override ignored: %s / %s", cfg.Network.Exposure(), cfg.Network.ListenAddr)
	}
}

func TestBindClassifiers(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:1", "localhost:1", "[::1]:1"} {
		if !IsLoopbackBind(addr) {
			t.Errorf("%q classified as non-loopback", addr)
		}
	}
	for _, addr := range []string{"0.0.0.0:1", "192.168.1.1:1", "203.0.113.1:1", "garbage"} {
		if IsLoopbackBind(addr) {
			t.Errorf("%q classified as loopback", addr)
		}
	}
	for _, addr := range []string{"0.0.0.0:1", "[::]:1", "192.168.1.1:1", "10.0.0.1:1", "100.88.1.2:1"} {
		if !IsPrivateBind(addr) {
			t.Errorf("%q classified as public", addr)
		}
	}
	for _, addr := range []string{"203.0.113.1:1", "8.8.8.8:1", "garbage"} {
		if IsPrivateBind(addr) {
			t.Errorf("%q classified as private", addr)
		}
	}
}

// Default() is what `panda init` and every section writer materialise on
// disk. A node with no config file is a lan node (Load says so), so the
// marshalled defaults must resolve the same way: writing the binds with an
// empty exposure_mode made resolveExposureMode read the file back as LEGACY,
// and doctor flagged a brand-new install for a mode its owner never chose.
func TestMarshalledDefaultsResolveToLAN(t *testing.T) {
	out, err := marshalYAML(Default())
	if err != nil {
		t.Fatal(err)
	}
	if mode := resolveExposureMode(out, false); mode != ExposureLAN {
		t.Fatalf("defaults resolve to %q, want lan", mode)
	}
}

// A pre-0.1.5 document that only declared a bind must keep reading as legacy
// even though Default() names lan — that is the compatibility rule
// `init --force` relies on when it merges an old file over the defaults.
func TestResolveExposureKeepsLegacyDocuments(t *testing.T) {
	raw := []byte("network:\n  listen_addr: \"0.0.0.0:7836\"\n")
	if got := ResolveExposure(raw); got != ExposureLegacy {
		t.Fatalf("ResolveExposure = %q, want legacy", got)
	}
	if got := ResolveExposure([]byte("network:\n  exposure_mode: lan\n  listen_addr: \"0.0.0.0:7836\"\n")); got != ExposureLAN {
		t.Fatalf("ResolveExposure = %q, want lan", got)
	}
}
