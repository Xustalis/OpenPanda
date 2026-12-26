// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/ledger"
)

func TestHandoffOnlyMatchesCapabilitiesOnAllowedAgents(t *testing.T) {
	n := ledger.Node{Agents: map[string]ledger.Agent{
		"codex":    {Capabilities: []string{"coding"}},
		"reviewer": {Capabilities: []string{"review"}},
	}, Native: []ledger.NativeAbility{{ID: "coding"}}}
	allowed := handoffCandidate(n, []string{"reviewer"})
	if allowed.Matches([]string{"coding"}) || !allowed.Matches([]string{"review"}) || !n.Matches([]string{"agent:codex"}) {
		t.Fatal("handoff mixed the roster and capabilities or mutated the original card")
	}
}

func TestPendingHandoffCarriesNewerUserCorrection(t *testing.T) {
	older := &steerNote{msg: TaskMessage{Sender: "user:1"}, body: "换 Codex 继续"}
	newer := &steerNote{msg: TaskMessage{Sender: "user:2"}, body: "先检查日志，再继续"}
	if got := pendingHandoff([]*steerNote{newer, older}); got != older {
		t.Fatalf("handoff lost after correction: %+v", got)
	}
	newer.body = "换一个"
	if got := pendingHandoff([]*steerNote{newer, older}); got != newer {
		t.Fatalf("current handoff was not selected: %+v", got)
	}
}

func TestCheckpointContainsOnlyBoundedWorkspaceEvidence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "scene"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{"gone", "scene", "scene", ".env", "../outside", ".ssh/key", "project/credentials.json", "private.pem", "evil\nname", "/etc/passwd"}
	if os.Symlink(filepath.Join(dir, "scene"), filepath.Join(dir, "link")) == nil {
		paths = append(paths, "link")
	}
	e := newExecEvidence()
	e.cmds = []evidenceCommand{{argv: []string{"go", "test"}}, {argv: []string{"npm", "test", "private"}, finished: true, failed: true}, {argv: []string{"unknown"}, finished: true}}
	h := newLocalHandoff("a", "b", "stagnation", dir, paths, e)
	if !h.Truncated || !slices.Equal(h.Files, []string{"gone", "scene"}) || !slices.Equal(h.Missing, []string{"gone"}) ||
		h.SHA256["scene"] != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" || !slices.Equal(h.Checks, []HandoffCheck{{Command: "npm test", Failed: true}}) {
		t.Fatalf("unexpected checkpoint: %+v", h)
	}
}
