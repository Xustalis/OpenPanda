// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import "testing"

func TestIsLocalModelURLPrivateAndLinkLocal(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"http://127.0.0.1:11434/v1", true},
		{"http://localhost:11434/v1", true},
		{"http://[::1]:11434/v1", true},
		// Private-network endpoints (LAN / Tailscale) count as local.
		{"http://192.168.1.20:11434/v1", true},
		{"http://10.0.0.5:11434/v1", true},
		{"http://172.16.3.4:11434/v1", true},
		{"http://[fd7a:115c:a1e0::1]:11434/v1", true},
		{"http://169.254.1.2:11434/v1", true},
		{"http://my-host.local:11434/v1", true},
		{"http://box.tail1234.ts.net:11434/v1", true},
		{"http://panda-tailscale:11434/v1", true},
		{"http://box.panda-tailscale.ts.net:11434/v1", true},
		{"https://panda-tailscale.attacker.com/v1", false},
		// Public endpoints stay remote.
		{"https://api.example.com/v1", false},
		{"https://8.8.8.8/v1", false},
		{"", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := IsLocalModelURL(tc.url); got != tc.want {
			t.Errorf("IsLocalModelURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}
