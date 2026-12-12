// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// Query expansion is on unless the user turns it off; the explicit flag
// tells the engine whether the user made that choice.
func TestQueryExpansionExplicit(t *testing.T) {
	enabled, explicit := (AssistantConfig{}).QueryExpansionExplicit()
	if !enabled || explicit {
		t.Fatalf("unset = (%v, %v), want (true, false)", enabled, explicit)
	}
	on := true
	if enabled, explicit := (AssistantConfig{QueryExpansion: &on}).QueryExpansionExplicit(); !enabled || !explicit {
		t.Fatalf("true = (%v, %v), want (true, true)", enabled, explicit)
	}
	off := false
	if enabled, explicit := (AssistantConfig{QueryExpansion: &off}).QueryExpansionExplicit(); enabled || !explicit {
		t.Fatalf("false = (%v, %v), want (false, true)", enabled, explicit)
	}
}

func TestQueryExpansionYAMLKey(t *testing.T) {
	var cfg AssistantConfig
	if err := yaml.Unmarshal([]byte("query_expansion: false\n"), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.QueryExpansion == nil || *cfg.QueryExpansion {
		t.Fatalf("query_expansion: false did not parse: %+v", cfg.QueryExpansion)
	}
}
