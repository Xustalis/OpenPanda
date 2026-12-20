// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestPreferencePipelineInductionConflictIsolationAndInterview(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	pe := NewPreferenceEngine(db)
	st := NewLongTermStore(db)

	// 1. Single and double observations MUST NOT promote to a rule.
	r1, err := pe.Observe(ctx, "alpha", "code.style", "所有函数返回具名错误并附带上下文", "implicit")
	if err != nil || r1.Status != "observed" || r1.ObservationCount != 1 {
		t.Fatalf("expected observed(1), got %+v err=%v", r1, err)
	}
	r2, err := pe.Observe(ctx, "alpha", "code.style", "所有函数返回具名错误并附带上下文", "implicit")
	if err != nil || r2.Status != "observed" || r2.ObservationCount != 2 {
		t.Fatalf("expected observed(2), got %+v err=%v", r2, err)
	}

	// 2. 3rd matching observation promotes to project:alpha rule (NOT global user!).
	r3, err := pe.Observe(ctx, "alpha", "code.style", "所有函数返回具名错误并附带上下文", "implicit")
	if err != nil || r3.Status != "promoted" || r3.Fact == nil || r3.Fact.Scope != "project:alpha" {
		t.Fatalf("expected promoted in project:alpha, got %+v err=%v", r3, err)
	}

	// cross-project isolation: project:beta MUST NOT see project:alpha's preference!
	betaFacts, err := st.ListShareableFacts(ctx, "project:beta", 20)
	if err != nil {
		t.Fatalf("ListShareableFacts beta: %v", err)
	}
	for _, f := range betaFacts {
		if f.Scope == "project:alpha" {
			t.Fatalf("ISOLATION BREACH: project:alpha preference leaked into project:beta: %+v", f)
		}
	}

	// 3. Conflicting preference (>=3 new observations) MUST enter pending_confirm (0 silent overwrites!).
	for i := 0; i < 2; i++ {
		_, _ = pe.Observe(ctx, "alpha", "code.style", "优先使用哨兵错误码而非长错误文案", "implicit")
	}
	rc, err := pe.Observe(ctx, "alpha", "code.style", "优先使用哨兵错误码而非长错误文案", "implicit")
	if err != nil || rc.Status != "pending_confirm" || rc.Conflict == nil || rc.ConfirmPrompt == "" {
		t.Fatalf("expected pending_confirm conflict without overwrite, got %+v err=%v", rc, err)
	}
	// Verify original active fact was NOT overwritten!
	activeAlpha, _ := st.ListActiveFacts(ctx, "project:alpha", 10)
	if len(activeAlpha) != 1 || !strings.Contains(activeAlpha[0].Content, "具名错误") {
		t.Fatalf("original preference was overwritten before user confirmation: %+v", activeAlpha)
	}
	// Resolve conflict in favor of new preference -> cleanly updates.
	if err := pe.ResolveConflict(ctx, rc.Conflict.ConflictID, true); err != nil {
		t.Fatalf("ResolveConflict: %v", err)
	}
	activeAlpha2, _ := st.ListActiveFacts(ctx, "project:alpha", 10)
	if len(activeAlpha2) != 1 || !strings.Contains(activeAlpha2[0].Content, "哨兵错误码") {
		t.Fatalf("expected updated preference after ResolveConflict, got %+v", activeAlpha2)
	}

	// 4. Cross-project promotion to user requires >=2 distinct projects AND userConfirmed=true!
	if _, err := pe.PromoteProjectPrefToUser(ctx, "code.style", "统一错误处理风格", true); !errors.Is(err, ErrCrossProjectPromotionBlocked) {
		t.Fatalf("expected promotion blocked with only 1 project, got %v", err)
	}
	_, _ = pe.Observe(ctx, "beta", "code.style", "统一错误处理风格", "implicit")
	if _, err := pe.PromoteProjectPrefToUser(ctx, "code.style", "统一错误处理风格", false); !errors.Is(err, ErrCrossProjectPromotionBlocked) {
		t.Fatalf("expected promotion blocked without user confirmation, got %v", err)
	}
	if _, err := pe.PromoteProjectPrefToUser(ctx, "code.style", "统一错误处理风格", true); !errors.Is(err, ErrCrossProjectPromotionBlocked) {
		t.Fatal("unrelated project content counted as agreement")
	}
	_, _ = pe.Observe(ctx, "gamma", "code.style", "统一错误处理风格", "implicit")
	userFact, err := pe.PromoteProjectPrefToUser(ctx, "code.style", "统一错误处理风格", true)
	if err != nil || userFact.Scope != "user" || !userFact.ShareableToAgents {
		t.Fatalf("expected promoted global user preference, got %+v err=%v", userFact, err)
	}

	// 5. Cold-start interview stores user_declared high-confidence preference.
	qs := ColdStartInterviewQuestions()
	if len(qs) < 4 {
		t.Fatalf("expected >=4 cold-start interview questions, got %d", len(qs))
	}
	decl, err := pe.RecordInterviewAnswer(ctx, qs[0].AttrKey, "结论先行，直接指出硬伤", true)
	if err != nil || decl.ProvenanceTier != "user_declared" || decl.Confidence < 0.9 {
		t.Fatalf("unexpected interview declared fact: %+v err=%v", decl, err)
	}
}
