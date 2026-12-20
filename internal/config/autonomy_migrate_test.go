// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAutonomyConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestMigrateAutonomyPromotesUnanimousSlotModel(t *testing.T) {
	path := writeAutonomyConfig(t, `# keep this comment
models:
  - name: cheap
    model: cheap-model
assistant:
  autonomy:
    tempo: light
    slots:
      - purpose: sense_summarize
        model: cheap
        level: draft
        bucket: organize
        daily_limit_tokens: 20000
      - purpose: research
        model: cheap
        level: draft
        bucket: organize
        daily_limit_tokens: 30000
`)
	res, err := MigrateAutonomy(path)
	if err != nil {
		t.Fatalf("MigrateAutonomy: %v", err)
	}
	if !res.Changed || res.BackupPath == "" {
		t.Fatalf("expected a migration with backup, got %+v", res)
	}
	backup, err := os.ReadFile(res.BackupPath)
	if err != nil || !strings.Contains(string(backup), "autonomy:") {
		t.Fatalf("backup missing original content: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read migrated: %v", err)
	}
	if !strings.Contains(string(raw), "# keep this comment") {
		t.Fatalf("migration dropped comments:\n%s", raw)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	a := cfg.Assistant.Autonomy
	for _, slotName := range []string{"fast", "background"} {
		pool, ok := a.ModelPools[slotName]
		if !ok || len(pool.Members) != 1 || pool.Members[0].Model != "cheap" || pool.Strategy != "priority" {
			t.Fatalf("model_pools[%s] = %+v, want one cheap member", slotName, pool)
		}
	}
	if len(a.ModelPools) != 2 {
		t.Fatalf("unexpected pools: %+v", a.ModelPools)
	}

	again, err := MigrateAutonomy(path)
	if err != nil {
		t.Fatalf("second MigrateAutonomy: %v", err)
	}
	if again.Changed {
		t.Fatalf("migration must be idempotent, got %+v", again)
	}
	matches, _ := filepath.Glob(path + ".bak.*")
	if len(matches) != 1 {
		t.Fatalf("expected one backup, got %v", matches)
	}
}

func TestMigrateAutonomyExplicitPoolWins(t *testing.T) {
	path := writeAutonomyConfig(t, `models:
  - name: cheap
    model: cheap-model
  - name: fast
    model: fast-model
assistant:
  autonomy:
    tempo: balanced
    model_pools:
      background:
        members:
          - model: fast
    slots:
      - purpose: sense_summarize
        model: cheap
        level: draft
        bucket: organize
      - purpose: journal
        model: cheap
        level: draft
        bucket: organize
`)
	res, err := MigrateAutonomy(path)
	if err != nil || !res.Changed {
		t.Fatalf("MigrateAutonomy = %+v, %v", res, err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	a := cfg.Assistant.Autonomy
	if got := a.EffectiveSlotModels("primary"); got["background"] != "fast" {
		t.Fatalf("background effective model = %q, want fast", got["background"])
	}
	if got := a.EffectiveSlotModels("primary"); got["fast"] != "cheap" {
		t.Fatalf("fast effective model = %q, want cheap", got["fast"])
	}
	slot, ok := a.Slot("journal")
	if !ok || slot.Model != "fast" {
		t.Fatalf("journal slot model = %+v, want rewritten to fast", slot)
	}
}

func TestMigrateAutonomyLeavesMixedOrUnknownModels(t *testing.T) {
	path := writeAutonomyConfig(t, `models:
  - name: a
    model: a-model
  - name: b
    model: b-model
assistant:
  autonomy:
    tempo: balanced
    slots:
      - purpose: research
        model: a
        level: draft
        bucket: organize
      - purpose: journal
        model: b
        level: draft
        bucket: organize
      - purpose: curiosity
        model: ghost
        level: draft
        bucket: organize
`)
	res, err := MigrateAutonomy(path)
	if err != nil {
		t.Fatalf("MigrateAutonomy: %v", err)
	}
	if res.Changed {
		t.Fatalf("mixed/unknown slot models must not be promoted: %+v", res)
	}
}

func TestValidateModelsAndEffectiveSlotModels(t *testing.T) {
	models := []ModelConfig{{Name: "alpha", Model: "alpha-model"}, {Name: "beta", Model: "beta-model"}}
	a := AutonomyConfig{
		ModelPools: map[string]ModelPool{
			"background": {Members: []PoolMember{{Model: "beta"}}},
		},
		Slots: []AutonomySlot{{Purpose: "journal", Model: "alpha", Level: AutonomyLevelDraft, Bucket: "organize"}},
	}
	if err := a.ValidateModels(models); err != nil {
		t.Fatalf("registered models rejected: %v", err)
	}
	if got := a.EffectiveSlotModels("alpha"); got["background"] != "beta" || got["primary"] != "alpha" {
		t.Fatalf("effective models = %+v", got)
	}
	bad := a
	bad.ModelPools = map[string]ModelPool{"background": {Members: []PoolMember{{Model: "ghost"}}}}
	if err := bad.ValidateModels(models); err == nil {
		t.Fatalf("unknown pool model accepted")
	}
}
