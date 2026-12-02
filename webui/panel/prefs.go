// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

// The console's node-wide preferences: today, the directories starred in the
// working-directory picker. They live here rather than inside /api/projects
// because a star belongs to a *path*, not to a project — a folder can be
// starred before it ever becomes one, and the star must survive a rename of the
// project that owns it.

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/projects"
)

// prefsView is the whole bag. A struct rather than a map so the next
// preference can be added without changing the endpoint's shape.
type prefsView struct {
	Favorites []string `json:"favorites"`
}

// getPrefs serves GET /api/prefs. A node without a project store answers with
// an empty list instead of failing: the picker then behaves as it did before
// favourites existed.
func (h *handler) getPrefs(w http.ResponseWriter, _ *http.Request) {
	favs := []string{}
	if h.projectStore != nil {
		list, err := h.projectStore.Favorites()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		favs = list
	}
	writeJSON(w, prefsView{Favorites: favs})
}

// postFavorite serves POST /api/prefs/favorite — one path, starred or not. The
// answer is the whole list, so the card never has to guess what the store now
// holds after a toggle it did not see.
func (h *handler) postFavorite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path     string `json:"path"`
		Favorite bool   `json:"favorite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		writeErr(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	if !filepath.IsAbs(path) {
		writeErr(w, http.StatusBadRequest, errors.New("path must be absolute"))
		return
	}
	if h.projectStore == nil {
		writeJSON(w, prefsView{Favorites: []string{}})
		return
	}
	list, err := h.projectStore.SetFavorite(path, req.Favorite)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, prefsView{Favorites: list})
}

func (h *handler) mkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	raw := strings.TrimSpace(req.Path)
	if raw == "" {
		writeErr(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	// A relative path is resolved against the daemon's own working directory,
	// which is not the directory the person is looking at — a service started
	// from C:\Windows\System32 would mint the folder there. The picker only
	// ever names a folder by the absolute path its listing returned.
	if strings.HasPrefix(raw, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			raw = filepath.Join(home, strings.TrimPrefix(raw, "~"))
		}
	}
	if !filepath.IsAbs(raw) {
		writeErr(w, http.StatusBadRequest, errors.New("path must be absolute"))
		return
	}
	abs := filepath.Clean(raw)
	// Resolve the parent before the breadth rule: a junction or symlink is a
	// perfectly ordinary parent, and the check has to see where the folder
	// will actually land. The leaf itself cannot exist yet, so it is not
	// resolved.
	if real, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(real, filepath.Base(abs))
	}
	// The projects' own breadth rule: no volume roots, no home or its
	// ancestors, no system trees. A folder picker that can mint directories is
	// a write surface, and "C:\" is not a project.
	if err := projects.ValidateWorkDir(abs); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	parent := filepath.Dir(abs)
	if st, err := os.Stat(parent); err != nil || !st.IsDir() {
		writeErr(w, http.StatusBadRequest, errors.New("the parent folder does not exist"))
		return
	}
	if st, err := os.Stat(abs); err == nil && st.IsDir() {
		writeJSON(w, map[string]any{"ok": true, "path": abs})
		return
	}
	if err := os.Mkdir(abs, 0o755); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "path": abs})
}
