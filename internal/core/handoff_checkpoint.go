// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// These observations describe the stopped run. They cannot confer acceptance.
// Include neither command arguments nor free-form output from the old model.
type HandoffCheck struct {
	Command string `json:"command"`
	Failed  bool   `json:"failed"`
}

func (e *execEvidence) handoffChecks() []HandoffCheck {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var checks []HandoffCheck
	for _, c := range e.cmds {
		if !c.finished || len(c.argv) == 0 {
			continue
		}
		cmd := c.argv[0]
		if len(c.argv) > 1 && cmd != "pytest" {
			cmd += " " + c.argv[1]
		}
		switch cmd {
		case "go test", "go vet", "go build", "npm test", "pnpm test", "yarn test", "cargo test", "cargo build", "make test", "make build", "pytest":
			checks = append(checks, HandoffCheck{Command: cmd, Failed: c.failed})
		}
	}
	return checks[max(0, len(checks)-8):]
}

func safeHandoffPath(path string) bool {
	if len(path) > 240 || !fs.ValidPath(path) || !filepath.IsLocal(path) || strings.ContainsAny(path, "\\:") || strings.IndexFunc(path, unicode.IsControl) >= 0 || security.Redact(path) != path {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(path), "/") {
		if strings.HasPrefix(part, ".") || strings.HasPrefix(part, "id_") || strings.Contains(part, "credential") || strings.Contains(part, "secret") || strings.Contains(part, "token") {
			return false
		}
		switch filepath.Ext(part) {
		case ".key", ".env", ".pem", ".p12", ".pfx", ".jks", ".keystore", ".kdbx":
			return false
		}
	}
	return true
}

func newLocalHandoff(from, to, reason, dir string, paths []string, evidence *execEvidence) LocalHandoff {
	h := LocalHandoff{From: from, To: to, Reason: reason, Checks: evidence.handoffChecks(), SHA256: map[string]string{}}
	if len(paths) == 0 {
		return h
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		h.Truncated = true
		return h
	}
	defer root.Close()
	paths = slices.Clone(paths)
	slices.Sort(paths)
	remaining := int64(8 << 20)
	for _, p := range slices.Compact(paths) {
		if len(h.Files) >= 32 {
			h.Truncated = true
			break
		}
		if !safeHandoffPath(p) {
			h.Truncated = true
			continue
		}
		st, err := root.Lstat(p)
		if os.IsNotExist(err) {
			h.Files = append(h.Files, p)
			h.Missing = append(h.Missing, p)
			continue
		}
		if err != nil || !st.Mode().IsRegular() {
			h.Truncated = true
			continue
		}
		h.Files = append(h.Files, p)
		if st.Size() > min(2<<20, remaining) {
			continue
		}
		if digest := handoffDigest(root, p, st); digest != "" {
			h.SHA256[p] = digest
		}
		remaining -= st.Size()
	}
	return h
}

func handoffDigest(root *os.Root, p string, st os.FileInfo) string {
	f, err := root.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	digest := sha256.New()
	if n, err := io.Copy(digest, io.LimitReader(f, st.Size()+1)); err != nil || n != st.Size() {
		return ""
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(st, after) || !after.ModTime().Equal(st.ModTime()) || after.Size() != st.Size() {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}
