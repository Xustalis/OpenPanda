// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"testing"
)

func TestDesktopExecQuoteAndTraySeenSet(t *testing.T) {
	got := desktopExecQuote(`/opt/Open Panda/100%/panda$1`)
	want := `"/opt/Open Panda/100%%/panda\$1"`
	if got != want {
		t.Fatalf("desktopExecQuote = %q, want %q", got, want)
	}

	seen := newTraySeenSet(2)
	if !seen.Add("a") || seen.Add("a") {
		t.Fatal("first Add(a) must return true, second false")
	}
	if !seen.Add("b") {
		t.Fatal("Add(b) must return true")
	}
	if !seen.Add("c") {
		t.Fatal("Add(c) must return true after evicting a")
	}
	if len(seen.items) != 2 {
		t.Fatalf("seen size = %d, want 2", len(seen.items))
	}
	if !seen.Add("a") {
		t.Fatal("evicted entry 'a' should be accepted again")
	}
}
