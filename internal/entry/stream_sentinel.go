// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"errors"
	"fmt"
)

// A stream is only finished when the provider says so. Every dialect ends a
// completed turn with a marker — `[DONE]` or a non-empty `finish_reason` for
// Chat Completions, `message_stop` (or a `message_delta` carrying a
// stop_reason) for Anthropic, `response.completed`/`response.incomplete` for
// the Responses API, a candidate `finishReason` for Gemini. A read that ends
// before one of those arrives is a stream that was cut short, even when the
// body ended cleanly at a chunk boundary: the scanner reports no error, so
// nothing else distinguishes a half-written answer from a finished one.
//
// truncatedStreamError is that verdict. Without it the accumulator was
// returned as a complete Response, the half sentence was filed as the
// assistant's whole reply, and a task directive cut mid-JSON parsed as prose —
// which reads to the user as "the task stopped by itself, with no error".
//
// It stays retryable: nothing about a missing marker is deterministic, so an
// attempt that showed the user nothing may be replayed like any other
// transport drop (streamWithRetry still refuses to replay once a delta has
// been delivered, because that would duplicate text).
type truncatedStreamError struct {
	dialect string
	cause   error
}

func (e *truncatedStreamError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("entry: %s stream ended before its completion marker: %v", e.dialect, e.cause)
	}
	return fmt.Sprintf("entry: %s stream ended before its completion marker", e.dialect)
}

func (e *truncatedStreamError) Unwrap() error { return e.cause }

// errStreamTruncated builds the truncation verdict for one dialect.
func errStreamTruncated(dialect string) error {
	return &truncatedStreamError{dialect: dialect}
}

// interruptedStreamError marks a stream that failed AFTER the caller had
// already been shown text. Two things must not happen to such a failure:
//
//   - it must not be replayed — the user would read the answer twice;
//   - it must not count as a model-health signal — a relay that drops a long
//     SSE response says nothing about the provider behind it. Treating it as
//     fatal opened the circuit breaker (routing other conversations away from
//     a healthy provider for up to five minutes) and re-ran the whole round
//     through a fallback with the same delta sink, streaming a second full
//     answer into the bubble the first attempt had already half-filled.
//
// So IsFatalModelError reports false for it: the turn surfaces the failure
// instead of failing over behind the user's back.
type interruptedStreamError struct{ err error }

func (e *interruptedStreamError) Error() string {
	return fmt.Sprintf("entry: stream interrupted after partial output: %v", e.err)
}

func (e *interruptedStreamError) Unwrap() error { return e.err }

// StreamInterrupted reports whether err is a stream failure that arrived after
// partial output had already reached the caller.
func StreamInterrupted(err error) bool {
	var ie *interruptedStreamError
	return errors.As(err, &ie)
}
