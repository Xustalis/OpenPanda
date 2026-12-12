// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestGrantStoreAndCommitmentLedger(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	gs := NewGrantStore(db)

	// Non-user source must be rejected.
	if _, err := gs.CreateUserGrant(ctx, "mail.send", "{}", time.Hour, "llm_auto"); !errors.Is(err, ErrGrantSourceRejected) {
		t.Fatalf("expected ErrGrantSourceRejected, got %v", err)
	}

	g, err := gs.CreateUserGrant(ctx, "calendar.write", `{"calendar":"work"}`, time.Hour, "user_confirmed")
	if err != nil {
		t.Fatalf("CreateUserGrant: %v", err)
	}
	if ok, err := gs.HasActiveGrant(ctx, "calendar.write"); err != nil || !ok {
		t.Fatalf("expected active grant, ok=%v err=%v", ok, err)
	}
	if err := gs.Revoke(ctx, g.GrantID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if ok, err := gs.HasActiveGrant(ctx, "calendar.write"); err != nil || ok {
		t.Fatalf("expected revoked grant inactive, ok=%v err=%v", ok, err)
	}

	cl := NewCommitmentLedger(db)
	c, err := cl.RecordDraft(ctx, "competition-committee", "Submit team roster by Friday", "commitment.accept", time.Now().Add(48*time.Hour).Unix())
	if err != nil || c.Status != "draft" {
		t.Fatalf("RecordDraft: c=%+v err=%v", c, err)
	}
	if err := cl.Confirm(ctx, c.CommitmentID, g.GrantID); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	list, err := cl.List(ctx, 10)
	if err != nil || len(list) != 1 || list[0].Status != "confirmed" {
		t.Fatalf("unexpected commitments: %+v err=%v", list, err)
	}
}

// The sandboxed classes autonomous work needs: a read, a write inside the
// worktree, and a test run. Reading is automatic; the other two are asked.
func TestBuiltinActionClassesIncludeSandboxedClasses(t *testing.T) {
	for name, wantMode := range map[string]string{
		"browser.read":      "auto",
		"fs.write.worktree": "ask",
		"test.run":          "ask",
	} {
		class, ok := BuiltinActionClasses[name]
		if !ok {
			t.Errorf("action class %q is not registered", name)
			continue
		}
		if class.Name != name || class.DefaultMode != wantMode {
			t.Errorf("%q = %+v, want default mode %q", name, class, wantMode)
		}
		if class.ExternalCommitment || class.MovesMoney || class.IdentityBound {
			t.Errorf("%q must not be an external, monetary or identity-bound class: %+v", name, class)
		}
	}
}
