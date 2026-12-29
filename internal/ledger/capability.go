// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ledger manages the local capability directory (SQLite cache of
// node capability cards) and this node's self-registration.
//
// In Phase 0 the ledger is fully local: each node registers its own card and
// heartbeats are recorded locally. A remote employee table is a later phase.
package ledger

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/agents"
	"github.com/Xustalis/OpenPanda/internal/storage"
)

// Card is the parsed form of capabilities.yaml for this node.
type Card struct {
	Device        string `yaml:"device" json:"device"`
	ResourceClass string `yaml:"resource_class" json:"resource_class"`
	NodeKind      string `yaml:"node_kind,omitempty" json:"node_kind,omitempty"`
	NodeIdentity  string `yaml:"node_identity,omitempty" json:"node_identity,omitempty"`
	Chip          string `yaml:"chip" json:"chip"`
	// OS and FormFactor are machine facts, not card declarations: the daemon
	// stamps them at registration (runtime.GOOS and the hwinfo probe) so the
	// workspace topology can draw the right glyph and system badge for this
	// row. `yaml:"-"` keeps them out of capabilities.yaml — an operator
	// editing the card must not be able to claim the machine runs something
	// it does not.
	OS              string            `yaml:"-" json:"os,omitempty"`
	FormFactor      string            `yaml:"-" json:"form_factor,omitempty"`
	Native          []NativeAbility   `yaml:"native" json:"native"`
	Agents          map[string]Agent  `yaml:"agents" json:"agents"`
	Manual          []ManualAbility   `yaml:"manual" json:"manual"`
	Actuators       []ActuatorProfile `yaml:"actuators,omitempty" json:"actuators,omitempty"`
	Capacity        Capacity          `yaml:"capacity" json:"capacity"`
	ResourceProfile ResourceProfile   `yaml:"resource_profile" json:"resource_profile"`
	// Relay declares which mesh-forwarding services this node offers peers
	// (cross-network mesh design M2/M3): rendezvous and transit are
	// advertised CAPABILITIES, not privileged roles — any node may claim
	// them, the network verifies them in use. Nil means the card declares
	// no relay services; member-level transit forwarding itself is baseline
	// behaviour (like punch relaying), not gated by this declaration.
	Relay *RelayProfile `yaml:"relay,omitempty" json:"relay,omitempty"`
}

// RelayProfile is the card's relay-capability block: which store-and-forward
// services the node offers, at what bandwidth, and for whom. Rendezvous
// marks the node a bootstrap/rendezvous candidate (long-uptime, reachable);
// Transit marks a good transit choice for sealed relay selection; MaxKbps is
// the offered relay bandwidth; ForTrust bounds the trust tiers served
// ("mesh" default — "" reads the same).
type RelayProfile struct {
	Rendezvous bool   `yaml:"rendezvous,omitempty" json:"rendezvous,omitempty"`
	Transit    bool   `yaml:"transit,omitempty" json:"transit,omitempty"`
	MaxKbps    int    `yaml:"max_kbps,omitempty" json:"max_kbps,omitempty"`
	ForTrust   string `yaml:"for_trust,omitempty" json:"for_trust,omitempty"`
}

// ActuatorProfile is the unified model equalizing software cognitive agents and hardware peripherals (docs/design/execution-and-defense.md).
type ActuatorProfile struct {
	ID           string   `yaml:"id" json:"id"`
	Type         string   `yaml:"type" json:"type"`                               // "software" or "hardware"
	Category     string   `yaml:"category" json:"category"`                       // "coding", "motor_control", "audio_sensing", etc.
	Interface    string   `yaml:"interface,omitempty" json:"interface,omitempty"` // "gpio", "usb_audio", "cli", etc.
	PinMapping   []int    `yaml:"pin_mapping,omitempty" json:"pin_mapping,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	CostTier     string   `yaml:"cost_tier,omitempty" json:"cost_tier,omitempty"`
	Tier         int      `yaml:"tier" json:"tier"` // 1=reversible (default), 2=irreversible (needs auth)
	// Command/Args are the actuator's driver invocation (docs/design/execution-and-defense.md): the program
	// that turns an intent or ActionSpec into a physical/software action —
	// e.g. a GPIO control script on an Orange Pi. Placeholders {intent},
	// {action} and {param:<name>} are substituted at execution. An actuator
	// without a command stays a routing advertisement only: tasks matching it
	// fall through to the agent tier, which figures the hardware out itself.
	Command string   `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string `yaml:"args,omitempty" json:"args,omitempty"`
}

// ActionSpec defines a uniform action dispatch across both software harnesses and hardware actuators (docs/design/execution-and-defense.md).
type ActionSpec struct {
	TargetActuator string         `json:"target_actuator"`
	Action         string         `json:"action"`
	Parameters     map[string]any `json:"parameters,omitempty"`
}

// RequiresForActionSpec returns requires with the spec's target actuator
// leading it. Commander.MatchActuator resolves the FIRST required token that
// matches any card actuator, so a vague token ("servo") ahead of the exact id
// can resolve a different actuator than the spec named — the substitution
// gate then refuses the mismatch and the task churns through declines and
// re-routes. Leading with the exact id makes the spec's stated target win;
// a duplicate exact id is folded rather than doubled.
func RequiresForActionSpec(requires []string, spec *ActionSpec) []string {
	if spec == nil || spec.TargetActuator == "" {
		return requires
	}
	out := make([]string, 0, len(requires)+1)
	out = append(out, spec.TargetActuator)
	for _, r := range requires {
		if r != spec.TargetActuator {
			out = append(out, r)
		}
	}
	return out
}

// ScreenCaptureActuatorID is the canonical card id for the desktop
// screen-capture actuator (drivers/panda-screen). Trust zones bound on it:
// whatever the driver produces is the node's display content, the most
// sensitive artifact class the bus can carry.
const ScreenCaptureActuatorID = "hardware:screen_capture"

// ScreenSensitiveAbility reports whether an ability id denotes desktop
// screen capture. The match goes through AbilityMatches so a requirement
// pattern ("hardware:*") or the exact id resolve the way routing does —
// conservative by construction: a token that COULD resolve to the screen
// actuator counts as sensitive.
func ScreenSensitiveAbility(id string) bool {
	return id != "" && AbilityMatches(ScreenCaptureActuatorID, id)
}

// NativeAbility is a deterministic command this node can run.
type NativeAbility struct {
	ID          string   `yaml:"id" json:"id"`
	Command     string   `yaml:"command" json:"command"`
	Args        []string `yaml:"args" json:"args"`
	Tier        int      `yaml:"tier" json:"tier"` // 1=reversible (default) 2=irreversible (needs auth)
	Description string   `yaml:"description" json:"description"`
}

// Agent is an installed agent CLI + its capabilities.
type Agent struct {
	Adapter      string `yaml:"adapter" json:"adapter"`
	InstallCheck string `yaml:"install_check" json:"install_check"`
	// Command is the argv template the generic adapter (generic.py) expands:
	// shlex-split, with "{prompt}" replaced by the task prompt as one literal
	// argv element (appended when no placeholder is present), plus optional
	// {stdin} (pipe the prompt to the child's stdin), {cwd}, {resume} and
	// {max_turns} placeholders (see the generic.py docstring). It lets a card
	// wire ANY headless CLI — `command: "zcode --prompt {prompt}"` — without
	// a bespoke adapter script. Ignored by adapters that carry their own
	// command line. Never crosses the wire (CapabilitySummary carries only
	// capability tags), so it stays a local declaration like NativeAbility.
	Command      string   `yaml:"command,omitempty" json:"command,omitempty"`
	Capabilities []string `yaml:"capabilities" json:"capabilities"`
	BestAt       []string `yaml:"best_at" json:"best_at"`
	NotFor       []string `yaml:"not_for" json:"not_for"`
	CostTier     string   `yaml:"cost_tier" json:"cost_tier"`
	// Tier mirrors NativeAbility.Tier: 1=reversible, 2=irreversible (needs
	// auth). Zero defaults to 2 — an agent CLI can run arbitrary shell through
	// the model, so the safe default is to require consent unless the card
	// explicitly declares the agent read-only (P1-15).
	Tier int `yaml:"tier" json:"tier"`
}

// ManualAbility is a human-performed task.
type ManualAbility struct {
	ID     string `yaml:"id" json:"id"`
	Notify string `yaml:"notify" json:"notify"`
}

// Capacity describes current resource availability.
type Capacity struct {
	// Full objectives, activities and attempt-scoped coordination; runtime only.
	ExecutionProtocol int `yaml:"-" json:"execution_protocol,omitempty"`
	// Runtime protocol fact; never accepted from capabilities.yaml.
	ArtifactMergeVersion int `yaml:"-" json:"artifact_merge_version,omitempty"`
	CPUCores             int `yaml:"cpu_cores" json:"cpu_cores"`
	RAMGB                int `yaml:"ram_gb" json:"ram_gb"`
	MaxConcurrent        int `yaml:"max_concurrent_tasks" json:"max_concurrent_tasks"`
	CurrentTasks         int `yaml:"current_tasks" json:"current_tasks"`
	// QueuedTasks is the backlog depth — tasks accepted locally and waiting
	// for a free slot (v0.0.10 Track 3). CurrentTasks alone understates load:
	// two nodes both at max in-flight differ enormously when one holds a
	// queue of twenty behind them. Sampled per heartbeat like CurrentTasks.
	QueuedTasks int `yaml:"-" json:"queued_tasks,omitempty"`
	// Live carries the measured compute metrics the heartbeat refreshes every
	// beat (v0.0.10 Track 2): unlike the static card fields above, these are
	// samples of the machine right now — a node whose memory is actually
	// exhausted must lose tasks to one that merely looks identical on paper.
	// Nil on old nodes and when every probe failed: absent means "no live
	// data", so each field can keep an honest zero.
	Live *LiveMetrics `yaml:"-" json:"live,omitempty"`
}

// LiveMetrics is the per-beat sampled half of Capacity. A negative field is
// "unmeasured" (probe failed or no such hardware), never a real reading —
// routing treats it as absence, not as zero headroom.
type LiveMetrics struct {
	// MemFreeGB is usable memory right now (Linux MemAvailable; darwin
	// free+inactive+purgeable pages; Windows FreePhysicalMemory).
	MemFreeGB float64 `json:"mem_free"`
	// DiskFreeGB is free space on the filesystem that holds the daemon's
	// work directory — the disk task results and worktrees actually land on.
	DiskFreeGB float64 `json:"disk_free"`
	// GPUUtil is the busiest GPU's utilization percent (0-100), or -1 when no
	// GPU/driver answered. Percent not fraction: it renders directly.
	GPUUtil int `json:"gpu_util"`
}

// ResourceProfile is a node-side, manually declared resource hint (docs/design/execution-and-defense.md;
// Sprint 5.1 consumes it for weighted scoring). It mirrors entry.ResourceProfile
// in shape so the task and node sides compare field-for-field, but is declared in
// ledger to avoid an entry→ledger import cycle. Static for the life of a card.
type ResourceProfile struct {
	CPU          int    `yaml:"cpu" json:"cpu"`
	RAMGB        int    `yaml:"ram_gb" json:"ram_gb"`
	GPUVRAMGB    int    `yaml:"gpu_vram_gb" json:"gpu_vram_gb"`
	DurationHint string `yaml:"duration_hint" json:"duration_hint"` // short | long
}

// GPUVRAMUnknown marks a node whose GPU exists but whose size could not be read
// — no nvidia-smi, a driver that reports nothing, a card behind a hypervisor.
//
// It has to be distinguishable from 0. Fits treats a declared VRAM figure as a
// hard filter, so if an unreadable card wrote 0 the machine that owns the GPU
// would be excluded from exactly the tasks it exists to run, while an Orange Pi
// that honestly declares 0 sits there holding the training stage. Unknown is
// therefore permissive (the node stays a candidate and finds out at run time),
// and a real 0 keeps excluding. hwinfo.GPUVRAMGB is what produces the value.
const GPUVRAMUnknown = -1

// Declared reports whether this profile says anything at all about hardware. An
// all-zero profile is the shape of a card that never wrote a resource_profile
// block, and that is silence, not a claim of zero capacity — every card shipped
// before v0.0.6 looks like this. Treating silence as "no VRAM" would decline
// every GPU task in the network, so Fits passes an undeclared node through and
// the requirement is enforced only where it can be checked.
func (r ResourceProfile) Declared() bool {
	return r.CPU > 0 || r.RAMGB > 0 || r.GPUVRAMGB > 0 || r.DurationHint != ""
}

// CapabilitySummary is the compact capability profile a node advertises in its
// hello handshake (capability exchange; see docs/design/execution-and-defense.md). It carries only what
// routing needs — ability IDs, scheduler tier, current capacity and the declared
// hardware profile — not the executable commands, which stay on the owning node.
type CapabilitySummary struct {
	Device        string `json:"device"`
	ResourceClass string `json:"resource_class"`
	NodeKind      string `json:"node_kind,omitempty"`
	NodeIdentity  string `json:"node_identity,omitempty"`
	// OS / FormFactor describe the machine behind the node (runtime.GOOS and
	// the hwinfo form-factor probe). Additive: peers that predate the fields
	// simply leave them empty and the console draws an unknown-system glyph.
	OS            string              `json:"os,omitempty"`
	FormFactor    string              `json:"form_factor,omitempty"`
	SchedulerTier int                 `json:"scheduler_tier"`
	Chip          string              `json:"chip,omitempty"`
	NativeIDs     []string            `json:"native_ids,omitempty"`
	AgentCaps     map[string][]string `json:"agent_caps,omitempty"`
	ManualIDs     []string            `json:"manual_ids,omitempty"`
	// ActuatorIDs advertises the unified actuator set (docs/design/execution-and-defense.md) so remote routing
	// can see this node's hardware "hands" — a GPIO servo on a Pi is a routing
	// target exactly like an agent capability, and invisible if unadvertised.
	ActuatorIDs []string `json:"actuator_ids,omitempty"`
	// Neighbors is the link-state advertisement: the peer node ids this node
	// currently holds a live connection to. The mesh builds its routing graph
	// G=(V,E) from these edges, which is what makes multi-hop shortest-path
	// forwarding (docs/design/execution-and-defense.md) computable off the directory.
	Neighbors []string `json:"neighbors,omitempty"`
	// Links carries the measured edge metrics for the same adjacency (docs/design/execution-and-defense.md):
	// one entry per peer this node has an RTT sample for. Weighted shortest
	// path reads these as edge costs; an advertised neighbor with no metric
	// gets the unknown-link default.
	Links    []LinkMetric `json:"links,omitempty"`
	Capacity Capacity     `json:"capacity"`
	// Contacts is the node's advertised contact plan (docs/design/execution-and-defense.md): scheduled
	// transmission windows toward peers that custody routing evaluates
	// alongside live adjacency. A node with no scheduled links advertises
	// nothing, and its row reads identically to a pre-contacts peer.
	Contacts []Contact `json:"contacts,omitempty"`
	// ResourceProfile is what makes "this node cannot run that" decidable off the
	// network instead of only locally: a task declaring 8 GiB of VRAM must not be
	// forwarded to a node with none, and before v0.0.6 the peer half of this
	// field was simply dropped, so every peer looked equally capable.
	ResourceProfile ResourceProfile `json:"resource_profile,omitempty"`
	// Projects lists the project names this node holds a checkout of, so a
	// project-bound task can be routed where its tree already lives instead of
	// packing it across the wire (residence term; see docs/design/execution-and-defense.md). Membership changes as
	// projects land, so the regular heartbeat carries the same list.
	Projects []string `json:"projects,omitempty"`
	// Relay is this node's advertised relay-capability block (cross-network
	// mesh M2/M3) — nil when the card declares no relay services.
	Relay *RelayProfile `json:"relay,omitempty"`
	// Addrs is the node's self-asserted dial candidates (host:wsPort —
	// interface addresses plus the public hints peers observed for it). A
	// hint, not a promise: the dialer verifies identity at the hello, so a
	// wrong address costs a failed dial, never a spoofed node. Additive;
	// absent on peers that predate the field.
	Addrs []string `json:"addrs,omitempty"`
}

// LinkMetric is one measured edge of the link-state graph (docs/design/execution-and-defense.md): the
// advertised cost of reaching Peer over this node's live connection. RTTms
// is milliseconds; zero means the link exists but has no sample yet.
type LinkMetric struct {
	Peer  string `json:"peer"`
	RTTms int64  `json:"rtt_ms,omitempty"`
	// Kind names the transport currently carrying the edge ("ws", "udp"),
	// so the fleet view can show which track a peer is on (Track 3). Empty
	// on metrics from nodes that predate the field — display treats it as
	// "ws", the only transport those builds had.
	Kind string `json:"kind,omitempty"`
}

// Register inserts (or upserts) this node's card into the local capability
// directory. In Phase 0 each node is its own directory; a remote employee
// table arrives in a later phase.
func Register(db *sql.DB, c Card, id string, tier int) error {
	nativeList := append([]NativeAbility{}, c.Native...)
	for _, act := range c.Actuators {
		// An actuator's driver command (when declared) is the executable its
		// folded native ability carries — falling back to the interface name
		// keeps the row honest about there being nothing to run rather than
		// recording a literal "gpio" as if it were a binary.
		cmd := act.Command
		if cmd == "" {
			cmd = act.Interface
		}
		nativeList = append(nativeList, NativeAbility{
			ID:          act.ID,
			Command:     cmd,
			Args:        act.Args,
			Tier:        act.Tier,
			Description: act.Category,
		})
	}
	native, err := json.Marshal(nativeList)
	if err != nil {
		return fmt.Errorf("marshal native: %w", err)
	}
	agents, err := json.Marshal(c.Agents)
	if err != nil {
		return fmt.Errorf("marshal agents: %w", err)
	}
	manual, err := json.Marshal(c.Manual)
	if err != nil {
		return fmt.Errorf("marshal manual: %w", err)
	}
	capJSON, err := json.Marshal(c.Capacity)
	if err != nil {
		return fmt.Errorf("marshal capacity: %w", err)
	}
	resJSON, err := json.Marshal(c.ResourceProfile)
	if err != nil {
		return fmt.Errorf("marshal resource profile: %w", err)
	}

	kind, identity := c.NodeKind, c.NodeIdentity
	if kind == "" {
		kind = "physical"
	}
	if identity == "" {
		identity = id
	}
	// The system is a fact about the process, not something a card can
	// declare, so it defaults here rather than at every call site: a card
	// loaded by the REPL, a test fixture and the daemon all report the same
	// runtime. Form factor needs a hardware probe and is stamped by the
	// caller (empty means "unknown", never a guess).
	osName := c.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	relayJSON := ""
	if c.Relay != nil {
		if b, err := json.Marshal(c.Relay); err == nil {
			relayJSON = string(b)
		}
	}
	if err := upsertNode(db, id, c.Device, c.Chip, kind, identity, string(native), string(agents), string(manual), string(capJSON), string(resJSON), "", "", "", "", "", relayJSON, tier, machineClass{OS: osName, Form: c.FormFactor}); err != nil {
		return err
	}
	// Register is this node's own row, so its identity is the one hardware
	// fact the directory can trust without a peer's word. A rename leaves the
	// old id behind; retiring it here is what keeps "this machine" from being
	// drawn twice for the next 30 days.
	reconcileIdentity(db, id, kind, identity)
	return nil
}

// machineClass is the pair of machine facts stored beside a row: the system
// the node runs and the form factor of the box it runs on.
type machineClass struct {
	OS   string
	Form string
}

// upsertNode writes one directory row — native/agents/manual/capacity/resource
// profile/neighbors/link metrics/contacts already marshalled to JSON — and
// marks it online. Shared by Register (self, full card) and UpsertRemote
// (peer, ID-only summary) so the upsert SQL lives in one place.
func upsertNode(db *sql.DB, id, device, chip, kind, identity, nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON string, tier int, m machineClass) error {
	_, err := db.Exec(`
		INSERT INTO employee_cache (id, name, department, chip, node_kind, node_identity, native_json, agents_json, manual_json, capacity_json, resource_profile_json, neighbors_json, links_json, contacts_json, projects_json, addrs, relay, status, last_seen, scheduler_tier, os, device_class)
		VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'online', ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, chip=excluded.chip,
			node_kind=excluded.node_kind, node_identity=excluded.node_identity,
			native_json=excluded.native_json, agents_json=excluded.agents_json,
			manual_json=excluded.manual_json, capacity_json=excluded.capacity_json,
			resource_profile_json=excluded.resource_profile_json,
			-- A silent upsert (self Register, a peer hello with no adjacency
			-- claim) carries no link-state data: preserve what heartbeat gossip
			-- published rather than blanking it until the next beat. 'null'
			-- alongside '': a marshalled nil slice claims nothing, unlike '[]'
			-- which explicitly claims zero neighbors.
			neighbors_json=CASE WHEN excluded.neighbors_json IN ('','null') THEN employee_cache.neighbors_json
				ELSE excluded.neighbors_json END,
			links_json=CASE WHEN excluded.links_json IN ('','null') THEN employee_cache.links_json
				ELSE excluded.links_json END,
			contacts_json=CASE WHEN excluded.contacts_json IN ('','null') THEN employee_cache.contacts_json
				ELSE excluded.contacts_json END,
			projects_json=CASE WHEN excluded.projects_json='' THEN employee_cache.projects_json
				ELSE excluded.projects_json END,
			-- Same "absent says nothing" contract for the reachability columns:
			-- '[]' is an explicit empty claim, ''/'null' preserves the last one.
			addrs=CASE WHEN excluded.addrs IN ('','null') THEN employee_cache.addrs
				ELSE excluded.addrs END,
			relay=CASE WHEN excluded.relay IN ('','null') THEN employee_cache.relay
				ELSE excluded.relay END,
			-- Machine facts survive a peer that cannot report them (an older
			-- build, a summary that omits the fields): empty means "this beat
			-- said nothing", not "this machine has no OS".
			os=CASE WHEN excluded.os='' THEN employee_cache.os ELSE excluded.os END,
			device_class=CASE WHEN excluded.device_class='' THEN employee_cache.device_class
				ELSE excluded.device_class END,
			status='online', last_seen=excluded.last_seen, scheduler_tier=excluded.scheduler_tier`,
		id, device, chip, kind, identity, nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON, storage.Now(), tier, m.OS, m.Form,
	)
	if err != nil {
		return fmt.Errorf("upsert %s: %w", id, err)
	}
	return nil
}

// reconcileIdentity retires directory rows that carry the same hardware
// identity under a different id. A node that was renamed — or a row filed
// under an older spelling of the same machine — otherwise stays in the
// directory as a second device until dirRowTTL (30 days) prunes it, which is
// the workspace showing "this machine" twice.
//
// (node_kind, node_identity) is the host key: two rows that agree on both
// describe one box, and the row just written is the live one. Rows that report
// no identity (an older peer, or Register's id-as-identity fallback) prove
// nothing and are left alone.
//
// Best-effort: a stale row is cosmetic, a failed registration is not, so the
// registration's success does not depend on the cleanup.
func reconcileIdentity(db *sql.DB, keepID, kind, identity string) {
	if identity == "" || identity == keepID {
		return
	}
	rows, err := db.Query(`SELECT id FROM employee_cache WHERE node_identity=? AND node_kind=? AND id<>?`, identity, kind, keepID)
	if err != nil {
		return
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return
		}
		stale = append(stale, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return
	}
	for _, id := range stale {
		if _, err := db.Exec(`DELETE FROM employee_cache WHERE id=?`, id); err != nil {
			return
		}
		// Same contract as Remove: the replay marks belong to the row.
		_ = deleteHelloBindingMarks(db, id)
	}
}

// Heartbeat updates status/capacity/last_seen for one node.
func Heartbeat(db *sql.DB, id, status string, capJSON string) error {
	if capJSON == "" {
		b, err := json.Marshal(Capacity{})
		if err != nil {
			return err
		}
		capJSON = string(b)
	}
	_, err := db.Exec(`UPDATE employee_cache SET status=?, capacity_json=?, last_seen=? WHERE id=?`,
		status, capJSON, storage.Now(), id)
	if err != nil {
		return fmt.Errorf("heartbeat %s: %w", id, err)
	}
	return nil
}

// HeartbeatIfChanged is Heartbeat behind a read-compare: the row is
// rewritten only when status or the capacity payload differs, or when
// last_seen is older than minRefreshSec — the freshness floor that keeps the
// 90s stale-peer sweep and the panel's 45s liveness check honest. A steady
// peer's 15s beat otherwise appends a WAL page on every arrival for a row
// that already says exactly this.
func HeartbeatIfChanged(db *sql.DB, id, status, capJSON string, minRefreshSec int64) error {
	// Normalize before comparing: Heartbeat stores "{}" for an empty payload,
	// so comparing raw "" against the stored "{}" would rewrite every beat
	// and the gate would never engage.
	if capJSON == "" {
		b, err := json.Marshal(Capacity{})
		if err != nil {
			return err
		}
		capJSON = string(b)
	}
	// One statement, not read-compare-write: the WHERE clause gates the
	// update on "something changed or the row went stale", so a steady beat
	// costs a single no-op UPDATE round-trip instead of a SELECT plus a
	// conditional write — and the change check is atomic with the write,
	// not two racing round-trips. RowsAffected tells the truth either way
	// (0 = unchanged/stale-gated, 1 = rewritten); callers don't care, so it
	// is deliberately discarded.
	now := storage.Now()
	_, err := db.Exec(
		`UPDATE employee_cache SET status=?, capacity_json=?, last_seen=?
		 WHERE id=? AND (
		   COALESCE(status,'') IS NOT ? OR
		   COALESCE(capacity_json,'') IS NOT ? OR
		   COALESCE(last_seen,0) <= ?)`,
		status, capJSON, now, id, status, capJSON, now-minRefreshSec)
	if err != nil {
		return fmt.Errorf("heartbeat %s: %w", id, err)
	}
	return nil
}

// SetNodeVerIfChanged stamps the version a peer advertised (hello or
// heartbeat Ver field) into its directory row — the fleet view's skew check
// (Track 3). A no-op write gate keeps a steady beat cheap; an empty ver
// (old-node hello) leaves the row alone rather than erasing a newer stamp.
func SetNodeVerIfChanged(db *sql.DB, id, ver string) error {
	if ver == "" {
		return nil
	}
	_, err := db.Exec(`UPDATE employee_cache SET ver=? WHERE id=? AND COALESCE(ver,'') IS NOT ?`, ver, id, ver)
	if err != nil {
		return fmt.Errorf("set ver %s: %w", id, err)
	}
	return nil
}

// SetNodeProvIfChanged stamps the build provenance a peer advertised (hello
// or heartbeat prov field) into its directory row — the input the trust
// layer's accept.<tier>.self_signed policy weighs a self-built origin
// against. Same contract as SetNodeVerIfChanged: a no-op write gate keeps a
// steady beat cheap, and an empty prov — an old node, or a new node that
// chose not to say — leaves the stored stamp alone rather than erasing it.
// The value is self-asserted bookkeeping, not attestation.
func SetNodeProvIfChanged(db *sql.DB, id, prov string) error {
	if prov == "" {
		return nil
	}
	_, err := db.Exec(`UPDATE employee_cache SET prov=? WHERE id=? AND COALESCE(prov,'') IS NOT ?`, prov, id, prov)
	if err != nil {
		return fmt.Errorf("set prov %s: %w", id, err)
	}
	return nil
}

// PeerProvenance returns the build provenance stamped on a node's row
// ("", "unsigned", "release", "self"). Row-level self-asserted build
// metadata — unlike trust it does NOT follow the Ed25519 key across
// sibling rows, since a restart can legitimately run a different build.
func PeerProvenance(db *sql.DB, nodeID string) string {
	if db == nil || nodeID == "" {
		return ""
	}
	var prov string
	_ = db.QueryRow(`SELECT COALESCE(prov,'') FROM employee_cache WHERE id=?`,
		nodeID).Scan(&prov)
	return prov
}

// UpdateAdjacency refreshes a node's advertised edge set, measured link
// weights (docs/design/execution-and-defense.md) and contact plan (docs/design/execution-and-defense.md) without touching the rest of its
// row — the gossip channel heartbeats drive between full card updates.
// Empty inputs leave that column alone, so a sender that only publishes one
// side does not blank the others.
func UpdateAdjacency(db *sql.DB, id, neighborsJSON, linksJSON, contactsJSON, projectsJSON string) error {
	if neighborsJSON != "" {
		if _, err := db.Exec(`UPDATE employee_cache SET neighbors_json=? WHERE id=?`, neighborsJSON, id); err != nil {
			return fmt.Errorf("update neighbors %s: %w", id, err)
		}
	}
	if linksJSON != "" {
		if _, err := db.Exec(`UPDATE employee_cache SET links_json=? WHERE id=?`, linksJSON, id); err != nil {
			return fmt.Errorf("update links %s: %w", id, err)
		}
	}
	if contactsJSON != "" {
		if _, err := db.Exec(`UPDATE employee_cache SET contacts_json=? WHERE id=?`, contactsJSON, id); err != nil {
			return fmt.Errorf("update contacts %s: %w", id, err)
		}
	}
	if projectsJSON != "" {
		if _, err := db.Exec(`UPDATE employee_cache SET projects_json=? WHERE id=?`, projectsJSON, id); err != nil {
			return fmt.Errorf("update projects %s: %w", id, err)
		}
	}
	return nil
}

// UpdateAddrsIfChanged writes this node's self-asserted dial candidates into
// its directory row's addrs column — the reachability half of the
// cross-network mesh card (M3): peers read it to try a direct dial before
// punching or relaying. Change-gated for the same reason as
// UpdateAdjacencyIfChanged: the 5s self-row refresh must not append a WAL
// page every tick for a set that almost never changes.
func UpdateAddrsIfChanged(db *sql.DB, id, addrsJSON string) error {
	_, err := db.Exec(
		`UPDATE employee_cache SET addrs=? WHERE id=? AND COALESCE(addrs,'') IS NOT ?`,
		addrsJSON, id, addrsJSON)
	if err != nil {
		return fmt.Errorf("update addrs %s: %w", id, err)
	}
	return nil
}

// UpdateAdjacencyIfChanged runs UpdateAdjacency only when one of the supplied
// columns would actually change. Timer-driven publishers (heartbeat
// residence, the 5s self-neighbor refresh) otherwise append a WAL page every
// tick for a row that already says exactly this. A missing or unreadable row
// falls through to the write — that is precisely when it matters.
func UpdateAdjacencyIfChanged(db *sql.DB, id, neighborsJSON, linksJSON, contactsJSON, projectsJSON string) error {
	// One statement: the CASEs keep the stored column for empty inputs (same
	// "absent means leave alone" contract UpdateAdjacency has), and the WHERE
	// clause asks SQLite whether any supplied value actually differs — a
	// steady tick is a single no-op UPDATE round-trip, atomic with the
	// compare, replacing the old SELECT-then-maybe-four-UPDATEs shape.
	_, err := db.Exec(
		`UPDATE employee_cache SET
		   neighbors_json = CASE WHEN ?1 != '' THEN ?1 ELSE neighbors_json END,
		   links_json     = CASE WHEN ?2 != '' THEN ?2 ELSE links_json END,
		   contacts_json  = CASE WHEN ?3 != '' THEN ?3 ELSE contacts_json END,
		   projects_json  = CASE WHEN ?4 != '' THEN ?4 ELSE projects_json END
		 WHERE id = ?5 AND (
		   (?1 != '' AND COALESCE(neighbors_json,'') IS NOT ?1) OR
		   (?2 != '' AND COALESCE(links_json,'') IS NOT ?2) OR
		   (?3 != '' AND COALESCE(contacts_json,'') IS NOT ?3) OR
		   (?4 != '' AND COALESCE(projects_json,'') IS NOT ?4))`,
		neighborsJSON, linksJSON, contactsJSON, projectsJSON, id)
	if err != nil {
		return fmt.Errorf("update adjacency %s: %w", id, err)
	}
	return nil
}

// NodeStamp is the minimal per-node triple a change-detection digest needs —
// the full Query projection carries every JSON payload the card holds.
type NodeStamp struct {
	ID       string
	Status   string
	LastSeen int64
}

// NodeStamps lists the digest input for every known node, ordered by id so a
// digest built from it is order-stable.
func NodeStamps(db *sql.DB) ([]NodeStamp, error) {
	rows, err := db.Query(`SELECT id, status, COALESCE(last_seen,0) FROM employee_cache ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query node stamps: %w", err)
	}
	defer rows.Close()
	var out []NodeStamp
	for rows.Next() {
		var n NodeStamp
		if err := rows.Scan(&n.ID, &n.Status, &n.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkOffline flips a node to offline and stamps last_seen.
func MarkOffline(db *sql.DB, id string) error {
	_, err := db.Exec(`UPDATE employee_cache SET status='offline', last_seen=? WHERE id=?`,
		storage.Now(), id)
	if err != nil {
		return fmt.Errorf("mark offline %s: %w", id, err)
	}
	return nil
}

// MarkOnline flips a node back to online without touching last_seen — the
// symmetric of MarkOffline for rows the stale sweep flipped by mistake (a
// self row caught between beats); the node's own next heartbeat restores
// capacity and freshness.
func MarkOnline(db *sql.DB, id string) error {
	_, err := db.Exec(`UPDATE employee_cache SET status='online' WHERE id=?`, id)
	if err != nil {
		return fmt.Errorf("mark online %s: %w", id, err)
	}
	return nil
}

// ExpireStale marks nodes offline whose status still claims online but whose
// last heartbeat is older than maxAgeSec seconds. IDs in exclude are left
// alone (peers the caller still holds a live connection to). Rows that never
// heartbeated (last_seen = 0, hand-built fixtures) are left untouched — the
// sweep acts on silence, not on the absence of a clock. Returns the ids
// actually flipped.
func ExpireStale(db *sql.DB, maxAgeSec int64, exclude []string) ([]string, error) {
	cutoff := storage.Now() - maxAgeSec
	rows, err := db.Query(
		`SELECT id FROM employee_cache WHERE status='online' AND last_seen > 0 AND last_seen < ?`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("scan stale nodes: %w", err)
	}
	skip := make(map[string]bool, len(exclude))
	for _, id := range exclude {
		skip[id] = true
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !skip[id] {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var flipped []string
	for _, id := range ids {
		if _, err := db.Exec(`UPDATE employee_cache SET status='offline' WHERE id=? AND status='online'`, id); err != nil {
			return flipped, fmt.Errorf("expire stale %s: %w", id, err)
		}
		flipped = append(flipped, id)
	}
	return flipped, nil
}

// PruneOffline deletes directory rows that have been offline past maxAgeSec
// and were never directly pinned (pub_key empty). Pinned rows are kept as
// TOFU commitments; unpinned rows are gossip-only entries that would
// otherwise accumulate forever (ExpireStale only flips status to offline).
func PruneOffline(db *sql.DB, maxAgeSec int64, exclude []string) (int64, error) {
	cutoff := storage.Now() - maxAgeSec
	skip := make(map[string]bool, len(exclude))
	for _, id := range exclude {
		skip[id] = true
	}
	rows, err := db.Query(
		`SELECT id FROM employee_cache
		  WHERE COALESCE(pub_key,'')='' AND status='offline'
		    AND COALESCE(last_seen,0) < ? AND COALESCE(seen_at,0) < ?`, cutoff, cutoff)
	if err != nil {
		return 0, fmt.Errorf("scan prunable nodes: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !skip[id] {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	var n int64
	for _, id := range ids {
		res, err := db.Exec(
			`DELETE FROM employee_cache
			  WHERE id=? AND COALESCE(pub_key,'')='' AND status='offline'`, id)
		if err != nil {
			return n, fmt.Errorf("prune stale %s: %w", id, err)
		}
		if k, _ := res.RowsAffected(); k > 0 {
			n += k
			// The id is gone from the directory, so its binding marks are dead
			// weight: nothing will ever dial under it again and the table has
			// no other pruner.
			if err := deleteHelloBindingMarks(db, id); err != nil {
				return n, fmt.Errorf("prune hello binding %s: %w", id, err)
			}
		}
	}
	return n, nil
}

// Remove deletes a node's directory row. A removed remote that is still
// alive re-appears on its next hello, so removal is for stale rows: a
// renamed machine, a peer whose identity changed, a decommissioned node.
// The self node is the callers' business to refuse (this layer has no
// notion of "local"), not this function's.
func Remove(db *sql.DB, id string) (int64, error) {
	res, err := db.Exec(`DELETE FROM employee_cache WHERE id=?`, id)
	if err != nil {
		return 0, fmt.Errorf("remove node %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("remove node %s: rows: %w", id, err)
	}
	// The hello-binding marks go with the row. Removal is the operator's
	// reset for a peer that was rebuilt or rolled back to a build without
	// binding / v2 hello signing; keeping them would lock that peer out.
	if err := deleteHelloBindingMarks(db, id); err != nil {
		return n, fmt.Errorf("remove hello binding %s: %w", id, err)
	}
	return n, nil
}

// SessionRowID reports whether id carries the "-"+8-hex suffix the ephemeral
// session-id convention mints (core.EphemeralNodeID / scheduler.EphemeralBase).
// It is duplicated here — scheduler imports ledger, so the reverse would
// cycle — and must stay in sync with both. A stable node id is forbidden
// this shape at config-load and daemon start, so a directory row keyed by
// one can only ever be a session ghost: a client seat, never a fleet member.
func SessionRowID(id string) bool {
	i := strings.LastIndex(id, "-")
	if i <= 0 || len(id)-i-1 != 8 {
		return false
	}
	for _, c := range id[i+1:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ReapGhosts deletes session-ghost rows: directory rows keyed by an
// ephemeral-suffix id that no live connection claims (exclude) and whose
// last_seen predates minAgeSec. Such a row can never become a node again —
// the suffix is random per session — so the directory must not keep it as a
// routing candidate forever. Stable rows are untouched: an offline node is
// still a known fleet member (DTN pins stay valid), only `nodes remove`
// retires those. Returns the deleted ids.
func ReapGhosts(db *sql.DB, minAgeSec int64, exclude []string) ([]string, error) {
	cutoff := storage.Now() - minAgeSec
	rows, err := db.Query(`SELECT id FROM employee_cache WHERE last_seen < ?`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("scan ghost rows: %w", err)
	}
	skip := make(map[string]bool, len(exclude))
	for _, id := range exclude {
		skip[id] = true
	}
	var ghosts []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if SessionRowID(id) && !skip[id] {
			ghosts = append(ghosts, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ghosts {
		if _, err := db.Exec(`DELETE FROM employee_cache WHERE id=?`, id); err != nil {
			return ghosts, fmt.Errorf("reap ghost %s: %w", id, err)
		}
	}
	return ghosts, nil
}

// ReapKeySiblings deletes directory rows that advertise the same pub_key as
// keepID under a different id. Called only after a signed hello PROVED the
// peer controls that key: two ids presenting one key are the same node seen
// under a rename/reinstall (or a copied keystore), and the stale row's id
// can never authenticate again — keeping it would ghost-pin the old name
// and inflate the fleet list. protected ids are never deleted — the caller
// passes the self row so a peer presenting a copied keystore cannot make us
// reap ourselves. Returns the deleted ids.
func ReapKeySiblings(db *sql.DB, keepID, pubKey string, protected ...string) ([]string, error) {
	if pubKey == "" {
		return nil, nil
	}
	rows, err := db.Query(`SELECT id FROM employee_cache WHERE pub_key=? AND id != ?`, pubKey, keepID)
	if err != nil {
		return nil, fmt.Errorf("scan key siblings: %w", err)
	}
	keep := make(map[string]bool, len(protected))
	for _, id := range protected {
		keep[id] = true
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range stale {
		if _, err := db.Exec(`DELETE FROM employee_cache WHERE id=?`, id); err != nil {
			return stale, fmt.Errorf("reap key sibling %s: %w", id, err)
		}
		if err := deleteHelloBindingMarks(db, id); err != nil {
			return stale, fmt.Errorf("reap hello binding %s: %w", id, err)
		}
	}
	return stale, nil
}

// MarkVerified stamps the node's CURRENT advertised key as human-confirmed —
// the `panda nodes verify` write. It refuses (false) when there is no key on
// record: there is nothing to have compared, and a verify that attaches to a
// later first-seen key would bless a key nobody looked at.
func MarkVerified(db *sql.DB, id string) (bool, error) {
	res, err := db.Exec(`UPDATE employee_cache SET key_verified=? WHERE id=? AND pub_key != ''`,
		time.Now().Unix(), id)
	if err != nil {
		return false, fmt.Errorf("verify node %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("verify node %s: rows: %w", id, err)
	}
	return n > 0, nil
}

// PendingNode is one row of the LAN discovery hint list: an unpaired node
// that broadcast its address recently. Everything in it is self-asserted —
// the row is a lead for `panda nodes add`, never proof of identity. Proof
// still comes from the paired hello (shared secret + Ed25519) after the
// operator admits the address. Verified only means the beacon's own
// signature checked out: the advertised fingerprint provably belongs to
// whoever broadcast it — it cannot be a spoof of another node's key — but it
// says nothing about membership.
type PendingNode struct {
	ID        string `json:"id"`
	Addr      string `json:"addr"`
	PubKey    string `json:"pub_key,omitempty"`
	Ver       string `json:"ver,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
	FirstSeen int64  `json:"first_seen"`
	LastSeen  int64  `json:"last_seen"`
}

// Fingerprint renders the advertised key's comparable prefix — the same
// 16-hex form the fleet list uses, so an operator can compare this row
// against the other machine's own `panda nodes` line before admitting it.
func (p PendingNode) Fingerprint() string {
	if len(p.PubKey) < 16 {
		return p.PubKey
	}
	return p.PubKey[:16]
}

// SetPeerTrust pins a trust-zone tier onto a directory row — the operator's
// local assertion about that node. The value is validated by the caller
// (trust.ParseLevel); "" clears back to mesh. The row must exist: asserting
// trust on a node the directory has never seen would be a silent no-op a
// later upsert could mask.
func SetPeerTrust(db *sql.DB, nodeID, level string) error {
	if db == nil || nodeID == "" {
		return nil
	}
	res, err := db.Exec(`UPDATE employee_cache SET trust=? WHERE id=?`, level, nodeID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("set peer trust: no directory row for %q", nodeID)
	}
	return nil
}

// SetPeerTrustByKey pins a tier onto every row carrying the proven Ed25519
// identity — the "k:"-stable handle for a node whose instance id may churn.
// Trust follows the key through peerTrustOf's sibling merge anyway, so
// stamping all sibling rows keeps a restarted node's new row zoned from the
// start. Returns how many rows were stamped; zero means the directory holds
// no row for that key.
func SetPeerTrustByKey(db *sql.DB, pubKeyHex, level string) (int64, error) {
	if db == nil || pubKeyHex == "" {
		return 0, nil
	}
	res, err := db.Exec(`UPDATE employee_cache SET trust=? WHERE pub_key=?`, level, pubKeyHex)
	if err != nil {
		return 0, fmt.Errorf("set peer trust by key: %w", err)
	}
	return res.RowsAffected()
}

// PeerTrust returns the tier pinned on a node's row ("" when unset = mesh),
// plus the key the row attests, so a caller can also check whether sibling
// rows of the same identity carry a tier — trust is asserted on one row but
// should follow the Ed25519 identity a restarted node keeps.
// PeerTrust returns the tier and key asserted on a node's directory row.
//
// The error is returned rather than swallowed: a caller that cannot read the
// assertion must not treat the peer as unasserted (which reads as the
// most-trusting tier). "No row" is the only case that legitimately means
// "no assertion".
func PeerTrust(db *sql.DB, nodeID string) (level, pubKey string) {
	level, pubKey, err := PeerTrustErr(db, nodeID)
	if err != nil {
		return "", ""
	}
	return level, pubKey
}

// PeerTrustErr is PeerTrust with the read error surfaced. sql.ErrNoRows
// means the node is simply not in the directory — no assertion, not a
// failure.
func PeerTrustErr(db *sql.DB, nodeID string) (level, pubKey string, err error) {
	if db == nil || nodeID == "" {
		return "", "", nil
	}
	err = db.QueryRow(`SELECT COALESCE(trust,''), COALESCE(pub_key,'') FROM employee_cache WHERE id=?`,
		nodeID).Scan(&level, &pubKey)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return level, pubKey, nil
}

// PeerTrustByKey returns the strongest tier assertion made on ANY row holding
// this identity — a node's trust survives its instance id changing across
// restarts because the tier is read through the proven key, not the row id.
// "Strongest" means the least-trusting non-empty value: an operator who ever
// downgraded this identity sees the downgrade until they explicitly lift it.
//
// The error is returned for the same reason PeerTrustErr surfaces it: a
// failed read must not read as "no assertion".
func PeerTrustByKey(db *sql.DB, pubKeyHex string) string {
	level, err := PeerTrustByKeyErr(db, pubKeyHex)
	if err != nil {
		return ""
	}
	return level
}

// PeerTrustByKeyErr is PeerTrustByKey with the read error surfaced.
func PeerTrustByKeyErr(db *sql.DB, pubKeyHex string) (string, error) {
	if db == nil || pubKeyHex == "" {
		return "", nil
	}
	rows, err := db.Query(`SELECT trust FROM employee_cache WHERE pub_key=? AND trust != ''`, pubKeyHex)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	best := ""
	for rows.Next() {
		var l string
		if rows.Scan(&l) != nil {
			continue
		}
		if best == "" || (l == "open" || (l == "guarded" && best != "open")) {
			best = l
		}
	}
	return best, rows.Err()
}

// RecordPeerAddr persists the binding from a configured dial address to the
// node id its hello bound. One row per address, overwritten on re-bind: the
// address is the stable key an operator configured, and a node id behind it
// changing (a reinstall) must update rather than accumulate. Written by the
// daemon at hello time; `panda status` — a separate process that cannot ask
// the daemon anything — reads it to say which CONFIGURED peers are up.
func RecordPeerAddr(db *sql.DB, addr, nodeID string) error {
	if db == nil || addr == "" || nodeID == "" {
		return nil
	}
	_, err := db.Exec(`INSERT INTO peer_addrs (addr, node_id, last_seen) VALUES (?, ?, ?)
		ON CONFLICT(addr) DO UPDATE SET node_id=excluded.node_id, last_seen=excluded.last_seen`,
		addr, nodeID, storage.Now())
	return err
}

// PeerAddrBindings returns every addr→node_id binding the daemon recorded.
func PeerAddrBindings(db *sql.DB) (map[string]string, error) {
	rows, err := db.Query(`SELECT addr, node_id FROM peer_addrs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var addr, id string
		if err := rows.Scan(&addr, &id); err != nil {
			return nil, err
		}
		out[addr] = id
	}
	return out, rows.Err()
}

// HelloV2SettingPrefix keys per-peer v2 hello downgrade-guard markers in settings.
const HelloV2SettingPrefix = "hello_v2_bound:"

func deleteHelloBindingMarks(db *sql.DB, id string) error {
	if _, err := db.Exec(`DELETE FROM hello_bindings WHERE node_id=?`, id); err != nil {
		return err
	}
	_, err := db.Exec(`DELETE FROM settings WHERE key=?`, HelloV2SettingPrefix+id)
	return err
}

// RecordHelloBinding remembers that nodeID signs its hellos for the receiver
// it names. The receiver refuses an unbound hello from a node on this list,
// so a captured bound hello cannot be downgraded by stripping its binding
// fields and replaying the legacy signature. Only a bound hello that
// authenticated is recorded; a node that never binds (an older build) never
// appears, so mixed fleets keep working.
//
// A node that is downgraded to a pre-binding build is therefore locked out
// until the operator clears the peer (`panda nodes remove`, then re-pair) —
// the same operator action a key re-install already requires.
func RecordHelloBinding(db *sql.DB, nodeID string) error {
	if db == nil || nodeID == "" {
		return nil
	}
	_, err := db.Exec(`INSERT INTO hello_bindings (node_id, bound_at) VALUES (?, ?)
		ON CONFLICT(node_id) DO UPDATE SET bound_at=excluded.bound_at`,
		nodeID, storage.Now())
	return err
}

// HelloBindingKnown reports whether nodeID has ever sent a bound hello here.
func HelloBindingKnown(db *sql.DB, nodeID string) (bool, error) {
	if db == nil || nodeID == "" {
		return false, nil
	}
	var one int
	err := db.QueryRow(`SELECT 1 FROM hello_bindings WHERE node_id = ?`, nodeID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// UpsertPending records a discovery beacon. first_seen survives across
// beacons so the listing can tell a just-appeared node from a long-announced
// one; a node already in the directory is skipped by the caller (it is
// joined, not pending).
func UpsertPending(db *sql.DB, p PendingNode) error {
	verified := 0
	if p.Verified {
		verified = 1
	}
	_, err := db.Exec(`INSERT INTO pending_nodes (id, addr, pub_key, ver, verified, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET addr=excluded.addr, pub_key=excluded.pub_key,
			ver=excluded.ver, verified=excluded.verified, last_seen=excluded.last_seen`,
		p.ID, p.Addr, p.PubKey, p.Ver, verified, p.FirstSeen, p.LastSeen)
	if err != nil {
		return fmt.Errorf("upsert pending %s: %w", p.ID, err)
	}
	return nil
}

// ListPending returns pending nodes freshest-first, first sweeping rows whose
// last beacon is older than maxAge — the read-side expiry keeps the list
// honest even when the daemon has stopped sweeping.
func ListPending(db *sql.DB, maxAge time.Duration) ([]PendingNode, error) {
	if maxAge > 0 {
		cutoff := time.Now().Add(-maxAge).Unix()
		if _, err := db.Exec(`DELETE FROM pending_nodes WHERE last_seen < ?`, cutoff); err != nil {
			return nil, fmt.Errorf("sweep pending: %w", err)
		}
	}
	rows, err := db.Query(`SELECT id, addr, pub_key, ver, verified, first_seen, last_seen FROM pending_nodes ORDER BY last_seen DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PendingNode, 0, 4)
	for rows.Next() {
		var p PendingNode
		var verified int
		if err := rows.Scan(&p.ID, &p.Addr, &p.PubKey, &p.Ver, &verified, &p.FirstSeen, &p.LastSeen); err != nil {
			return nil, err
		}
		p.Verified = verified != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// ForgetPending drops a pending row — after `nodes admit` converts it to a
// configured peer, or when the operator wants a broadcaster gone from view.
func ForgetPending(db *sql.DB, id string) error {
	_, err := db.Exec(`DELETE FROM pending_nodes WHERE id=?`, id)
	return err
}

// UpsertRemote writes a peer's capability summary into the local directory,
// marking it online. Remote nodes are stored with ID-only abilities (no
// executable commands) since this node never runs their commands directly —
// it forwards to them. Mirrors Register's ON CONFLICT upsert.
// summaryWireJSON explodes a CapabilitySummary into the employee_cache JSON
// columns. Shared by UpsertRemote (direct hello/heartbeat observation) and
// UpsertGossiped (epidemic-directory rows) so both paths store the same shape.
func summaryWireJSON(s CapabilitySummary) (nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON string, err error) {
	native := make([]NativeAbility, 0, len(s.NativeIDs)+len(s.ActuatorIDs))
	for _, nid := range s.NativeIDs {
		native = append(native, NativeAbility{ID: nid})
	}
	// Remote actuators fold into the remote native set: from this side they
	// are abilities the peer owns, which is exactly what Matches consults.
	for _, aid := range s.ActuatorIDs {
		native = append(native, NativeAbility{ID: aid})
	}
	agents := make(map[string]Agent, len(s.AgentCaps))
	for name, caps := range s.AgentCaps {
		agents[name] = Agent{Capabilities: caps}
	}
	manual := make([]ManualAbility, 0, len(s.ManualIDs))
	for _, mid := range s.ManualIDs {
		manual = append(manual, ManualAbility{ID: mid})
	}

	b, err := json.Marshal(native)
	if err != nil {
		err = fmt.Errorf("marshal remote native: %w", err)
		return
	}
	nativeJSON = string(b)
	if b, err = json.Marshal(agents); err != nil {
		err = fmt.Errorf("marshal remote agents: %w", err)
		return
	}
	agentsJSON = string(b)
	if b, err = json.Marshal(manual); err != nil {
		err = fmt.Errorf("marshal remote manual: %w", err)
		return
	}
	manualJSON = string(b)
	if b, err = json.Marshal(s.Capacity); err != nil {
		err = fmt.Errorf("marshal remote capacity: %w", err)
		return
	}
	capJSON = string(b)
	if b, err = json.Marshal(s.ResourceProfile); err != nil {
		err = fmt.Errorf("marshal remote resource profile: %w", err)
		return
	}
	resJSON = string(b)
	if b, err = json.Marshal(s.Neighbors); err != nil {
		err = fmt.Errorf("marshal remote neighbors: %w", err)
		return
	}
	neighborsJSON = string(b)
	if b, err = json.Marshal(s.Links); err != nil {
		err = fmt.Errorf("marshal remote link metrics: %w", err)
		return
	}
	linksJSON = string(b)
	if b, err = json.Marshal(s.Contacts); err != nil {
		err = fmt.Errorf("marshal remote contacts: %w", err)
		return
	}
	contactsJSON = string(b)
	// s.Projects stays nil on a peer that predates the field: marshalling the
	// nil slice still lands as "null" in the column, which decodes to the same
	// absence — the row simply reads as "unknown residence" until a heartbeat
	// carrying the list arrives.
	if b, err = json.Marshal(s.Projects); err != nil {
		err = fmt.Errorf("marshal remote projects: %w", err)
		return
	}
	projectsJSON = string(b)
	if b, err = json.Marshal(s.Addrs); err != nil {
		err = fmt.Errorf("marshal remote addrs: %w", err)
		return
	}
	addrsJSON = string(b)
	relayJSON = ""
	if s.Relay != nil {
		if b, err = json.Marshal(s.Relay); err != nil {
			err = fmt.Errorf("marshal remote relay: %w", err)
			return
		}
		relayJSON = string(b)
	}
	return
}

func UpsertRemote(db *sql.DB, id string, s CapabilitySummary) error {
	nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON, err := summaryWireJSON(s)
	if err != nil {
		return err
	}
	kind, identity := s.NodeKind, s.NodeIdentity
	if kind == "" {
		kind = "physical"
	}
	if identity == "" {
		identity = id
	}
	return upsertNode(db, id, s.Device, s.Chip, kind, identity, nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON, s.SchedulerTier, machineClass{OS: s.OS, Form: s.FormFactor})
}

// UpsertGossiped applies a directory row that arrived over epidemic sync
// (M1): the card columns land like UpsertRemote, but freshness is
// source-minted (lastSeen is the row's seen_at, not our clock) and status is
// promote-only — a fresh signed row may mark its node online, while nothing
// gossiped ever demotes a live one: staleness is the local sweep's job, not
// a foreign claim's.
func UpsertGossiped(db *sql.DB, id string, s CapabilitySummary, lastSeen int64, online bool) error {
	nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON, err := summaryWireJSON(s)
	if err != nil {
		return err
	}
	kind, identity := s.NodeKind, s.NodeIdentity
	if kind == "" {
		kind = "physical"
	}
	if identity == "" {
		identity = id
	}
	status := "offline"
	if online {
		status = "online"
	}
	_, err = db.Exec(`
		INSERT INTO employee_cache (id, name, department, chip, node_kind, node_identity, native_json, agents_json, manual_json, capacity_json, resource_profile_json, neighbors_json, links_json, contacts_json, projects_json, addrs, relay, status, last_seen, scheduler_tier, os, device_class)
		VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name, chip=excluded.chip,
			node_kind=excluded.node_kind, node_identity=excluded.node_identity,
			native_json=excluded.native_json, agents_json=excluded.agents_json,
			manual_json=excluded.manual_json, capacity_json=excluded.capacity_json,
			resource_profile_json=excluded.resource_profile_json,
			neighbors_json=CASE WHEN excluded.neighbors_json IN ('','null') THEN employee_cache.neighbors_json
				ELSE excluded.neighbors_json END,
			links_json=CASE WHEN excluded.links_json IN ('','null') THEN employee_cache.links_json
				ELSE excluded.links_json END,
			contacts_json=CASE WHEN excluded.contacts_json IN ('','null') THEN employee_cache.contacts_json
				ELSE excluded.contacts_json END,
			projects_json=CASE WHEN excluded.projects_json='' THEN employee_cache.projects_json
				ELSE excluded.projects_json END,
			addrs=CASE WHEN excluded.addrs IN ('','null') THEN employee_cache.addrs
				ELSE excluded.addrs END,
			relay=CASE WHEN excluded.relay IN ('','null') THEN employee_cache.relay
				ELSE excluded.relay END,
			os=CASE WHEN excluded.os='' THEN employee_cache.os ELSE excluded.os END,
			device_class=CASE WHEN excluded.device_class='' THEN employee_cache.device_class
				ELSE employee_cache.device_class END,
			-- promote-only status and monotone last_seen: gossip can mark a
			-- fresh node online but never rewinds one we observed more
			-- recently, and never asserts offline on its own.
			status=CASE WHEN excluded.status='online' THEN 'online' ELSE employee_cache.status END,
			last_seen=CASE WHEN excluded.last_seen > COALESCE(employee_cache.last_seen,0)
				THEN excluded.last_seen ELSE employee_cache.last_seen END,
			scheduler_tier=excluded.scheduler_tier`,
		id, s.Device, s.Chip, kind, identity, nativeJSON, agentsJSON, manualJSON, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON, status, lastSeen, s.SchedulerTier, s.OS, s.FormFactor,
	)
	if err != nil {
		return fmt.Errorf("upsert gossiped %s: %w", id, err)
	}
	return nil
}

// Node is a single employee_cache row, decoded.
type Node struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Chip         string `json:"chip,omitempty"`
	NodeKind     string `json:"node_kind"`
	NodeIdentity string `json:"node_identity,omitempty"`
	// OS / FormFactor: the system this node runs and the kind of box it is,
	// as advertised in its hello summary (employee_cache.os / device_class,
	// v50). Empty on rows whose peer predates the fields or has not spoken
	// since the upgrade — the workspace topology then draws an unknown glyph
	// rather than guessing.
	OS              string            `json:"os,omitempty"`
	FormFactor      string            `json:"form_factor,omitempty"`
	Status          string            `json:"status"`
	LastSeen        int64             `json:"last_seen"`
	OfflineID       string            `json:"-"` // local identity of this outage
	SchedulerTier   int               `json:"scheduler_tier"`
	Native          []NativeAbility   `json:"native,omitempty"`
	Agents          map[string]Agent  `json:"agents,omitempty"`
	Manual          []ManualAbility   `json:"manual,omitempty"`
	Actuators       []ActuatorProfile `json:"actuators,omitempty"`
	Capacity        Capacity          `json:"capacity"`
	ResourceProfile ResourceProfile   `json:"resource_profile"`
	// Neighbors is this node's link-state advertisement — the peers it holds
	// live connections to — learned from its capability summary and stored in
	// neighbors_json. It is the edge set E of the mesh routing graph.
	Neighbors []string `json:"neighbors,omitempty"`
	// LinkMetrics is the edge weight table for the same adjacency (docs/design/execution-and-defense.md):
	// peer id → RTT in milliseconds, decoded from links_json. A neighbor
	// with no entry costs the unknown-link default in weighted routing.
	LinkMetrics map[string]int64 `json:"link_metrics,omitempty"`
	// LinkKinds is the transport table for the same edges (Track 3): peer
	// id → "ws"/"udp", decoded from links_json alongside LinkMetrics. An
	// absent entry means the peer's metrics predate the kind field.
	LinkKinds map[string]string `json:"link_kinds,omitempty"`
	// Ver is the software version the node advertised in its hello or latest
	// heartbeat (employee_cache.ver, v34). Empty until a new-protocol peer
	// speaks; the fleet view diffs it against the local version for the
	// skew warning.
	Ver string `json:"ver,omitempty"`
	// Contacts is the advertised contact plan, decoded from contacts_json:
	// the scheduled windows this node can transmit on. Contact-graph routing
	// (scheduler.ContactNextHop) treats them as edges that open at a known
	// time, alongside the always-on live adjacency above.
	Contacts []Contact `json:"contacts,omitempty"`
	// Projects is the advertised residence set (docs/design/execution-and-defense.md), decoded from
	// projects_json: the names of the projects this node holds a checkout of.
	// A project-bound task scores a resident node higher — the tree does not
	// have to cross the wire when the work lands where the code lives.
	Projects []string `json:"projects,omitempty"`
	// PubKey is the node's advertised Ed25519 key (hex), learned from signed
	// hellos — the bytes the fingerprint is rendered from and every signed
	// grant verifies against.
	PubKey string `json:"pub_key,omitempty"`
	// KeyVerified is the unix timestamp a human confirmed the fingerprint
	// (panda nodes verify). Zero means TOFU-recorded but never compared — a
	// state the fleet list shows rather than silently treats as trusted.
	KeyVerified int64 `json:"key_verified,omitempty"`
	// Trust is the operator-asserted trust-zone tier pinned on this row
	// (mesh|guarded|open; "" = mesh). Locally asserted only — a level the
	// peer claims for itself is never honored — and a key change under the
	// row demotes mesh to guarded alongside the key_verified reset.
	Trust string `json:"trust,omitempty"`
	// XPub is the node's advertised X25519 identity key (hex) — the transit
	// seal's destination half, learned from signed hellos alongside PubKey.
	XPub string `json:"x_pub,omitempty"`
	// Addrs is the node's self-advertised dial candidates (cross-network
	// mesh M3), decoded from the addrs column. Hints, not promises.
	Addrs []string `json:"addrs,omitempty"`
	// Relay is the node's advertised relay-capability block, decoded from
	// the relay column; nil when the peer declares no relay services.
	Relay *RelayProfile `json:"relay,omitempty"`
	// LearnedVia names the peer that gossiped this row to us (cross-network
	// mesh M1); "" means the row came from a direct signed hello. It is a
	// provenance label, not an identity assertion — the row's own signature
	// is what makes it a credential.
	LearnedVia string `json:"learned_via,omitempty"`
	// Reputation is a runtime-only annotation, never stored or serialized:
	// the local delegation_metrics success rate this node observed for the
	// row's owner, stamped in by Core when routing.reputation is enabled.
	Reputation *float64 `json:"-"`
}

// Fingerprint renders the comparable form of PubKey — enough hex digits that
// two machines' listings can be eyeballed side by side, short enough to say
// out loud. Empty when the node predates signed hellos.
func (n Node) Fingerprint() string {
	if len(n.PubKey) < 16 {
		return n.PubKey
	}
	return n.PubKey[:16]
}

// Verified reports whether the current key has been human-confirmed. A node
// with no key at all is not "verified" — there is nothing to have checked.
func (n Node) Verified() bool {
	return n.PubKey != "" && n.KeyVerified > 0
}

// Abilities returns this node's displayable ability list — native IDs,
// actuator IDs, plus an "agent:<name>" entry per configured agent — sorted
// for deterministic output.
func (n Node) Abilities() []string {
	out := make([]string, 0, len(n.Native)+len(n.Agents)+len(n.Actuators))
	for _, a := range n.Native {
		out = append(out, a.ID)
	}
	for name := range n.Agents {
		out = append(out, "agent:"+name)
	}
	for _, act := range n.Actuators {
		out = append(out, act.ID)
	}
	sort.Strings(out)
	return out
}

// Matches reports whether this node declares any of required, across the
// four ability layers (native / agent / manual / actuators).
//
// Matching is allocation-free: ids are tokenized on the fly and compared
// token-by-token, so the routing hot path does not churn the heap per
// candidate node. (The previous form materialized token slices for the whole
// card per call — ~40 allocs against a representative card.)
func normalizeAgentPin(name string) string {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
	if norm == "claude" {
		return "claude_code"
	}
	return norm
}

func nodeHasAgent(agentMap map[string]Agent, want string) bool {
	if _, ok := agentMap[want]; ok {
		return true
	}
	norm := normalizeAgentPin(want)
	if norm == "" {
		return false
	}
	canonical := norm
	for _, k := range agents.Registry() {
		if normalizeAgentPin(k.Name) == norm {
			canonical = k.Name
			break
		}
		for _, bin := range k.Binaries {
			if normalizeAgentPin(bin) == norm {
				canonical = k.Name
				break
			}
		}
	}
	for k := range agentMap {
		kn := normalizeAgentPin(k)
		if kn == norm || kn == normalizeAgentPin(canonical) {
			return true
		}
	}
	return false
}

func (n Node) matchesCapability(req string, reqN int) bool {
	for _, ab := range n.Native {
		if idTokensSubset(ab.ID, req, reqN) {
			return true
		}
	}
	for _, ag := range n.Agents {
		for _, cap := range ag.Capabilities {
			if idTokensSubset(cap, req, reqN) {
				return true
			}
		}
	}
	for _, ab := range n.Manual {
		if idTokensSubset(ab.ID, req, reqN) {
			return true
		}
	}
	for _, act := range n.Actuators {
		if idTokensSubset(act.ID, req, reqN) {
			return true
		}
		for _, cap := range act.Capabilities {
			if idTokensSubset(cap, req, reqN) {
				return true
			}
		}
	}
	return false
}

func (n Node) Matches(required []string) bool {
	sawCap := false
	matchedCap := false
	sawPin := false
	for _, req := range required {
		if name, ok := strings.CutPrefix(req, "agent:"); ok {
			sawPin = true
			if !nodeHasAgent(n.Agents, name) {
				return false
			}
			continue
		}
		reqN := tokenCount(req)
		if reqN == 0 {
			continue
		}
		sawCap = true
		if !matchedCap && n.matchesCapability(req, reqN) {
			matchedCap = true
		}
	}
	if sawCap {
		return matchedCap
	}
	return sawPin
}

// Fits reports whether this node's declared hardware satisfies a task's declared
// requirement. It is the compute half of routing, where Matches is the ability
// half: the Orange Pi genuinely has the coding ability and genuinely cannot train
// a model, and only this comparison can tell those apart.
//
// Both sides are permissive when silent. A requirement of zero asks for nothing
// and every node fits it; a node that declares no profile at all is unknown
// rather than empty (see ResourceProfile.Declared) and is allowed through, since
// the alternative is that a network of pre-v0.0.6 cards can route nothing. Only
// a node that positively declares its hardware can be positively excluded — and
// GPUVRAMUnknown is not a positive declaration, it is "there is a card here and
// nothing would tell me how big it is".
func (n Node) Fits(req ResourceProfile) bool {
	if !req.Declared() || !n.ResourceProfile.Declared() {
		return true
	}
	if req.GPUVRAMGB > 0 && n.ResourceProfile.GPUVRAMGB >= 0 &&
		n.ResourceProfile.GPUVRAMGB < req.GPUVRAMGB {
		return false
	}
	if req.RAMGB > 0 && n.ResourceProfile.RAMGB > 0 && n.ResourceProfile.RAMGB < req.RAMGB {
		return false
	}
	if req.CPU > 0 && n.ResourceProfile.CPU > 0 && n.ResourceProfile.CPU < req.CPU {
		return false
	}
	return true
}

// idTokensSubset applies the tokenSubset rule to two ids without
// materializing their token slices: the shorter side's tokens must all
// appear among the longer side's. reqN is tokenCount(required), passed in by
// callers that evaluate one required id against many declared ones.
func idTokensSubset(declared, required string, reqN int) bool {
	declN := tokenCount(declared)
	if declN == 0 || reqN == 0 {
		return false
	}
	if declN <= reqN {
		return tokensAllIn(declared, required)
	}
	return tokensAllIn(required, declared)
}

// nextToken returns the next alphanumeric token in s at or after i and the
// index just past it. An empty token means no token remains. Tokenization
// mirrors the id grammar the card and the entry model share: tokens are runs
// of Unicode letters/digits, and every other rune is a separator.
func nextToken(s string, i int) (string, int) {
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isTokenRune(r) {
			j := i + size
			for j < len(s) {
				r2, size2 := utf8.DecodeRuneInString(s[j:])
				if !isTokenRune(r2) {
					break
				}
				j += size2
			}
			return s[i:j], j
		}
		i += size
	}
	return "", len(s)
}

// isTokenRune is the token alphabet shared with the card loader.
func isTokenRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// tokenCount counts s's tokens without allocating.
func tokenCount(s string) int {
	n := 0
	for i := 0; i < len(s); {
		tok, next := nextToken(s, i)
		if tok == "" {
			break
		}
		i = next
		n++
	}
	return n
}

// tokensAllIn reports whether every token of small occurs among the tokens
// of large, compared case-insensitively.
func tokensAllIn(small, large string) bool {
	for i := 0; i < len(small); {
		tok, next := nextToken(small, i)
		if tok == "" {
			break
		}
		if !containsToken(large, tok) {
			return false
		}
		i = next
	}
	return true
}

// containsToken reports whether tok occurs as a whole token of s.
func containsToken(s, tok string) bool {
	for i := 0; i < len(s); {
		t, next := nextToken(s, i)
		if t == "" {
			break
		}
		if strings.EqualFold(t, tok) {
			return true
		}
		i = next
	}
	return false
}

// AbilityMatches reports whether a declared ability id satisfies a required id.
// Exact equality wins; otherwise a token-subset match bridges ids where one is a
// category-prefixed form of the other — e.g. required "code:lint" against a card
// id "lint". Tokens are compared whole, so a required "lint" never matches an
// unrelated "glint", and "build" never matches "rebuild".
//
// The subset check is deliberately SYMMETRIC and fuzzy: the declared side is
// the card's claim and the required side is the model's phrasing, and neither
// is authoritative about granularity. That trades precision for reach — a node
// declaring the broad ability "build" is treated as able to serve a task
// requiring the narrower "build:macos" it may not actually have. The safety
// margin is structural rather than in this predicate: routing prefers exact-id
// and richer matches upstream in the score, the executor fails loudly on a
// capability it lacks, and the supervision layer judges the result. Tightening
// this to a directional (required ⊆ declared) match would strand every card
// written at the broad granularity, so the fuzz is kept and documented.
func AbilityMatches(declared, required string) bool {
	if declared == required {
		return true
	}
	reqN := tokenCount(required)
	if reqN == 0 {
		return false
	}
	return idTokensSubset(declared, required, reqN)
}

// Query returns nodes matching filters. Empty status or name matches all.
func Query(db *sql.DB, status, name string) ([]Node, error) {
	q := `SELECT id, COALESCE(name,''), COALESCE(chip,''), COALESCE(node_kind, 'physical'), COALESCE(node_identity, ''), COALESCE(status,''), COALESCE(last_seen,0), COALESCE(scheduler_tier,0), native_json, agents_json, manual_json, capacity_json, resource_profile_json, neighbors_json, links_json, contacts_json, projects_json, COALESCE(pub_key,''), COALESCE(key_verified,0), COALESCE(ver,''), COALESCE(trust,''), COALESCE(os,''), COALESCE(device_class,''), COALESCE(x_pub,''), COALESCE(addrs,''), COALESCE(relay,''), COALESCE(learned_via,''), offline_id
	      FROM employee_cache WHERE 1=1`
	var args []any
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	if name != "" {
		q += " AND name = ?"
		args = append(args, name)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("query employees: %w", err)
	}
	defer rows.Close()

	var out []Node
	for rows.Next() {
		var n Node
		// JSON columns are nullable in practice: resource_profile_json is added
		// later by a migration (legacy rows are NULL until re-upserted), and a
		// partial insert leaves the others NULL too. Scan all of them as nullable
		// so a single such row does not fail the whole directory query.
		var native, agents, manual, capJSON, resJSON, neighborsJSON, linksJSON, contactsJSON, projectsJSON, addrsJSON, relayJSON sql.NullString
		if err := rows.Scan(&n.ID, &n.Name, &n.Chip, &n.NodeKind, &n.NodeIdentity, &n.Status, &n.LastSeen, &n.SchedulerTier,
			&native, &agents, &manual, &capJSON, &resJSON, &neighborsJSON, &linksJSON, &contactsJSON, &projectsJSON,
			&n.PubKey, &n.KeyVerified, &n.Ver, &n.Trust, &n.OS, &n.FormFactor, &n.XPub, &addrsJSON, &relayJSON,
			&n.LearnedVia, &n.OfflineID); err != nil {
			return nil, err
		}
		if native.Valid && native.String != "" {
			_ = json.Unmarshal([]byte(native.String), &n.Native)
		}
		if agents.Valid && agents.String != "" {
			_ = json.Unmarshal([]byte(agents.String), &n.Agents)
		}
		if manual.Valid && manual.String != "" {
			_ = json.Unmarshal([]byte(manual.String), &n.Manual)
		}
		if capJSON.Valid && capJSON.String != "" {
			_ = json.Unmarshal([]byte(capJSON.String), &n.Capacity)
		}
		if resJSON.Valid && resJSON.String != "" {
			_ = json.Unmarshal([]byte(resJSON.String), &n.ResourceProfile)
		}
		if neighborsJSON.Valid && neighborsJSON.String != "" {
			_ = json.Unmarshal([]byte(neighborsJSON.String), &n.Neighbors)
		}
		if linksJSON.Valid && linksJSON.String != "" {
			var links []LinkMetric
			if err := json.Unmarshal([]byte(linksJSON.String), &links); err == nil {
				for _, l := range links {
					if n.LinkMetrics == nil {
						n.LinkMetrics = make(map[string]int64)
					}
					n.LinkMetrics[l.Peer] = l.RTTms
					if l.Kind != "" {
						if n.LinkKinds == nil {
							n.LinkKinds = make(map[string]string)
						}
						n.LinkKinds[l.Peer] = l.Kind
					}
				}
			}
		}
		if contactsJSON.Valid && contactsJSON.String != "" {
			_ = json.Unmarshal([]byte(contactsJSON.String), &n.Contacts)
		}
		if projectsJSON.Valid && projectsJSON.String != "" {
			_ = json.Unmarshal([]byte(projectsJSON.String), &n.Projects)
		}
		if addrsJSON.Valid && addrsJSON.String != "" {
			_ = json.Unmarshal([]byte(addrsJSON.String), &n.Addrs)
		}
		if relayJSON.Valid && relayJSON.String != "" && relayJSON.String != "null" {
			var r RelayProfile
			if err := json.Unmarshal([]byte(relayJSON.String), &r); err == nil {
				n.Relay = &r
			}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
