// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// Device pairing — the `panda pair` flow the web console's empty-fleet copy
// promises, in three commands:
//
//	panda nodes add <host:port>   # this machine dials a peer: append to peers,
//	                              # generate network.shared_secret when missing
//	panda nodes invite            # print the copy-paste guide for the other
//	                              # machine (never the secret itself)
//	panda pair --secret <s> --peer <host:port>
//	                              # the other machine's half: adopt the secret,
//	                              # dial back
//	panda nodes disconnect <addr> # remove a peer from the dial list
//
// The shared secret is symmetric HMAC material (see internal/bus/auth.go): both
// ends must hold the same value, and it must not travel in plaintext. So
// `nodes add`/`invite` only ever say where it lives (config.yaml under
// network.shared_secret) — the human copies it across machines through their
// own channel, which is the one channel this code cannot open for them.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"

	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/scheduler"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

// generateSharedSecret mints the HMAC material node hellos sign with. Random
// 128-bit hex: enough entropy that guessing is hopeless, short enough to
// paste between machines.
func generateSharedSecret() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// runNodesAdd implements `panda nodes add <host:port>` — validate the address,
// make sure a shared secret exists (generating one when missing), append the
// peer to config.yaml, then print what to do on the other machine. The live
// daemon keeps its old peer list until restart; the hint says so instead of
// letting the user assume the dial already happened.
func runNodesAdd(args []string) {
	fs := flag.NewFlagSet("nodes add", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	trustLevel := fs.String("trust", "", "trust level for the new peer (mesh|guarded|open)")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) != 1 {
		fatal("usage", fmt.Errorf("panda nodes add <host:port>"))
	}
	addr := rest[0]
	// host:port dials ws:// (subject to the cleartext gate at dial time);
	// an explicit ws(s):// URL carries its scheme — wss is the way to reach
	// a peer over an untrusted network; punch:<id> names a NAT peer.
	if err := config.ValidatePeerAddr(addr); err != nil {
		fatal("bad address", fmt.Errorf("%s", i18n.Tf(i18n.Detect(), "cli.nodes.badaddr", "addr", addr)))
	}
	if _, err := trust.ParseLevel(*trustLevel); err != nil {
		fatal("bad trust level", err)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	admitPeerAddr(*configPath, cfg, addr, *trustLevel)
}

// admitPeerAddr is the shared half of `nodes add` and `nodes admit`: ensure a
// shared secret exists, append addr to the peer list, persist, report. A
// running daemon is SIGHUPed into applying the fresh peer list, and the
// self-check dials the peer through the real handshake so the report says
// "linked" or "unreachable" — not "restart and hope". trustLevel is the
// optional trust-zone tier to pin on the new peer entry ("" = mesh).
func admitPeerAddr(configPath string, cfg *config.Config, addr, trustLevel string) {
	if lv, err := trust.ParseLevel(trustLevel); err == nil {
		trustLevel = trust.StoredLevel(lv) // mesh stores as "" (scalar form)
	}
	secret := cfg.Network.SharedSecret
	generated := false
	if secret == "" {
		var err error
		secret, err = generateSharedSecret()
		if err != nil {
			fatal("generate shared secret", err)
		}
		generated = true
	}

	peers := slices.Clone(cfg.Network.Peers)
	if slices.ContainsFunc(peers, func(p config.PeerEntry) bool { return p.Addr == addr }) {
		fmt.Println(i18n.Tf(i18n.Detect(), "cli.nodes.add.exists", "addr", addr))
		printJoinGuide(i18n.Detect(), cfg)
		return
	}
	peers = append(peers, config.PeerEntry{Addr: addr, Trust: trustLevel})
	// Persist the secret only when we just generated it. A secret that
	// Load() injected from OPENPANDA_SHARED_SECRET must stay env-provided —
	// materializing it into config.yaml leaks what the operator chose to
	// keep out of the file.
	persistSecret := ""
	if generated {
		persistSecret = secret
	}
	writePath := configWritePath(configPath)
	if err := config.UpdateNetworkSection(writePath, config.NetworkConfig{
		ListenAddr:   cfg.Network.ListenAddr,
		SharedSecret: persistSecret,
		Peers:        peers,
	}); err != nil {
		fatal("write config", err)
	}

	loc := i18n.Detect()
	if generated {
		fmt.Println(i18n.T(loc, "cli.nodes.secret.gen"))
	}
	fmt.Println(i18n.Tf(loc, "cli.nodes.add.done", "addr", addr))
	notifyDaemonMeshTo(os.Stdout, writePath)
	// The in-memory cfg predates the write; the self-check must present the
	// secret we just persisted, or it would test the old material.
	cfg.Network.SharedSecret = secret
	selfCheckPeer(os.Stdout, loc, configPath, cfg, addr)
	printJoinGuide(i18n.Detect(), cfg)
}

// selfCheckPeer runs the admit-time link check: one real outbound handshake
// against the just-configured address (ProbePeer). Encrypted links report
// ready immediately. A failure whose cause could be the cleartext gate (the
// peer is a pre-sessaead build) opens the host-scoped exemption and retries
// once — the operator's admit command is the consent for exactly that host.
// punch: peers ride the UDP plane; there is nothing to probe over TCP.
func selfCheckPeer(w io.Writer, loc i18n.Locale, configPath string, cfg *config.Config, addr string) {
	if strings.HasPrefix(addr, "punch:") {
		return
	}
	var pub ed25519.PublicKey
	var privKey ed25519.PrivateKey
	if db, _, err := panelStore(cfg); err == nil {
		pub, privKey, _ = core.LoadNodeKey(db)
		db.Close()
	}
	selfID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
	card := ledger.Card{Device: cfg.Node.Name, NodeKind: cfg.Node.Kind, NodeIdentity: cfg.Node.EffectiveIdentity()}
	for attempt := 0; attempt < 2; attempt++ {
		res, err := core.ProbePeer(context.Background(), selfID, card, cfg.Model, cfg.Network, addr, pub, privKey)
		if err == nil {
			if res.Encrypted {
				fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.probe.enc", "id", res.PeerID))
			} else {
				fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.probe.plain", "id", res.PeerID))
			}
			return
		}
		// Only an actual cleartext-gate verdict earns the exemption. The old
		// static check opened it on ANY first failure, so a host that never
		// answered (i/o timeout) and a peer rejecting our hello (auth) both
		// came away with a permanent plaintext allowance for that host.
		if attempt == 0 && errors.Is(err, core.ErrCleartextRefused) &&
			core.CleartextDialError(addr, cfg.Network.AllowCleartext, cfg.Network.AllowCleartextFor) != nil {
			ensureCleartextAllowed(w, loc, configPath, cfg, addr)
			continue
		}
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.probe.fail", "err", err.Error()))
		return
	}
}

// ensureCleartextAllowed handles the explicit admit/add/pair paths: the peer
// row is persisted before the daemon ever dials, so a ws:// LAN address the
// dial-time cleartext gate refuses would otherwise only surface as a `peer
// dial failed` line inside keepalive logs — the "admit succeeded but it never
// connects" trap the LAN-discovery flow runs straight into. When the gate
// would refuse the very address the operator just asked to connect, the
// refusal is itself the bug — the operator's command IS consent to talk to
// that host. So the gate opens for exactly that host (never a subnet, never
// global) and the change is said out loud. A punch: peer rides the AEAD plane
// and needs nothing; a wss:// or safe host never reaches here. When the host
// cannot be resolved from the address, or the config write fails, the plain
// hint still prints — the peer row is already written either way.
func ensureCleartextAllowed(w io.Writer, loc i18n.Locale, configPath string, cfg *config.Config, addr string) {
	if core.CleartextDialError(addr, cfg.Network.AllowCleartext, cfg.Network.AllowCleartextFor) == nil {
		return
	}
	host := peerDialHost(addr)
	if host == "" {
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.cleartext.hint", "addr", addr))
		return
	}
	allowFor := append(slices.Clone(cfg.Network.AllowCleartextFor), host)
	if err := config.UpdateNetworkSection(configWritePath(configPath), config.NetworkConfig{
		AllowCleartextFor: allowFor,
	}); err != nil {
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.cleartext.hint", "addr", addr))
		return
	}
	cfg.Network.AllowCleartextFor = allowFor
	fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.cleartext.opened", "host", host))
}

// peerDialHost extracts the host a ws:// dial would target from a configured
// peer address: bare host:port, ws(s):// URLs, or "" for punch: ids (those
// never touch the cleartext gate).
func peerDialHost(addr string) string {
	if strings.HasPrefix(addr, "punch:") {
		return ""
	}
	u := strings.TrimPrefix(strings.TrimPrefix(addr, "ws://"), "wss://")
	host, _, err := net.SplitHostPort(u)
	if err != nil {
		return ""
	}
	return host
}

// runNodesAdmit implements `panda nodes admit <id>` — convert a LAN-discovered
// pending row into a configured peer in one step: look up the beacon's
// advertised address, run the same add path `nodes add` uses, then drop the
// pending row. Admission still travels through the operator's own channels —
// the beacon only carried the hint; the shared secret and the signed hello
// remain what actually let the node in.
func runNodesAdmit(args []string) {
	fs := flag.NewFlagSet("nodes admit", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	trustLevel := fs.String("trust", "", "trust level for the admitted peer (mesh|guarded|open)")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) > 1 {
		fatal("usage", fmt.Errorf("panda nodes admit [node-id]"))
	}
	id := ""
	if len(rest) == 1 {
		id = rest[0]
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	pending, err := ledger.ListPending(db, 90*time.Second)
	if err != nil {
		fatal("query pending", err)
	}
	loc := i18n.Detect()
	if id == "" {
		// Bare `nodes admit`: the common case is exactly one node waiting —
		// admit it without making the operator retype an id they just read.
		// With several pending rows there is no safe default to pick.
		if len(pending) == 1 {
			id = pending[0].ID
		} else {
			fatal("usage", fmt.Errorf("panda nodes admit <node-id>"))
		}
	}
	for _, p := range pending {
		if p.ID != id {
			continue
		}
		if err := config.ValidatePeerAddr(p.Addr); err != nil {
			fatal("bad address", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.badaddr", "addr", p.Addr)))
		}
		admitPeerAddr(*configPath, cfg, p.Addr, *trustLevel)
		_ = ledger.ForgetPending(db, id)
		fmt.Println(i18n.Tf(loc, "cli.nodes.admit.done", "id", id))
		if !p.Verified {
			fmt.Println(i18n.Tf(loc, "cli.nodes.admit.unverified", "id", id))
		}
		return
	}
	fatal("admit node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.admit.none", "id", id)))
}

// runNodesDisconnect implements `panda nodes disconnect <addr>` — the opposite
// of add: the address leaves the dial list. (The stale-directory-row cleanup
// stays `nodes remove`, a different thing: that drops a ledger row, this
// changes who the daemon dials.)
func runNodesDisconnect(args []string) {
	fs := flag.NewFlagSet("nodes disconnect", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) != 1 {
		fatal("usage", fmt.Errorf("panda nodes disconnect <host:port>"))
	}
	addr := rest[0]

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	remaining := make([]config.PeerEntry, 0, len(cfg.Network.Peers))
	for _, p := range cfg.Network.Peers {
		if p.Addr != addr {
			remaining = append(remaining, p)
		}
	}
	if len(remaining) == len(cfg.Network.Peers) {
		fmt.Println(i18n.Tf(i18n.Detect(), "cli.nodes.disconnect.none", "addr", addr))
		return
	}
	// A host-scoped cleartext exemption is consent to talk to THAT peer.
	// Once the peer is gone it has no subject left; leaving it behind keeps
	// plaintext dialing open for a machine the operator just removed.
	allowFor := cfg.Network.AllowCleartextFor
	host := peerDialHost(addr)
	if host != "" && len(allowFor) > 0 {
		stillUsed := false
		for _, p := range remaining {
			if peerDialHost(p.Addr) == host {
				stillUsed = true
				break
			}
		}
		if !stillUsed {
			kept := make([]string, 0, len(allowFor))
			for _, entry := range allowFor {
				if entry != host {
					kept = append(kept, entry)
				}
			}
			// Non-nil empty slice clears the key; nil means "leave alone".
			allowFor = kept
		}
	}
	writePath := configWritePath(*configPath)
	if err := config.UpdateNetworkSection(writePath, config.NetworkConfig{
		Peers:             remaining,
		AllowCleartextFor: allowFor,
	}); err != nil {
		fatal("write config", err)
	}
	fmt.Println(i18n.Tf(i18n.Detect(), "cli.nodes.disconnect.done", "addr", addr))
	notifyDaemonMeshTo(os.Stdout, writePath)
}

// runNodesInvite implements `panda nodes invite` — print the peer-side join
// guide without touching the peer list. It is what the web console's
// "add a second device" flow links out to, and what a user pastes to a
// colleague standing in front of the new machine.
func runNodesInvite(args []string) {
	fs := flag.NewFlagSet("nodes invite", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	asURI := fs.Bool("uri", false, "print a panda://join URI instead of the three-step guide")
	fs.Parse(reorderFlags(fs, args))
	rejectExtraArgs(fs, "usage: panda nodes invite [--uri]")

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	if cfg.Network.SharedSecret == "" {
		secret, err := generateSharedSecret()
		if err != nil {
			fatal("generate shared secret", err)
		}
		if err := config.UpdateNetworkSection(configWritePath(*configPath), config.NetworkConfig{
			ListenAddr:   cfg.Network.ListenAddr,
			SharedSecret: secret,
		}); err != nil {
			fatal("write config", err)
		}
		fmt.Println(i18n.T(i18n.Detect(), "cli.nodes.secret.gen"))
	}
	if *asURI {
		printJoinURI(os.Stdout, *configPath, cfg)
		return
	}
	printJoinGuide(i18n.Detect(), cfg)
}

// printJoinURI prints the one-line join form (docs/protocol.md): the
// contact address this node listens on plus its stable Ed25519 identity, so
// the joiner can refuse a secret that does not come from THIS machine. The
// shared secret is still never printed — the pairing ceremony carries it.
func printJoinURI(w io.Writer, configPath string, cfg *config.Config) {
	loc := i18n.Detect()
	addr, _ := joinDialAddr(cfg.Network.ListenAddr, firstLANHost())
	if host, port, err := net.SplitHostPort(cfg.Network.ListenAddr); err == nil && isLoopbackHost(host) {
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.invite.loopback", "port", port))
	}
	spec := &core.JoinSpec{Bootstraps: []string{addr}}
	if db, _, err := panelStore(cfg); err == nil {
		if pub, _, ok := core.LoadNodeKey(db); ok && len(pub) > 0 {
			spec.Introducer = hex.EncodeToString(pub)
		}
		db.Close()
	}
	fmt.Fprintln(w, i18n.T(loc, "cli.nodes.invite.uri"))
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  "+spec.URI())
	fmt.Fprintln(w)
}

// runPair implements `panda pair` — Bluetooth-style LAN pairing:
//
//	panda pair                 # 发现的设备 + 待确认的配对请求
//	panda pair <设备名|地址>   # 向该设备发起配对,显示配对码,等待对方确认
//	panda pair confirm [id]    # 对方设备上:核对配对码并确认 → 入网
//	panda pair reject [id]     # 拒绝
//	panda pair --secret s --peer a   # 手动抄密钥的旧路径(SSH/无发现场景)
//
// The interactive path never touches the shared secret by hand: an
// ephemeral X25519 exchange binds a 6-digit code to both identity keys,
// the humans compare the code on both screens, and the responder hands
// the secret over the DH-sealed channel only after confirmation.
func runPair(args []string) {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	secret := fs.String("secret", "", "shared secret copied from the inviting node's config.yaml")
	peer := fs.String("peer", "", "the inviting node's host:port to dial")
	listen := fs.String("listen", "", "this node's listen address (default: keep current)")
	yes := fs.Bool("yes", false, "skip the interactive code-compare prompt (confirm only)")
	trustLevel := fs.String("trust", "", "trust level pinned on the joined peer (mesh|guarded|open; default mesh)")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if lv, err := trust.ParseLevel(*trustLevel); err != nil {
		fatal("bad trust level", err)
	} else {
		// Mesh stores as "" (the absence of a zone), so `--trust mesh` leaves
		// the config entry in its pre-feature scalar form.
		*trustLevel = trust.StoredLevel(lv)
	}

	// Legacy manual path stays: --secret/--peer is still the way to join a
	// machine you can only reach over SSH, where no screen exists to
	// compare a code against.
	if *secret != "" && *peer != "" {
		runPairLegacy(*configPath, *secret, *peer, *listen, *trustLevel)
		return
	}
	if *secret != "" || *peer != "" || *listen != "" {
		fail(2, i18n.T(i18n.Detect(), "cli.pair.usage"))
	}

	if len(rest) == 0 {
		pairList(os.Stdout, *configPath)
		return
	}
	switch rest[0] {
	case "confirm":
		pairAnswer(os.Stdout, *configPath, rest[1:], core.PairStateConfirmed, *yes)
	case "reject":
		pairAnswer(os.Stdout, *configPath, rest[1:], core.PairStateRejected, true)
	default:
		pairInitiate(os.Stdout, *configPath, rest[0], *trustLevel)
	}
}

// runPairLegacy is the pre-discovery join: adopt a hand-copied secret +
// peer address. Kept verbatim — nothing about it becomes wrong just
// because a better front door now exists.
func runPairLegacy(configPath, secret, peer, listen, trustLevel string) {
	if err := config.ValidatePeerAddr(peer); err != nil {
		fatal("bad address", fmt.Errorf("%s", i18n.Tf(i18n.Detect(), "cli.nodes.badaddr", "addr", peer)))
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	peers := slices.Clone(cfg.Network.Peers)
	if !slices.ContainsFunc(peers, func(p config.PeerEntry) bool { return p.Addr == peer }) {
		peers = append(peers, config.PeerEntry{Addr: peer, Trust: trustLevel})
	}
	writePath := configWritePath(configPath)
	if err := config.UpdateNetworkSection(writePath, config.NetworkConfig{
		ListenAddr:   listen,
		SharedSecret: secret,
		Peers:        peers,
	}); err != nil {
		fatal("write config", err)
	}
	fmt.Println(i18n.Tf(i18n.Detect(), "cli.pair.done", "peer", peer))
	notifyDaemonMeshTo(os.Stdout, writePath)
	// Same caveat as admitPeerAddr: the loaded cfg predates the write, so
	// hand the self-check the secret the joining operator just typed.
	cfg.Network.SharedSecret = secret
	selfCheckPeer(os.Stdout, i18n.Detect(), configPath, cfg, peer)
}

// printJoinGuide writes the three-step instructions for whoever sets up the
// other machine. The secret itself is deliberately not in the text — only the
// file it lives in — so logs and terminals never carry it.
func printJoinGuide(loc i18n.Locale, cfg *config.Config) {
	printJoinGuideTo(os.Stdout, loc, cfg)
}

// printJoinGuideTo is the writer-scoped form — /nodes invite and /nodes add
// route it through commandOutput so the guide lands in the TUI transcript
// instead of escaping to the host terminal behind the alt screen.
func printJoinGuideTo(w io.Writer, loc i18n.Locale, cfg *config.Config) {
	listen, replaced := joinDialAddr(cfg.Network.ListenAddr, firstLANHost())
	if host, port, err := net.SplitHostPort(cfg.Network.ListenAddr); err == nil && isLoopbackHost(host) {
		// A loopback listener is reachable only from this machine — a peer
		// elsewhere cannot dial 127.0.0.1. Point the operator at a routable
		// (or overlay) listen_addr before the join can work.
		fmt.Fprintln(w)
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.invite.loopback", "port", port))
	} else if replaced && err == nil && !isLoopbackHost(host) {
		fmt.Fprintln(w)
		fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.invite.wildcard", "addr", listen))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, i18n.T(loc, "cli.nodes.invite.head"))
	fmt.Fprintln(w, i18n.T(loc, "cli.nodes.invite.step1"))
	fmt.Fprintln(w, "  curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh")
	fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.invite.step2", "path", configWritePath("")))
	fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.invite.step3", "listen", listen))
	fmt.Fprintln(w, i18n.T(loc, "cli.nodes.invite.step4"))
	// The joining side will dial ws://<listen>: when this machine's dial
	// address is a literal host outside the cleartext gate's safe set, the
	// join dead-ends in the joiner's keepalive log unless we say so here.
	if host, _, err := net.SplitHostPort(listen); err == nil && host != "" && !strings.HasPrefix(host, "<") {
		if core.CleartextDialError("ws://"+host, cfg.Network.AllowCleartext, cfg.Network.AllowCleartextFor) != nil {
			fmt.Fprintln(w, i18n.Tf(loc, "cli.nodes.cleartext.hint", "addr", "ws://"+listen))
		}
	}
}

// joinDialAddr turns a configured listen address into one a peer can actually
// dial. A wildcard bind ("0.0.0.0", "::", "") and a loopback bind are not
// dialable from another machine; substitute the first routable interface
// address when one exists, otherwise leave a clearly editable placeholder.
// The second return value reports that substitution happened.
func joinDialAddr(configured, lanHost string) (string, bool) {
	host, port, err := net.SplitHostPort(configured)
	if err != nil || port == "" {
		return configured, false
	}
	ip := net.ParseIP(host)
	unroutable := host == "" || (ip != nil && (ip.IsUnspecified() || ip.IsLoopback())) || isLoopbackHost(host)
	if !unroutable {
		return configured, false
	}
	if lanHost == "" {
		return "<this-machine>:" + port, true
	}
	return net.JoinHostPort(lanHost, port), true
}

// firstLANHost returns a routable interface address for the join guide:
// a private IPv4 first, then any non-loopback IPv4/IPv6. Empty means no
// usable address was found (headless container, only loopback up).
func firstLANHost() string {
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	fallback := ""
	for _, ia := range ifaces {
		ipnet, ok := ia.(*net.IPNet)
		if !ok || ipnet.IP == nil || ipnet.IP.IsLoopback() ||
			ipnet.IP.IsLinkLocalUnicast() || ipnet.IP.IsLinkLocalMulticast() {
			continue
		}
		if v4 := ipnet.IP.To4(); v4 != nil {
			if v4.IsPrivate() {
				return v4.String()
			}
			if fallback == "" {
				fallback = v4.String()
			}
			continue
		}
		if fallback == "" {
			fallback = ipnet.IP.String()
		}
	}
	return fallback
}

// isLoopbackHost reports whether host names a loopback address (127.0.0.1,
// ::1, or "localhost") — an address a peer on another machine cannot dial.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// displayLevel renders a stored tier for humans: "" is the absence of a
// zone (mesh), which would otherwise print as a blank level in confirmations.
func displayLevel(level string) string {
	if level == "" {
		return string(trust.Mesh)
	}
	return level
}

// peerKeyRowIDs returns the directory row ids carrying a proven Ed25519 key —
// the sibling set a "k:" trust pin applies to.
func peerKeyRowIDs(db *sql.DB, pubKeyHex string) map[string]bool {
	ids := map[string]bool{}
	if db == nil || pubKeyHex == "" {
		return ids
	}
	rows, err := db.Query(`SELECT id FROM employee_cache WHERE pub_key=?`, pubKeyHex)
	if err != nil {
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		if rows.Scan(&sid) == nil {
			ids[sid] = true
		}
	}
	return ids
}

// syncPeerTrustConfig mirrors a trust pin into network.peers: every
// configured entry whose dial address is bound (peer_addrs) to one of the
// given directory rows gets the tier written. The addr hint and the row pin
// are two writes of the same assertion — without the file write, a SIGHUP
// reload re-asserts the stale hint and the least-trusting merge silently
// defeats a raise. The web console's setNodeTrust performs the same
// synchronization.
func syncPeerTrustConfig(db *sql.DB, cfg *config.Config, configPath string, ids map[string]bool, level string) error {
	if cfg == nil || len(ids) == 0 {
		return nil
	}
	bindings, err := ledger.PeerAddrBindings(db)
	if err != nil {
		return nil // no bindings recorded: nothing to mirror
	}
	changed := false
	for addr, id := range bindings {
		if !ids[id] {
			continue
		}
		for i, e := range cfg.Network.Peers {
			if core.NormalizeDialAddr(e.Addr) == addr && e.Trust != level {
				cfg.Network.Peers[i].Trust = level
				changed = true
			}
		}
	}
	if !changed || configPath == "" {
		return nil
	}
	return config.UpdateNetworkSection(configPath, config.NetworkConfig{Peers: cfg.Network.Peers})
}

// runNodesTrust implements `panda nodes trust <id> [level]` — the operator's
// hand on the trust-zone dial (experimental). With no level it reports the
// row's pinned tier (empty = mesh). With one it pins it: the store write is
// live — peerTrustOf reads the row on every admission/exposure decision —
// and the matching network.peers entry is updated too when the id resolves
// to a configured address, so a config reload cannot silently drop the
// assertion. Trust is asserted on the AUTHENTICATED row: a self-claimed
// level on the wire is never honored, and a later key change under the row
// demotes mesh → guarded (recordPeerPubKey) as a fresh-TOFU signal.
func runNodesTrust(args []string) {
	fs := flag.NewFlagSet("nodes trust", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) < 1 || len(rest) > 2 {
		fatal("usage", fmt.Errorf("panda nodes trust <id> [mesh|guarded|open]"))
	}
	id := rest[0]

	var level string
	if len(rest) == 2 {
		lv, err := trust.ParseLevel(rest[1])
		if err != nil {
			fatal("bad trust level", err)
		}
		level = trust.StoredLevel(lv)
	}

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

	// A "k:"-prefixed argument is the stable Ed25519 identity: pin (or report
	// the merged pin of) every sibling row carrying that key, so trust follows
	// a node whose instance id churns across restarts.
	if strings.HasPrefix(id, "k:") {
		pub := strings.TrimPrefix(id, "k:")
		if len(rest) == 1 {
			cur, err := ledger.PeerTrustByKeyErr(db, pub)
			if err != nil {
				fatal("read trust", err)
			}
			if cur == "" {
				cur = string(trust.Mesh)
			}
			fmt.Println(i18n.Tf(loc, "cli.nodes.trust.show", "id", id, "level", cur))
			return
		}
		n, serr := ledger.SetPeerTrustByKey(db, pub, level)
		if serr != nil {
			fatal("set trust", serr)
		}
		if n == 0 {
			fatal("trust node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.none", "id", id)))
		}
		// Mirror the pin into network.peers for every sibling row's bound
		// address — same synchronization the id-form below (and the web
		// console) performs. Without it a stale stricter hint re-asserts on
		// the next SIGHUP and silently defeats a raise.
		writePath := configWritePath(*configPath)
		if uerr := syncPeerTrustConfig(db, cfg, writePath, peerKeyRowIDs(db, pub), level); uerr != nil {
			fmt.Fprintln(os.Stderr, i18n.Tf(loc, "cli.nodes.trust.cfgfail", "err", uerr.Error()))
		}
		fmt.Println(i18n.Tf(loc, "cli.nodes.trust.done", "id", id, "level", displayLevel(level)))
		notifyDaemonMeshTo(os.Stdout, writePath)
		return
	}

	// Resolve against the directory exactly as `nodes verify` does — a bare
	// name lands on a real row, and an unknown id fails loudly instead of
	// asserting trust into the void.
	node, err := ledger.Query(db, "", "")
	if err != nil {
		fatal("query employees", err)
	}
	found := ""
	for _, n := range node {
		if n.ID == id || scheduler.NodeNamePart(n.ID) == id {
			found = n.ID
			break
		}
	}
	if found == "" {
		fatal("trust node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.none", "id", id)))
	}
	if len(rest) == 1 {
		cur, _, err := ledger.PeerTrustErr(db, found)
		if err != nil {
			fatal("read trust", err)
		}
		if cur == "" {
			cur = string(trust.Mesh)
		}
		fmt.Println(i18n.Tf(loc, "cli.nodes.trust.show", "id", found, "level", cur))
		return
	}
	if err := ledger.SetPeerTrust(db, found, level); err != nil {
		fatal("set trust", err)
	}
	// Keep the configured peer entry in step when the id maps to a dial
	// address the config already knows: the addr hint and the row pin are
	// two writes of the same assertion, and a stale hint would resurrect a
	// cleared tier on the next ApplyNetworkConfig.
	writePath := configWritePath(*configPath)
	if uerr := syncPeerTrustConfig(db, cfg, writePath, map[string]bool{found: true}, level); uerr != nil {
		fmt.Fprintln(os.Stderr, i18n.Tf(loc, "cli.nodes.trust.cfgfail", "err", uerr.Error()))
	}
	fmt.Println(i18n.Tf(loc, "cli.nodes.trust.done", "id", found, "level", displayLevel(level)))
	notifyDaemonMeshTo(os.Stdout, writePath)
}

// runNodesDrain implements `panda nodes drain [id] [--off]` — maintenance
// mode (Track 2). Draining writes a flag into the shared settings table; the
// running daemon picks it up within one heartbeat and then: advertises
// "draining" instead of "online" so peers stop routing new work here,
// declines inbound delegates outright, and pauses new queue claims — while
// in-flight tasks run to completion. Only the local node can be drained:
// there is no remote admin channel, so a remote id fails with the
// instruction to run the command on that machine.
func runNodesDrain(args []string) {
	fs := flag.NewFlagSet("nodes drain", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	off := fs.Bool("off", false, "lift the drain and resume accepting work")
	fs.Parse(reorderFlags(fs, args))
	rest := fs.Args()
	if len(rest) > 1 {
		fatal("usage", fmt.Errorf("panda nodes drain [id] [--off]"))
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	loc := i18n.Detect()
	selfID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())
	id := selfID
	if len(rest) == 1 {
		id = rest[0]
	}
	if !scheduler.SameRuntimeIdentity(id, selfID) {
		fatal("drain node", fmt.Errorf("%s", i18n.Tf(loc, "cli.nodes.drain.notSelf", "id", id)))
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	v := "1"
	key := "cli.nodes.drain.on"
	if *off {
		v, key = "0", "cli.nodes.drain.off"
	}
	if _, err := db.Exec(`INSERT INTO settings(key, value) VALUES('node_drain', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, v); err != nil {
		fatal("set drain flag", err)
	}
	fmt.Println(i18n.Tf(loc, key, "id", selfID))
}

// pairList implements bare `panda pair`: the two things an operator needs
// in one view — pairing requests waiting for THIS machine's answer, and
// LAN devices discovered via beacons that can be paired to.
func pairList(w io.Writer, configPath string) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()
	loc := i18n.Detect()
	p := pal()

	sessions, err := core.ListPairSessions(db)
	if err != nil {
		fatal("list pair sessions", err)
	}
	ready := 0
	for _, s := range sessions {
		if s.State != core.PairStateReady {
			continue
		}
		if ready == 0 {
			fmt.Fprintln(w, i18n.T(loc, "cli.pair.pending.head"))
		}
		ready++
		fmt.Fprintf(w, "  %s  %s  %s  %s\n",
			p.Warn(s.ID[:8]), cell(s.PeerName, 20), cell(s.PeerAddr, 24), p.Warn(s.SAS))
	}
	if ready > 0 {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.pending.hint"))
	}

	pending, err := ledger.ListPending(db, 90*time.Second)
	if err != nil {
		fatal("query pending", err)
	}
	shown := 0
	for _, n := range pending {
		if shown == 0 {
			fmt.Fprintln(w)
			fmt.Fprintln(w, i18n.T(loc, "cli.pair.discovered.head"))
		}
		shown++
		mark := p.Success(p.MarkOK())
		if !n.Verified {
			mark = p.Warn(p.Glyph("⚠", "!"))
		}
		fmt.Fprintf(w, "  %s  %s  %s\n", mark, cell(n.ID, 30), cell(n.Addr, 24))
	}
	if shown > 0 {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.discovered.hint"))
	}
	if ready == 0 && shown == 0 {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.none"))
	}
}

// pairInitiate implements `panda pair <name|addr>` — the initiator half:
// resolve the target, open the pairing channel, exchange ephemeral keys,
// display the code, and wait out the responder's confirmation. On success
// the delivered secret + peer address land in config and the local daemon
// is nudged to dial — by the time the command exits, the join is real.
func pairInitiate(w io.Writer, configPath, target, trustLevel string) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()
	loc := i18n.Detect()

	addr, displayName, err := resolvePairTarget(db, target)
	if err != nil {
		fatal("resolve target", err)
	}
	if cfg.Network.SharedSecret != "" && len(cfg.Network.Peers) > 0 {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.adopt.warn"))
	}

	pub, priv, _ := core.LoadNodeKey(db)
	if len(pub) == 0 {
		pub, priv, _ = ed25519.GenerateKey(rand.Reader)
	}
	_ = priv
	selfID := core.RuntimeNodeID(cfg.Node.Name, cfg.Node.Kind, cfg.Node.EffectiveIdentity())

	dialAddr := normalizeDialable(addr)
	fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.start", "name", displayName, "addr", dialAddr))
	pc, err := core.DialPair(context.Background(), dialAddr, selfID, cfg.Node.Name, cfg.Network.ListenAddr, pub)
	if err != nil {
		var rj *core.PairRejected
		if errors.As(err, &rj) {
			fatal("pair", fmt.Errorf("%s", i18n.Tf(loc, "cli.pair.rejected", "reason", rj.Reason)))
		}
		fatal("dial", fmt.Errorf("%s — %s", dialAddr, i18n.T(loc, "cli.pair.unreachable")))
	}
	defer pc.Close()

	p := pal()
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  "+p.Accent(i18n.Tf(loc, "cli.pair.code", "code", pc.Code)))
	fmt.Fprintln(w)
	fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.confirm_hint", "name", displayName))
	fmt.Fprintln(w, i18n.T(loc, "cli.pair.waiting"))

	// Wait out the human on the other side: the responder's session TTL is
	// 4 minutes, so give up slightly past it.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute+30*time.Second)
	defer cancel()
	secret, err := pc.WaitSecret(ctx)
	if err != nil {
		var rj *core.PairRejected
		switch {
		case errors.As(err, &rj):
			fatal("pair", fmt.Errorf("%s", i18n.Tf(loc, "cli.pair.rejected", "reason", rj.Reason)))
		case errors.Is(err, core.ErrPairExpired), errors.Is(err, context.DeadlineExceeded):
			fatal("pair", fmt.Errorf("%s", i18n.T(loc, "cli.pair.timeout")))
		default:
			fatal("waiting", fmt.Errorf("%s — %s", err, i18n.T(loc, "cli.pair.daemonhint")))
		}
	}
	adoptPairedSecret(w, loc, configPath, cfg, secret, dialAddr, trustLevel)
}

// adoptPairedSecret lands the join on the initiator: persist the delivered
// secret + responder address (with the --trust pin, when given), nudge the
// daemon, and run the same link self-check the manual path does.
func adoptPairedSecret(w io.Writer, loc i18n.Locale, configPath string, cfg *config.Config, secret, peerAddr, trustLevel string) {
	peers := slices.Clone(cfg.Network.Peers)
	if !slices.ContainsFunc(peers, func(e config.PeerEntry) bool { return e.Addr == peerAddr }) {
		peers = append(peers, config.PeerEntry{Addr: peerAddr, Trust: trustLevel})
	}
	writePath := configWritePath(configPath)
	if err := config.UpdateNetworkSection(writePath, config.NetworkConfig{
		SharedSecret: secret,
		Peers:        peers,
	}); err != nil {
		fatal("write config", err)
	}
	fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.joined", "addr", peerAddr))
	notifyDaemonMeshTo(w, writePath)
	cfg.Network.SharedSecret = secret
	selfCheckPeer(w, loc, configPath, cfg, peerAddr)
}

// pairAnswer implements `panda pair confirm|reject [id]` — the responder's
// human decision. The daemon holds the session; this command flips the
// row and, on confirm, waits for the join to actually complete.
func pairAnswer(w io.Writer, configPath string, args []string, state string, autoYes bool) {
	cfg, err := config.Load(configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, _, err := panelStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()
	loc := i18n.Detect()

	sessions, err := core.ListPairSessions(db)
	if err != nil {
		fatal("list pair sessions", err)
	}
	var ready []core.PairSessionRow
	for _, s := range sessions {
		if s.State == core.PairStateReady {
			ready = append(ready, s)
		}
	}
	if len(ready) == 0 {
		fatal("pair", fmt.Errorf("%s", i18n.T(loc, "cli.pair.confirm.none")))
	}
	var target core.PairSessionRow
	if len(args) > 0 {
		var matches []core.PairSessionRow
		for _, s := range ready {
			if strings.HasPrefix(s.ID, args[0]) || s.PeerName == args[0] {
				matches = append(matches, s)
			}
		}
		switch len(matches) {
		case 0:
			fatal("pair", fmt.Errorf("%s: %s", i18n.T(loc, "cli.pair.confirm.none"), args[0]))
		case 1:
			target = matches[0]
		default:
			fmt.Fprintln(w, i18n.T(loc, "cli.pair.confirm.busy"))
			for _, s := range matches {
				fmt.Fprintf(w, "  %s  %s  %s\n", s.ID[:8], cell(s.PeerName, 20), s.SAS)
			}
			os.Exit(2)
		}
	} else if len(ready) == 1 {
		target = ready[0]
	} else {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.confirm.busy"))
		for _, s := range ready {
			fmt.Fprintf(w, "  %s  %s  %s\n", s.ID[:8], cell(s.PeerName, 20), s.SAS)
		}
		os.Exit(2)
	}

	if state == core.PairStateConfirmed {
		fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.incoming", "name", target.PeerName, "addr", target.PeerAddr))
		p := pal()
		fmt.Fprintln(w, "  "+p.Accent(i18n.Tf(loc, "cli.pair.code", "code", target.SAS)))
		if !autoYes {
			fmt.Fprint(w, i18n.T(loc, "cli.pair.confirm_prompt"))
			var answer string
			fmt.Scanln(&answer)
			if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
				state = core.PairStateRejected
			}
		}
	}
	if err := core.AnswerPairSession(db, target.ID, state); err != nil {
		fatal("answer pair session", err)
	}
	if state == core.PairStateRejected {
		fmt.Fprintln(w, i18n.T(loc, "cli.pair.denied"))
		return
	}
	// The daemon's session goroutine resolves within ~1s of the flip; give
	// it a few seconds so the user sees "joined" rather than "probably".
	for i := 0; i < 30; i++ {
		st, err := core.PairSessionState(db, target.ID)
		if err != nil || st == "" {
			break
		}
		if st == core.PairStateDone {
			fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.confirmed", "name", target.PeerName))
			return
		}
		if st == core.PairStateExpired || st == core.PairStateRejected {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Fprintln(w, i18n.Tf(loc, "cli.pair.confirmed", "name", target.PeerName))
}

// normalizeDialable strips ws://, wss:// and a trailing /ws from an
// address — peer entries and dial targets live as bare host:port.
func normalizeDialable(addr string) string {
	addr = strings.TrimPrefix(addr, "ws://")
	addr = strings.TrimPrefix(addr, "wss://")
	return strings.TrimSuffix(addr, "/ws")
}

// resolvePairTarget turns the operator's selection into a dialable
// host:port — a pending-discovery id or configured-name fragment first,
// then a literal host:port or ws(s):// address.
func resolvePairTarget(db *sql.DB, target string) (addr, name string, err error) {
	pending, err := ledger.ListPending(db, 90*time.Second)
	if err != nil {
		return "", "", err
	}
	for _, n := range pending {
		if n.ID == target || scheduler.NodeNamePart(n.ID) == target || n.Addr == target {
			return n.Addr, scheduler.NodeNamePart(n.ID), nil
		}
	}
	// Literal address forms — ValidatePeerAddr will vet them at dial time.
	if config.ValidatePeerAddr(target) == nil {
		return target, scheduler.NodeNamePart(target), nil
	}
	return "", "", fmt.Errorf("%s", i18n.Tf(i18n.Detect(), "cli.pair.notfound", "target", target))
}
