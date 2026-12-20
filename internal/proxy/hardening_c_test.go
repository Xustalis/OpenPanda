// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubProxyCompleter struct{ reply string }

func (s stubProxyCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	return s.reply, nil
}

func TestAlterEgoPreparesPromptBeforeSubmitter(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	var seenPrompt string
	ae := NewAlterEgo(db).WithSubmitter(func(_ context.Context, tr ProxyTrack, _ string) (string, error) {
		seenPrompt = tr.PreparedPrompt
		return "task-123", nil
	})
	plan, err := ae.PlanDelegation(ctx, "ship v0.2.0", "alpha", nil, stubProxyCompleter{
		reply: `{"tracks":[{"id":"t1","title":"Draft tests","kind":"autonomous_code","instruction":"Write unit tests","success_criteria":"go test passes"}]}`,
	})
	if err != nil {
		t.Fatalf("PlanDelegation: %v", err)
	}
	if len(plan.AutonomousTracks) != 1 {
		t.Fatalf("expected 1 track, got %+v", plan.AutonomousTracks)
	}
	if !strings.Contains(seenPrompt, "Write unit tests") {
		t.Fatalf("expected submitter to receive populated PreparedPrompt, got %q", seenPrompt)
	}
}
