// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import "testing"

func TestClassifyOrigin(t *testing.T) {
	cases := []struct {
		name              string
		hint              string
		tainted, external bool
		want              OriginClass
	}{
		{"external content is never trusted", "owner", false, true, OriginUntrusted},
		{"system hint wins over agent", "system", false, false, OriginSystem},
		{"tainted turn downgrades owner", "owner", true, false, OriginUntrusted},
		{"owner hint", "owner", false, false, OriginOwner},
		{"empty hint is agent", "", false, false, OriginAgent},
		{"unknown hint is agent", "whatever", false, false, OriginAgent},
		{"unknown hint under taint is untrusted", "whatever", true, false, OriginUntrusted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyOrigin(c.hint, c.tainted, c.external); got != c.want {
				t.Errorf("ClassifyOrigin(%q, %v, %v) = %q, want %q", c.hint, c.tainted, c.external, got, c.want)
			}
		})
	}
}

func TestPromotable(t *testing.T) {
	cases := []struct {
		origin OriginClass
		kind   SessionKind
		want   bool
	}{
		{OriginOwner, SessionInteractive, true},
		{OriginAgent, SessionInteractive, true},
		{OriginAgent, SessionBackground, true},
		{OriginAgent, SessionSubagent, true},
		{OriginUntrusted, SessionInteractive, false},
		{OriginSystem, SessionInteractive, false},
		{OriginOwner, SessionHeartbeat, false},
		{OriginAgent, SessionCron, false},
		{OriginUntrusted, SessionHeartbeat, false},
	}
	for _, c := range cases {
		if got := Promotable(c.origin, c.kind); got != c.want {
			t.Errorf("Promotable(%q, %q) = %v, want %v", c.origin, c.kind, got, c.want)
		}
	}
}
