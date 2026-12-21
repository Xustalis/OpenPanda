// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import "testing"

func TestNormalizePrivacyTier(t *testing.T) {
	tests := []struct {
		in    string
		want  string
		valid bool
	}{
		{"", PrivacyTierStandard, true},
		{"standard", PrivacyTierStandard, true},
		{"  STRICT ", PrivacyTierStrict, true},
		{"local_only", PrivacyTierLocalOnly, true},
		{"LOCAL_ONLY", PrivacyTierLocalOnly, true},
		{"bogus", PrivacyTierStandard, false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			if got := ValidPrivacyTier(tc.in); got != tc.valid {
				t.Fatalf("ValidPrivacyTier(%q) = %v, want %v", tc.in, got, tc.valid)
			}
			if got := NormalizePrivacyTier(tc.in); got != tc.want {
				t.Fatalf("NormalizePrivacyTier(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestNormalizePauseScope(t *testing.T) {
	tests := []struct {
		name      string
		kind      string
		value     string
		wantKind  string
		wantValue string
		wantErr   bool
	}{
		{"global ignores value", "global", "whatever", PauseScopeGlobal, PauseScopeGlobalValue, false},
		{"global blank value", "global", "", PauseScopeGlobal, PauseScopeGlobalValue, false},
		{"source", " Source ", "imap_mail", PauseScopeSource, "imap_mail", false},
		{"provider", "provider", "deepseek", PauseScopeProvider, "deepseek", false},
		{"source without value", "source", "  ", "", "", true},
		{"provider without value", "provider", "", "", "", true},
		{"unknown kind", "planet", "earth", "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kind, value, err := NormalizePauseScope(tc.kind, tc.value)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got kind=%q value=%q", kind, value)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if kind != tc.wantKind || value != tc.wantValue {
				t.Fatalf("got (%q, %q), want (%q, %q)", kind, value, tc.wantKind, tc.wantValue)
			}
		})
	}
}

func TestIsLocalModel(t *testing.T) {
	tests := []struct {
		name string
		m    ModelConfig
		want bool
	}{
		{"ollama provider", ModelConfig{Provider: "ollama", BaseURL: "https://api.example.com/v1"}, true},
		{"local source", ModelConfig{Source: "local", BaseURL: "https://api.example.com/v1"}, true},
		{"loopback base url", ModelConfig{BaseURL: "http://127.0.0.1:11434/v1"}, true},
		{"localhost base url", ModelConfig{BaseURL: "http://localhost:1234/v1"}, true},
		{"cloud base url", ModelConfig{Provider: "deepseek", BaseURL: "https://api.deepseek.com/anthropic"}, false},
		{"empty", ModelConfig{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLocalModel(tc.m); got != tc.want {
				t.Fatalf("IsLocalModel(%+v) = %v, want %v", tc.m, got, tc.want)
			}
		})
	}
}

func TestTierCapabilityNoteIsHonest(t *testing.T) {
	local := TierCapabilityNote(PrivacyTierLocalOnly)
	if local.Key == "" || local.Text == "" {
		t.Fatalf("local_only note = %+v, want a key and a text", local)
	}
	if got := TierCapabilityNote(PrivacyTierStandard); got.Key != "" || got.Text != "" {
		t.Fatalf("standard tier carried a note: %+v", got)
	}
	if got := TierCapabilityNote("bogus"); got.Key != "" {
		t.Fatalf("unknown tier produced a note: %+v", got)
	}
}
