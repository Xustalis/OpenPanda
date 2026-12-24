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

func TestRedactionSessionMultiTurnNoCollisionAndStreamRestore(t *testing.T) {
	sess := NewRedactionSession()
	s1 := sess.SanitizeOutbound("第一轮手机号 13900139000")
	s2 := sess.SanitizeOutbound("第二轮手机号 13800138000 和邮箱 bob@example.com")
	if strings.Contains(s1, "13900139000") || strings.Contains(s2, "13800138000") || strings.Contains(s2, "bob@example.com") {
		t.Fatalf("PII leaked: s1=%q s2=%q", s1, s2)
	}
	if s1 == s2 || !strings.Contains(s1, "〈电话1〉") || !strings.Contains(s2, "〈电话2〉") || !strings.Contains(s2, "〈邮箱3〉") {
		t.Fatalf("placeholder collision detected: s1=%q s2=%q", s1, s2)
	}

	// StreamRestorer restores placeholders even when split across arbitrary streaming chunks.
	var emitted strings.Builder
	sr := NewStreamRestorer(sess.Mapping(), func(chunk string) { emitted.WriteString(chunk) })
	for _, chunk := range []string{"收到，已联系 〈电", "话1〉 以及 〈", "电话2〉 和 〈邮箱", "3〉 完成确认。"} {
		sr.Write(chunk)
	}
	sr.Flush()
	got := emitted.String()
	if !strings.Contains(got, "13900139000") || !strings.Contains(got, "13800138000") || !strings.Contains(got, "bob@example.com") {
		t.Fatalf("stream restore failed: %q", got)
	}
}

func TestClassifySensitivityUnifiedS0Patterns(t *testing.T) {
	s0Inputs := []string{
		"github_pat_11ABCDEFG0123456789_abcdef",
		"ASIAIOSFODNN7EXAMPLE",
		"AIzaSyDaGmWKa4JsXZ-HjGw7ISLn_3namBGewQe",
		"xoxp-1234567890-abcdef",
		"sk_live_0123456789abcdef",
		"ghr_0123456789abcdefghij",
		"Authorization: Basic dXNlcjpwYXNz",
		"Bearer eyJhbGciOiJIUzI1NiJ9",
		"cookie=abcdef123456789",
		"authorization=abcdef123456789",
		"private_key=abcdef123456789",
		"apiKey: abcdef123456789",
		"accessToken=abcdef123456789",
		"refreshToken=abcdef123456789",
		"clientSecret=abcdef123456789",
	}
	for _, s := range s0Inputs {
		if got := ClassifySensitivity(s); got != SensitivityS0 {
			t.Errorf("ClassifySensitivity(%q) = %s, want S0", s, got)
		}
	}
}
