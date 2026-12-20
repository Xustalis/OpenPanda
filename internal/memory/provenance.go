// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import "strings"

// Source records where a memory candidate came from (OpenClaw provenance,
// docs/memory-lifecycle.md). A Trusted source is the agent's own daily log; untrusted or
// system sources are excluded from promotion by the provenance gate.
type Source struct {
	Path    string // daily log filename, e.g. "2026-08-13.md"
	Line    int    // 1-based line number
	Trusted bool   // whether this origin may be promoted into MEMORY.md
}

// Sources is a candidate's provenance list.
type Sources []Source

// Trusted reports whether the candidate has at least one source and every
// source is trusted. OpenClaw removes untrusted/system provenance before
// consolidation — a structural taint gate, not a score penalty — so a candidate
// with any untrusted origin is dropped wholesale rather than partially trusted.
func (s Sources) Trusted() bool {
	if len(s) == 0 {
		return false
	}
	for _, src := range s {
		if !src.Trusted {
			return false
		}
	}
	return true
}

// OriginClass is the closed set of content origins every memory candidate
// carries (memory-and-autonomy-redesign.md, "来源类别"). It is stored as a column the model cannot write
// through prose, and the promotion gate is structural: untrusted and system
// content never reaches the curated tier, whatever its score.
type OriginClass string

const (
	// OriginOwner is content the user typed in a trusted channel.
	OriginOwner OriginClass = "owner"
	// OriginAgent is content the assistant derived from owner content or its own work.
	OriginAgent OriginClass = "agent"
	// OriginUntrusted is content derived from external sources: web pages, mail,
	// tool output, non-owner participants in a group chat.
	OriginUntrusted OriginClass = "untrusted"
	// OriginSystem is runtime instruction: heartbeat prompts, cron preambles, tool schemas.
	OriginSystem OriginClass = "system"
)

// SessionKind records what kind of run produced the content.
type SessionKind string

const (
	SessionInteractive SessionKind = "interactive"
	SessionBackground  SessionKind = "background"
	SessionSubagent    SessionKind = "subagent"
	SessionHeartbeat   SessionKind = "heartbeat"
	SessionCron        SessionKind = "cron"
	// SessionImported marks events re-chained from an export bundle. They are
	// history, not fresh observations, so they never become candidates.
	SessionImported SessionKind = "imported"
)

// ClassifyOrigin resolves the origin of one piece of content. Classification
// is conservative: anything derived from external content, and anything in a
// tainted turn, is untrusted; runtime instruction is system; the rest is agent
// unless the caller can prove the user typed it. An unknown hint never
// defaults to owner.
func ClassifyOrigin(hint string, tainted, external bool) OriginClass {
	if external {
		return OriginUntrusted
	}
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case string(OriginSystem):
		return OriginSystem
	}
	if tainted {
		return OriginUntrusted
	}
	if strings.EqualFold(strings.TrimSpace(hint), string(OriginOwner)) {
		return OriginOwner
	}
	return OriginAgent
}

// ValidOrigin reports whether o is one of the four closed origin classes.
func ValidOrigin(o OriginClass) bool {
	switch o {
	case OriginOwner, OriginAgent, OriginUntrusted, OriginSystem:
		return true
	default:
		return false
	}
}

// Promotable is the structural half of the promotion gate: untrusted and
// system origins can never be promoted, and heartbeat and cron runs produce no
// durable candidates at all (they only restate runtime instructions).
func Promotable(o OriginClass, k SessionKind) bool {
	switch o {
	case OriginUntrusted, OriginSystem:
		return false
	}
	switch k {
	case SessionHeartbeat, SessionCron, SessionImported:
		return false
	}
	return true
}
