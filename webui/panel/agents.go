// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

// agentJSON is the wire form of one probed agent. It carries the install
// guidance from the registry so the settings page can render a download /
// install link for agents that are not yet on PATH.
type agentJSON struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Binary      string `json:"binary"`
	Installed   bool   `json:"installed"`
	Path        string `json:"path,omitempty"`
	Version     string `json:"version,omitempty"`
	InstallHint string `json:"install_hint,omitempty"`
	InstallURL  string `json:"install_url,omitempty"`
	// BestAt/CostTier are the registry's own description of the agent — what
	// it is good at and what it costs. The composer's team picker reads them
	// to say what each "employee" does instead of only naming a CLI.
	BestAt   []string `json:"best_at,omitempty"`
	CostTier string   `json:"cost_tier,omitempty"`
}

// probeAgent resolves one registry entry's install path and best-effort
// version. Some CLIs print their version on stderr or exit non-zero for
// --version, so a failed probe still counts as installed when the binary
// resolves.
//
// The version half is cached: resolving the path stays live (a LookPath is a
// handful of stats) while spawning the CLI is what costs, and a Node-based
// agent spends hundreds of milliseconds starting just to print one line. The
// card is fetched by the settings page, the workspace, the node list and the
// team picker, so without a cache one open of the console re-spawns every
// installed agent several times over.
func probeAgent(k agents.Known) agentJSON {
	out := locateAgent(k)
	if out.Installed {
		out.Version, _ = probeVersion(out.Path, false)
	}
	return out
}

func locateAgent(k agents.Known) agentJSON {
	out := agentJSON{
		Name:        k.Name,
		DisplayName: k.DisplayName,
		InstallHint: k.InstallHint,
		InstallURL:  k.InstallURL,
		BestAt:      k.DefaultBestAt,
		CostTier:    k.DefaultCostTier,
	}
	for _, bin := range k.Binaries {
		if path, err := exec.LookPath(bin); err == nil {
			out.Installed = true
			out.Binary = bin
			out.Path = path
			break
		}
	}
	if !out.Installed {
		out.Binary = k.PrimaryBinary()
		return out
	}
	return out
}

// firstLine collapses a CLI's --version output to its opening line so a
// multi-line banner (e.g. Hermes) does not pollute the one-line table.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// Both sides of the merge keep their own cache layer, because they sit at
// different granularities: the list cache (local) makes GET /api/agents cost
// nothing while views poll it, and the version cache (upstream) stops one
// CLI's --version from being re-run by every view that renders a roster.
// listAgents below reads through the former; probeVersion backs the roster's
// version column and the test button.
//
// agentListCacheTTL keeps the expensive CLI probes out of the panel's polling
// path while still noticing an install or removal promptly. A settings-page
// refresh bypasses the TTL explicitly.
const agentListCacheTTL = time.Minute

// agentListCache serializes the slow probe and shares its result with every
// concurrent reader. Holding the lock through the probe is intentional: it is
// also the single-flight mechanism, so a cold cache cannot start one CLI queue
// per open view. Entries are immutable after publication.
type agentListCache struct {
	mu      sync.Mutex
	entries []agentJSON
	expires time.Time
}

func (c *agentListCache) get(force bool, probe func() []agentJSON) []agentJSON {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.entries != nil && time.Now().Before(c.expires) {
		return c.entries
	}
	entries := probe()
	c.entries = entries
	c.expires = time.Now().Add(agentListCacheTTL)
	return entries
}

// versionTTL bounds how stale a cached version string may be. Long enough that
// opening the console repeatedly costs one probe, short enough that an upgrade
// shows up without a restart — and the explicit test button always bypasses it.
const versionTTL = 5 * time.Minute

// versionProbeTimeout bounds one `<cli> --version` run. 20s because the point
// of the probe is to learn an agent's version, not to police its startup: a
// Python-venv CLI doing an update check legitimately spends well over the old
// 5s budget answering (issue #213 measured ~15s for a working hermes). Slow
// answers now succeed instead of being reported — and cached — as
// "signal: killed"; genuinely wedged CLIs still hit the ceiling and get a
// timeout verdict instead of a kill signal (see probeVersion). Tests shorten
// the ceiling through probeVersionWithTimeout rather than mutating this.
const versionProbeTimeout = 20 * time.Second

// versionProbeWaitDelay bounds the pipe-drain wait after the probe process is
// already gone. Some CLIs fork a child (an update checker, a daemon hand-off)
// that inherits stdout/stderr; without the bound, Output blocks until that
// grandchild exits — a probe killed at the deadline once held its caller for
// the full lifetime of an orphaned `sleep`, long past the budget itself.
const versionProbeWaitDelay = 2 * time.Second

// versionTimeoutTTL bounds how long a timeout verdict is remembered. A timeout
// is a verdict about OUR budget, not about the agent, so it must not live as
// long as a real answer (versionTTL) — but a wedged CLI is the most expensive
// one to ask twice, and four views fetch the roster, so a short negative TTL
// keeps one hung CLI from re-spending its whole budget on every refresh. The
// explicit Test button (force) always re-asks.
const versionTimeoutTTL = 30 * time.Second

// agentListProbeBudget bounds the version probing of one roster pass. The
// probes are serial, the console's request timeout is 60s, and three wedged
// CLIs at 20s each would blow straight through it; once the pass has spent
// this much, the remaining entries are reported with their install state and
// an unknown version instead.
const agentListProbeBudget = 30 * time.Second

// versionCache is keyed by resolved executable path, not by agent name: an
// agent that was missing from PATH and has since been installed resolves to a
// path it did not have before, which is a miss by construction. Failures are
// cached too (empty version plus the error) — a CLI that hangs or exits
// non-zero on --version is the one most worth not asking again.
var (
	versionCacheMu sync.Mutex
	versionCache   = map[string]versionProbe{}
)

type versionProbe struct {
	version string
	err     error
	at      time.Time
	// timeout marks a verdict that came from our own budget rather than from
	// the CLI, so the read path expires it on versionTimeoutTTL instead of
	// versionTTL.
	timeout bool
}

// probeVersion returns the CLI's --version first line, from cache when fresh.
// force skips the read cache and always writes the result back, which is how
// the explicit connectivity test refreshes the roster for the next open.
//
// The 5s ceiling is the reason for caching at all: a probe that hits it has
// cost the caller five seconds to learn "this CLI does not answer", and the
// roster is fetched by four views.
func probeVersion(path string, force bool) (string, error) {
	return probeVersionWithTimeout(path, force, versionProbeTimeout)
}

// probeVersionWithTimeout is probeVersion with an explicit budget, so tests
// can shorten the ceiling without mutating a package-level var (which races
// with any parallel test that hits /api/agents under -race).
func probeVersionWithTimeout(path string, force bool, budget time.Duration) (string, error) {
	if !force {
		versionCacheMu.Lock()
		cached, ok := versionCache[path]
		versionCacheMu.Unlock()
		if ok {
			ttl := versionTTL
			if cached.timeout {
				ttl = versionTimeoutTTL
			}
			if time.Since(cached.at) < ttl {
				return cached.version, cached.err
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	// A killed probe's orphaned children can hold the output pipes open; the
	// WaitDelay caps that drain wait so the budget above is the real ceiling.
	cmd.WaitDelay = versionProbeWaitDelay
	out, err := cmd.Output()
	line := firstLine(string(out))
	var exit *exec.ExitError
	if line == "" && errors.As(err, &exit) {
		// A --version banner goes to stderr for some CLIs. Read it BEFORE
		// classifying the deadline: a CLI that answered on stderr and then
		// lingered past the budget was killed after answering, and reporting
		// a timeout there would repeat #213 for every stderr CLI.
		line = firstLine(string(exit.Stderr))
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded && line != "" {
		// Our budget SIGKILLed the CLI after it answered — not an agent
		// failure (issue #213). Output() returns the bytes the killed process
		// had already written, so the probe's actual question was answered:
		// cache the banner as a success.
		versionCacheMu.Lock()
		versionCache[path] = versionProbe{version: line, at: time.Now()}
		versionCacheMu.Unlock()
		return line, nil
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		// Killed before any answer: the verdict is genuinely "unknown", and it
		// is a verdict about our budget rather than about the agent — so it is
		// remembered only briefly (versionTimeoutTTL) instead of for the full
		// versionTTL, and never as a kill signal.
		timeoutErr := fmt.Errorf("version check timed out after %s", budget)
		versionCacheMu.Lock()
		versionCache[path] = versionProbe{err: timeoutErr, at: time.Now(), timeout: true}
		versionCacheMu.Unlock()
		return "", timeoutErr
	}

	versionCacheMu.Lock()
	versionCache[path] = versionProbe{version: line, err: err, at: time.Now()}
	versionCacheMu.Unlock()
	return line, err
}

// listAgents serves GET /api/agents — the known agent CLIs (from the
// registry) with install state, path, best-effort version, and install
// guidance for the settings page.
//
// The probes stay serial on purpose. They were parallelised once to shorten
// the roster card's wait and measured *worse* (2.5s → 10s on a Windows box):
// each probe spawns a Node-based CLI, and eleven of them starting at once
// saturate the disk and blow through the 5s per-probe timeout. One at a time
// is the faster queue here, and the card opens on skeletons meanwhile.
func (h *handler) listAgents(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("refresh") == "1"
	out := h.agentList.get(force, func() []agentJSON {
		known := agents.Registry()
		entries := make([]agentJSON, 0, len(known))
		deadline := time.Now().Add(agentListProbeBudget)
		for _, k := range known {
			if time.Now().After(deadline) {
				// The pass has spent its budget: report install state and
				// leave the version unknown rather than pushing the response
				// past the console's 60s request timeout.
				entries = append(entries, locateAgent(k))
				continue
			}
			entries = append(entries, probeAgent(k))
		}
		return entries
	})
	writeJSON(w, out)
}

// installAgent runs only the registry's supported non-elevated package-manager
// flow. The client reaches this handler after an explicit confirmation dialog.
func (h *handler) installAgent(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Confirmed bool `json:"confirmed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Confirmed {
		writeErr(w, http.StatusBadRequest, errors.New("explicit install confirmation required"))
		return
	}
	name := r.PathValue("name")
	k, ok := agents.ByName(name)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("unknown agent"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	if err := agents.Install(ctx, k); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err)
		return
	}
	// Only the installed binary needs a new probe. Invalidate the roster
	// without starting every unrelated CLI in the installation request.
	h.agentList.mu.Lock()
	h.agentList.entries = nil
	h.agentList.mu.Unlock()
	h.checkInstalledAgent(w, k)
}

// testAgent serves POST /api/agents/{name}/test — a connectivity check for one
// agent: runs `<cli> --version` and reports the outcome.
//
// This one forces a fresh probe: the button exists to ask the CLI itself, and
// answering from a cache would make a click that just fixed the agent still
// report the old failure. The result is written back, so the roster reflects it
// on the next open.
func (h *handler) testAgent(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	k, ok := agents.ByName(name)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("unknown agent"))
		return
	}
	h.checkInstalledAgent(w, k)
}

func (h *handler) checkInstalledAgent(w http.ResponseWriter, k agents.Known) {
	name := k.Name
	agent := locateAgent(k)

	if !agent.Installed {
		writeJSON(w, map[string]any{"name": name, "ok": false, "installed": false, "error": agent.Binary + " not found on PATH"})
		return
	}
	version, err := probeVersion(agent.Path, true)
	if err == nil && version == "" {
		err = errors.New("CLI did not report a version")
	}
	if err != nil {
		writeJSON(w, map[string]any{"name": name, "ok": false, "installed": true, "ready": false, "path": agent.Path, "error": err.Error()})
		return
	}
	ready, reason := h.agentReadiness(k)
	writeJSON(w, map[string]any{"name": name, "ok": true, "installed": true, "running": true, "path": agent.Path, "version": version, "ready": ready, "readiness": reason})
}

func (h *handler) agentReadiness(k agents.Known) (bool, string) {
	var snapshot *config.Config
	h.readCfg(func(cfg *config.Config) {
		if cfg != nil {
			copy := *cfg
			snapshot = &copy
		}
	})
	if snapshot == nil {
		return false, "installed and responds to --version; configuration unavailable for credential/provider check"
	}
	ag := ledger.Agent{Adapter: k.Adapter}
	card := ledger.Card{Agents: map[string]ledger.Agent{k.Name: ag}}
	router := commander.NewRouter(card, commander.NewExecutor(), snapshot.Model, snapshot.Injection, snapshot.Routing)
	check := router.CheckAgent(k.Name, ag)
	if check.Endpoint != "" {
		router.ProbeAgentFresh(k.Name, ag)
		check = router.CheckAgent(k.Name, ag)
	}
	if !check.Usable {
		return false, check.Reason
	}
	if check.Endpoint == "" || !check.Reachable || check.Rejected {
		return false, "Provider access has not been verified. Check the login and endpoint."
	}
	return true, "CLI responds, model credentials are available, and configured provider is reachable"
}
