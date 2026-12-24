// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/work"
)

type fileFingerprint struct {
	modUnix int64
	size    int64
	sha256  string
}

// WorkspaceWatcher incrementally scans local directories (e.g. active projects
// or mounted Obsidian Vaults) using mtime+size fast-path and SHA-256 verification.
// Supports plain text, source files, and zero-CGO Office/PDF documents (.docx, .xlsx, .pptx, .pdf).
type WorkspaceWatcher struct {
	roots []string
	exts  map[string]bool

	mu    sync.Mutex
	state map[string]fileFingerprint
}

func NewWorkspaceWatcher(roots []string) *WorkspaceWatcher {
	return &WorkspaceWatcher{
		roots: roots,
		exts: map[string]bool{
			".md": true, ".txt": true, ".go": true, ".ts": true, ".tsx": true,
			".py": true, ".yaml": true, ".yml": true, ".csv": true,
			".docx": true, ".xlsx": true, ".pptx": true, ".pdf": true, ".html": true,
		},
		state: make(map[string]fileFingerprint),
	}
}

func isStructuredBinaryDocExt(ext string) bool {
	switch ext {
	case ".docx", ".xlsx", ".pptx", ".pdf", ".html":
		return true
	default:
		return false
	}
}

// Scan walks configured roots and returns SensorySignals only for newly created
// or content-modified files since the previous scan.
func (w *WorkspaceWatcher) Scan(now time.Time) ([]SensorySignal, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	var signals []SensorySignal
	for _, root := range w.roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				base := d.Name()
				if strings.HasPrefix(base, ".") || base == "node_modules" || base == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !w.exts[ext] {
				return nil
			}
			info, err := d.Info()
			maxBytes := int64(2 << 20)
			if isStructuredBinaryDocExt(ext) {
				maxBytes = 10 << 20
			}
			if err != nil || info.Size() > maxBytes {
				return nil
			}
			prev, known := w.state[path]
			if known && prev.modUnix == info.ModTime().UnixNano() && prev.size == info.Size() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			sum := sha256.Sum256(raw)
			hashHex := hex.EncodeToString(sum[:])
			w.state[path] = fileFingerprint{modUnix: info.ModTime().UnixNano(), size: info.Size(), sha256: hashHex}
			if known && prev.sha256 == hashHex {
				return nil
			}
			var snippet string
			if isStructuredBinaryDocExt(ext) {
				extracted, exErr := work.ExtractDocumentSnippet(path, 240)
				if exErr != nil || strings.TrimSpace(extracted) == "" {
					return nil
				}
				snippet = extracted
			} else {
				snippet = truncateUTF8Runes(strings.TrimSpace(string(raw)), 240)
			}
			signals = append(signals, SensorySignal{
				ID:         "ws-" + hashHex[:16],
				Source:     "workspace_watch",
				Title:      filepath.Base(path),
				Snippet:    snippet,
				URL:        path,
				Hash:       hashHex,
				Tainted:    true,
				ObservedAt: now,
			})
			return nil
		})
		if err != nil {
			return signals, err
		}
	}
	return signals, nil
}
