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
)

type fileFingerprint struct {
	modUnix int64
	size    int64
	sha256  string
}

// WorkspaceWatcher incrementally scans local directories (e.g. active projects
// or mounted Obsidian Vaults) using mtime+size fast-path and SHA-256 verification.
type WorkspaceWatcher struct {
	roots []string
	exts  map[string]bool

	mu    sync.Mutex
	state map[string]fileFingerprint
}

func NewWorkspaceWatcher(roots []string) *WorkspaceWatcher {
	return &WorkspaceWatcher{
		roots: roots,
		exts:  map[string]bool{".md": true, ".txt": true, ".go": true, ".ts": true, ".tsx": true, ".py": true, ".yaml": true, ".yml": true},
		state: make(map[string]fileFingerprint),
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
			if !w.exts[strings.ToLower(filepath.Ext(path))] {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.Size() > 2<<20 {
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
			snippet := strings.TrimSpace(string(raw))
			if len(snippet) > 240 {
				snippet = snippet[:240]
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
