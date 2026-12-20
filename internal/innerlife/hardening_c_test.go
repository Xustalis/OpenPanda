// SPDX-License-Identifier: AGPL-3.0-or-later

package innerlife

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEvolutionS0ChecksAllFields(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	ev := NewEvolver(db, nil)
	secret := "sk-1234567890abcdefghijklmnop"

	if err := ev.RecordBelief(ctx, Belief{Topic: secret, Stance: "clean"}, false); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked on Belief.Topic, got %v", err)
	}
	if err := ev.RecordBelief(ctx, Belief{Topic: "arch", Stance: "clean", Evidence: secret}, false); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked on Belief.Evidence, got %v", err)
	}
	if err := ev.RecordTaste(ctx, TasteStandard{Domain: secret, Principle: "simple"}, false); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked on Taste.Domain, got %v", err)
	}
	if err := ev.RecordTaste(ctx, TasteStandard{Domain: "code", Principle: "simple", AntiPattern: secret}, false); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked on Taste.AntiPattern, got %v", err)
	}
	if err := ev.RecordMilestone(ctx, Milestone{Key: secret, Summary: "shipped"}, false); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked on Milestone.Key, got %v", err)
	}
}

func TestApplyImpulseValidatesEmotionAndDelta(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewStore(db)
	if _, err := st.ApplyImpulse(ctx, "rage", 0.2, "invalid"); err == nil {
		t.Fatal("expected unknown emotion rejected")
	}
	if _, err := st.ApplyImpulse(ctx, EmotionPride, math.NaN(), "nan"); err == nil {
		t.Fatal("expected NaN delta rejected")
	}
	if _, err := st.ApplyImpulse(ctx, EmotionPride, math.Inf(1), "inf"); err == nil {
		t.Fatal("expected Inf delta rejected")
	}
}
