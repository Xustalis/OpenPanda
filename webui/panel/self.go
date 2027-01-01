// SPDX-License-Identifier: AGPL-3.0-or-later

package panel

import (
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/hwinfo"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/nodeidentity"
	"github.com/Xustalis/OpenPanda/internal/updater"
	"github.com/Xustalis/OpenPanda/internal/version"
)

// hostHWin memoizes the hardware probe for the life of the process.
//
// CPUModel/RAMGB shell out (PowerShell on Windows, with a 5s ceiling), which
// measured ~3s per call — and /api/self is read by the sidebar's identity chip
// on every mount and now by the profile page too, so probing per request made
// the console's own identity take seconds to appear. The values are properties
// of the machine, not of the request; `panda detect` still probes live for the
// one surface that exists to re-read hardware.
type hostHWin struct {
	chip string
	ram  int
}

var (
	hostHWinMu  sync.Mutex
	hostHWinVal hostHWin
)

// hostHardware returns the memoized probe, filling in whatever is still
// missing. A field is cached only once it answered: a probe that failed (a
// machine without pwsh, a timeout under load) must not become the answer for
// the rest of the process's life.
func hostHardware() hostHWin {
	hostHWinMu.Lock()
	defer hostHWinMu.Unlock()
	if hostHWinVal.chip == "" {
		hostHWinVal.chip = hwinfo.CPUModel()
	}
	if hostHWinVal.ram == 0 {
		hostHWinVal.ram = hwinfo.RAMGB()
	}
	return hostHWinVal
}

// selfJSON is the wire form of GET /api/self — this machine's device profile
// (C3): OS/architecture/CPU/memory probed via internal/hwinfo (the same
// helpers `panda detect` uses, sunk into the internal layer), plus this
// node's capability-card summary from the ledger when one is registered,
// plus the running Version and the self-update manager's live status (so
// the console can paint a soft banner when the updater has degraded to
// idle after a 403 / rate limit GitHub API call, instead of silently
// hiding it until the user clicks System).
//
// ReleaseDate is the release line's ship date ("2006-01-02"), empty on
// ad-hoc builds: the profile page pairs it with the version and codename so
// the build can say when it went out, not just what it is.
type selfJSON struct {
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Chip         string `json:"chip,omitempty"`
	CPUCores     int    `json:"cpu_cores"`
	RAMGB        int    `json:"ram_gb,omitempty"`
	NodeName     string `json:"node_name,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
	NodeKind     string `json:"node_kind,omitempty"`
	NodeIdentity string `json:"node_identity,omitempty"`
	NodeRunning  bool   `json:"node_running"`
	// FormFactor is the box this console runs on, probed once per process.
	// The workspace map draws its own device from /api/self even when the
	// directory has not registered this node yet.
	FormFactor  string       `json:"form_factor,omitempty"`
	Node        *nodeRow     `json:"node,omitempty"`
	Version     string       `json:"version"`
	Codename    string       `json:"codename,omitempty"`
	ReleaseDate string       `json:"release_date,omitempty"`
	Update      *updateSlice `json:"update,omitempty"`
	Runtime     *runtimeJSON `json:"runtime,omitempty"`
	Mesh        *meshJSON    `json:"mesh,omitempty"`
}

// meshStaleAfter is how old a counters snapshot may be before the console
// calls it stale. The owner refreshes an unchanged snapshot every 15 s
// (internal/core/meshmetrics_snapshot.go), so two missed refreshes mean the
// owner is gone — a stopped daemon must read as stale, not as a mesh whose
// traffic fell to zero.
const meshStaleAfter = 30 * time.Second

// meshJSON is the panel's projection of the node-row owner's mesh counters
// snapshot. The counters live in the daemon's memory; the panel is a separate
// process that shares the store, so it reads what the owner published.
// Absent when no owner has published a row — the console says so rather than
// painting zeros.
type meshJSON struct {
	Epoch      string            `json:"epoch"`
	PID        int               `json:"pid"`
	StartedAt  int64             `json:"started_at"`
	ObservedAt int64             `json:"observed_at"`
	Stale      bool              `json:"stale"`
	Counters   core.MeshMetrics  `json:"counters"`
	Previous   *meshPreviousJSON `json:"previous,omitempty"`
}

// meshPreviousJSON is the final counters of the run before the current one.
// A restart resets the counters, so without it a restarted daemon would look
// like a mesh that had just gone quiet.
type meshPreviousJSON struct {
	Epoch      string           `json:"epoch"`
	StartedAt  int64            `json:"started_at"`
	ObservedAt int64            `json:"observed_at"`
	Counters   core.MeshMetrics `json:"counters"`
}

// runtimeJSON reports this (panel/web) process's Go runtime — the surface a
// user actually watches for load. The daemon's own numbers are not reachable
// here (separate process, no IPC); `panda metrics --runtime` reads its pid
// file + ps for that side.
type runtimeJSON struct {
	Goroutines int    `json:"goroutines"`
	HeapAlloc  int64  `json:"heap_alloc_bytes"`
	HeapSys    int64  `json:"heap_sys_bytes"`
	NumGC      uint32 `json:"gc_cycles"`
	UptimeSec  int64  `json:"uptime_sec"`
}

// processStart anchors the uptime field; wall-clock, so a host suspend
// counts as uptime — honest for "how long has this process been up".
var processStart = time.Now()

// updateSlice is the panel's projection of updater.Status, with one
// derived flag, `degraded`, added: it is true when the check loop has
// backed off to idle because of a transient upstream error (rate limit,
// 403 forbidden, network offline) and will not retry until the next
// restart. The UI paints this as a soft "updates paused" banner rather
// than silently leaving the user unable to discover why no new version
// ever surfaces.
type updateSlice struct {
	Stage     string `json:"stage"`
	Current   string `json:"current"`
	Latest    string `json:"latest,omitempty"`
	Notes     string `json:"notes,omitempty"`
	Available bool   `json:"available"`
	Idle      bool   `json:"idle"`
	Error     string `json:"error,omitempty"`
	// Degraded means "check has opted out of network calls this run".
	// Mirrors the StageIdle-with-error contract internal/updater uses on
	// 403/429 (rate limit / private repo access denied).
	Degraded bool `json:"degraded"`
}

// nodeRow is the full decoded directory row: the hardware/resources/agents
// breakdown the nodes page expands. Shared by GET /api/self and the extended
// GET /api/nodes.
type nodeRow struct {
	ID              string                     `json:"id"`
	Name            string                     `json:"name"`
	Status          string                     `json:"status"`
	NodeKind        string                     `json:"node_kind"`
	NodeIdentity    string                     `json:"node_identity,omitempty"`
	IsLocal         bool                       `json:"is_local,omitempty"`
	Running         bool                       `json:"running"`
	Chip            string                     `json:"chip,omitempty"`
	LastSeen        string                     `json:"last_seen"`
	SchedulerTier   int                        `json:"scheduler_tier"`
	Abilities       []string                   `json:"abilities"`
	NativeIDs       []string                   `json:"native_ids,omitempty"`
	Agents          map[string]nodeAgentDetail `json:"agents,omitempty"`
	Capacity        ledger.Capacity            `json:"capacity"`
	ResourceProfile *ledger.ResourceProfile    `json:"resource_profile,omitempty"`
	// Fleet observability (Track 3): Ver is the node's advertised software
	// version (empty until a new-protocol peer speaks); RTTMs/Transport are
	// this node's measured edge toward that peer — filled by listNodes from
	// the self row's link metrics, and unset for the local row and for
	// peers reachable only through gossip.
	Ver       string `json:"ver,omitempty"`
	RTTMs     int64  `json:"rtt_ms,omitempty"`
	Transport string `json:"transport,omitempty"`
	// OS / FormFactor: the system the node runs and the kind of box it is
	// (laptop|desktop|mini|server|vm). Advertised by the node itself; empty
	// on a peer that predates the fields. The workspace topology draws its
	// device glyph from these.
	OS         string `json:"os,omitempty"`
	FormFactor string `json:"form_factor,omitempty"`
	// Neighbors / LinkMetrics / LinkKinds are this row's link-state
	// advertisement: the peers it holds a live connection to, plus the
	// measured RTT and transport for those edges. The workspace topology
	// draws an edge per entry, which is what makes the map a mesh rather
	// than a star around this console.
	Neighbors   []string          `json:"neighbors,omitempty"`
	LinkMetrics map[string]int64  `json:"link_metrics,omitempty"`
	LinkKinds   map[string]string `json:"link_kinds,omitempty"`
	// Trust is the operator-pinned trust-zone tier (experimental): empty or
	// "mesh" is the pre-feature fleet default; guarded/open mark a zoned
	// peer so the console can show the boundary it runs under.
	Trust string `json:"trust,omitempty"`
}

type nodeAgentDetail struct {
	Capabilities []string `json:"capabilities,omitempty"`
	BestAt       []string `json:"best_at,omitempty"`
	NotFor       []string `json:"not_for,omitempty"`
	CostTier     string   `json:"cost_tier,omitempty"`
	Tier         int      `json:"tier,omitempty"`
}

// getSelf serves GET /api/self — the local device profile and, when the
// ledger knows this node (matched by the configured node name), its
// capability-card summary.
func (h *handler) getSelf(w http.ResponseWriter, r *http.Request) {
	hw := hostHardware()
	out := selfJSON{
		Hostname:    hwinfo.Hostname(),
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		Chip:        hw.chip,
		CPUCores:    runtime.NumCPU(),
		RAMGB:       hw.ram,
		FormFactor:  hwinfo.FormFactor(),
		Version:     version.Version,
		Codename:    version.Codename,
		ReleaseDate: version.ReleaseDate,
	}
	{
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		out.Runtime = &runtimeJSON{
			Goroutines: runtime.NumGoroutine(),
			HeapAlloc:  int64(m.HeapAlloc),
			HeapSys:    int64(m.HeapSys),
			NumGC:      m.NumGC,
			UptimeSec:  int64(time.Since(processStart).Seconds()),
		}
	}
	hasCfg := false
	var nodeKind, nodeIdent string
	h.readCfg(func(c *config.Config) {
		hasCfg = true
		out.NodeName = c.Node.Name
		out.NodeID = localNodeID(c)
		nodeKind = c.Node.Kind
		nodeIdent = c.Node.EffectiveIdentity()
		out.NodeKind = nodeKind
		out.NodeIdentity = nodeIdent
	})
	if hasCfg {
		held, err := nodeidentity.Held(nodeKind, nodeIdent)
		out.NodeRunning = err == nil && held
	}
	if h.db != nil && out.NodeID != "" {
		// A read error degrades to "no mesh": this is a status field on an
		// endpoint the console polls, not a request that should fail because
		// the snapshot row could not be read.
		if snap, ok, err := core.ReadMeshSnapshot(h.db, out.NodeID); err == nil && ok {
			m := &meshJSON{
				Epoch:      snap.Epoch,
				PID:        snap.PID,
				StartedAt:  snap.StartedAt,
				ObservedAt: snap.ObservedAt,
				Stale:      time.Since(time.Unix(snap.ObservedAt, 0)) > meshStaleAfter,
				Counters:   snap.Counters,
			}
			if prev, pok, perr := core.ReadPrevMeshSnapshot(h.db, out.NodeID); perr == nil && pok {
				m.Previous = &meshPreviousJSON{
					Epoch:      prev.Epoch,
					StartedAt:  prev.StartedAt,
					ObservedAt: prev.ObservedAt,
					Counters:   prev.Counters,
				}
			}
			out.Mesh = m
		}
	}
	if h.db != nil && out.NodeName != "" {
		if nodes, err := ledger.Query(h.db, "", ""); err == nil {
			for _, n := range nodes {
				if n.ID != out.NodeID {
					continue
				}
				row := toNodeRow(n)
				row.IsLocal = true
				out.Node = &row
				out.NodeRunning = out.NodeRunning && n.Status == "online"
				break
			}
		}
	}
	if h.updater != nil {
		s := h.updater.Status()
		degraded := false
		// StageIdle means "not attempting anything right now". It is
		// semantically degraded when it is accompanied by a sticky error
		// (rate limit exceeded, private repo 403) — those are the cases
		// internal/updater opts into by explicitly setting the stage to
		// Idle in the error handler.
		if strings.EqualFold(string(s.Stage), string(updater.StageIdle)) && s.Error != "" {
			degraded = true
		}
		out.Update = &updateSlice{
			Stage:     string(s.Stage),
			Current:   s.Current,
			Latest:    s.Latest,
			Notes:     s.Notes,
			Available: s.Available,
			Idle:      s.Idle,
			Error:     s.Error,
			Degraded:  degraded,
		}
	}
	writeJSON(w, out)
}

// toNodeRow converts one decoded ledger row to its wire form.
func toNodeRow(n ledger.Node) nodeRow {
	row := nodeRow{
		ID:            n.ID,
		Name:          n.Name,
		Status:        n.Status,
		NodeKind:      n.NodeKind,
		NodeIdentity:  n.NodeIdentity,
		Running:       n.Status == "online" && n.LastSeen > 0 && time.Now().Unix()-n.LastSeen <= 45,
		Chip:          n.Chip,
		LastSeen:      "never",
		SchedulerTier: n.SchedulerTier,
		Abilities:     n.Abilities(),
		Capacity:      n.Capacity,
		Ver:           n.Ver,
		Trust:         n.Trust,
		OS:            n.OS,
		FormFactor:    n.FormFactor,
		Neighbors:     n.Neighbors,
		LinkMetrics:   n.LinkMetrics,
		LinkKinds:     n.LinkKinds,
	}
	if n.LastSeen != 0 {
		row.LastSeen = ts(n.LastSeen)
	}
	for _, ab := range n.Native {
		row.NativeIDs = append(row.NativeIDs, ab.ID)
	}
	if len(n.Agents) > 0 {
		row.Agents = make(map[string]nodeAgentDetail, len(n.Agents))
		for name, ag := range n.Agents {
			row.Agents[name] = nodeAgentDetail{
				Capabilities: ag.Capabilities,
				BestAt:       ag.BestAt,
				NotFor:       ag.NotFor,
				CostTier:     ag.CostTier,
				Tier:         ag.Tier,
			}
		}
	}
	if row.ResourceProfile == nil && (n.ResourceProfile.CPU != 0 || n.ResourceProfile.RAMGB != 0 || n.ResourceProfile.GPUVRAMGB != 0 || n.ResourceProfile.DurationHint != "") {
		rp := n.ResourceProfile
		row.ResourceProfile = &rp
	}
	return row
}

func localNodeID(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
}
