// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
)

type fakeNarrativeLLM struct {
	out string
}

func (f fakeNarrativeLLM) Complete(_ context.Context, _, _ string) (string, error) {
	return f.out, nil
}

func TestNarrativeFiltersNoiseAndComposesParagraphs(t *testing.T) {
	if !IsTrivialFragment("123") || !IsTrivialFragment("?") || !IsTrivialFragment("  ... ") {
		t.Fatal("expected trivial test inputs to be filtered")
	}
	if IsTrivialFragment("偏好简洁直接的回答") || IsTrivialFragment("Prefers Go") {
		t.Fatal("meaningful fragments must not be marked trivial")
	}

	in := NarrativeInputs{
		About:       []string{"[fact:identity:user.name] 我叫小明", "住在上海"},
		Preferences: []string{"偏好结论先行", "不吃香菜"},
		Recent:      []string{"123", "?", "正在打磨 OpenPanda 的个人助理体验"},
	}
	prose := ComposeFallbackNarrative(in, "zh-CN")
	if strings.Contains(prose, "123") || strings.Contains(prose, "?") || strings.Contains(prose, "[fact:") {
		t.Fatalf("fallback prose leaked noise or raw metadata: %q", prose)
	}
	paras := strings.Split(prose, "\n\n")
	if len(paras) != 3 {
		t.Fatalf("expected 3 clean paragraphs, got %d:\n%s", len(paras), prose)
	}

	// Pure noise input yields empty narrative.
	if got := ComposeFallbackNarrative(NarrativeInputs{Recent: []string{"123", "?"}}, "zh-CN"); got != "" {
		t.Fatalf("expected empty prose for pure noise, got %q", got)
	}
}

func TestNarrativeSynthesizeAndVaultCAS(t *testing.T) {
	ctx := context.Background()
	in := NarrativeInputs{
		About:       []string{"常住上海的工程师"},
		Preferences: []string{"偏好简洁直接的沟通风格"},
	}
	llm := fakeNarrativeLLM{out: "你是一位常住上海的工程师，平时偏好简洁直接、结论先行的沟通方式。"}
	text, by, err := SynthesizeNarrative(ctx, llm, in, "", "zh-CN")
	if err != nil || by != "llm" || !strings.Contains(text, "结论先行") {
		t.Fatalf("SynthesizeNarrative: text=%q by=%q err=%v", text, by, err)
	}

	v := NewVault(t.TempDir())
	// S0 secret must be blocked.
	if _, err := v.WriteNarrativeCAS("", "sk-proj-1234567890abcdefghijklmnop", "", "user", true); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked, got %v", err)
	}

	doc, err := v.WriteNarrativeCAS("", text, in.ComputeSourceHash(), by, false)
	if err != nil || doc.Content != text {
		t.Fatalf("WriteNarrativeCAS: %+v err=%v", doc, err)
	}
	readBack, err := v.ReadNarrative()
	if err != nil || readBack.Content != text || readBack.SourceHash != in.ComputeSourceHash() {
		t.Fatalf("ReadNarrative mismatch: %+v err=%v", readBack, err)
	}
	// Stale SHA triggers CAS conflict without overwriting.
	if _, err := v.WriteNarrativeCAS("stale-sha", "overwrite", "", "user", true); !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict, got %v", err)
	}
	// Externally deleted NARRATIVE.md with non-empty expectedSHA256 must conflict
	// without recreating NARRATIVE.md or scaffold files.
	emptyRoot := t.TempDir()
	vEmpty := NewVault(emptyRoot)
	if _, err := vEmpty.WriteNarrativeCAS("deleted-sha", "resurrect", "", "user", true); !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict for deleted narrative, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(emptyRoot, "profile", "NARRATIVE.md")); !os.IsNotExist(err) {
		t.Fatalf("WriteNarrativeCAS must not recreate deleted NARRATIVE.md on conflict, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(emptyRoot, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("WriteNarrativeCAS must not create scaffold MEMORY.md on conflict, stat err=%v", err)
	}
}
