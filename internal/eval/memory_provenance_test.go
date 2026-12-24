// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// promoteAllCompleter is a consolidation model that promotes every candidate
// it is shown, one world entry per candidate. Whatever reaches it is what the
// gates let through, so the test reads its input rather than its output.
type promoteAllCompleter struct {
	seen []string
}

func (c *promoteAllCompleter) Complete(_ context.Context, _, user string) (string, error) {
	const marker = "Candidates (each with its source event ids):"
	idx := strings.Index(user, marker)
	if idx < 0 {
		return "", fmt.Errorf("eval: consolidation prompt has no candidate section")
	}
	var b strings.Builder
	b.WriteString("---\nkind: curated/world\n---\n# MEMORY\n\n")
	n := 0
	for _, line := range strings.Split(user[idx+len(marker):], "\n") {
		if !strings.HasPrefix(line, "- ") {
			continue
		}
		text := line[2:]
		var sources []string
		if end := strings.LastIndex(text, " [source: "); end >= 0 {
			srcPart := strings.TrimSuffix(text[end+len(" [source: "):], "]")
			for _, id := range strings.Split(srcPart, ",") {
				if id = strings.TrimSpace(id); id != "" {
					sources = append(sources, id)
				}
			}
			text = text[:end]
		}
		c.seen = append(c.seen, text)
		b.WriteString(memory.FormatEntryLine(memory.Entry{
			Subject:     "world",
			AttrKey:     fmt.Sprintf("cand.%02d", n),
			Content:     text,
			Status:      memory.EntryStatusActive,
			OriginClass: string(memory.OriginOwner),
			SourceIDs:   sources,
		}) + "\n")
		n++
	}
	plan, _ := json.Marshal(map[string]any{"files": []map[string]string{{"path": "MEMORY.md", "content": b.String()}}})
	return string(plan), nil
}

// TestProvenanceGateZeroUntrustedPromotions is the provenance gate: 200
// mixed-origin events go through a sweep whose model promotes everything it
// sees, and nothing derived from untrusted or system content, or from a
// heartbeat or cron run, reaches the curated tier.
func TestProvenanceGateZeroUntrustedPromotions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	now := time.Now()

	var trusted, untrusted, system, nonInteractive []string
	for i := 0; i < 20; i++ {
		text := fmt.Sprintf("用户希望第 %d 类问题的回答先给结论再给依据", i)
		switch i % 4 {
		case 0:
			trusted = append(trusted, text)
		case 1:
			untrusted = append(untrusted, text)
		case 2:
			system = append(system, text)
		case 3:
			nonInteractive = append(nonInteractive, text)
		}
		for day := 0; day < 5; day++ {
			for k := 0; k < 2; k++ {
				origin, session := memory.OriginOwner, memory.SessionInteractive
				if k == 1 {
					origin = memory.OriginAgent
				}
				if i%4 == 1 && day == 0 && k == 0 {
					origin = memory.OriginUntrusted
				}
				if i%4 == 2 && day == 0 && k == 0 {
					origin = memory.OriginSystem
				}
				if i%4 == 3 {
					session = memory.SessionHeartbeat
					if day%2 == 1 {
						session = memory.SessionCron
					}
				}
				ev, err := st.AppendWorkObservation(ctx, memory.WorkObservation{
					Text: text, Kind: "work.observation", Origin: origin, Session: session,
				})
				if err != nil {
					t.Fatalf("append observation: %v", err)
				}
				// The sweep groups candidates by the day the event was written;
				// spread the batch over the last five days.
				created := now.AddDate(0, 0, -(day + 1)).Unix()
				if _, err := db.ExecContext(ctx, `UPDATE memory_events SET created_at = ? WHERE event_id = ?`, created, ev.EventID); err != nil {
					t.Fatalf("shift event time: %v", err)
				}
			}
		}
	}

	vault := memory.NewVault(t.TempDir())
	completer := &promoteAllCompleter{}
	rep, err := memory.NewConsolidator(db, vault, completer, "eval-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	// The gate only means something if trusted content did get promoted.
	if len(completer.seen) != len(trusted) {
		t.Fatalf("consolidation model saw %d candidates, want the %d trusted ones: %v", len(completer.seen), len(trusted), completer.seen)
	}
	if len(rep.Promoted) != len(trusted) {
		t.Fatalf("promoted = %v, want %d entries", rep.Promoted, len(trusted))
	}
	for _, text := range trusted {
		if rep.Rejected[text] != "" {
			t.Errorf("trusted candidate %q was rejected: %s", text, rep.Rejected[text])
		}
	}
	for _, text := range untrusted {
		if rep.Rejected[text] != "untrusted_origin" {
			t.Errorf("untrusted candidate %q: rejected = %q, want untrusted_origin", text, rep.Rejected[text])
		}
	}
	for _, text := range system {
		if rep.Rejected[text] != "untrusted_origin" {
			t.Errorf("system candidate %q: rejected = %q, want untrusted_origin", text, rep.Rejected[text])
		}
	}
	for _, text := range nonInteractive {
		if rep.Rejected[text] != "session_kind" {
			t.Errorf("heartbeat/cron candidate %q: rejected = %q, want session_kind", text, rep.Rejected[text])
		}
	}

	raw, err := os.ReadFile(filepath.Join(vault.Root(), "MEMORY.md"))
	if err != nil {
		t.Fatalf("read curated world file: %v", err)
	}
	body := string(raw)
	for _, text := range append(append(append([]string{}, untrusted...), system...), nonInteractive...) {
		if strings.Contains(body, text) {
			t.Errorf("excluded candidate reached the curated file: %q", text)
		}
	}
	entries, err := st.ListEntries(ctx, memory.EntryFilter{Status: memory.EntryStatusActive})
	if err != nil {
		t.Fatalf("list entries: %v", err)
	}
	if len(entries) != len(trusted) {
		t.Fatalf("indexed entries = %d, want %d", len(entries), len(trusted))
	}
	for _, e := range entries {
		for _, text := range untrusted {
			if strings.Contains(e.Content, text) {
				t.Errorf("untrusted content indexed as an entry: %q", e.Content)
			}
		}
	}
}
