// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAutonomySubmitterPersistsPolicyIntoTaskSpec(t *testing.T) {
	db := testdb.Open(t)
	c := core.NewCore(db, "local", ledger.Card{Device: "test", ResourceClass: "Standard"}, 3, slog.Default(), config.ModelConfig{})
	submitter := autonomySubmitter{core: c, scratch: t.TempDir()}
	taskID, err := submitter.SubmitAutonomous(context.Background(), proactive.TaskSpec{
		Title:          "Fix failing test",
		Prompt:         "run the test and report",
		Project:        "",
		Isolated:       true,
		AllowedActions: []string{"test.run"},
		ProposalID:     "wp-test",
		Tainted:        true,
	})
	if err != nil {
		t.Fatalf("SubmitAutonomous: %v", err)
	}
	task, err := c.TaskStore().Get(context.Background(), taskID)
	if err != nil {
		t.Fatalf("Get task: %v", err)
	}
	var spec struct {
		Autonomous     bool     `json:"autonomous"`
		Tainted        bool     `json:"tainted"`
		AllowedActions []string `json:"allowed_actions"`
		PermissionMode string   `json:"permission_mode"`
	}
	if err := json.Unmarshal([]byte(task.SpecJSON), &spec); err != nil {
		t.Fatalf("decode spec %q: %v", task.SpecJSON, err)
	}
	if !spec.Autonomous || !spec.Tainted || spec.PermissionMode != defense.ModePlan {
		t.Fatalf("spec = %+v, want autonomous tainted plan", spec)
	}
	if len(spec.AllowedActions) != 1 || spec.AllowedActions[0] != "test.run" {
		t.Fatalf("allowed_actions = %v, want test.run", spec.AllowedActions)
	}
}
