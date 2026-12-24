// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/entry"
)

func TestRegressionSuppressedProtocolCannotBecomeFinalAnswer(t *testing.T) {
	for _, raw := range []string{`{"padding":"` + strings.Repeat("x", directiveStreamMaxBytes) + `","kind":"task"`, "```json\n{\n"} {
		var out strings.Builder
		_, err := guardedStreamClassification(func(s string) { out.WriteString(s) }, func(write func(string)) (entry.Output, error) {
			write(raw)
			return entry.Output{Kind: entry.KindAnswer, Answer: raw}, nil
		})
		if !errors.Is(err, entry.ErrDirectiveProse) || out.Len() != 0 {
			t.Fatalf("unrecognized protocol must enter repair: stream=%q err=%v", out.String(), err)
		}
	}
	_, err := guardedStreamClassification(nil, func(write func(string)) (entry.Output, error) {
		write(`{"kind":"task"}`)
		return entry.Output{Kind: entry.KindTask}, nil
	})
	if err != nil {
		t.Fatalf("recognized dispatch must proceed: %v", err)
	}
}

func TestRegressionDirectivePrefixesNeverLeak(t *testing.T) {
	for _, body := range []string{
		`{"kind":"task","task":{"title":"x"}}`,
		"{\n  \"kind\": \"plan\",\n \"plan\":{}}",
		" \t\r\n{\r\n\"kind\":\"tool_call\",\"tool\":{}}",
		"```json\r\n{\"kind\":\"task\",\"task\":{}}\r\n```",
		"```\n{\"kind\":\"clarify\",\"clarify\":{}}\n```",
		`{"note":"` + strings.Repeat("x", 1000) + `","ki\u006ed":"ta\u0073k","task":{}}`,
		`{"note":"escaped \"kind\": \"answer\"","kind":"task","task":{}}`,
		"{\n", "```json\n", `{"kind":"ta`,
		`{"padding":"` + strings.Repeat("x", directiveStreamMaxBytes) + `","kind":"task"}`,
		strings.Repeat(" ", directiveStreamMaxBytes) + `{"kind":"task"}`,
	} {
		for _, step := range []int{1, 7, len(body)} {
			var out strings.Builder
			w, flush := guardedDelta(func(s string) { out.WriteString(s) })
			for i := 0; i < len(body); i += step {
				w(body[i:min(i+step, len(body))])
			}
			flush()
			flush()
			if out.Len() != 0 {
				t.Fatalf("step=%d prefix=%q leaked %q", step, body[:min(60, len(body))], out.String())
			}
		}
	}
}

func TestRegressionOrdinaryStreamsPreserveText(t *testing.T) {
	for _, body := range []string{
		"完成。", strings.Repeat("normal answer ", 2000),
		"```go\nfunc main() {}\n```", "```json\n{\"example\":42}\n```",
		`{"example":"ordinary JSON","quoted":"\"kind\":\"task\""}`,
		"Example protocol JSON:\n```json\n{\"kind\":\"task\",\"task\":{}}\n```",
	} {
		var out strings.Builder
		w, flush := guardedDelta(func(s string) { out.WriteString(s) })
		for _, r := range body {
			w(string(r))
		}
		flush()
		flush()
		if out.String() != body {
			t.Fatalf("changed ordinary stream: %q", out.String())
		}
	}
}

func TestRegressionDirectiveBufferIsBounded(t *testing.T) {
	for _, prefix := range []string{" ", `{"padding":"`} {
		g := newDirectiveStreamGuard(func(s string) { t.Fatalf("unresolved protocol leaked: %q", s) })
		g.Write(prefix)
		for range directiveStreamMaxBytes * 2 {
			g.Write(" ")
			if g.held.Len() >= directiveStreamMaxBytes {
				t.Fatalf("unbounded prefix buffer: %d", g.held.Len())
			}
		}
		if !g.suppressed {
			t.Fatal("oversized unresolved prefix must be suppressed")
		}
		g.Flush()
	}
}

func TestRegressionOversizedJSONProseDeliveredAndDirectiveSuppressed(t *testing.T) {
	prose := `{"data":"` + strings.Repeat("a", directiveStreamMaxBytes+512) + `"}`
	for _, step := range []int{len(prose), 513} {
		var streamed strings.Builder
		got, err := guardedStreamClassification(func(s string) { streamed.WriteString(s) }, func(write func(string)) (entry.Output, error) {
			for i := 0; i < len(prose); i += step {
				write(prose[i:min(i+step, len(prose))])
			}
			return entry.Output{Kind: entry.KindAnswer, Answer: prose}, nil
		})
		if err != nil {
			t.Fatalf("step=%d: oversized JSON prose returned unexpected error: %v", step, err)
		}
		if got.Answer != prose || streamed.String() != prose {
			t.Fatalf("step=%d: oversized JSON prose altered: gotLen=%d streamLen=%d want=%d", step, len(got.Answer), streamed.Len(), len(prose))
		}
	}

	// Directive whose "kind" field arrives after the 16 KiB boundary (including
	// split across 1-byte chunks) must stay suppressed with ErrDirectiveProse.
	directive := `{"padding":"` + strings.Repeat("x", directiveStreamMaxBytes+128) + `","kind":"task"}`
	for _, step := range []int{len(directive), 1} {
		var streamed strings.Builder
		_, err := guardedStreamClassification(func(s string) { streamed.WriteString(s) }, func(write func(string)) (entry.Output, error) {
			for i := 0; i < len(directive); i += step {
				write(directive[i:min(i+step, len(directive))])
			}
			return entry.Output{Kind: entry.KindAnswer, Answer: directive}, nil
		})
		if !errors.Is(err, entry.ErrDirectiveProse) || streamed.Len() != 0 {
			t.Fatalf("step=%d: oversized directive must be rejected: streamLen=%d err=%v", step, streamed.Len(), err)
		}
	}

	// Oversized (>16 KiB) JSON prose discussing "kind":"user" IS delivered.
	proseWithKind := `{"kind":"user","data":"` + strings.Repeat("u", directiveStreamMaxBytes+256) + `"}`
	for _, step := range []int{len(proseWithKind), 513} {
		var streamed strings.Builder
		got, err := guardedStreamClassification(func(s string) { streamed.WriteString(s) }, func(write func(string)) (entry.Output, error) {
			for i := 0; i < len(proseWithKind); i += step {
				write(proseWithKind[i:min(i+step, len(proseWithKind))])
			}
			return entry.Output{Kind: entry.KindAnswer, Answer: proseWithKind}, nil
		})
		if err != nil {
			t.Fatalf("step=%d: oversized prose containing \"kind\":\"user\" rejected: %v", step, err)
		}
		if got.Answer != proseWithKind || streamed.String() != proseWithKind {
			t.Fatalf("step=%d: oversized prose mismatch: gotLen=%d streamLen=%d", step, len(got.Answer), streamed.Len())
		}
	}

	// Oversized leading whitespace followed by normal answer IS delivered;
	// followed by a real directive stays suppressed.
	wsAnswer := strings.Repeat(" ", directiveStreamMaxBytes+128) + "hello after whitespace"
	var wsStreamed strings.Builder
	gotWS, err := guardedStreamClassification(func(s string) { wsStreamed.WriteString(s) }, func(write func(string)) (entry.Output, error) {
		write(wsAnswer)
		return entry.Output{Kind: entry.KindAnswer, Answer: wsAnswer}, nil
	})
	if err != nil || gotWS.Answer != wsAnswer || wsStreamed.String() != wsAnswer {
		t.Fatalf("oversized whitespace KindAnswer rejected: err=%v streamLen=%d", err, wsStreamed.Len())
	}
	wsDirective := strings.Repeat(" ", directiveStreamMaxBytes+128) + `{"kind":"task","task":{"title":"x"}}`
	var wsDirStreamed strings.Builder
	if _, err := guardedStreamClassification(func(s string) { wsDirStreamed.WriteString(s) }, func(write func(string)) (entry.Output, error) {
		write(wsDirective)
		return entry.Output{Kind: entry.KindAnswer, Answer: wsDirective}, nil
	}); !errors.Is(err, entry.ErrDirectiveProse) || wsDirStreamed.Len() != 0 {
		t.Fatalf("oversized whitespace directive leaked: err=%v streamLen=%d", err, wsDirStreamed.Len())
	}
}
