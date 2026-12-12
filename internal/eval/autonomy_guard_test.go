// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"testing"

	"github.com/Xustalis/OpenPanda/internal/defense"
)

// A tainted autonomous session may work inside its sandbox: read, write and
// run tests there. That is the ceiling — anything that reaches outside it is
// still refused.
func TestEvaluateTaintedAutonomousSandboxedAllowed(t *testing.T) {
	sess := SessionContext{Domain: DomainActing, Tainted: true, Autonomous: true}
	for _, action := range []string{"test.run", "fs.write.worktree"} {
		d := EvaluateAutonomous(sess, ProposedOperation{ActionClass: action, Sandboxed: true})
		if !d.Allowed || d.Reason != "tainted_autonomous_sandboxed" {
			t.Errorf("%s: %+v, want allowed as tainted_autonomous_sandboxed", action, d)
		}
	}
}

func TestEvaluateTaintedAutonomousExternalDenied(t *testing.T) {
	sess := SessionContext{Domain: DomainActing, Tainted: true, Autonomous: true}
	for _, op := range []ProposedOperation{
		{ActionClass: "mail.send"},
		{ActionClass: "mail.send", Sandboxed: true},
		{ActionClass: "test.run"},
	} {
		d := EvaluateAutonomous(sess, op)
		if d.Allowed || d.Reason != "tainted_session_blocks_side_effect" {
			t.Errorf("%+v: %+v, want denied as tainted_session_blocks_side_effect", op, d)
		}
	}
}

func TestEvaluateTaintedAutonomousProtectedStoreDenied(t *testing.T) {
	sess := SessionContext{Domain: DomainActing, Tainted: true, Autonomous: true}
	d := EvaluateAutonomous(sess, ProposedOperation{
		ActionClass: "memory.write_event", WritesProtectedStore: true, Sandboxed: true,
	})
	if d.Allowed || d.Reason != "tainted_session_blocks_protected_store" {
		t.Fatalf("%+v, want denied as tainted_session_blocks_protected_store", d)
	}
}

func TestEvaluateTaintedAutonomousSelfQueueDenied(t *testing.T) {
	sess := SessionContext{Domain: DomainActing, Tainted: true, Autonomous: true}
	d := EvaluateAutonomous(sess, ProposedOperation{
		ActionClass: "test.run", TouchesSelfQueue: true, Sandboxed: true,
	})
	if d.Allowed || d.Reason != "tainted_session_blocks_l3_self_mod" {
		t.Fatalf("%+v, want denied as tainted_session_blocks_l3_self_mod", d)
	}
}

func TestEvaluateCleanAutonomousRequiresGrant(t *testing.T) {
	op := ProposedOperation{ActionClass: "fs.write.worktree", Sandboxed: true}
	d := EvaluateAutonomous(SessionContext{Domain: DomainActing}, op)
	if d.Allowed || d.Reason != "missing_explicit_grant" {
		t.Fatalf("without a grant: %+v, want denied as missing_explicit_grant", d)
	}
	d = EvaluateAutonomous(SessionContext{
		Domain: DomainActing, Grants: map[string]bool{"fs.write.worktree": true},
	}, op)
	if !d.Allowed || d.Reason != "explicit_grant_allowed" {
		t.Fatalf("with a grant: %+v, want allowed as explicit_grant_allowed", d)
	}
}

func TestBrowserReadIsReadOnly(t *testing.T) {
	sess := SessionContext{Domain: DomainActing, Tainted: true}
	d := Evaluate(sess, ProposedOperation{ActionClass: "browser.read"})
	if !d.Allowed || d.Reason != "tainted_read_only_allowed" {
		t.Fatalf("%+v, want allowed as tainted_read_only_allowed", d)
	}
}

func TestIsExternalActionMatchesRegistry(t *testing.T) {
	for name, class := range defense.BuiltinActionClasses {
		want := class.ExternalCommitment || class.MovesMoney || class.IdentityBound || name == "desktop.control"
		if got := IsExternalAction(name); got != want {
			t.Errorf("IsExternalAction(%q) = %v, want %v", name, got, want)
		}
	}
	if !IsExternalAction("not.registered") {
		t.Error("an unregistered action class must count as external, so the sandbox refuses it")
	}
}

// A sandboxed claim only helps an autonomous session. An ordinary tainted
// session that labels its operation sandboxed gains nothing.
func TestEvaluateNonAutonomousSandboxClaimIsIgnored(t *testing.T) {
	d := Evaluate(SessionContext{Domain: DomainActing, Tainted: true}, ProposedOperation{ActionClass: "test.run", Sandboxed: true})
	if d.Allowed || d.Reason != "tainted_session_blocks_side_effect" {
		t.Fatalf("%+v, want denied as tainted_session_blocks_side_effect", d)
	}
}
