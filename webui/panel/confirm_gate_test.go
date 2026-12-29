// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// confirmAsk answers the pre-dispatch confirmation cards a panel ask parks on.
// Every mutating task dispatch and every multi-stage plan now shows a clarify
// card (askengine.confirmTaskPlan / confirmPlanStart) and waits for the
// browser's POST /api/sessions/{id}/clarify. A test that drives the HTTP ask
// directly has no browser, so while the ask runs this poller accepts each card
// with the recommended choice. The returned stop function unwinds the poller;
// answered counts the cards it accepted so a test can prove the gate ran
// instead of passing because nothing asked.
func confirmAsk(t *testing.T, h *handler, sessionID string) (stop func(), answered *atomic.Int64) {
	t.Helper()
	answered = &atomic.Int64{}
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-tick.C:
				for _, opID := range h.parkedClarifyIDs(sessionID) {
					if h.answerClarify(sessionID, opID, nil) {
						answered.Add(1)
					}
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stopCh); <-done }) }, answered
}

func (h *handler) parkedClarifyIDs(sessionID string) []string {
	h.clarifyMu.Lock()
	defer h.clarifyMu.Unlock()
	var ids []string
	for id, w := range h.clarifyWaiters {
		if w.sessionID == sessionID {
			ids = append(ids, id)
		}
	}
	return ids
}

// autoClarifyWriter answers a parked pre-execution question through the
// panel's own /clarify endpoint while the SSE ask that emitted it stays
// blocked. A test that only has New's http.Handler cannot reach the handler's
// clarify waiter map, so this stands in for the browser: it watches the SSE
// bytes for a question event and posts the recommended answer back.
type autoClarifyWriter struct {
	*httptest.ResponseRecorder
	h         http.Handler
	sessionID string
	answered  *atomic.Int64
}

func (w *autoClarifyWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	const prefix = "event: question\ndata: "
	if i := strings.Index(string(p), prefix); i >= 0 {
		rest := string(p)[i+len(prefix):]
		if j := strings.Index(rest, "\n\n"); j >= 0 {
			var ev struct {
				OperationID string `json:"operation_id"`
			}
			if json.Unmarshal([]byte(rest[:j]), &ev) == nil && ev.OperationID != "" {
				w.answer(ev.OperationID)
			}
		}
	}
	return n, err
}

func (w *autoClarifyWriter) answer(operationID string) {
	if w.answered != nil {
		w.answered.Add(1)
	}
	body, _ := json.Marshal(map[string]any{"operation_id": operationID, "answers": []any{}})
	go func() {
		req := authedReq(http.MethodPost, "/api/sessions/"+w.sessionID+"/clarify", strings.NewReader(string(body)))
		w.h.ServeHTTP(httptest.NewRecorder(), req)
	}()
}
