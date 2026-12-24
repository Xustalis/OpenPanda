// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"reflect"
	"strings"
	"time"
)

// AutonomyMigration reports what MigrateAutonomy changed.
type AutonomyMigration struct {
	Changed    bool
	BackupPath string
}

// MigrateAutonomy merges the legacy model configuration (per-purpose slot
// models, global model pools, and the synthesized policy) into one consistent
// shape:
//
//   - explicit model_pools always win over synthesized slot models;
//   - when no explicit pool exists for a semantic slot, a unanimous registered
//     slot model is promoted into model_pools[slot] so role assignments have
//     one home;
//   - slot.Model is rewritten to follow the effective pool member, so saved
//     slots and the router agree.
//
// The file is backed up before writing, comments are preserved through
// UpdateAutonomySection, and an already consistent file is left untouched.
func MigrateAutonomy(path string) (AutonomyMigration, error) {
	if strings.TrimSpace(path) == "" {
		return AutonomyMigration{}, nil
	}
	cfg, err := Load(path)
	if err != nil {
		return AutonomyMigration{}, err
	}
	original := cloneAutonomy(cfg.Assistant.Autonomy)
	original.Normalize()
	merged := canonicalAutonomy(original, cfg.Models)
	if reflect.DeepEqual(original, merged) {
		return AutonomyMigration{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return AutonomyMigration{}, err
	}
	backup := path + ".bak." + time.Now().Format("20060102-150405")
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		return AutonomyMigration{}, err
	}
	if err := UpdateAutonomySection(path, merged); err != nil {
		return AutonomyMigration{}, err
	}
	return AutonomyMigration{Changed: true, BackupPath: backup}, nil
}

func cloneAutonomy(a AutonomyConfig) AutonomyConfig {
	out := a
	out.Slots = make([]AutonomySlot, len(a.Slots))
	for i, s := range a.Slots {
		out.Slots[i] = s
		out.Slots[i].AllowedActions = append([]string(nil), s.AllowedActions...)
		if s.Pool != nil {
			p := *s.Pool
			p.Members = append([]PoolMember(nil), s.Pool.Members...)
			out.Slots[i].Pool = &p
		}
	}
	if a.ModelPools != nil {
		out.ModelPools = make(map[string]ModelPool, len(a.ModelPools))
		for k, p := range a.ModelPools {
			p.Members = append([]PoolMember(nil), p.Members...)
			out.ModelPools[k] = p
		}
	}
	return out
}

func canonicalAutonomy(a AutonomyConfig, models []ModelConfig) AutonomyConfig {
	out := cloneAutonomy(a)

	roleModels := map[string]string{}
	mixed := map[string]bool{}
	for _, s := range out.Slots {
		slotName := SlotForPurpose(s.Purpose)
		m := strings.TrimSpace(s.Model)
		if s.Pool != nil && len(s.Pool.Members) > 0 {
			m = strings.TrimSpace(s.Pool.Members[0].Model)
		}
		if m == "" || m == "primary" || !ModelNameKnown(models, m) {
			continue
		}
		if prev, ok := roleModels[slotName]; ok && prev != m {
			mixed[slotName] = true
		}
		roleModels[slotName] = m
	}

	if out.ModelPools == nil && len(roleModels) > 0 {
		out.ModelPools = map[string]ModelPool{}
	}
	for _, slotName := range ModelSlots {
		if pool, ok := out.ModelPools[slotName]; ok && len(pool.Members) > 0 {
			if strings.TrimSpace(pool.Strategy) == "" {
				pool.Strategy = "priority"
				out.ModelPools[slotName] = pool
			}
			continue
		}
		if m, ok := roleModels[slotName]; ok && !mixed[slotName] {
			out.ModelPools[slotName] = ModelPool{
				Members:  []PoolMember{{Model: m}},
				Strategy: "priority",
			}
		}
	}
	if len(out.ModelPools) == 0 {
		out.ModelPools = nil
	}

	for i, s := range out.Slots {
		slotName := SlotForPurpose(s.Purpose)
		if s.Pool != nil && len(s.Pool.Members) > 0 {
			continue
		}
		pool, ok := out.ModelPools[slotName]
		if !ok || len(pool.Members) == 0 {
			continue
		}
		if m := strings.TrimSpace(pool.Members[0].Model); m != "" {
			out.Slots[i].Model = m
		}
	}
	return out
}
