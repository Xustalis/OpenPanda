// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/webui/push"
)

func newTestStore(t *testing.T) *core.TaskStore {
	t.Helper()
	db := newTestDB(t)
	return core.NewTaskStore(db, slog.New(slog.DiscardHandler))
}

// testToken is the Bearer credential the auth tests use. Production must set
// network.panel_token; here a fixed value keeps assertions simple.
const testToken = "test-token"

// authedReq builds a request carrying the test token, so authenticated endpoint
// tests exercise the real auth path rather than bypassing it.
func authedReq(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Authorization", "Bearer "+testToken)
	return req
}

// reviewTask drives a freshly-created task into review via the normal
// queue→dispatch→accept→pause path, so approval tests start from a real review
// state rather than hand-inserted rows.
func reviewTask(t *testing.T, store *core.TaskStore) core.Task {
	t.Helper()
	ctx := context.Background()
	task, err := store.Create(ctx, "", "proj", "reviewed", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, step := range []func() error{
		func() error { return store.Queue(ctx, task.TaskID, "node") },
		func() error { return store.Dispatch(ctx, task.TaskID, "node", "node") },
		func() error { return store.Accept(ctx, task.TaskID, "node") },
		func() error {
			return store.PauseWithResult(ctx, task.TaskID, "node", map[string]any{
				"ok": true, "stdout": "reviewed output",
			})
		},
	} {
		if err := step(); err != nil {
			t.Fatalf("drive to review: %v", err)
		}
	}
	return task
}

func authorizationReviewTask(t *testing.T, store *core.TaskStore) core.Task {
	t.Helper()
	ctx := context.Background()
	task, err := store.Create(ctx, "", "proj", "tier-2 task", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	reason := defense.ErrNotAuthorized.Error()
	for _, step := range []func() error{
		func() error { return store.Queue(ctx, task.TaskID, "node") },
		func() error { return store.Dispatch(ctx, task.TaskID, "node", "node") },
		func() error { return store.Accept(ctx, task.TaskID, "node") },
		func() error { return store.Fail(ctx, task.TaskID, "node", reason) },
		func() error {
			return store.ReviewWithDisposition(ctx, task.TaskID, "node", reason, core.ApprovalResumeExecution)
		},
	} {
		if err := step(); err != nil {
			t.Fatalf("drive to authorization review: %v", err)
		}
	}
	return task
}

func TestListTasks(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	_, _ = store.Create(ctx, "", "proj", "task one", "node", []string{"node"})
	_, _ = store.Create(ctx, "", "other", "task two", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var tasks []taskJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &tasks); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("len = %d, want 2", len(tasks))
	}
}

func TestListTasksFilterByProject(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	_, _ = store.Create(ctx, "", "proj", "task one", "node", []string{"node"})
	_, _ = store.Create(ctx, "", "other", "task two", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks?project=proj", nil))
	var tasks []taskJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &tasks); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(tasks) != 1 || tasks[0].Title != "task one" {
		t.Fatalf("filtered = %+v, want only 'task one'", tasks)
	}
}

func TestGetTaskNotFound(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks/nope", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

// TestGetTaskChildren locks the sub-agent tree the detail view renders: the
// parent's payload carries each child with its live state and parallel mode,
// so "the parent fanned out to N sub-agents" is visible from one fetch.
func TestGetTaskChildren(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	parent, err := store.Create(ctx, "", "proj", "orchestrate", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	scoped, err := store.Create(ctx, parent.TaskID, "proj", "api lane", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if err := store.SetScopePaths(ctx, scoped.TaskID, []string{"pkg/api"}); err != nil {
		t.Fatalf("scope paths: %v", err)
	}
	iso, err := store.Create(ctx, parent.TaskID, "proj", "renderer copy", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create iso child: %v", err)
	}
	if err := store.SetIsolate(ctx, iso.TaskID, true); err != nil {
		t.Fatalf("isolate: %v", err)
	}

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks/"+parent.TaskID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var out taskJSON
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Children) != 2 {
		t.Fatalf("children = %+v, want 2", out.Children)
	}
	byID := map[string]taskChildJSON{}
	for _, c := range out.Children {
		byID[c.ID] = c
	}
	if c := byID[scoped.TaskID]; len(c.ScopePaths) != 1 || c.ScopePaths[0] != "pkg/api" {
		t.Fatalf("scoped child = %+v", c)
	}
	if c := byID[iso.TaskID]; !c.Isolate {
		t.Fatalf("isolated child lost its flag: %+v", c)
	}
	// The board list must NOT pay the N+1: children stay detail-only.
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, authedReq(http.MethodGet, "/api/tasks", nil))
	var listed []taskJSON
	if err := json.Unmarshal(rr2.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, lt := range listed {
		if len(lt.Children) > 0 {
			t.Fatalf("listTasks leaked children for %s", lt.ID)
		}
	}
}

func TestApproveReview(t *testing.T) {
	store := newTestStore(t)
	task := reviewTask(t, store)

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/approve", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body.String())
	}
	got, _ := store.Get(context.Background(), task.TaskID)
	if got.State != core.StateDone {
		t.Fatalf("state = %s, want done", got.State)
	}
}

func TestApproveChangedInputReturnsConflict(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	task, err := store.Create(ctx, "", "proj", "scope drift", "node", []string{"node"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, step := range []func() error{
		func() error { return store.Queue(ctx, task.TaskID, "node") },
		func() error { return store.Dispatch(ctx, task.TaskID, "node", "node") },
		func() error { return store.Accept(ctx, task.TaskID, "node") },
		func() error { return store.Pause(ctx, task.TaskID, "node", "scope drift") },
	} {
		if err := step(); err != nil {
			t.Fatalf("drive to review: %v", err)
		}
	}

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/approve", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, body %s; want 409", rr.Code, rr.Body.String())
	}
	got, err := store.Get(ctx, task.TaskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.State != core.StateReview || got.ApprovalDisposition != core.ApprovalNeedsChangedInput {
		t.Fatalf("task after conflict = state %s disposition %q", got.State, got.ApprovalDisposition)
	}
}

func TestApproveAuthorizationReviewWithoutEngine(t *testing.T) {
	store := newTestStore(t)
	task := authorizationReviewTask(t, store)

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/approve", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body %s; want 503", rr.Code, rr.Body.String())
	}
	got, err := store.Get(context.Background(), task.TaskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.State != core.StateReview || got.Authorized {
		t.Fatalf("task after 503 = state %s authorized=%v, want unchanged review", got.State, got.Authorized)
	}
}

func TestWriteApprovalResultReportsExecutionStates(t *testing.T) {
	cases := []struct {
		name  string
		state string
		code  int
	}{
		{name: "failed", state: core.StateFailed, code: http.StatusOK},
		{name: "cancelled", state: core.StateCancelled, code: http.StatusOK},
		{name: "review", state: core.StateReview, code: http.StatusOK},
		{name: "conflict", state: core.StateQueued, code: http.StatusConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			writeApprovalResult(rr, "task-1", &askengine.Result{
				Kind: "task", TaskID: "task-1", TaskState: tc.state,
				Stderr: "execution outcome", ExitCode: 1,
			})
			if rr.Code != tc.code {
				t.Fatalf("status = %d, body %s; want %d", rr.Code, rr.Body.String(), tc.code)
			}
			if tc.code == http.StatusOK {
				var got map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if got["status"] != tc.state || got["error"] != "execution outcome" {
					t.Fatalf("body = %v", got)
				}
			}
		})
	}
}

func TestRejectReview(t *testing.T) {
	store := newTestStore(t)
	task := reviewTask(t, store)

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/reject?reason=nope", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rr.Code, rr.Body.String())
	}
	got, _ := store.Get(context.Background(), task.TaskID)
	if got.State != core.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
}

func TestApproveNonReviewConflicts(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	task, _ := store.Create(ctx, "", "proj", "still submitted", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/approve", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rr.Code)
	}
}

func newTestPushService(t *testing.T) *push.Service {
	t.Helper()
	db := testdb.Open(t)
	keys, err := push.GenerateVAPIDKeys("mailto:test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return push.NewService(keys, push.NewStore(db), slog.New(slog.DiscardHandler))
}

func TestPushKey(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Push: newTestPushService(t), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/push/key", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	var m map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["key"] == "" {
		t.Fatal("empty applicationServerKey")
	}
}

func TestPushStatusReportsCapabilityWithoutProbingAKey(t *testing.T) {
	for name, deps := range map[string]Deps{
		"disabled": {Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken},
		"enabled":  {Store: newTestStore(t), StaticDir: t.TempDir(), Push: newTestPushService(t), Token: testToken},
	} {
		h := New(deps)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/push/status", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", name, rr.Code, rr.Body.String())
		}
		var out struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Enabled != (name == "enabled") {
			t.Fatalf("%s enabled=%v", name, out.Enabled)
		}
	}
}

// validSubJSON builds a well-formed subscription body with 65-byte p256dh and
// 16-byte auth keys.
func validSubJSON() string {
	p256dh := make([]byte, 65)
	p256dh[0] = 0x04
	_, _ = rand.Read(p256dh[1:])
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return fmt.Sprintf(`{"endpoint":"https://example.com/push/1","keys":{"p256dh":%q,"auth":%q}}`,
		base64.RawURLEncoding.EncodeToString(p256dh),
		base64.RawURLEncoding.EncodeToString(auth))
}

func TestPushSubscribeRejectsInvalid(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Push: newTestPushService(t), Token: testToken})
	rr := httptest.NewRecorder()
	req := authedReq(http.MethodPost, "/api/push/subscribe", nil)
	req.Body = io.NopCloser(strings.NewReader(`{"endpoint":"https://example.com/push/1","keys":{"p256dh":"short","auth":"short"}}`))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestPushSubscribeUnsubscribeRoundTrip(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Push: newTestPushService(t), Token: testToken})
	// subscribe
	rr := httptest.NewRecorder()
	req := authedReq(http.MethodPost, "/api/push/subscribe", nil)
	req.Body = io.NopCloser(strings.NewReader(validSubJSON()))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("subscribe status = %d, body %s", rr.Code, rr.Body.String())
	}
	// unsubscribe
	rr = httptest.NewRecorder()
	req = authedReq(http.MethodPost, "/api/push/unsubscribe", nil)
	req.Body = io.NopCloser(strings.NewReader(`{"endpoint":"https://example.com/push/1"}`))
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("unsubscribe status = %d, body %s", rr.Code, rr.Body.String())
	}
}

func TestAPIAuthRequired(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tasks", nil)) // no header
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
}

func TestAPIWrongToken(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
}

func TestEmptyTokenFailsClosed(t *testing.T) {
	// A panel configured without a token must never serve /api/* — fail closed
	// even if a client supplies a Bearer header.
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir()})
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer anything")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (fail closed)", rr.Code)
	}
}

func TestStaticServedWithoutAuth(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := New(Deps{Store: newTestStore(t), StaticDir: dir, Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil)) // no header
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (static assets are not gated)", rr.Code)
	}
}

// TestApproveErrorDoesNotLeakInternals verifies the panel maps internal state
// errors to a generic message (P2-15): the task id, internal state name, or
// underlying store error text must never reach the HTTP client.
func TestApproveErrorDoesNotLeakInternals(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	task, _ := store.Create(ctx, "", "proj", "internal-secret-detail", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodPost, "/api/tasks/"+task.TaskID+"/approve", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rr.Code)
	}
	body := rr.Body.String()
	for _, leak := range []string{task.TaskID, "state=", "want review", "sqlite", "ErrConflict"} {
		if strings.Contains(body, leak) {
			t.Fatalf("error body leaked internal detail %q: %q", leak, body)
		}
	}
}

// TestAuthRateLimited verifies the per-IP failure budget (L1): after
// maxAuthFailures wrong tokens the IP is locked out with 429, while other IPs
// are unaffected.
func TestAuthRateLimited(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})

	badAttempt := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
		req.Header.Set("Authorization", "Bearer wrong")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	for i := 0; i < maxAuthFailures; i++ {
		if rr := badAttempt(); rr.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, rr.Code)
		}
	}
	if rr := badAttempt(); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 after %d failures", rr.Code, maxAuthFailures)
	}

	// A different client IP still has its own budget and can authenticate.
	req := authedReq(http.MethodGet, "/api/tasks", nil)
	req.RemoteAddr = "198.51.100.7:9999"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("other ip: status = %d, want 200", rr.Code)
	}
}

// TestAuthLockoutStillAcceptsCorrectToken verifies a locked-out IP can still
// authenticate with the correct token: the lockout throttles wrong guesses, it
// must never lock the user out of the panel while their browser reconnects
// with valid credentials (EventSource retries with a stale token used to burn
// the whole budget and freeze the panel with 429s).
func TestAuthLockoutStillAcceptsCorrectToken(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	for i := 0; i < maxAuthFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
		req.Header.Set("Authorization", "Bearer wrong")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with correct token despite lockout", rr.Code)
	}
	// The successful auth reset the budget: the next wrong guess is a fresh 401.
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (budget was reset by the successful auth)", rr.Code)
	}
}

// TestAuthTokenViaQueryRefused verifies the ?token= fallback is gone: a
// credential in a URL lands in browser history and proxy access logs, so the
// API ignores it entirely — even the correct token gets a 401, and the
// attempt still counts against the brute-force budget.
func TestAuthTokenViaQueryRefused(t *testing.T) {
	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	req := httptest.NewRequest(http.MethodGet, "/api/tasks?token="+testToken, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 — query-param credentials are refused", rr.Code)
	}
	// Header auth on the same handler still passes.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 via Authorization header", rr.Code)
	}
}

// TestAuthRateLimitWindowReset verifies the lockout expires with its window.
func TestAuthRateLimitWindowReset(t *testing.T) {
	old := authFailWindow
	authFailWindow = 50 * time.Millisecond
	t.Cleanup(func() { authFailWindow = old })

	h := New(Deps{Store: newTestStore(t), StaticDir: t.TempDir(), Token: testToken})
	for i := 0; i < maxAuthFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	time.Sleep(2 * authFailWindow)

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodGet, "/api/tasks", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d after window reset, want 200", rr.Code)
	}
}

// TestAuthLimiterBoundedMap: a sprayed brute-force run from fresh
// addresses must not grow the failure table without end — expired windows
// reap first and the map stays inside the cap regardless of address count.
func TestAuthLimiterBoundedMap(t *testing.T) {
	l := &authLimiter{failures: map[string]*authFailure{}}
	for i := 0; i < authFailureMapMax+100; i++ {
		l.fail(fmt.Sprintf("10.%d.%d.%d", i>>16&0xff, i>>8&0xff, i&0xff))
	}
	l.mu.Lock()
	n := len(l.failures)
	l.mu.Unlock()
	if n > authFailureMapMax {
		t.Fatalf("failures map = %d entries, want <= %d", n, authFailureMapMax)
	}
}

// TestAuthLimiterReapsExpired: an expired window must not linger in the
// table — reads drop it so a long-lived panel never accumulates dead IPs.
func TestAuthLimiterReapsExpired(t *testing.T) {
	old := authFailWindow
	authFailWindow = 20 * time.Millisecond
	t.Cleanup(func() { authFailWindow = old })

	l := &authLimiter{failures: map[string]*authFailure{}}
	l.fail("192.0.2.1")
	time.Sleep(2 * authFailWindow)
	if l.locked("192.0.2.1") {
		t.Fatal("expired window still locks")
	}
	l.mu.Lock()
	n := len(l.failures)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("expired entry left behind: %d entries", n)
	}
}

func TestDeleteTask(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	task, _ := store.Create(ctx, "", "proj", "deletable task", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})

	// Deleting submitted task succeeds
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodDelete, "/api/tasks/"+task.TaskID, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	// Deleting active task returns 409
	activeTask := reviewTask(t, store)
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, authedReq(http.MethodDelete, "/api/tasks/"+activeTask.TaskID, nil))
	if rr2.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 for active task", rr2.Code)
	}
}

func TestClearTasks(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	_, _ = store.Create(ctx, "", "proj", "t1", "node", []string{"node"})
	_, _ = store.Create(ctx, "", "proj", "t2", "node", []string{"node"})

	h := New(Deps{Store: store, StaticDir: t.TempDir(), Token: testToken})

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedReq(http.MethodDelete, "/api/tasks", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}

	var res map[string]int
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res["deleted"] != 2 {
		t.Fatalf("deleted = %d, want 2", res["deleted"])
	}
}

// TestTaskJSONNamesTheRunningAdapter: the console's live progress row is fed
// by the session's task list, which carries no trace timeline — the adapter
// the task is running under is the only place that row can name the employee
// from, so it has to leave the wire bare of the adapter's file extension
// ("claude_code", not "claude_code.py").
func TestTaskJSONNamesTheRunningAdapter(t *testing.T) {
	got := (&handler{}).toTaskJSON(core.Task{TaskID: "t-1", AgentSessionAdapter: "claude_code.py"})
	if got.Agent != "claude_code" {
		t.Fatalf("agent = %q, want claude_code", got.Agent)
	}
	if bare := (&handler{}).toTaskJSON(core.Task{TaskID: "t-2"}); bare.Agent != "" {
		t.Fatalf("agent on a task with none = %q, want empty", bare.Agent)
	}
}
