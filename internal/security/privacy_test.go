// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestPrivacyS0S1S2AndReversibleRedaction(t *testing.T) {
	if _, _, _, err := RedactForCloud("key is sk-proj-1234567890abcdefghijklmnop"); !errors.Is(err, ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked for API key, got %v", err)
	}
	if _, _, _, err := RedactForCloud("登录验证码是 839201 请勿泄露"); !errors.Is(err, ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked for OTP, got %v", err)
	}

	orig := "请联系 13800138000 或 alice@example.com 确认会议"
	red, level, mapping, err := RedactForCloud(orig)
	if err != nil || level != SensitivityS1 {
		t.Fatalf("expected S1 redaction, got level=%s err=%v", level, err)
	}
	if strings.Contains(red, "13800138000") || strings.Contains(red, "alice@example.com") {
		t.Fatalf("S1 PII leaked into redacted output: %q", red)
	}
	restored := RestorePlaceholders("已通知"+red, mapping)
	if !strings.Contains(restored, "13800138000") || !strings.Contains(restored, "alice@example.com") {
		t.Fatalf("failed to restore placeholders: %q", restored)
	}

	clean, level2, _, err := RedactForCloud("整理周报并更新项目里程碑")
	if err != nil || level2 != SensitivityS2 || clean == "" {
		t.Fatalf("expected S2 pass-through, got level=%s err=%v", level2, err)
	}
}

func TestEgressLedgerRecordAndSummary(t *testing.T) {
	db := testdb.Open(t)
	ledger := NewEgressLedger(db)
	ctx := context.Background()

	if err := ledger.Record(ctx, EgressEntry{
		Source: "imap_mail", Sensitivity: SensitivityS1, ModelSlot: "light",
		Provider: "deepseek", Tokens: 640, RedactionApplied: true, Purpose: "sensing_summary",
	}); err != nil {
		t.Fatalf("record1: %v", err)
	}
	if err := ledger.Record(ctx, EgressEntry{
		Source: "chat", Sensitivity: SensitivityS2, ModelSlot: "primary",
		Provider: "deepseek", Tokens: 1200, RedactionApplied: false, Purpose: "foreground_reply",
	}); err != nil {
		t.Fatalf("record2: %v", err)
	}

	sum, err := ledger.SummaryLastDays(ctx, 30)
	if err != nil || len(sum) != 1 || sum[0].TotalTokens != 1840 || sum[0].RedactedCalls != 1 {
		t.Fatalf("unexpected summary: %+v err=%v", sum, err)
	}
}
