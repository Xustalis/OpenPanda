// SPDX-License-Identifier: AGPL-3.0-or-later

package version

import "testing"

// TestProvenanceClass pins the normalizer every reporting surface shares:
// defined classes pass through; the unset default and any unrecognized
// injected stamp fold to "unsigned" — never "" — so a dev build stays
// distinguishable from a pre-provenance peer that sends nothing.
// TestDisplayUsesCodename pins the human-facing identity format: the semver
// carries the codename when one is set and falls back to the bare version
// when it is empty.
func TestDisplayUsesCodename(t *testing.T) {
	origVersion, origCodename := Version, Codename
	t.Cleanup(func() { Version, Codename = origVersion, origCodename })

	Version, Codename = "1.2.3", "Cynosure"
	if got, want := Display(), "v1.2.3 Cynosure"; got != want {
		t.Errorf("Display() = %q, want %q", got, want)
	}
	Codename = ""
	if got, want := Display(), "v1.2.3"; got != want {
		t.Errorf("Display() without codename = %q, want %q", got, want)
	}
}

func TestProvenanceClass(t *testing.T) {
	orig := Provenance
	t.Cleanup(func() { Provenance = orig })

	cases := []struct {
		stamp string
		want  string
	}{
		{"", ProvenanceUnsigned},
		{ProvenanceRelease, ProvenanceRelease},
		{ProvenanceSelf, ProvenanceSelf},
		{ProvenanceUnsigned, ProvenanceUnsigned},
		{"banana", ProvenanceUnsigned},
		{"SELF", ProvenanceUnsigned},
	}
	for _, tc := range cases {
		Provenance = tc.stamp
		if got := ProvenanceClass(); got != tc.want {
			t.Errorf("ProvenanceClass(%q) = %q, want %q", tc.stamp, got, tc.want)
		}
	}
}
