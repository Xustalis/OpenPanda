// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/sessions"
)

func TestRPCRedactsErrorsAndPersonalReads(t *testing.T) {
	store := sessions.NewStore(t.TempDir())
	sess, err := store.Create("my key sk-1234567890abcdefghijklmnop", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{
		Role: "user", Text: "token=sk-1234567890abcdefghijklmnop",
	}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	srv := &rpcServer{
		ctx:   context.Background(),
		cfg:   config.Default(),
		store: store,
		out:   bufio.NewWriter(&buf),
	}

	// Error replies are redacted.
	srv.replyError(json.RawMessage("1"), "upstream sk-1234567890abcdefghijklmnop failed")
	if strings.Contains(buf.String(), "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("replyError leaked secret: %s", buf.String())
	}

	// session.get scrubs when include_personal_memory is omitted/false.
	buf.Reset()
	srv.dispatch(&rpcRequest{
		ID:     json.RawMessage("2"),
		Method: "session.get",
		Params: json.RawMessage(`{"id":"` + sess.ID + `"}`),
	})
	if strings.Contains(buf.String(), "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("session.get leaked secret without personal memory grant: %s", buf.String())
	}

	// session.list scrubs when include_personal_memory is omitted/false.
	buf.Reset()
	srv.dispatch(&rpcRequest{
		ID:     json.RawMessage("3"),
		Method: "session.list",
	})
	if strings.Contains(buf.String(), "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("session.list leaked secret without personal memory grant: %s", buf.String())
	}

	// handleAsk validates WorkDir before launching engine.
	buf.Reset()
	srv.handleAsk(&rpcRequest{
		ID:     json.RawMessage("4"),
		Method: "ask",
		Params: json.RawMessage(`{"prompt":"hi","work_dir":"/"}`),
	})
	if !strings.Contains(buf.String(), `"error"`) {
		t.Fatalf("expected invalid work_dir error, got %s", buf.String())
	}

	// scrubConvoTurnsForRPC redacts turns without mutating input.
	turns := []entry.Turn{{Role: "user", Content: "secret sk-1234567890abcdefghijklmnop"}}
	scrubbed := scrubConvoTurnsForRPC(turns, nil)
	if len(scrubbed) != 1 || scrubbed[0].Content != turns[0].Content {
		t.Fatalf("nil redaction modified turns: %+v", scrubbed)
	}
}

func TestRenderDetectOutputJSONAndYAML(t *testing.T) {
	card := ledger.Card{Device: "test-host", ResourceClass: "desktop"}
	jsonBytes, err := renderDetectOutput(card, true)
	if err != nil {
		t.Fatalf("renderDetectOutput(json): %v", err)
	}
	var decoded ledger.Card
	if err := json.Unmarshal(jsonBytes, &decoded); err != nil {
		t.Fatalf("json output invalid: %v (%q)", err, string(jsonBytes))
	}
	if decoded.Device != "test-host" {
		t.Fatalf("decoded device = %q, want test-host", decoded.Device)
	}
	if !strings.Contains(string(jsonBytes), "\n  \"device\"") {
		t.Fatalf("expected indented JSON output, got %q", string(jsonBytes))
	}

	yamlBytes, err := renderDetectOutput(card, false)
	if err != nil {
		t.Fatalf("renderDetectOutput(yaml): %v", err)
	}
	if !strings.Contains(string(yamlBytes), "device: test-host") {
		t.Fatalf("expected YAML output, got %q", string(yamlBytes))
	}
}
