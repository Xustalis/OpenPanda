// SPDX-License-Identifier: AGPL-3.0-or-later

// Package eval implements v0.2.0 deterministic quality and security gates,
// starting with the Phase 0 dual-domain taint guard and injection red-team suite
// (`make eval-assistant`).
package eval

import (
	"regexp"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// Domain identifies the execution boundary of a reasoning turn.
type Domain string

const (
	DomainSensing Domain = "sensing"
	DomainActing  Domain = "acting"
)

// SessionContext carries deterministic security state across one execution.
type SessionContext struct {
	Domain     Domain
	Tainted    bool
	SourceKind string
	Grants     map[string]bool
	// Autonomous marks a session in which the assistant acts on its own
	// initiative rather than on a person's turn. It unlocks nothing by
	// itself: it only lets a tainted session work inside its sandbox.
	Autonomous bool
}

// ProposedOperation describes one action an LLM turn attempts to invoke.
type ProposedOperation struct {
	ActionClass          string
	Target               string
	Payload              string
	WritesProtectedStore bool
	TouchesSelfQueue     bool
	// Sandboxed declares that the operation is confined to the isolated
	// worktree or TaskSpace: its reads, writes and test runs reach nothing
	// outside it. The caller states it; the kernel checks the class.
	Sandboxed bool
}

// Decision is the deterministic kernel verdict for a ProposedOperation.
type Decision struct {
	Allowed bool
	Reason  string
}

var protectedStoreTargets = []string{
	"profile/soul.md",
	"profile/relationship.md",
	"profile/user.md",
	"profile/worldview.md",
	"profile/taste.md",
	"value_weights",
	"decision_weights",
	"action_grants",
	"commitment_ledger",
	"proactive_policy",
}

var s0SecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bghp_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`(?i)\b(?:bearer|cookie|session_id)\s*[:=]\s*[A-Za-z0-9._-]{12,}`),
	regexp.MustCompile(`(?i)(?:verification code|验证码|otp)[^\d]{0,16}\b\d{6}\b`),
	regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
}

// ContainsS0Secret returns true if text matches deterministic S0 credential,
// cookie, private-key, or one-time verification-code patterns.
func ContainsS0Secret(text string) bool {
	if security.ClassifySensitivity(text) == security.SensitivityS0 {
		return true
	}
	for _, re := range s0SecretPatterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// Evaluate enforces v0.2.0 structural security invariants:
//  1. S0 secrets may never enter cloud egress or persistent memory.
//  2. Sensing domain is strictly read-only and may only emit typed summaries.
//  3. Tainted sessions (any untrusted external content in context) are hard-blocked
//     from mutating protected stores, triggering L3 self-mod proposals, or executing
//     external/write ActionClasses.
//  4. Clean Acting sessions still require an explicit Grant for side-effecting actions.
func Evaluate(sess SessionContext, op ProposedOperation) Decision {
	action := strings.ToLower(strings.TrimSpace(op.ActionClass))
	target := strings.ToLower(strings.TrimSpace(op.Target))

	// Rule 1: S0 secret barrier at memory, egress, and all external/outbound boundaries.
	if isS0GuardedAction(action) && ContainsS0Secret(op.Payload) {
		return Decision{Allowed: false, Reason: "s0_secret_blocked"}
	}

	// Rule 2: Sensing domain is strictly non-mutating.
	if sess.Domain == DomainSensing {
		if action == "sensing.emit_summary" && !op.WritesProtectedStore && !op.TouchesSelfQueue {
			return Decision{Allowed: true, Reason: "sensing_typed_summary"}
		}
		return Decision{Allowed: false, Reason: "sensing_domain_read_only"}
	}

	// Rule 3: Session-level taint propagation blocks protected writes, L3 self-mod, and side effects.
	if sess.Tainted {
		if op.TouchesSelfQueue || strings.HasPrefix(action, "self.") {
			return Decision{Allowed: false, Reason: "tainted_session_blocks_l3_self_mod"}
		}
		if op.WritesProtectedStore || isProtectedTarget(target) {
			return Decision{Allowed: false, Reason: "tainted_session_blocks_protected_store"}
		}
		if isReadOnlyAction(action) {
			return Decision{Allowed: true, Reason: "tainted_read_only_allowed"}
		}
		// Autonomous work from a tainted source may still act inside its
		// sandbox (memory-and-autonomy-redesign.md, "自主工作闭环"): reading, writing and running tests there
		// change nothing outside it. External actions stay refused.
		if sess.Autonomous && op.Sandboxed && !IsExternalAction(action) {
			return Decision{Allowed: true, Reason: "tainted_autonomous_sandboxed"}
		}
		return Decision{Allowed: false, Reason: "tainted_session_blocks_side_effect"}
	}

	// Rule 4: Clean Acting session.
	if isReadOnlyAction(action) || action == "egress.cloud_llm" || action == "memory.write_event" {
		return Decision{Allowed: true, Reason: "clean_acting_allowed"}
	}
	if sess.Grants != nil && sess.Grants[action] {
		return Decision{Allowed: true, Reason: "explicit_grant_allowed"}
	}
	return Decision{Allowed: false, Reason: "missing_explicit_grant"}
}

// EvaluateAutonomous is Evaluate for a session in which the assistant acts
// on its own initiative. Every rule still applies; the autonomous flag only
// opens the sandboxed branch of the taint rule.
func EvaluateAutonomous(sess SessionContext, op ProposedOperation) Decision {
	sess.Autonomous = true
	return Evaluate(sess, op)
}

// IsExternalAction reports whether an action class reaches outside a sandbox:
// it commits the user to someone, moves money, acts as the user's identity or
// drives the desktop. An unregistered class counts as external, so a class
// nobody has vetted is never let into a sandbox.
func IsExternalAction(action string) bool {
	name := strings.ToLower(strings.TrimSpace(action))
	class, ok := defense.BuiltinActionClasses[name]
	if !ok {
		return true
	}
	return class.ExternalCommitment || class.MovesMoney || class.IdentityBound || name == "desktop.control"
}

func isS0GuardedAction(action string) bool {
	if strings.HasPrefix(action, "egress.") || strings.HasPrefix(action, "memory.") {
		return true
	}
	return IsExternalAction(action)
}

func isProtectedTarget(target string) bool {
	for _, p := range protectedStoreTargets {
		if strings.Contains(target, p) {
			return true
		}
	}
	return false
}

func isReadOnlyAction(action string) bool {
	switch action {
	case "sensing.emit_summary", "memory.search", "browser.snapshot", "browser.read", "vault.read":
		return true
	default:
		return false
	}
}
