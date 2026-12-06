// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/askengine"
	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/cliui"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/nodeidentity"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// The panel subcommands (status/queue/task/cancel/logs) are read-mostly views
// over the same SQLite store the daemon writes. They share a quiet logger and
// a one-shot DB handle; none of them starts the daemon loop.

// panelStore opens the DB, applies migrations, and returns a ready store.
// Storage startup is shared with runDaemon via openStore (see store.go), so
// the REPL, web server, and panel commands all see the same directory list —
// nothing fails because a user data directory was missing on first launch
// from an arbitrary cwd.
func panelStore(cfg *config.Config) (*sql.DB, *core.TaskStore, error) {
	db, err := openStore(cfg)
	if err != nil {
		return nil, nil, err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// NewSigningTaskStore: the CLI writes events too (queue edits, cancels,
	// intake), and a `panda task` write must not land as a gap in an
	// otherwise-signed chain. Load-only — a node that never ran a daemon
	// has no key to mint, and its events stay unsigned rather than signed
	// by a key nobody advertised.
	return db, core.NewSigningTaskStore(db, logger), nil
}

// verifyAudit returns an Audit bound to this node's key when one exists:
// signature verification must check that audit rows were signed BY THIS
// NODE, not merely by whatever key a row names (P2-9), so `panda audit
// verify` resolves the key the same way the signing store does.
func verifyAudit(db *sql.DB) *security.Audit {
	a := security.NewAudit(db)
	if pub, _, ok := core.LoadNodeKey(db); ok {
		a.SetSigner(pub, nil)
	}
	return a
}

// runStatus implements `panda status` — this node's identity and the local
// capability directory (Phase 0 employees are all local).
func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	runningOnly := fs.Bool("running", false, "show only currently running nodes")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda status [--running]")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	nodes, err := ledger.Query(db, "", "")
	if err != nil {
		fatal("query employees", err)
	}
	views := make([]nodeStatusView, 0, len(nodes))
	for _, n := range nodes {
		local := n.ID == core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
		running := false
		if local {
			held, lockErr := nodeidentity.Held(cfg.Node.Kind, cfg.Node.EffectiveIdentity())
			running = lockErr == nil && held && n.Status == "online"
		} else {
			running = n.Status == "online" && n.LastSeen > 0 && time.Now().Unix()-n.LastSeen <= 45
		}
		if *runningOnly && !running {
			continue
		}
		views = append(views, nodeStatusView{Node: n, Local: local, Running: running})
	}
	if jsonOutput {
		emitJSON(views)
		return
	}
	loc := i18n.Detect()
	if len(views) == 0 {
		fmt.Println(i18n.T(loc, "cli.status.none"))
		// An empty fleet is exactly when the discovery list matters: a fresh
		// node that hears beacons must still show them. --running filters the
		// listing itself, so it suppresses this section like everywhere else.
		if !*runningOnly {
			printPendingTo(os.Stdout, db, cfg, loc)
		}
		return
	}

	// Stable order: by ID.
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })

	// Column widths follow the data, capped: a fleet of short hostnames should
	// not pay for the one long one, and the long one is clipped rather than
	// allowed to wrap (a wrapped row reads as two machines).
	p := pal()
	nameW := cliui.DisplayWidth(i18n.T(loc, "cli.col.node"))
	kindW := cliui.DisplayWidth(i18n.T(loc, "cli.col.kind"))
	chipW := cliui.DisplayWidth(i18n.T(loc, "cli.col.chip"))
	for _, v := range views {
		nameW = max(nameW, cliui.DisplayWidth(v.ID))
		kindW = max(kindW, cliui.DisplayWidth(v.NodeKind))
		chipW = max(chipW, cliui.DisplayWidth(v.Chip))
	}
	nameW, kindW, chipW = min(nameW, 30), min(kindW, 10), min(chipW, 22)
	const whereW, stateW, trustW = 6, 8, 7

	// The trust-zone tier column appears only when the fleet actually opted
	// in: an all-mesh table with a constant "mesh" column is noise, so the
	// header and every row grow the cell together only once some row carries
	// a non-mesh assertion.
	showTrust := false
	for _, v := range views {
		if !v.Local && v.Trust != "" && v.Trust != "mesh" {
			showTrust = true
			break
		}
	}
	// The mesh column follows the same "only when it says something" rule as
	// trust: a fleet that never advertises relay services, dial addrs, or a
	// gossip-learned row pays nothing for it.
	showMesh := false
	for _, v := range views {
		if !v.Local && (v.Relay != nil || len(v.Addrs) > 0 || v.LearnedVia != "") {
			showMesh = true
			break
		}
	}
	const meshW = 12
	meshCell := func(v nodeStatusView) string {
		if v.Local {
			return cell("—", meshW)
		}
		var parts []string
		if v.Relay != nil {
			if v.Relay.Rendezvous {
				parts = append(parts, "rv")
			}
			if v.Relay.Transit {
				parts = append(parts, "tx")
			}
		}
		if n := len(v.Addrs); n > 0 {
			parts = append(parts, fmt.Sprintf("a%d", n))
		}
		if v.LearnedVia != "" {
			parts = append(parts, "via:"+v.LearnedVia)
		}
		return cell(cliui.Truncate(strings.Join(parts, " "), meshW, true), meshW)
	}
	trustCell := func(v nodeStatusView) string {
		if v.Local {
			return cell("—", trustW)
		}
		tier := v.Trust
		if tier == "" {
			tier = "mesh"
		}
		return cell(tier, trustW)
	}
	header := []string{
		cell(i18n.T(loc, "cli.col.node"), nameW),
		cell(i18n.T(loc, "cli.col.kind"), kindW),
		cell(i18n.T(loc, "cli.col.where"), whereW),
		cell(i18n.T(loc, "cli.col.state"), stateW),
		cell(i18n.T(loc, "cli.col.chip"), chipW),
	}
	if showTrust {
		header = append(header, cell(i18n.T(loc, "cli.col.trust"), trustW))
	}
	if showMesh {
		header = append(header, cell(i18n.T(loc, "cli.col.mesh"), meshW))
	}
	header = append(header, cell(i18n.T(loc, "cli.col.fp"), 17), i18n.T(loc, "cli.col.seen"))
	fmt.Println(listHeader(header...))
	online := 0
	for _, view := range views {
		n := view.Node
		if view.Running {
			online++
		}
		where := "remote"
		if view.Local {
			where = "local"
		}
		cells := []string{
			cell(n.ID, nameW),
			cell(n.NodeKind, kindW),
			cell(where, whereW),
			styledCell(nodeStateWord(view), stateW, nodeStateTint(view)),
			cell(n.Chip, chipW),
		}
		if showTrust {
			cells = append(cells, trustCell(view))
		}
		if showMesh {
			cells = append(cells, meshCell(view))
		}
		cells = append(cells, nodeFP(n), humanAge(loc, n.LastSeen))
		fmt.Println(row(cells...))
		if abilities := n.Abilities(); len(abilities) > 0 {
			// Clipped, not padded: the ability list is a detail row under its
			// node, and padding it would trail invisible whitespace into every
			// copy-paste of a listing. The "+N" tail names what the clip hid —
			// a bare ellipsis reads like the line itself broke.
			fmt.Println("  " + p.Muted(truncateListCount(abilities, listWidth()-2, p.Unicode())))
		}
	}
	fmt.Println(p.Muted(i18n.Tf(loc, "cli.status.summary",
		"total", strconv.Itoa(len(views)), "online", strconv.Itoa(online))))

	// The table lists the directory; the question a reader actually brings is
	// "is THIS node up?". Say so outright — an empty or offline local row is
	// otherwise indistinguishable from a healthy listing at a glance. Skipped
	// under --running: filtering already answers it by omission.
	if !*runningOnly {
		hasLocal, localRunning := false, false
		for _, v := range views {
			if v.Local {
				hasLocal, localRunning = true, v.Running
			}
		}
		switch {
		case !hasLocal:
			fmt.Println(p.Muted(i18n.T(loc, "cli.status.notRegistered")))
		case !localRunning:
			fmt.Println(p.Muted(i18n.T(loc, "cli.status.localDown")))
		}
		printMeshLineTo(os.Stdout, loc, cfg, db, views)
		printPendingTo(os.Stdout, db, cfg, loc)
		printPairWaitingTo(os.Stdout, db, loc)
	}
}

// printMeshLineTo appends the one-line mesh summary `status` owes a fleet
// listing: whether THIS node's WS listener answers (self-dialed — a
// wildcard listen_addr is probed via loopback), how many CONFIGURED peers
// are up, and whether the mesh secret exists at all. "0 peers configured"
// is information; a down listener with peers configured is the fault line
// this surfaces.
//
// The fraction is configured-peers-online / configured-peers, both sides
// from the config: a peer is online when the daemon's addr→id binding
// (peer_addrs, written at hello time) maps its configured address to an id
// the self row currently advertises as a live neighbor. Counting live
// directory rows instead — the old behavior — let an inbound-only stranger
// make a dead configured peer read as "1/1 online".
func printMeshLineTo(w io.Writer, loc i18n.Locale, cfg *config.Config, db *sql.DB, views []nodeStatusView) {
	p := pal()
	peersOnline := 0
	// The configured fallback remains useful even without a live daemon or
	// a readable address binding: report it as down until links prove it up.
	fallbackPeer, fallbackUp := relayFallbackState(cfg, nil, nil)
	if len(cfg.Network.Peers) > 0 {
		// Live ids come from the local row's link-state advertisement, which
		// the daemon refreshes on its monitor tick. A daemon that is not
		// running cannot vouch for anything: the advertisement is stale, so
		// the count degrades to 0 rather than repeating the last state.
		live := map[string]bool{}
		localRunning := false
		for _, v := range views {
			if v.Local {
				localRunning = v.Running
				for _, id := range v.Neighbors {
					live[id] = true
				}
			}
		}
		if localRunning {
			if bindings, err := ledger.PeerAddrBindings(db); err == nil {
				for _, addr := range cfg.Network.PeerAddrs() {
					if id := bindings[core.NormalizeDialAddr(addr)]; id != "" && live[id] {
						peersOnline++
					}
				}
				fallbackPeer, fallbackUp = relayFallbackState(cfg, bindings, live)
			}
		}
	}
	host, port, err := net.SplitHostPort(cfg.Network.ListenAddr)
	listenUp := false
	if err == nil {
		dial := host
		if dial == "" || dial == "0.0.0.0" || dial == "::" {
			dial = "127.0.0.1"
		}
		if conn, derr := net.DialTimeout("tcp", net.JoinHostPort(dial, port), 800*time.Millisecond); derr == nil {
			conn.Close()
			listenUp = true
		}
	}
	state := i18n.T(loc, "cli.status.mesh.down")
	if listenUp {
		state = i18n.T(loc, "cli.status.mesh.up")
	}
	secret := i18n.T(loc, "cli.status.mesh.secret.no")
	if cfg.Network.SharedSecret != "" {
		secret = i18n.T(loc, "cli.status.mesh.secret.yes")
	}
	fmt.Fprintln(w, p.Muted(i18n.Tf(loc, "cli.status.mesh",
		"listen", cfg.Network.ListenAddr, "state", state,
		"online", strconv.Itoa(peersOnline), "configured", strconv.Itoa(len(cfg.Network.Peers)),
		"secret", secret)))
	// The fallback relay gets its own line rather than a segment inside the
	// one above: it answers a different question ("when punching fails, who
	// carries it?") and is only meaningful when the operator marked a peer.
	if fallbackPeer != "" {
		relayState := i18n.T(loc, "cli.status.mesh.down")
		if fallbackUp {
			relayState = i18n.T(loc, "cli.status.mesh.up")
		}
		fmt.Fprintln(w, p.Muted(i18n.Tf(loc, "cli.status.mesh.fallback",
			"peer", fallbackPeer, "state", relayState)))
	}
}

// relayFallbackState picks the peer `status` should name for the fallback
// relay: the first configured relay that is actually linked, else the first
// configured one — the operator still wants to see WHAT the node would fall
// back to when it is not up yet. Empty means no peer carries the mark.
func relayFallbackState(cfg *config.Config, bindings map[string]string, live map[string]bool) (peer string, up bool) {
	addrs := cfg.Network.RelayFallbackAddrs()
	if len(addrs) == 0 {
		return "", false
	}
	resolve := func(addr string) string {
		if id, ok := strings.CutPrefix(addr, "punch:"); ok {
			return strings.TrimSpace(id)
		}
		return bindings[core.NormalizeDialAddr(addr)]
	}
	for _, addr := range addrs {
		if id := resolve(addr); id != "" && live[id] {
			return addr, true
		}
	}
	return addrs[0], false
}

// printPendingTo appends the LAN-discovery hint list: nodes broadcasting on
// this subnet that have not been paired yet. Each line carries the beacon's
// advertised fingerprint — the value the operator compares against the other
// machine's own `panda nodes` row before `nodes admit <id>` / `nodes add`.
// Rows whose id already sits in the directory are filtered: joined, not
// pending. Writer-scoped so the REPL can route it through commandOutput.
//
// An empty list says why when this node is the reason: a loopback node never
// hears a beacon, and a bare `panda nodes` read as "no other panda on this
// LAN" — the list and its missing cause were indistinguishable. cfg is nil
// for a REPL without a config; nothing is known then, so nothing is claimed.
func printPendingTo(w io.Writer, db *sql.DB, cfg *config.Config, loc i18n.Locale) {
	pending, err := ledger.ListPending(db, 90*time.Second)
	if err != nil {
		return
	}
	if len(pending) == 0 {
		printDiscoveryOffTo(w, cfg, loc)
		return
	}
	joined, err := ledger.Query(db, "", "")
	if err != nil {
		return
	}
	fleet := make(map[string]bool, len(joined))
	for _, v := range joined {
		fleet[v.ID] = true
	}
	p := pal()
	lines := 0
	for _, n := range pending {
		if fleet[n.ID] {
			continue
		}
		if lines == 0 {
			fmt.Fprintln(w)
			fmt.Fprintln(w, p.Muted(i18n.T(loc, "cli.nodes.pending.head")))
		}
		lines++
		fp := n.Fingerprint()
		if fp == "" {
			fp = "—"
		}
		// A signed beacon proves the fingerprint belongs to the broadcaster;
		// an unsigned (v1) one could name anybody's key next to its own
		// address, so it wears the warn mark until the hello proves more.
		sigMark := p.Success(p.MarkOK())
		if !n.Verified {
			sigMark = p.Warn(p.Glyph("⚠", "!"))
			fp = p.Warn(fp)
		}
		fmt.Fprintln(w, row(
			"  "+cell(n.ID, 24),
			cell(n.Addr, 24),
			sigMark+" "+fp,
			humanAge(loc, n.LastSeen),
		))
	}
	if lines > 0 {
		fmt.Fprintln(w, p.Muted(i18n.T(loc, "cli.nodes.pending.hint")))
	}
}

// printDiscoveryOffTo names the setting that keeps this node from hearing LAN
// beacons. Muted like the rest of the section: it is an explanation, not a
// fault — loopback is a legitimate choice — but it belongs next to the list
// it empties, where the operator is already looking.
func printDiscoveryOffTo(w io.Writer, cfg *config.Config, loc i18n.Locale) {
	if cfg == nil || cfg.Network.DiscoveryEnabled() {
		return
	}
	p := pal()
	fmt.Fprintln(w, p.Muted(i18n.Tf(loc, "cli.nodes.pending.off", "cause", cfg.Network.DiscoveryOffCause())))
}

// printPairWaitingTo appends the pairing queue to `status`.
//
// On a node with no console and no TUI — the daemon alone behind SSH — an
// inbound request had exactly one trace: a line in the daemon log. Nobody
// tails that log, so the request died unanswered while the other human waited
// out the four-minute window. `status` is the command a person runs when a
// pairing "does not work", which makes it the right place to say that someone
// is knocking right now and which command answers.
func printPairWaitingTo(w io.Writer, db *sql.DB, loc i18n.Locale) {
	if db == nil {
		return
	}
	rows, err := core.PairPending(db)
	if err != nil || len(rows) == 0 {
		return
	}
	p := pal()
	fmt.Fprintln(w, p.Warn(i18n.Tf(loc, "cli.status.pairWaiting", "n", strconv.Itoa(len(rows)))))
}

// nodeStateWord collapses the directory's two overlapping liveness fields into
// the one word a reader actually wants. `status` records what the node last
// claimed; `Running` is whether that claim is still fresh (a held identity lock
// locally, a heartbeat inside the 45s window remotely). Printing both invited
// the question the old "stopped status=online" row raised on every listing —
// which of these do I believe? — so the fresh case is "running", a stale claim
// is named "stale" instead of repeating "online", and everything else is
// "offline".
func nodeStateWord(v nodeStatusView) string {
	switch {
	case v.Running:
		return "running"
	case v.Status == "online":
		return "stale"
	default:
		return "offline"
	}
}

// nodeStateTint is the colour for nodeStateWord: green for a live node, yellow
// for a stale claim (the state a user has to act on), dim for a node that is
// honestly gone.
func nodeStateTint(v nodeStatusView) func(string) string {
	p := pal()
	switch {
	case v.Running:
		return p.Success
	case v.Status == "online":
		return p.Warn
	default:
		return p.Muted
	}
}

// truncateListCount joins items into one width-bounded line; when not all fit
// the tail names how many were dropped ("a, b, c … +4") instead of a bare
// ellipsis that reads like mid-item damage. Items are never cut mid-word —
// the line ends at the last whole item that fits alongside the count.
func truncateListCount(items []string, maxWidth int, unicode bool) string {
	ellipsis := "…"
	if !unicode {
		ellipsis = "..."
	}
	full := strings.Join(items, ", ")
	if cliui.DisplayWidth(full) <= maxWidth {
		return full
	}
	shown, used := "", 0
	for i, it := range items {
		cand := it
		if shown != "" {
			cand = shown + ", " + it
		}
		rest := len(items) - i - 1
		// The row this item would produce must leave room for its count.
		suffixW := cliui.DisplayWidth(" " + ellipsis + "+" + strconv.Itoa(rest))
		if rest == 0 {
			suffixW = 0
		}
		if cliui.DisplayWidth(cand)+suffixW <= maxWidth {
			shown, used = cand, i+1
			continue
		}
		break
	}
	rest := len(items) - used
	if shown == "" {
		return ellipsis + "+" + strconv.Itoa(rest)
	}
	return shown + " " + ellipsis + "+" + strconv.Itoa(rest)
}

// nodeFP renders the key column: a human-checked fingerprint carries a green
// ✓ suffix; a TOFU-recorded one is printed bare in warn tint — present, but
// nobody has compared it; a keyless row (node predates signed hellos) is an
// honest dash, not a missing fingerprint wearing "unverified".
func nodeFP(n ledger.Node) string {
	p := pal()
	fp := n.Fingerprint()
	switch {
	case fp == "":
		return p.Muted(cell("—", 17))
	case n.Verified():
		return cell(fp, 15) + " " + p.Success("✓")
	default:
		return p.Warn(cell(fp, 15)) + "  "
	}
}

// runNodeRemove implements `panda nodes remove <id>` — drops a stale row
// from the capability directory: a renamed machine, a peer whose identity
// changed (the pre-identity-fix rows with random suffixes), a decommissioned
// node. The self row and online nodes are refused for the same reason the
// panel refuses them: both re-register themselves, so "removing" them would
// be a no-op wearing a success message.
func runNodeRemove(args []string) {
	fs := flag.NewFlagSet("nodes remove", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) != 1 {
		fatal("usage", fmt.Errorf("panda nodes remove <id>"))
	}
	id := rest[0]

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	loc := i18n.Detect()
	if id == core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity()) {
		fatal("remove node", fmt.Errorf("%s", i18n.T(loc, "cli.nodes.self")))
	}
	nodes, err := ledger.Query(db, "", "")
	if err != nil {
		fatal("query employees", err)
	}
	for _, n := range nodes {
		if n.ID != id {
			continue
		}
		if n.Status == "online" {
			fatal("remove node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.online", "id", id)))
		}
		if _, err := ledger.Remove(db, id); err != nil {
			fatal("remove node", err)
		}
		fmt.Println(i18n.Tf(loc, "cli.nodes.removed", "id", id))
		return
	}
	fatal("remove node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.none", "id", id)))
}

// runNodePrune implements `panda nodes prune` — bulk-cleans directory rows a
// single `nodes remove` would make tedious: every row keyed by an ephemeral
// "-8hex" session id (a client seat, never a fleet member — old versions
// left one per `panda ask`/`repl` dial), plus optionally offline rows older
// than --offline-days. The self row and online nodes are refused on the
// same grounds as `nodes remove`.
func runNodePrune(args []string) {
	fs := flag.NewFlagSet("nodes prune", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	offlineDays := fs.Int("offline-days", 0, "also delete rows offline longer than this many days")
	fs.Parse(reorderFlags(fs, args))

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	loc := i18n.Detect()
	selfID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
	nodes, err := ledger.Query(db, "", "")
	if err != nil {
		fatal("query employees", err)
	}
	cutoff := time.Now().Add(-time.Duration(*offlineDays) * 24 * time.Hour).Unix()
	var ghosts, stale []string
	for _, n := range nodes {
		if n.ID == selfID || n.Status == "online" {
			continue
		}
		if ledger.SessionRowID(n.ID) {
			ghosts = append(ghosts, n.ID)
			continue
		}
		if *offlineDays > 0 && n.LastSeen > 0 && n.LastSeen < cutoff {
			stale = append(stale, n.ID)
		}
	}
	for _, id := range append(ghosts, stale...) {
		if _, err := ledger.Remove(db, id); err != nil {
			fatal("remove node", err)
		}
	}
	fmt.Println(i18n.Tf(loc, "cli.nodes.pruned",
		"sessions", strconv.Itoa(len(ghosts)), "stale", strconv.Itoa(len(stale))))
}

// runNodesVerify implements `panda nodes verify <id>` — the human half of
// TOFU. The user has compared this listing's fingerprint against the other
// machine's own `panda nodes` row (or its first-run log line) and confirms it
// is the key they expect; the stamp is what separates "a signed hello once
// claimed this" from "I checked". A node whose key later changes loses the
// stamp — see recordPeerPubKey — and must be compared and verified again.
func runNodesVerify(args []string) {
	fs := flag.NewFlagSet("nodes verify", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) != 1 {
		fatal("usage", fmt.Errorf("panda nodes verify <id>"))
	}
	id := rest[0]

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	loc := i18n.Detect()
	nodes, err := ledger.Query(db, "", "")
	if err != nil {
		fatal("query employees", err)
	}
	for _, n := range nodes {
		if n.ID != id {
			continue
		}
		fp := n.Fingerprint()
		if fp == "" {
			fatal("verify node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.verify.nokey", "id", id)))
		}
		ok, err := ledger.MarkVerified(db, id)
		if err != nil {
			fatal("verify node", err)
		}
		if !ok {
			fatal("verify node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.verify.nokey", "id", id)))
		}
		fmt.Println(i18n.Tf(loc, "cli.nodes.verify.done", "id", id, "fp", fp))
		return
	}
	fatal("verify node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.none", "id", id)))
}

type nodeStatusView struct {
	ledger.Node
	Local   bool `json:"local"`
	Running bool `json:"running"`
}

// runQueue implements `panda queue [--state s] [--project p] [--watch]` —
// the task board, newest activity first (the web listTasks semantics);
// --watch switches to the in-place refreshing live board. `panda queue clear`
// (with --yes to skip the prompt) empties the board.
func runQueue(args []string) {
	fs := flag.NewFlagSet("queue", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	state := fs.String("state", "", "filter by state (empty = all)")
	project := fs.String("project", "", "filter by project (empty = all)")
	watch := fs.Bool("watch", false, "live view: redraw in place until Ctrl-C")
	yes := fs.Bool("yes", false, "with `clear`: skip the confirmation prompt")
	fs.Parse(reorderFlags(fs, args))

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}

	// `panda queue clear` — the one-shot board wipe. Checked before the state
	// validation so `clear` is never mistaken for a state filter.
	if fs.NArg() > 0 && fs.Arg(0) == "clear" {
		runQueueClear(cfg, *yes, *configPath)
		return
	}
	// A verb the board does not have used to be ignored: `panda queue helpp`
	// printed the board and exited 0, which reads as "your filter applied".
	rejectExtraArgs(fs, "usage: panda queue [--state s] [--project p] [--watch] | panda queue clear [--yes]")

	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	// A mistyped state used to come back as "queue is empty", which reads as
	// "you have no tasks" rather than "that is not a state" — the one wrong
	// answer a filter can give. Name the vocabulary instead.
	if *state != "" && !core.IsTaskState(*state) {
		fatalMsg(i18n.Tf(i18n.Detect(), "cli.queue.badState",
			"state", *state, "valid", strings.Join(core.TaskStates(), ", ")))
	}

	if *watch {
		watchQueue(context.Background(), cfg, store, *state, *project)
		return
	}

	// The listing is capped at the recent-activity window — the board renders
	// the working set, and an uncapped history read is what made this view
	// slow on long-lived daemons.
	const queueListCap = 500
	tasks, err := store.ListRecentByState(context.Background(), *state, queueListCap)
	if err != nil {
		fatal("list tasks", err)
	}
	var filtered []core.Task
	for _, t := range tasks {
		if *project == "" || t.Project == *project {
			filtered = append(filtered, t)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].UpdatedAt > filtered[j].UpdatedAt })
	loc := i18n.Detect()
	if len(tasks) == queueListCap && !jsonOutput {
		fmt.Fprintln(os.Stderr, i18n.Tf(loc, "cli.queue.truncated", "n", strconv.Itoa(queueListCap)))
	}

	// Queued/submitted rows plus no live consumer is the silent-stall shape:
	// the listing is truthful, but without the hint it reads as "work in
	// progress" when nothing will ever pick it up. Checked before the output
	// split so --json callers get the advisory on stderr too.
	for _, t := range filtered {
		if t.State == core.StateQueued || t.State == core.StateSubmitted {
			if !queueConsumerAlive(cfg) {
				warnNoConsumerStderr(loc)
			}
			break
		}
	}
	if jsonOutput {
		out := make([]taskJSON, 0, len(filtered))
		for _, t := range filtered {
			out = append(out, taskToJSON(t))
		}
		emitJSON(out)
		return
	}
	if len(filtered) == 0 {
		fmt.Println(i18n.T(loc, "cli.queue.none"))
		return
	}
	printTaskTable(loc, filtered, taskRefsFor(context.Background(), store, filtered), store)
}

// dispState is the display state a task row should show: mostly t.State, but
// a dispatched row whose delivery sits parked in the task outbox is "waiting
// for the peer's link", not running — without the distinction a dead link
// reads on the board as work in flight.
func dispState(ctx context.Context, store *core.TaskStore, loc i18n.Locale, t core.Task) string {
	if t.State == core.StateDispatched && store != nil && store.TaskOutboxPending(ctx, t.TaskID) {
		return i18n.T(loc, "cli.task.state.wait_link")
	}
	return t.State
}

// runQueueClear implements `panda queue clear [--yes]` — the board's "clear
// queue": cancel everything still moving, then delete every task row.
//
// Cancels travel through the ask engine when one can be built (same contract
// as `panda cancel`: a remote executor only stops when the task_cancel reaches
// it over the bus), but a missing engine degrades to the local row update
// rather than failing — clearing a board of finished tasks needs no engine.
// The wipe itself always confirms first on a TTY unless --yes is given.
func runQueueClear(cfg *config.Config, yes bool, configPath string) {
	loc := i18n.Detect()
	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	n, err := store.CountByState(context.Background(), "")
	if err != nil {
		fatal("count tasks", err)
	}
	if n == 0 {
		fmt.Println(i18n.T(loc, "cli.queue.clear.empty"))
		return
	}

	if !yes {
		if !stdinIsTTY() {
			fail(2, "panda queue clear: pass --yes to clear non-interactively")
		}
		fmt.Print(i18n.Tf(loc, "cli.queue.clear.confirm", "n", strconv.Itoa(n)))
		var ans string
		if _, err := fmt.Scanln(&ans); err != nil && ans == "" {
			return // empty line = the default "no"
		}
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans != "y" && ans != "yes" {
			return
		}
	}

	// Best-effort engine cancel for the tasks still moving, so a remote
	// executor is told to stop instead of burning its lease on deleted work.
	engine, err := askengine.New(context.Background(), cfg, askengine.Options{
		CardPath:   defaultCardPath(),
		ConfigPath: configPath,
	})
	if err == nil {
		defer engine.Close()
		// Only the active set can still be executing — the settled archive
		// has nothing to cancel.
		if active, lerr := store.ListActive(context.Background()); lerr == nil {
			for _, t := range active {
				_, _ = engine.CancelTask(context.Background(), t.TaskID)
			}
		}
	} else {
		fmt.Println(pal().Muted(i18n.T(loc, "cli.queue.clear.noEngine")))
	}

	cancelled, deleted, err := store.ClearQueue(context.Background())
	if err != nil {
		fatal("clear queue", err)
	}
	if jsonOutput {
		emitJSON(map[string]int{"cancelled": cancelled, "deleted": deleted})
		return
	}
	fmt.Println(i18n.Tf(loc, "cli.queue.clear.done",
		"c", strconv.Itoa(cancelled), "d", strconv.Itoa(deleted)))
}

// queueListLimit caps the one-shot listing. A queue accumulates: this store had
// several hundred rows, and printing all of them scrolls the ones a user came to
// see off the top of the terminal. The newest page plus a line saying what was
// held back is the answer to "what is my queue doing"; --state / --project (or
// --json) is the answer to "show me everything".
const queueListLimit = 25

// printTaskTable renders the task board as an aligned table: a short id (the
// prefix `panda task`, `approve` and `cancel` all accept), a tinted state, the
// priority, the owning node and as much title as the terminal has room for.
// `panda queue --watch` renders the same rows through the same helpers, so the
// live board and the one-shot listing cannot drift apart.
func printTaskTable(loc i18n.Locale, tasks []core.Task, refs map[string]string, store *core.TaskStore) {
	printTaskTableTo(os.Stdout, loc, tasks, refs, store)
}

func printTaskTableTo(out io.Writer, loc i18n.Locale, tasks []core.Task, refs map[string]string, store *core.TaskStore) {
	p := pal()
	shown := tasks
	if len(shown) > queueListLimit {
		shown = shown[:queueListLimit]
	}
	cols := planTaskTableRefs(loc, shown, listWidth(), refs)

	_, _ = fmt.Fprintln(out, taskTableHeader(loc, cols))
	ctx := context.Background()
	for _, t := range shown {
		_, _ = fmt.Fprintln(out, taskTableRowState(t, cols, dispState(ctx, store, loc, t)))
	}
	if hidden := len(tasks) - len(shown); hidden > 0 {
		_, _ = fmt.Fprintln(out, p.Muted(i18n.Tf(loc, "cli.queue.more", "n", strconv.Itoa(hidden))))
	}
	_, _ = fmt.Fprintln(out, p.Muted(i18n.Tf(loc, "cli.queue.summary",
		"shown", strconv.Itoa(len(shown)), "total", strconv.Itoa(len(tasks))))+
		p.Separator()+stateTally(tasks))
}

// taskTableCols is the column plan for a task listing: fixed budgets for the
// id, state and priority (their vocabularies are bounded), a node column sized
// to the widest owner actually present, and the title taking whatever the
// terminal has left. Shared by the one-shot listing and the watch board.
//
// refs carries each row's shortest-unique prefix (see taskref.go): the width
// of the id column follows the longest ref actually shown, so a listing of
// same-second tasks widens instead of printing indistinguishable rows.
type taskTableCols struct {
	id, state, prio, node, ws, title int
	refs                             map[string]string
}

func planTaskTableRefs(loc i18n.Locale, tasks []core.Task, width int, refs map[string]string) taskTableCols {
	c := taskTableCols{id: 10, state: 10, prio: 8, refs: refs}
	c.node = cliui.DisplayWidth(i18n.T(loc, "cli.col.node"))
	c.ws = cliui.DisplayWidth(i18n.T(loc, "cli.col.workspace"))
	for _, t := range tasks {
		c.node = max(c.node, cliui.DisplayWidth(shortNode(t.OwnerNode)))
		c.id = max(c.id, cliui.DisplayWidth(refOr(refs, t.TaskID)))
		c.ws = max(c.ws, cliui.DisplayWidth(elidePath(taskWorkspace(t), taskWorkspaceCap)))
	}
	c.node = min(c.node, 26)
	c.id = min(c.id, taskRefCeil)
	c.ws = min(c.ws, taskWorkspaceCap)
	c.title = max(20, width-(c.id+c.state+c.prio+c.node+c.ws+5))
	return c
}

// taskWorkspaceCap bounds the workspace column: paths are long, the board is
// for locating — the tail of the path is what identifies the directory, and
// the full path lives in `task show`.
const taskWorkspaceCap = 30

// taskWorkspace is the workspace a row should show: the directory the run
// actually used, or the submitter's pin before a run has derived one.
func taskWorkspace(t core.Task) string {
	if t.ExecWorkDir != "" {
		return t.ExecWorkDir
	}
	return t.WorkDir
}

// elidePath shortens a path to fit w columns, keeping its tail — the part
// that names the directory — with a leading "…/" marking the cut.
func elidePath(p string, w int) string {
	if p == "" {
		return ""
	}
	if cliui.DisplayWidth(p) <= w {
		return p
	}
	runes := []rune(p)
	// Keep the tail; reserve 2 columns for the "…/" marker.
	keep := w - 2
	if keep < 1 {
		keep = 1
	}
	start := len(runes) - keep
	if start < 0 {
		start = 0
	}
	// Cut at a separator when one is nearby so the tail reads as path
	// segments, not a byte soup.
	tail := string(runes[start:])
	if i := strings.IndexByte(tail, '/'); i > 0 && i < len(tail)/2 {
		tail = tail[i:]
	}
	return "…" + tail
}

// taskTableHeader is the dimmed column-name row.
func taskTableHeader(loc i18n.Locale, c taskTableCols) string {
	return listHeader(
		cell(i18n.T(loc, "cli.col.id"), c.id),
		cell(i18n.T(loc, "cli.col.state"), c.state),
		cell(i18n.T(loc, "cli.col.priority"), c.prio),
		cell(i18n.T(loc, "cli.col.node"), c.node),
		cell(i18n.T(loc, "cli.col.workspace"), c.ws),
		i18n.T(loc, "cli.col.title"),
	)
}

// taskTableRowState renders the row with a display state in place of the
// stored one — used for the "waiting for link" sub-state, which is not a
// real state (the row is dispatched; its delivery is parked in the outbox)
// but is the honest thing to show where a state column claims liveness.
func taskTableRowState(t core.Task, c taskTableCols, state string) string {
	ws := elidePath(taskWorkspace(t), c.ws)
	if ws == "" {
		ws = "-"
	}
	// Parallel-mode marker: how the row relates to the shared tree — the
	// same glyphs the web kanban uses, so the two boards read alike. ⧉ is a
	// private copy that merges back, ◫ a scoped claim inside the tree.
	title := t.Title
	switch {
	case t.Isolate:
		title = "⧉ " + title
	case len(t.ScopePaths) > 0:
		title = "◫ " + title
	}
	return row(
		cell(refOr(c.refs, t.TaskID), c.id),
		stateCell(state, c.state),
		cell(priorityName(t.Priority), c.prio),
		cell(shortNode(t.OwnerNode), c.node),
		cell(ws, c.ws),
		cell(title, c.title),
	)
}

// stateTally counts the listing by state, busiest first, so the summary line
// answers "how much of this is still moving" without the reader tallying rows.
func stateTally(tasks []core.Task) string {
	counts := map[string]int{}
	for _, t := range tasks {
		counts[t.State]++
	}
	parts := make([]string, 0, len(counts))
	for _, st := range core.TaskStates() { // lifecycle order, not map order
		if n := counts[st]; n > 0 {
			parts = append(parts, colorState(st)+" "+strconv.Itoa(n))
		}
	}
	return strings.Join(parts, "  ")
}

// shortNode trims the runtime suffix off an owner id ("mac-2a08d48f" → "mac").
// The suffix distinguishes two daemons on one host, which matters to the router
// and to nobody reading a queue; it cost 9 columns of every row.
func shortNode(id string) string {
	if id == "" {
		return "-"
	}
	if i := strings.LastIndexByte(id, '-'); i > 0 && len(id)-i == 9 {
		if _, err := strconv.ParseUint(id[i+1:], 16, 64); err == nil {
			return id[:i]
		}
	}
	return id
}

// runCancel implements `panda cancel <id>` — cancels a task and its subtree.
func runCancel(args []string) {
	fs := flag.NewFlagSet("cancel", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	id := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if id == "" {
		fail(2, "usage: panda cancel [--config PATH] <task-id>")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	// The cancel must travel through the scheduler core: a delegated task's
	// executor only stops when a task_cancel reaches it over the bus, and the
	// store alone never sends one. The engine dials the configured peers (the
	// executor among them) and CancelTree fans the cancel out through them.
	// The card is what makes the engine build that core at all.
	engine, err := askengine.New(context.Background(), cfg, askengine.Options{
		CardPath:   defaultCardPath(),
		ConfigPath: *configPath,
	})
	if err != nil {
		fatal("ask engine", err)
	}
	defer engine.Close()

	id = resolveTaskRef(engine.TaskStore(), id)
	ids, err := engine.CancelTask(context.Background(), id)
	if err != nil {
		fatal("cancel", err)
	}
	if jsonOutput {
		emitJSON(map[string]any{"cancelled": ids})
		return
	}
	fmt.Println(i18n.Tf(i18n.Detect(), "cli.cancel.done", "n", fmt.Sprint(len(ids))))
}

// parkedQuestion reads a parked task's question payload: the plain text and,
// when the agent offered choices, the ClarifySpec JSON. ok is false for a row
// that is not parked on a question.
func parkedQuestion(store *core.TaskStore, id string) (bus.TaskResultPayload, bool) {
	task, err := store.Get(context.Background(), id)
	if err != nil || task.ResultJSON == "" {
		return bus.TaskResultPayload{}, false
	}
	var payload bus.TaskResultPayload
	if json.Unmarshal([]byte(task.ResultJSON), &payload) != nil {
		return bus.TaskResultPayload{}, false
	}
	if strings.TrimSpace(payload.Question) == "" {
		return bus.TaskResultPayload{}, false
	}
	return payload, true
}

// runApprove implements `panda approve <id>` — accepts completed reviewed work
// or resumes a task that parked before execution. -m/--answer carries the
// reply to an agent's clarification question (PANDA_QUESTION park): the text
// travels on task_resume and is folded into the re-run's intent.
func runApprove(args []string) {
	fs := flag.NewFlagSet("approve", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	answer := fs.String("m", "", "answer to a parked clarification question")
	fs.StringVar(answer, "answer", "", "answer to a parked clarification question")
	fs.Parse(reorderFlags(fs, args))
	id := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if id == "" {
		fail(2, "usage: panda approve [--config PATH] [-m ANSWER] <task-id>")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	id = resolveTaskRef(store, id)
	disposition, err := store.ApprovalDisposition(context.Background(), id)
	if err != nil {
		fatal("approval disposition", err)
	}
	if disposition == core.ApprovalNeedsChangedInput {
		fatal("approve", core.ErrApprovalNeedsChangedInput)
	}
	// A resume without -m used to re-run the agent with no answer at all — the
	// task parks again on the same question. Read the parked question from the
	// row and ask it here: bounded options when the agent offered them, one
	// free-text line otherwise. A non-interactive stdin leaves the answer
	// empty, which is the old behaviour and still resumes.
	if strings.TrimSpace(*answer) == "" && disposition == core.ApprovalResumeExecution {
		if parked, ok := parkedQuestion(store, id); ok {
			loc := i18n.Detect()
			var spec *entry.ClarifySpec
			if strings.TrimSpace(parked.QuestionSpec) != "" {
				var s entry.ClarifySpec
				if json.Unmarshal([]byte(parked.QuestionSpec), &s) == nil {
					spec = &s
				}
			}
			if spec != nil {
				if answers, answered := promptClarifyCLI(*spec, loc); answered {
					*answer = entry.ClarifyAnswerText(spec, answers)
				}
			} else if stdinIsTTY() {
				fmt.Println(pal().Heading(i18n.T(loc, "cli.ask.question")) + " " + parked.Question)
				fmt.Print("> ")
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				*answer = strings.TrimSpace(line)
			}
		}
	}
	// A question park cannot be resumed without an answer: the agent would
	// re-ask and the round is wasted. Non-interactive callers get told to pass
	// -m instead of silently re-parking.
	if disposition == core.ApprovalResumeExecution && strings.TrimSpace(*answer) == "" {
		if _, parked := parkedQuestion(store, id); parked {
			fatal("approve", errors.New("this task is waiting on an answer — pass -m \"<answer>\" or run interactively"))
		}
	}

	// The engine carries the approval through the scheduler core: for an
	// AcceptWork park its ResumeApproved also mirrors the decision to the
	// sibling copy parked on the other node (forwardAcceptDownstream), which
	// a store-only approve cannot do. Only an AcceptWork approve whose engine
	// cannot be built degrades to the local row update — the peer's own human
	// can still approve its copy.
	engine, eerr := askengine.New(context.Background(), cfg, askengine.Options{
		CardPath:   defaultCardPath(),
		ConfigPath: *configPath,
	})
	if eerr != nil && disposition != core.ApprovalAcceptWork {
		fatal("ask engine", eerr)
	}
	var out *askengine.Result
	switch {
	case eerr == nil:
		defer engine.Close()
		out = engine.ResumeApproved(context.Background(), id, "", askengine.StreamCallbacks{}, *answer)
	default:
		if err := store.Approve(context.Background(), id); err != nil {
			fatal("approve", err)
		}
		final, err := store.Get(context.Background(), id)
		if err != nil {
			fatal("get task", err)
		}
		result := bus.TaskResultPayload{OK: true}
		if final.ResultJSON != "" {
			_ = json.Unmarshal([]byte(final.ResultJSON), &result)
		}
		out = &askengine.Result{
			Kind:      "task",
			TaskID:    final.TaskID,
			TaskTitle: final.Title,
			TaskState: final.State,
			OK:        result.OK,
			Stdout:    result.Stdout,
			Stderr:    result.Stderr,
			ExitCode:  result.ExitCode,
			Agent:     result.Agent,
			Model:     result.Model,
			Injected:  result.Injected,
			Executor:  result.Executor,
		}
	}
	// A successful AcceptWork approve is a success whatever the stored result
	// says: the result describes why the task parked (drift text, a notify
	// payload, a failed-looking run the human chose to accept), not whether
	// the approve action worked. Exit 0 and surface the text as a note.
	approved := disposition == core.ApprovalAcceptWork
	if jsonOutput {
		emitJSON(resultToJSON(out))
		if !out.OK && !out.Deferred && !approved {
			os.Exit(1)
		}
		return
	}
	reportNote := i18n.Tf(i18n.Detect(), "repl.ask.task", "id", out.TaskID, "state", out.TaskState)
	if out.Agent != "" || out.Executor != "" {
		execNote := out.Agent
		if out.Model != "" {
			execNote += fmt.Sprintf(" (%s)", out.Model)
		}
		if out.Injected {
			execNote += " · " + i18n.T(i18n.Detect(), "tui.task.injected")
		}
		if out.Executor != "" {
			if execNote != "" {
				execNote += " @ "
			}
			execNote += out.Executor
		}
		reportNote += " · " + i18n.Tf(i18n.Detect(), "tui.task.execBy", "exec", execNote)
	}
	if out.RouteFallback != "" {
		reportNote += " · " + i18n.Tf(i18n.Detect(), "cli.task.route_fallback", "peer", out.RouteFallback)
	}
	fmt.Println(pal().Muted(reportNote))
	if out.Deferred {
		// Approval parked for the executor's next link — a custody receipt,
		// not a failure. Print what it is and exit clean.
		if s := strings.TrimSpace(out.Stdout); s != "" {
			fmt.Println(pal().Muted(s))
		}
		return
	}
	if !out.OK {
		if approved {
			if s := strings.TrimSpace(out.Stderr); s != "" {
				fmt.Fprintln(os.Stderr, s)
			}
			return
		}
		failf(1, "exit %d: %s\n", out.ExitCode, out.Stderr)
	}
	if stdout := strings.TrimRight(out.Stdout, "\n"); stdout != "" {
		fmt.Println(renderCliMd(stdout))
	}
}

// runReject implements `panda reject <id> [--reason s]` — rejects a reviewed
// task (review -> failed). Kernel-form replacement for the web panel's reject.
// The reject must travel through the scheduler core like `panda cancel` does:
// a delegated task's executor also parks a review copy, and only a task_cancel
// over the bus takes it out — a local store write would leave that copy
// approvable, running work the origin explicitly denied.
func runReject(args []string) {
	fs := flag.NewFlagSet("reject", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	reason := fs.String("reason", "", "rejection reason")
	fs.Parse(reorderFlags(fs, args))
	id := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if id == "" {
		fail(2, "usage: panda reject [--config PATH] [--reason s] <task-id>")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	engine, err := askengine.New(context.Background(), cfg, askengine.Options{
		CardPath:   defaultCardPath(),
		ConfigPath: *configPath,
	})
	if err != nil {
		fatal("ask engine", err)
	}
	defer engine.Close()

	id = resolveTaskRef(engine.TaskStore(), id)
	if err := engine.RejectTask(context.Background(), id, *reason); err != nil {
		fatal("reject", err)
	}
	if jsonOutput {
		emitJSON(map[string]string{"id": id, "status": "rejected"})
		return
	}
	fmt.Println(i18n.Tf(i18n.Detect(), "cli.reject.done", "id", id))
}

// runLogs implements `panda logs <id>` — the event timeline only.
func runLogs(args []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	full := fs.Bool("full", false, "print raw event payloads without terminal truncation")
	fs.Parse(reorderFlags(fs, args))
	id := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if id == "" {
		fail(2, "usage: panda logs [--config PATH] <task-id>")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	id = resolveTaskRef(store, id)
	events, err := store.Events(context.Background(), id)
	if err != nil {
		fatal("load events", err)
	}
	if jsonOutput {
		emitJSON(events)
		return
	}
	if len(events) == 0 {
		fmt.Println(i18n.Tf(i18n.Detect(), "cli.logs.none", "id", id))
		return
	}
	printEventTimelineFull(events, "", *full)
}

// orDash renders an empty string as "-" for aligned fields.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ts renders a Unix-seconds timestamp as RFC3339, or "-" if zero.
func ts(unix int64) string {
	if unix == 0 {
		return "-"
	}
	return time.Unix(unix, 0).Format(time.RFC3339)
}

// runAudit implements `panda audit [entries|verify]` — the hash-chained
// trail. Bare `panda audit` keeps its historical verify semantics; `entries`
// prints the rows (optionally one task's event timeline), `verify` checks the
// chain of either the global audit_log or one task's events.
func runAudit(args []string) {
	// The verb is the first bare word — flags may precede it
	// (`panda audit -task <id> entries`), so scan flag-aware rather than
	// trusting args[0]: a value flag's payload must never read as the verb.
	verb := "verify"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if !strings.Contains(a, "=") && (strings.TrimLeft(a, "-") == "task" || strings.TrimLeft(a, "-") == "config") {
				i++ // the flag's value is not the verb
			}
			continue
		}
		if a == "entries" || a == "verify" {
			verb = a
			args = append(append([]string{}, args[:i]...), args[i+1:]...)
		}
		break
	}

	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	taskID := fs.String("task", "", "scope the operation to one task (entries: its events; verify: its event chain)")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda audit [verify|entries] [--task ID]")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	if verb == "entries" {
		runAuditEntries(db, store, *taskID)
		return
	}

	if *taskID != "" {
		if err := store.VerifyTaskEventChain(context.Background(), *taskID); err != nil {
			failf(1, "panda: task event chain broken: %v\n", err)
		}
		events, err := store.Events(context.Background(), *taskID)
		if err != nil {
			fatal("load events", err)
		}
		signed := 0
		for _, e := range events {
			if e.Sig != "" {
				signed++
			}
		}
		if jsonOutput {
			emitJSON(map[string]any{"scope": "task", "id": *taskID, "chain": "ok",
				"events": len(events), "signed": signed})
			return
		}
		fmt.Printf("task %s event chain: OK (%d events, %d signed)\n", *taskID, len(events), signed)
		return
	}

	audit := verifyAudit(db)
	if err := audit.VerifyChain(context.Background()); err != nil {
		failf(1, "panda: audit chain broken: %v\n", err)
	}
	if jsonOutput {
		emitJSON(map[string]string{"scope": "global", "chain": "ok"})
		return
	}
	fmt.Println("audit chain: OK")
}

// runAuditEntries prints audit trail rows — the global audit_log, or one
// task's event timeline with --task.
func runAuditEntries(db *sql.DB, store *core.TaskStore, taskID string) {
	if taskID != "" {
		events, err := store.Events(context.Background(), taskID)
		if err != nil {
			fatal("load events", err)
		}
		if jsonOutput {
			emitJSON(events)
			return
		}
		if len(events) == 0 {
			fmt.Println(i18n.Tf(i18n.Detect(), "cli.logs.none", "id", taskID))
			return
		}
		for _, e := range events {
			fmt.Printf("%s  %-10s %s\n", ts(e.TS), e.Type, e.DataJSON)
		}
		return
	}

	rows, err := security.NewAudit(db).Entries(context.Background())
	if err != nil {
		fatal("load audit entries", err)
	}
	if jsonOutput {
		emitJSON(rows)
		return
	}
	if len(rows) == 0 {
		fmt.Println(i18n.T(i18n.Detect(), "cli.audit.none"))
		return
	}
	for _, r := range rows {
		fmt.Printf("%-20s %-24s %-16s %-12s %-8s %s\n", ts(r.TS), r.Who, r.What, r.Target, r.Result, r.Detail)
	}
}

// runMetrics implements `panda metrics [--csv|--runtime]` — delegation
// metrics, or this process's runtime stats for live-load inspection.
func runMetrics(args []string) {
	fs := flag.NewFlagSet("metrics", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	// Opt-in, as `panda help` has always documented it ("metrics [--csv]").
	// The default was true, which made the human table below dead code — plain
	// `panda metrics` answered "how is delegation going" with a spreadsheet.
	asCSV := fs.Bool("csv", false, "output the full history as CSV")
	// --runtime reports THIS process's Go runtime — goroutines, heap, GC
	// pressure. Note it measures the `panda metrics` invocation itself, not
	// the daemon (a separate process); for the daemon's numbers run it via
	// the daemon host's own shell or check the panel's /api/self.
	runtimeStats := fs.Bool("runtime", false, "print this process's runtime stats (goroutines, heap, GC)")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda metrics [--csv] [--runtime]")

	if *runtimeStats {
		if jsonOutput {
			emitJSON(snapshotRuntimeStats(*configPath))
		} else {
			printRuntimeStats(os.Stdout, *configPath)
		}
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, store, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	metrics, err := store.ListDelegationMetrics(context.Background())
	if err != nil {
		fatal("list metrics", err)
	}
	if len(metrics) == 0 {
		if jsonOutput {
			emitJSON([]struct{}{})
			return
		}
		fmt.Println(i18n.T(i18n.Detect(), "cli.metrics.none"))
		return
	}

	if jsonOutput {
		emitJSON(metrics)
		return
	}

	if *asCSV {
		w := csv.NewWriter(os.Stdout)
		_ = w.Write([]string{"id", "task_id", "delegator", "executor", "abilities", "success", "latency_ms", "tokens", "cost", "created_at"})
		for _, m := range metrics {
			abilities := ""
			if m.AbilitiesJSON != "" {
				var parsed []string
				if err := json.Unmarshal([]byte(m.AbilitiesJSON), &parsed); err == nil {
					abilities = strings.Join(parsed, ";")
				} else {
					abilities = m.AbilitiesJSON
				}
			}
			tokens := ""
			if m.Tokens.Valid {
				tokens = strconv.FormatInt(m.Tokens.Int64, 10)
			}
			cost := ""
			if m.Cost.Valid {
				cost = strconv.FormatFloat(m.Cost.Float64, 'f', 6, 64)
			}
			_ = w.Write([]string{
				strconv.FormatInt(m.ID, 10),
				m.TaskID,
				m.Delegator,
				m.Executor,
				abilities,
				strconv.FormatBool(m.Success),
				strconv.FormatInt(m.LatencyMs, 10),
				tokens,
				cost,
				ts(m.CreatedAt),
			})
		}
		w.Flush()
		if err := w.Error(); err != nil {
			fatal("write csv", err)
		}
		return
	}

	printMetricsTableTo(os.Stdout, i18n.Detect(), metrics)
}

// runtimeStatsSnapshot gathers the numbers `panda metrics --runtime` prints —
// shared with the --json path so both forms answer the same question.
type runtimeStatsSnapshot struct {
	Daemon    string `json:"daemon"`
	ProcStats struct {
		Goroutines int    `json:"goroutines"`
		HeapAlloc  uint64 `json:"heap_alloc_bytes"`
		HeapSys    uint64 `json:"heap_sys_bytes"`
		NumGC      uint32 `json:"gc_cycles"`
	} `json:"process"`
}

func snapshotRuntimeStats(configPath string) runtimeStatsSnapshot {
	var snap runtimeStatsSnapshot
	cfg, err := config.Load(configPath)
	if err == nil {
		pidPath := filepath.Join(filepath.Dir(cfg.Storage.DBPath), "daemon.pid")
		if data, err := os.ReadFile(pidPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				if detail, ok := daemonProcStats(pid); ok {
					snap.Daemon = fmt.Sprintf("pid %d — %s", pid, detail)
				} else {
					snap.Daemon = fmt.Sprintf("pid %d not alive (stale daemon.pid)", pid)
				}
			}
		}
	}
	if snap.Daemon == "" {
		snap.Daemon = "no daemon.pid next to the database (not running)"
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	snap.ProcStats.Goroutines = runtime.NumGoroutine()
	snap.ProcStats.HeapAlloc = m.HeapAlloc
	snap.ProcStats.HeapSys = m.HeapSys
	snap.ProcStats.NumGC = m.NumGC
	return snap
}

// printRuntimeStats is `panda metrics --runtime`: the load numbers of the
// long-running processes on this host. The daemon's RSS/CPU come through its
// pid file + ps (daemonProcStats); this CLI's own Go runtime is printed too —
// labelled, since a newborn `panda metrics` process says little on its own
// but keeps the flag useful where no daemon runs.
func printRuntimeStats(w io.Writer, configPath string) {
	snap := snapshotRuntimeStats(configPath)
	fmt.Fprintf(w, "daemon: %s\n", snap.Daemon)
	fmt.Fprintf(w, "this process: goroutines=%d heap_alloc=%.1fMiB heap_sys=%.1fMiB gc_cycles=%d\n",
		snap.ProcStats.Goroutines,
		float64(snap.ProcStats.HeapAlloc)/1048576,
		float64(snap.ProcStats.HeapSys)/1048576,
		snap.ProcStats.NumGC)
}

// metricsListLimit caps the human listing at one screen of recent delegations.
// The summary line above it is computed over every row, so capping the table
// costs detail, not truth; --csv still prints the whole history.
const metricsListLimit = 20

// printMetricsTableTo renders delegation metrics to w as a summary plus the
// most recent rows. The summary is the part that answers the question the
// command is asked — is delegation working, and how fast — so it leads, and
// the rows are the evidence under it. The REPL (and the TUI exec pump behind
// it) renders the same table into its transcript through this writer form.
func printMetricsTableTo(w io.Writer, loc i18n.Locale, metrics []core.DelegationMetric) {
	p := pal()
	fmt.Fprintln(w, p.Muted(metricsSummary(loc, metrics)))

	shown := metrics
	if len(shown) > metricsListLimit {
		shown = shown[:metricsListLimit]
	}
	routeW := cliui.DisplayWidth(i18n.T(loc, "cli.col.route"))
	for _, m := range shown {
		routeW = max(routeW, cliui.DisplayWidth(metricRoute(m)))
	}
	routeW = min(routeW, max(24, listWidth()-42))
	const whenW, okW, latW, tokW = 16, 4, 9, 8

	fmt.Fprintln(w, listHeader(
		cell(i18n.T(loc, "cli.col.when"), whenW),
		cell(i18n.T(loc, "cli.col.route"), routeW),
		cell(i18n.T(loc, "cli.col.ok"), okW),
		cell(i18n.T(loc, "cli.col.latency"), latW),
		i18n.T(loc, "cli.col.tokens"),
	))
	for _, m := range shown {
		mark, tint := p.MarkOK(), p.Success
		if !m.Success {
			mark, tint = p.MarkFail(), p.Danger
		}
		tokens := "-"
		if m.Tokens.Valid {
			tokens = cliui.HumanCount(m.Tokens.Int64)
			if m.Cost.Valid && m.Cost.Float64 > 0 {
				tokens += fmt.Sprintf(" ($%.4f)", m.Cost.Float64)
			}
		}
		fmt.Fprintln(w, row(
			cell(time.Unix(m.CreatedAt, 0).Format("01-02 15:04:05"), whenW),
			cell(metricRoute(m), routeW),
			styledCell(mark, okW, tint),
			cell(cliui.HumanDuration(time.Duration(m.LatencyMs)*time.Millisecond), latW),
			tokens,
		))
	}
	if hidden := len(metrics) - len(shown); hidden > 0 {
		fmt.Fprintln(w, p.Muted(i18n.Tf(loc, "cli.metrics.more", "n", strconv.Itoa(hidden))))
	}
}

// metricRoute is the "who asked → who ran" cell, with the runtime suffixes
// trimmed the same way the queue trims them.
func metricRoute(m core.DelegationMetric) string {
	return shortNode(m.Delegator) + " " + pal().MarkArrow() + " " + shortNode(m.Executor)
}

// metricsSummary reduces the whole history to the line a user actually reads:
// how many delegations, how many succeeded, the median and tail latency, and the
// tokens they cost. p50/p95 rather than a mean — one 20-second agent run drags a
// mean far away from what a typical delegation feels like.
func metricsSummary(loc i18n.Locale, metrics []core.DelegationMetric) string {
	lat := make([]int64, 0, len(metrics))
	var ok int
	var tokens int64
	var totalCost float64
	for _, m := range metrics {
		if m.Success {
			ok++
		}
		if m.Tokens.Valid {
			tokens += m.Tokens.Int64
		}
		if m.Cost.Valid {
			totalCost += m.Cost.Float64
		}
		lat = append(lat, m.LatencyMs)
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	ms := func(v int64) string { return cliui.HumanDuration(time.Duration(v) * time.Millisecond) }
	summary := i18n.Tf(loc, "cli.metrics.summary",
		"n", strconv.Itoa(len(metrics)),
		"ok", strconv.Itoa(ok),
		"p50", ms(percentile(lat, 50)),
		"p95", ms(percentile(lat, 95)),
		"tokens", cliui.HumanCount(tokens))
	if totalCost > 0 {
		summary += fmt.Sprintf(" · $%.4f", totalCost)
	}
	return summary
}

// percentile returns the p-th percentile of a sorted slice (nearest-rank), 0 for
// an empty one.
func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := (p * len(sorted)) / 100
	if i >= len(sorted) {
		i = len(sorted) - 1
	}
	return sorted[i]
}
