// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"strings"
	"testing"
)

// The classifier's recall flag is read, never inferred: a directive that
// carries it sets it, one that does not leaves the deep-recall lane closed.
func TestParseOutputCarriesRecallIntent(t *testing.T) {
	out, err := ParseOutput(`{"kind":"answer","answer":"去年我们决定用 Go。","recall_intent":true}`)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	if out.Kind != KindAnswer || !out.RecallIntent {
		t.Fatalf("output = %+v, want an answer with recall intent", out)
	}
	out, err = ParseOutput(`{"kind":"answer","answer":"你好。"}`)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	if out.RecallIntent {
		t.Fatalf("output = %+v, want no recall intent", out)
	}
	if !strings.Contains(coreRules, "recall_intent") {
		t.Fatal("the classification prompt does not ask for the recall flag")
	}
}
