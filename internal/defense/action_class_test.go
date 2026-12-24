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
	// Unknown action class must be rejected.
	if _, err := gs.CreateUserGrant(ctx, "shell.arbitrary", "{}", time.Hour, "user_confirmed"); !errors.Is(err, ErrUnknownActionClass) {
		t.Fatalf("expected ErrUnknownActionClass, got %v", err)
	}

	g, err := gs.CreateUserGrant(ctx, "calendar.write", `{"calendar":"work"}`, time.Hour, "user_confirmed")
	if err != nil {
		t.Fatalf("CreateUserGrant: %v", err)
	}
	if ok, err := gs.HasActiveGrant(ctx, "calendar.write"); err != nil || !ok {
		t.Fatalf("expected active grant, ok=%v err=%v", ok, err)
	}
	active, err := gs.ListActive(ctx)
	if err != nil || len(active) != 1 || active[0].GrantID != g.GrantID {
		t.Fatalf("ListActive = %+v err=%v", active, err)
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
	// Revoked / wrong-class grant must fail Confirm.
	if err := cl.Confirm(ctx, c.CommitmentID, g.GrantID); !errors.Is(err, ErrGrantMismatch) {
		t.Fatalf("expected ErrGrantMismatch for revoked wrong-class grant, got %v", err)
	}
	cg, err := gs.CreateUserGrant(ctx, "commitment.accept", `{}`, time.Hour, "user_confirmed")
	if err != nil {
		t.Fatalf("CreateUserGrant commitment.accept: %v", err)
	}
	if err := cl.Confirm(ctx, c.CommitmentID, cg.GrantID); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	// Re-confirming an already confirmed commitment must return ErrCommitmentNotFound.
	if err := cl.Confirm(ctx, c.CommitmentID, cg.GrantID); !errors.Is(err, ErrCommitmentNotFound) {
		t.Fatalf("expected ErrCommitmentNotFound on double confirm, got %v", err)
	}
	list, err := cl.List(ctx, 10)
	if err != nil || len(list) != 1 || list[0].Status != "confirmed" {
		t.Fatalf("unexpected commitments: %+v err=%v", list, err)
	}

	// CancelByMatch must escape LIKE wildcards so "%" does not cancel unrelated rows.
	if _, err := cl.RecordDraft(ctx, "literal_100%_match", "Special row", "mail.send", 0); err != nil {
		t.Fatal(err)
	}
	n, err := cl.CancelByMatch(ctx, "%")
	if err != nil || n != 1 {
		t.Fatalf("CancelByMatch('%%') = %d, err=%v, want 1", n, err)
	}
	if err := cl.Confirm(ctx, "nonexistent", ""); !errors.Is(err, ErrCommitmentNotFound) {
		t.Fatalf("Confirm nonexistent = %v, want ErrCommitmentNotFound", err)
	}

	// WithEpoch must return a shallow copy without mutating the receiver.
	gsPinned := gs.WithEpoch(99)
	if gs.epoch != 0 || gsPinned.epoch != 99 {
		t.Fatalf("GrantStore.WithEpoch mutated receiver: orig=%d copy=%d", gs.epoch, gsPinned.epoch)
	}
	clPinned := cl.WithEpoch(99)
	if cl.epoch != 0 || clPinned.epoch != 99 {
		t.Fatalf("CommitmentLedger.WithEpoch mutated receiver: orig=%d copy=%d", cl.epoch, clPinned.epoch)
	}
}

func TestMatchGrantScope(t *testing.T) {
	if !MatchGrantScope("", nil) || !MatchGrantScope("{}", map[string]string{"x": "y"}) {
		t.Fatal("empty scope should allow")
	}
	if MatchGrantScope("{bad", nil) || MatchGrantScope(`{"unknown":true}`, nil) || MatchGrantScope(`[]`, nil) {
		t.Fatal("malformed or unrecognized scope keys must fail closed")
	}
	if !MatchGrantScope(`{"domains":["example.com"]}`, map[string]string{"url": "https://example.com/api"}) {
		t.Fatal("exact domain should match domain scope")
	}
	if !MatchGrantScope(`{"domains":["example.com"]}`, map[string]string{"url": "https://sub.example.com/api"}) {
		t.Fatal("subdomain should match domain scope")
	}
	if !MatchGrantScope(`{"domains":["*.example.com"]}`, map[string]string{"url": "https://sub.example.com/api"}) {
		t.Fatal("wildcard domain scope should match subdomain")
	}
	if MatchGrantScope(`{"allowed_domains":["example.com"]}`, map[string]string{"url": "https://evil-example.com/api"}) {
		t.Fatal("lookalike domain must not match")
	}
	if !MatchGrantScope(`{"recipients":["@corp.test","alice@other.test"]}`, map[string]string{"to": "Bob <bob@corp.test>, alice@other.test"}) {
		t.Fatal("valid recipients should match")
	}
	if MatchGrantScope(`{"allowed_recipients":["@corp.test"]}`, map[string]string{"to": ",,,"}) {
		t.Fatal("empty delimiter-only recipients must fail closed")
	}
	if MatchGrantScope(`{"allowed_recipients":["@corp.test"]}`, map[string]string{"to": "not-an-email"}) {
		t.Fatal("malformed recipient must fail closed")
	}
	if MatchGrantScope(`{"allowed_recipients":["@corp.test"]}`, map[string]string{"to": "bob@corp.test, mallory@evil.test"}) {
		t.Fatal("mixed recipient list with disallowed address must fail")
	}
	if !MatchGrantScope(`{"max_amount":50}`, map[string]string{"amount": "49.5"}) {
		t.Fatal("amount within limit should match")
	}
	if MatchGrantScope(`{"max_amount":50}`, map[string]string{"amount": "50.01"}) || MatchGrantScope(`{"max_amount":50}`, nil) {
		t.Fatal("amount over limit or missing must fail")
	}
	if !MatchGrantScope(`{"task_types":["deploy"],"projects":["alpha"],"paths":["src/app"]}`,
		map[string]string{"task_type": "deploy", "project": "alpha", "path": "src/app/main.go"}) {
		t.Fatal("matching task_types/projects/paths should pass")
	}
	if MatchGrantScope(`{"paths":["src/app"]}`, map[string]string{"path": "src/app/../../etc/passwd"}) {
		t.Fatal("path traversal must fail")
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
