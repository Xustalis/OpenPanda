// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBriefCompilerMemoryIsolationWall(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st)

	// 1. Whitelisted global working habit -> MUST appear.
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{
		Scope: "user", AttrKey: "go.cgo", Content: "Always keep CGO_ENABLED=0 and pure-Go sqlite", ShareableToAgents: true,
	})
	// 2. Private personal memory (shareable_to_agents=false) -> MUST NOT leak.
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{
		Scope: "user", AttrKey: "personal.secret", Content: "Private family medical note", ShareableToAgents: false,
	})
	// 3. Sibling project memory -> MUST NOT leak into project:alpha.
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{
		Scope: "project:beta", AttrKey: "beta.rule", Content: "Beta-only deploy target", ShareableToAgents: false,
	})
	// 4. Post-task distillation for project:alpha -> MUST appear for alpha only.
	if _, err := bc.DistillPostTask(ctx, "alpha", "alpha.pitfall", "Run make eval-assistant before PR"); err != nil {
		t.Fatalf("DistillPostTask: %v", err)
	}

	brief, err := bc.Compile(ctx, "alpha")
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !strings.Contains(brief, "<cognitive_proxy_brief>") || !strings.Contains(brief, "CGO_ENABLED=0") || !strings.Contains(brief, "make eval-assistant") {
		t.Fatalf("missing expected whitelisted/project lines in brief:\n%s", brief)
	}
	if strings.Contains(brief, "Private family medical note") {
		t.Fatalf("ISOLATION WALL BREACH: private personal memory leaked into agent brief:\n%s", brief)
	}
	if strings.Contains(brief, "Beta-only deploy target") {
		t.Fatalf("ISOLATION WALL BREACH: sibling project memory leaked into agent brief:\n%s", brief)
	}
}
