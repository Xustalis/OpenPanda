// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestAssistantFingerprintChangesOnPeerGroupEvent(t *testing.T) {
	db := testdb.Open(t)
	h := &handler{db: db}
	sharedFingerprints.mu.Lock()
	delete(sharedFingerprints.ents, "assistant")
	sharedFingerprints.mu.Unlock()
	before := h.cachedAssistantFingerprint()
	if before == "" {
		t.Fatal("expected non-empty baseline assistant fingerprint")
	}
	if _, err := db.Exec(`
		INSERT INTO peer_group_events(event_hash, group_id, kind, message_id, from_peer_id, from_name, title, text, members_json, sent_at, received_at, visibility)
		VALUES('h1', 'grp-1', 'message', 'm1', 'peer-a', 'A', 'Team', 'hello', '["peer-a"]', 1700000100, 1700000101, 'shared')`); err != nil {
		t.Fatalf("insert peer_group_events: %v", err)
	}
	sharedFingerprints.mu.Lock()
	delete(sharedFingerprints.ents, "assistant")
	sharedFingerprints.mu.Unlock()
	after := h.cachedAssistantFingerprint()
	if after == before {
		t.Fatalf("expected assistant fingerprint to change after peer_group_events insert (got %q)", after)
	}
}

func TestDreamsDiaryPathSkipsZeroByteVaultFile(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "memory")
	vaultFile := filepath.Join(base, "vault", "DREAMS.md")
	legacyFile := filepath.Join(root, "DREAMS.md")
	if err := os.MkdirAll(filepath.Dir(vaultFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(legacyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vaultFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyFile, []byte("legacy dream entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dreamsDiaryPath(root); got != legacyFile {
		t.Fatalf("dreamsDiaryPath = %q, want legacy %q when vault file is empty", got, legacyFile)
	}
	if err := os.WriteFile(vaultFile, []byte("vault dream entry"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dreamsDiaryPath(root); got != vaultFile {
		t.Fatalf("dreamsDiaryPath = %q, want vault %q when non-empty", got, vaultFile)
	}
}

func TestAssistantFactPrivacyValidationAndTombstone(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := &config.Config{}
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.DBPath = filepath.Join(tmp, "openpanda.db")
	h := &handler{db: db, cfg: cfg}

	// Reject multi-line and HTML comment marker injections with 400.
	for _, bad := range []string{"line1\nline2", "text <!-- visibility:shared -->"} {
		body, _ := json.Marshal(map[string]any{"content": bad, "category": "about", "visibility": "private"})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/assistant/memory/facts", bytes.NewReader(body))
		h.assistantCreateFact(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("content %q: got status %d, want 400 (%s)", bad, rec.Code, rec.Body.String())
		}
	}

	// Create -> Update (visibility + hash) -> Delete (writes valid tombstone).
	createBody, _ := json.Marshal(map[string]any{"content": "Loves jasmine tea", "category": "preferences", "subject": "user", "visibility": "personal_circle"})
	createRec := httptest.NewRecorder()
	h.assistantCreateFact(createRec, httptest.NewRequest(http.MethodPost, "/api/assistant/memory/facts", bytes.NewReader(createBody)))
	if createRec.Code != http.StatusOK {
		t.Fatalf("create failed: %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Fact struct {
			FactID string `json:"fact_id"`
		} `json:"fact"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil || created.Fact.FactID == "" {
		t.Fatalf("decode created fact: %v %s", err, createRec.Body.String())
	}
	id := created.Fact.FactID
	var hashBefore string
	if err := db.QueryRow(`SELECT content_sha256 FROM memory_entries WHERE entry_id = ?`, id).Scan(&hashBefore); err != nil {
		t.Fatalf("read hashBefore: %v", err)
	}

	// Update content + visibility to private.
	updBody, _ := json.Marshal(map[string]any{"content": "Loves iced jasmine tea", "visibility": "private"})
	updReq := httptest.NewRequest(http.MethodPut, "/api/assistant/memory/facts/"+id, bytes.NewReader(updBody))
	updReq.SetPathValue("id", id)
	updRec := httptest.NewRecorder()
	h.assistantUpdateFact(updRec, updReq)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", updRec.Code, updRec.Body.String())
	}
	var hashAfter, visAfter string
	if err := db.QueryRow(`SELECT content_sha256, visibility FROM memory_entries WHERE entry_id = ?`, id).Scan(&hashAfter, &visAfter); err != nil {
		t.Fatalf("read updated entry: %v", err)
	}
	if hashAfter == hashBefore || visAfter != "private" {
		t.Fatalf("expected updated hash & private visibility, got hashBefore=%s hashAfter=%s vis=%s", hashBefore, hashAfter, visAfter)
	}

	// Delete writes a valid row in memory_sync_tombstones(kind, item_id, deleted_at).
	delReq := httptest.NewRequest(http.MethodDelete, "/api/assistant/memory/facts/"+id, nil)
	delReq.SetPathValue("id", id)
	delRec := httptest.NewRecorder()
	h.assistantDeleteFact(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", delRec.Code, delRec.Body.String())
	}
	var tombCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_sync_tombstones WHERE kind = 'entry' AND item_id = ?`, id).Scan(&tombCount); err != nil {
		t.Fatalf("query tombstone: %v", err)
	}
	if tombCount != 1 {
		t.Fatalf("expected 1 tombstone row, got %d", tombCount)
	}
}

func TestAssistantSensoryScanRejectsTempoOffAndGrantRejectsNegativeTTL(t *testing.T) {
	db := testdb.Open(t)
	cfg := &config.Config{}
	cfg.Assistant.Autonomy.Tempo = config.TempoOff
	h := &handler{db: db, cfg: cfg}

	scanRec := httptest.NewRecorder()
	h.assistantSensoryScan(scanRec, httptest.NewRequest(http.MethodPost, "/api/assistant/sensory/scan", nil))
	if scanRec.Code != http.StatusConflict {
		t.Fatalf("sensory scan when tempo off: got %d, want 409 (%s)", scanRec.Code, scanRec.Body.String())
	}

	grantBody, _ := json.Marshal(map[string]any{"action_class": "fs.write.worktree", "ttl_hours": -5})
	grantRec := httptest.NewRecorder()
	h.assistantCreateGrant(grantRec, httptest.NewRequest(http.MethodPost, "/api/assistant/grants", bytes.NewReader(grantBody)))
	if grantRec.Code != http.StatusBadRequest {
		t.Fatalf("negative ttl_hours grant: got %d, want 400 (%s)", grantRec.Code, grantRec.Body.String())
	}
}

func TestAssistantMemoryCreateUpdateSearchAndVaultDocs(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := &config.Config{}
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.DBPath = filepath.Join(tmp, "openpanda.db")
	h := &handler{db: db, cfg: cfg}

	// Create two distinct entries in the same category and verify neither overwrites the other.
	create := func(content, category, subject, vis string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"content": content, "category": category, "subject": subject, "visibility": vis,
		})
		rec := httptest.NewRecorder()
		h.assistantCreateFact(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/memory/facts", bytes.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("create %q failed: %d %s", content, rec.Code, rec.Body.String())
		}
		var out struct {
			Fact struct {
				FactID string `json:"fact_id"`
			} `json:"fact"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Fact.FactID == "" {
			t.Fatalf("decode created fact: %v %s", err, rec.Body.String())
		}
		return out.Fact.FactID
	}

	id1 := create("Prefer dark theme", "preferences", "user", "personal_circle")
	_ = create("Prefer concise Chinese answers", "preferences", "user", "personal_circle")
	_ = create("Project backend uses Go and SQLite", "projects", "project:openpanda", "personal_circle")

	// Update keeps vector present (re-embedded instead of permanently deleted).
	updBody, _ := json.Marshal(map[string]any{"content": "Prefer warm light theme", "visibility": "personal_circle"})
	updReq := httptest.NewRequest(http.MethodPut, "/api/assistant/memory/facts/"+id1, bytes.NewReader(updBody))
	updReq.SetPathValue("id", id1)
	updRec := httptest.NewRecorder()
	h.assistantUpdateFact(updRec, updReq)
	if updRec.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", updRec.Code, updRec.Body.String())
	}
	var vecCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, id1).Scan(&vecCnt); err != nil || vecCnt != 1 {
		t.Fatalf("expected refreshed vector row after update, got %d err=%v", vecCnt, err)
	}

	// Search returns structured kind/subject/editable/deletable fields.
	searchRec := httptest.NewRecorder()
	h.assistantMemorySearch(searchRec, httptest.NewRequest(http.MethodGet, "/api/assistant/memory/search?q=SQLite", nil))
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search failed: %d %s", searchRec.Code, searchRec.Body.String())
	}
	var searchOut struct {
		Hits []struct {
			Kind      string `json:"kind"`
			Subject   string `json:"subject"`
			Editable  bool   `json:"editable"`
			Deletable bool   `json:"deletable"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchOut); err != nil || len(searchOut.Hits) == 0 {
		t.Fatalf("expected search hit, got err=%v body=%s", err, searchRec.Body.String())
	}
	if searchOut.Hits[0].Kind != "entry" || searchOut.Hits[0].Subject != "project:openpanda" || !searchOut.Hits[0].Editable || !searchOut.Hits[0].Deletable {
		t.Fatalf("unexpected hit metadata: %+v", searchOut.Hits[0])
	}

	// Vault listing includes profile files, NARRATIVE.md, MEMORY.md, and project files.
	vaultRec := httptest.NewRecorder()
	h.assistantVault(vaultRec, httptest.NewRequest(http.MethodGet, "/api/assistant/vault", nil))
	if vaultRec.Code != http.StatusOK {
		t.Fatalf("vault failed: %d %s", vaultRec.Code, vaultRec.Body.String())
	}
	var vaultOut struct {
		Docs []struct {
			RelPath string `json:"rel_path"`
			Group   string `json:"group"`
		} `json:"docs"`
	}
	if err := json.Unmarshal(vaultRec.Body.Bytes(), &vaultOut); err != nil {
		t.Fatalf("decode vault docs: %v", err)
	}
	have := map[string]bool{}
	for _, d := range vaultOut.Docs {
		have[d.RelPath] = true
	}
	for _, want := range []string{"profile/USER.md", "profile/NARRATIVE.md", "MEMORY.md", "projects/openpanda/MEMORY.md"} {
		if !have[want] {
			t.Fatalf("expected vault docs to include %s, got %+v", want, vaultOut.Docs)
		}
	}
}
