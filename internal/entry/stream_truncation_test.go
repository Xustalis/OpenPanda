// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/i18n"
)

// truncatingClient builds a client with the retry ladder disabled, so a
// truncation verdict surfaces on the first attempt instead of being replayed.
func truncatingClient(t *testing.T, apiType, base string) *Client {
	t.Helper()
	c, err := NewClient(config.ModelConfig{
		APIType: apiType, BaseURL: base, APIKey: "sk-test", Model: "m",
		MaxTokens: 128, MaxRetries: -1,
	})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

func sseLines(lines ...string) string {
	return strings.Join(lines, "\n\n") + "\n\n"
}

// TestOpenAIStreamWithoutCompletionMarkerIsTruncated pins the half-answer bug:
// a proxy that closes the body cleanly at a chunk boundary used to leave
// scanner.Err() == nil, so the accumulator was returned as a complete answer
// and the cut-off text was filed as the assistant's whole reply.
func TestOpenAIStreamWithoutCompletionMarkerIsTruncated(t *testing.T) {
	srv := sseServer(t, sseLines(`data: {"choices":[{"delta":{"content":"half an ans"}}]}`))
	c := truncatingClient(t, config.APITypeOpenAI, srv.URL+"/v1")

	var streamed strings.Builder
	resp, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil,
		func(s string) { streamed.WriteString(s) }, nil)
	if err == nil {
		t.Fatalf("truncated stream reported success with %q", resp.Text)
	}
	if resp.Text != "" {
		t.Fatalf("truncated stream returned partial text as a Response: %q", resp.Text)
	}
	var tr *truncatedStreamError
	if !errors.As(err, &tr) {
		t.Fatalf("err = %v, want a truncatedStreamError", err)
	}
	if kind, _ := APIErrorKind(err); kind != ErrKindTruncated {
		t.Fatalf("kind = %q, want %q", kind, ErrKindTruncated)
	}
	if !retryable(err) {
		t.Fatalf("a truncation with nothing delivered must stay replayable: %v", err)
	}
}

// TestOpenAIStreamFinishReasonCompletesWithoutDONE: a relay may send the
// finish_reason and close without the [DONE] sentinel — that is a finished
// answer, not a truncation.
func TestOpenAIStreamFinishReasonCompletesWithoutDONE(t *testing.T) {
	srv := sseServer(t, sseLines(
		`data: {"choices":[{"delta":{"content":"done"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	))
	c := truncatingClient(t, config.APITypeOpenAI, srv.URL+"/v1")

	resp, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if resp.Text != "done" {
		t.Fatalf("response = %+v", resp)
	}
}

// TestAnthropicStreamWithoutMessageStopIsTruncated: an EOF at an Anthropic
// event boundary used to be indistinguishable from a finished message.
func TestAnthropicStreamWithoutMessageStopIsTruncated(t *testing.T) {
	srv := sseServer(t, sseLines(
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`,
	))
	c := truncatingClient(t, config.APITypeAnthropic, srv.URL+"/v1")

	resp, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil)
	if err == nil {
		t.Fatalf("truncated stream reported success with %q", resp.Text)
	}
	var tr *truncatedStreamError
	if !errors.As(err, &tr) {
		t.Fatalf("err = %v, want a truncatedStreamError", err)
	}
}

// TestAnthropicMessageStopCompletes: the terminal event is the contract, and
// message_delta's stop_reason counts as one for relays that skip message_stop.
func TestAnthropicMessageStopCompletes(t *testing.T) {
	for name, tail := range map[string]string{
		"message_stop":       `data: {"type":"message_stop"}`,
		"message_delta_stop": `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := sseServer(t, sseLines(
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
				tail,
			))
			c := truncatingClient(t, config.APITypeAnthropic, srv.URL+"/v1")
			resp, err := c.StreamTurnsWithTools(context.Background(), "sys",
				[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			if resp.Text != "hi" {
				t.Fatalf("response = %+v", resp)
			}
		})
	}
}

// TestResponsesStreamWithoutCompletionEnvelopeIsTruncated and its Google twin
// pin the same rule for the two remaining dialects.
func TestResponsesStreamWithoutCompletionEnvelopeIsTruncated(t *testing.T) {
	srv := sseServer(t, sseLines(`data: {"type":"response.output_text.delta","delta":"half"}`))
	c := truncatingClient(t, config.APITypeResponses, srv.URL+"/v1")

	if _, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil); err == nil {
		t.Fatal("truncated Responses stream reported success")
	} else {
		var tr *truncatedStreamError
		if !errors.As(err, &tr) {
			t.Fatalf("err = %v, want a truncatedStreamError", err)
		}
	}
}

func TestGoogleStreamWithoutFinishReasonIsTruncated(t *testing.T) {
	srv := sseServer(t, sseLines(`data: {"candidates":[{"content":{"parts":[{"text":"half"}]}}]}`))
	c := truncatingClient(t, config.APITypeGoogle, srv.URL+"/v1beta")

	if _, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil); err == nil {
		t.Fatal("truncated Google stream reported success")
	} else {
		var tr *truncatedStreamError
		if !errors.As(err, &tr) {
			t.Fatalf("err = %v, want a truncatedStreamError", err)
		}
	}
}

// TestTruncatedStreamIsReplayedWhenNothingWasDelivered: a cut-off stream the
// user never saw may be replayed like any other transport drop.
func TestTruncatedStreamIsReplayedWhenNothingWasDelivered(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		if calls.Add(1) == 1 {
			// No visible delta: the guard holds nothing, so a replay is safe.
			_, _ = w.Write([]byte(sseLines(`data: {"choices":[{"delta":{}}]}`)))
			return
		}
		_, _ = w.Write([]byte(sseLines(
			`data: {"choices":[{"delta":{"content":"whole"}}]}`,
			`data: [DONE]`,
		)))
	}))
	defer srv.Close()

	c, err := NewClient(config.ModelConfig{
		APIType: config.APITypeOpenAI, BaseURL: srv.URL + "/v1",
		APIKey: "sk-test", Model: "m", MaxTokens: 128, MaxRetries: 2,
	})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	resp, err := c.StreamTurnsWithTools(context.Background(), "sys",
		[]Turn{{Role: "user", Content: "hi"}}, nil, nil, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if resp.Text != "whole" {
		t.Fatalf("response = %+v", resp)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 (the unseen truncation must be replayed)", got)
	}
}

// TestInterruptedStreamIsNeitherReplayedNorFatal pins the mid-stream contract
// from #214: once text has reached the caller the turn may not be replayed
// (the user would read the answer twice) and the failure is not a provider
// health signal (it used to open the circuit breaker and re-run the whole
// round through a fallback with the same delta sink).
func TestInterruptedStreamIsNeitherReplayedNorFatal(t *testing.T) {
	c := &Client{maxRetry: 3, retryBase: time.Millisecond}
	attempts := 0
	var seen []string
	_, err := c.streamWithRetry(context.Background(),
		func(onDelta, onReasoning func(string), _ *usageEmitter) (Response, error) {
			attempts++
			onDelta("half an ans")
			return Response{}, &transientError{err: errors.New("connection reset")}
		},
		func(s string) { seen = append(seen, s) }, nil, nil)
	if err == nil {
		t.Fatal("interrupted stream reported success")
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 — a delivered turn must not be replayed", attempts)
	}
	if joined := strings.Join(seen, ""); joined != "half an ans" {
		t.Fatalf("delivered = %q", joined)
	}
	if !StreamInterrupted(err) {
		t.Fatalf("err = %v, want an interruptedStreamError", err)
	}
	if IsFatalModelError(err) {
		t.Fatalf("a mid-stream drop must not be a fatal model error (no breaker, no failover): %v", err)
	}
	if !errors.Is(err, context.Canceled) && IsModelCallError(err) == false {
		t.Fatalf("an interrupted stream is still a model-call failure: %v", err)
	}
	if kind, _ := APIErrorKind(err); kind != ErrKindTruncated {
		t.Fatalf("kind = %q, want %q", kind, ErrKindTruncated)
	}
	var ce *ClassifyError
	if wrapped := WrapAPIError(err, i18n.English); !errors.As(wrapped, &ce) || ce.Kind != ErrKindTruncated {
		t.Fatalf("WrapAPIError = %v, want kind %q", wrapped, ErrKindTruncated)
	}
}

// TestInterruptedStreamKeepsACanceledTurnCanceled: a stop button pressed after
// a delta is a cancelled turn, not a model failure — surfaces phrase it as
// "interrupted" and must keep seeing context.Canceled.
func TestInterruptedStreamKeepsACanceledTurnCanceled(t *testing.T) {
	c := &Client{maxRetry: 2, retryBase: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := c.streamWithRetry(ctx,
		func(onDelta, onReasoning func(string), _ *usageEmitter) (Response, error) {
			onDelta("half")
			cancel()
			return Response{}, context.Canceled
		},
		func(string) {}, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if StreamInterrupted(err) {
		t.Fatalf("a cancelled turn must not be dressed as an interrupted stream: %v", err)
	}
}

// TestTruncatedKindHasCopyInEveryLocale: the TUI expands entry.hints.<kind>
// and the console expands err.hints.<kind>, so a new kind without copy would
// show a raw key.
func TestTruncatedKindHasCopyInEveryLocale(t *testing.T) {
	for _, loc := range i18n.Locales {
		if got := i18n.T(loc, "entry.err.truncated"); got == "entry.err.truncated" {
			t.Fatalf("locale %s has no entry.err.truncated", loc)
		}
		if got := i18n.T(loc, "entry.hints."+ErrKindTruncated); got == "entry.hints."+ErrKindTruncated {
			t.Fatalf("locale %s has no entry.hints.%s", loc, ErrKindTruncated)
		}
	}
}
