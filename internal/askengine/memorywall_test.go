// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/storage"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// Personal memory follows the trusted owner entry, independently of cwd.
// Non-owner asks remain isolated even when they do not name a project.
func TestAskTurnsMemoryWall(t *testing.T) {
	// One Vault holding one deliberately recognizable user directive.
	root := t.TempDir()
	hermes := memory.NewHermes(filepath.Join(root, "memory"))
	vault := memory.NewVault(filepath.Join(root, "vault"))
	if err := vault.EnsureScaffold(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vault", "profile", "USER.md"),
		[]byte("- 用户喜欢暗色主题 <!-- subject:user key:preference.theme status:active -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A fake OpenAI endpoint that records the request body and always answers.
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	client, err := entry.NewClient(config.ModelConfig{
		APIType: "openai", BaseURL: srv.URL, Model: "test-model", APIKey: "test-key",
	})
	if err != nil {
		t.Fatal(err)
	}

	e := &Engine{
		cfg:      &config.Config{},
		injector: memory.NewInjector(hermes, nil),
	}
	e.cfg.Storage.MemoryPath = filepath.Join(root, "MEMORY.md")
	e.registry = buildToolRegistry(e, hermes, nil, nil)
	// AskTurns reads the capability directory (ledger.Query); give it a real
	// (empty) SQLite store so the query succeeds with no devices.
	db, err := storage.Open(filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		t.Fatal(err)
	}
	e.db = db
	e.client.Store(client)

	for _, tc := range []struct {
		name  string
		scope AskScope
		want  bool
	}{
		{"owner project-free", AskScope{PersonalMemory: true}, true},
		{"owner workspace", AskScope{PersonalMemory: true, Project: "alpha", WorkDir: filepath.Join(root, "alpha")}, true},
		{"owner side", AskScope{PersonalMemory: true, Side: true, Project: "beta", WorkDir: filepath.Join(root, "beta")}, true},
		{"worker workspace", AskScope{Project: "alpha", WorkDir: filepath.Join(root, "alpha")}, false},
		{"worker project-free", AskScope{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.AskTurnsScoped(context.Background(), nil, "读取我的偏好", tc.scope, true, StreamCallbacks{}); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			body := bodies[len(bodies)-1]
			mu.Unlock()
			if got := strings.Contains(body, "暗色主题"); got != tc.want {
				t.Fatalf("personal memory in prompt = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWorkPath ensures the panel can pin non-repo sessions to the work path.
func TestWorkPath(t *testing.T) {
	e := &Engine{cfg: &config.Config{}}
	e.cfg.Storage.WorkPath = "/tmp/panda-work"
	var got atomic.Value
	got.Store(e.WorkPath())
	if got.Load() != "/tmp/panda-work" {
		t.Fatalf("WorkPath = %v, want /tmp/panda-work", got.Load())
	}
}

func TestSessionWorkDirUsesConfirmedProject(t *testing.T) {
	e := newApprovalTestEngine(t, config.ApprovalModeOnRequest)
	e.cfg.Storage.WorkPath = t.TempDir()
	projectDir := t.TempDir()
	if _, err := e.projStore.Create("project", projectDir, ""); err != nil {
		t.Fatal(err)
	}
	sess := &sessions.Session{Project: "project"}
	if got := e.SessionWorkDir(sess); got != projectDir {
		t.Fatalf("session project source = %q, want %q", got, projectDir)
	}
	sess.Worktree = t.TempDir()
	if got := e.SessionWorkDir(sess); got != sess.Worktree {
		t.Fatalf("session worktree = %q, want %q", got, sess.Worktree)
	}
	if got := e.SessionWorkDir(&sessions.Session{}); got != e.WorkPath() {
		t.Fatalf("default workspace = %q, want %q", got, e.WorkPath())
	}
}

func TestBoardSessionWorkDirSurvivesFollowUp(t *testing.T) {
	e := &Engine{cfg: &config.Config{}, db: testdb.OpenFile(t, filepath.Join(t.TempDir(), "test.db"))}
	e.cfg.Storage.WorkPath = t.TempDir()
	pinned := t.TempDir()
	if _, err := e.db.Exec("INSERT INTO tasks(task_id, session_id, work_dir, intent,state,owner_node,attempt_id) VALUES('task','board',?,'first','done','local','attempt')", pinned); err != nil {
		t.Fatal(err)
	}
	sess := &sessions.Session{ID: "board", Turns: []sessions.Turn{{Role: "user", Text: "first"}, {Role: "assistant", Ref: "task", IdempotencyKey: "session_summary:task:attempt"}}}
	if got := e.SessionWorkDir(sess); got != pinned {
		t.Fatalf("legacy board follow-up uses %q, want %q", got, pinned)
	}
	sess.ID = "other"
	if got := e.SessionWorkDir(sess); got != e.WorkPath() {
		t.Fatalf("unrelated session inherited %q", got)
	}
	sess.WorkDir = pinned
	if got := e.SessionWorkDir(sess); got != pinned {
		t.Fatalf("explicit board directory lost: %q", got)
	}
}
