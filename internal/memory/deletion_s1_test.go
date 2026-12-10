// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestHMACPayloadHashCascadeDeletionReceiptAndS1VectorBan(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	vault := NewVault(t.TempDir())
	st := NewLongTermStore(db)
	st.now = func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC) }

	// 1. Append two events -> payload_hash MUST use HMAC(device_secret, payload) ("hmac:...").
	ev1, err := st.AppendEvent(ctx, "note", "user", "user_stated", `{"text":"保留这条关于机器人控制的记忆"}`)
	if err != nil {
		t.Fatalf("AppendEvent 1: %v", err)
	}
	ev2, err := st.AppendEvent(ctx, "note", "user", "user_stated", `{"text":"需要彻底忘掉的敏感私事"}`)
	if err != nil {
		t.Fatalf("AppendEvent 2: %v", err)
	}
	if !strings.HasPrefix(ev1.PayloadHash, "hmac:") || !strings.HasPrefix(ev2.PayloadHash, "hmac:") {
		t.Fatalf("expected hmac: prefixed payload_hash, got %q / %q", ev1.PayloadHash, ev2.PayloadHash)
	}

	// Build daily fractal summary covering both events so we verify cascade rebuild!
	fc := NewFractalCompactor(db, vault, nil, "")
	fc.now = func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }
	if _, err := fc.Compact(ctx); err != nil {
		t.Fatalf("Fractal Compact: %v", err)
	}

	// 2. ForgetEventCascade wipes ev2, deletes old episode, rebuilds period without ev2, and records receipt.
	receipt, err := st.ForgetEventCascade(ctx, ev2.EventID, vault, nil)
	if err != nil {
		t.Fatalf("ForgetEventCascade: %v", err)
	}
	if receipt.ReceiptID == "" || receipt.DeletedEpisodes < 1 || len(receipt.RebuiltPeriods) < 1 {
		t.Fatalf("expected cascaded episode purge + fractal period rebuild, got %+v", receipt)
	}

	// Chain verification MUST still pass cleanly with tombstone intact.
	if n, err := st.VerifyChain(ctx); err != nil || n != 2 {
		t.Fatalf("VerifyChain after ForgetEventCascade: n=%d err=%v", n, err)
	}

	// Rebuilt daily chronicle must NOT contain forgotten phrase while retaining ev1.
	dailyPath := vault.Root() + "/episodes/daily/2026-12-05.md"
	rawDaily, err := os.ReadFile(dailyPath)
	if err != nil {
		t.Fatalf("read rebuilt daily chronicle: %v", err)
	}
	if strings.Contains(string(rawDaily), "需要彻底忘掉的敏感私事") {
		t.Fatalf("forgotten event still present in rebuilt daily summary: %s", string(rawDaily))
	}
	if !strings.Contains(string(rawDaily), "机器人控制") {
		t.Fatalf("retained event missing from rebuilt daily summary: %s", string(rawDaily))
	}

	// 3. S1 PII (phone/email) MUST NOT enter memory_vectors (neither inline nor via BackfillVectors).
	s1Fact, err := st.UpsertFact(ctx, LongTermFact{
		Scope:   "personal",
		AttrKey: "contact.phone",
		Content: "我的常用手机号是 13800138000，邮箱是 alice@example.com",
	})
	if err != nil {
		t.Fatalf("UpsertFact S1: %v", err)
	}
	s2Fact, err := st.UpsertFact(ctx, LongTermFact{
		Scope:   "personal",
		AttrKey: "pref.editor",
		Content: "偏好零 CGO 纯 Go 工程架构",
	})
	if err != nil {
		t.Fatalf("UpsertFact S2: %v", err)
	}
	_, _ = st.BackfillVectors(ctx)

	var s1VecCount, s2VecCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s1Fact.FactID).Scan(&s1VecCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s2Fact.FactID).Scan(&s2VecCount)
	if s1VecCount != 0 {
		t.Fatalf("PRIVACY VIOLATION: S1 PII fact entered memory_vectors")
	}
	if s2VecCount != 1 {
		t.Fatalf("expected S2 fact vectorized, got count=%d", s2VecCount)
	}
}
