// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"context"
	"crypto/cipher"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/guard"
	"github.com/gorilla/websocket"
)

const (
	// readLimit caps a single message; Phase 0 control messages are tiny.
	readLimit = 4 << 20 // 4 MiB

	// pongWait is how long we wait for a pong before considering the peer
	// dead. The application-level heartbeat (ledger) has a slower cadence;
	// this only guards the TCP/WS layer.
	pongWait = 60 * time.Second

	// pingPeriod is how often we send a ping; must be < pongWait so a
	// healthy peer's pongs keep refreshing our read deadline.
	pingPeriod = 30 * time.Second

	// writeWait bounds how long a write (data or ping) may block.
	writeWait = 10 * time.Second
)

// KeepaliveTimeout exposes pongWait for the connection registry: a conn with
// no inbound proof-of-life for this long is dead even if its socket has not
// noticed, which is the bound same-id duplicate arbitration uses.
func KeepaliveTimeout() time.Duration { return pongWait }

// defaultHelloTimeout is how long an inbound connection has to send a valid
// hello before the server drops it. This bounds slow-/never-handshake DoS.
const defaultHelloTimeout = 10 * time.Second

// QoS lanes (docs/protocol.md): control beats signal beats data beats bulk.
// The lanes exist so a task_cancel or a negotiation yield jumps ahead of the
// artifact stream that would otherwise hold the write slot — the mesh's
// "control plane can always speak" guarantee.
const (
	QoSControl = iota // cancels, declines, grants, yields, hello/heartbeat
	QoSSignal         // task lifecycle: delegate/result/resume/context
	QoSData           // artifact chunks — the bandwidth-heavy plane
	QoSBulk           // everything else
	qosLanes
)

// qosLaneCap bounds each lane's backlog; a full lane back-pressures the
// sender exactly the way the old write mutex did.
const qosLaneCap = 64

// qosForType classifies an envelope by its message type.
func qosForType(typ string) int {
	switch typ {
	case MsgHello, MsgHelloReject, MsgHeartbeat, MsgTaskCancel, MsgTaskDecline,
		MsgAgentGrant, MsgAgentYield, MsgArtifactPushStatus, MsgArtifactPushDone:
		return QoSControl
	case MsgTaskDelegate, MsgTaskAccept, MsgTaskResult, MsgTaskProgress, MsgTaskActivities, MsgTaskActivityFetch,
		MsgTaskRetry, MsgTaskTransfer, MsgTaskResume, MsgTaskMessage,
		MsgContextFetch, MsgContextAck, MsgAgentNegotiate, MsgJoin,
		MsgDTNBundle:
		return QoSSignal
	case MsgArtifactChunk, MsgArtifactFetch, MsgArtifactPush:
		return QoSData
	default:
		return QoSBulk
	}
}

// queuedWrite is one frame awaiting the writer goroutine. res carries the
// real write result back to the sender — Send stays synchronous, only the
// ORDER of writes is prioritized. binary marks a data-frame write: the data
// lanes carry both, and the flag selects the WS opcode at write time.
type queuedWrite struct {
	data     []byte
	binary   bool
	closeMsg bool
	res      chan error
}

// Conn wraps one websocket.Conn with a prioritized writer goroutine (the
// single writer goroutine; reads happen on the caller's side).
type Conn struct {
	ws     *websocket.Conn
	idMu   sync.RWMutex
	peerID string // authenticated node id, bound once at hello
	// outbound marks a locally-initiated connection (we dialed); inbound
	// conns (we accepted) leave it false. Peer dedup uses it to pick a
	// deterministic winner between simultaneous mutual dials.
	outbound bool
	logger   *slog.Logger
	// lanes hold pending writes by QoS class; wake nudges the writer that a
	// lane gained work; done closes the writer on Close. doneOnce guards the
	// close: the writer, Close() and the write-error path all converge here.
	lanes    [qosLanes]chan queuedWrite
	wake     chan struct{}
	done     chan struct{}
	doneOnce sync.Once
	// caps holds the peer's hello-advertised wire capabilities (HelloPayload
	// .Caps), set once the handshake verifies. atomic.Value because the
	// read loop writes it once and every sender may consult it.
	caps atomic.Value // []string
	// sessAEAD, once armed, seals every subsequent application frame
	// (negotiated via the sessaead hello cap). atomic.Value because the
	// read loop arms it mid-handshake while sender goroutines consult it
	// per frame; before arming it holds nil and frames go plaintext.
	sessAEAD atomic.Value // cipher.AEAD
	// localNonce/remoteNonce carry the two hello nonces that key the
	// session cipher; dialAddr records the operator-configured outbound
	// address so the post-handshake link policy evaluates it rather than
	// the resolved socket. Written once during the handshake under idMu.
	localNonce  string
	remoteNonce string
	dialAddr    string
	// rttNanos is the last measured ping/pong round trip (link metric; see docs/protocol.md):
	// nanoseconds, zero until the first pong answers a timestamped ping.
	rttNanos atomic.Int64
	pingMu   sync.Mutex
	pingID   uint64
	pingSent time.Time
	// lastSeen is the unixnano timestamp of the last inbound proof-of-life —
	// a pong, or any successfully read frame. Peer-registration uses it to
	// tell a live same-id duplicate conn from a half-dead socket nobody has
	// noticed yet: only the latter may be replaced.
	lastSeen atomic.Int64
	// rejectReason records the hello_reject code the peer sent before
	// dropping us — "auth", "identity", "replay" — so the dialer can tell
	// "peer online but refusing our credential" from a transport flap.
	// Written once, on the unauthenticated leg the frame is allowed to ride.
	rejectReason atomic.Value // string
}

// SetPeerID binds the authenticated node id to this connection (set once, at
// hello). PeerID returns it, or "" before the handshake completes.
func (c *Conn) SetPeerID(id string) {
	c.idMu.Lock()
	c.peerID = id
	c.idMu.Unlock()
}

// PeerID returns the node id bound to this connection by the hello handshake.
func (c *Conn) PeerID() string {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.peerID
}

// SetRejectReason records the hello_reject reason the peer sent us (first
// write wins — a later frame must not rewrite the verdict). RejectReason
// returns "" until one arrives.
func (c *Conn) SetRejectReason(reason string) {
	if reason == "" {
		return
	}
	c.rejectReason.CompareAndSwap(nil, reason)
}

// RejectReason returns the hello_reject code the peer sent before closing,
// or "" when the conn died without a stated reason.
func (c *Conn) RejectReason() string {
	if v := c.rejectReason.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// MarkOutbound flags this connection as locally-initiated; Outbound reports it.
func (c *Conn) MarkOutbound() {
	c.idMu.Lock()
	c.outbound = true
	c.idMu.Unlock()
}

// Outbound reports whether this connection was initiated by this side.
func (c *Conn) Outbound() bool {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.outbound
}

// RemoteAddr returns the peer's transport address as our socket observed it
// — the reflexive-IP hint the hello reply hands back so a NAT-bound peer can
// learn its public address without a STUN server (HelloPayload.You).
func (c *Conn) RemoteAddr() string {
	return c.ws.RemoteAddr().String()
}

// SetCaps records the capabilities the peer advertised in its hello; call it
// once the hello is verified. Supports reports whether cap was advertised —
// senders consult it before choosing an encoding old peers would not parse.
func (c *Conn) SetCaps(caps []string) { c.caps.Store(caps) }

func (c *Conn) Supports(cap string) bool {
	v := c.caps.Load()
	if v == nil {
		return false
	}
	for _, s := range v.([]string) {
		if s == cap {
			return true
		}
	}
	return false
}

// SetLocalNonce records the nonce this side sent in its hello (the dial
// nonce outbound, the reply nonce inbound); the session-key KDF needs it
// because the nonce never returns to us over the wire.
func (c *Conn) SetLocalNonce(n string) {
	c.idMu.Lock()
	c.localNonce = n
	c.idMu.Unlock()
}

// LocalNonce returns the hello nonce this side sent.
func (c *Conn) LocalNonce() string {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.localNonce
}

// SetRemoteNonce records the peer's hello nonce. First-write-wins: a
// second hello on an already-bound conn must not silently re-key the
// session cipher out from under in-flight frames.
func (c *Conn) SetRemoteNonce(n string) {
	c.idMu.Lock()
	if c.remoteNonce == "" {
		c.remoteNonce = n
	}
	c.idMu.Unlock()
}

// RemoteNonce returns the first hello nonce the peer presented.
func (c *Conn) RemoteNonce() string {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.remoteNonce
}

// SetDialAddr records the configured outbound address (pre-resolution) so
// post-handshake link policy can evaluate the operator's intent — an
// allow_cleartext_for entry names the configured host, not the socket IP.
func (c *Conn) SetDialAddr(addr string) {
	c.idMu.Lock()
	c.dialAddr = addr
	c.idMu.Unlock()
}

// DialAddr returns the configured outbound address, or "" on inbound conns.
func (c *Conn) DialAddr() string {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.dialAddr
}

// ArmSession installs the negotiated per-connection cipher; every
// subsequent application frame is AEAD-sealed on write and opened on read.
// Called once per conn, after the verified hello exchange.
func (c *Conn) ArmSession(aead cipher.AEAD) { c.sessAEAD.Store(aead) }

// sessionCipher returns the armed cipher or nil before negotiation.
func (c *Conn) sessionCipher() cipher.AEAD {
	if v := c.sessAEAD.Load(); v != nil {
		return v.(cipher.AEAD)
	}
	return nil
}

// Encrypted reports whether this conn carries sealed application frames.
func (c *Conn) Encrypted() bool { return c.sessionCipher() != nil }

// CloseReason sends a WebSocket close frame carrying a human-readable
// reason via the single writer goroutine, then closes the socket — the far
// read loop surfaces it as the close error, so a post-handshake policy
// refusal is diagnosable instead of a bare EOF that looks like flaky
// connectivity.
func (c *Conn) CloseReason(code int, reason string) {
	m := queuedWrite{
		data:     websocket.FormatCloseMessage(code, reason),
		closeMsg: true,
		res:      make(chan error, 1),
	}
	timer := time.NewTimer(writeWait)
	defer timer.Stop()
	select {
	case c.lanes[QoSControl] <- m:
		select {
		case c.wake <- struct{}{}:
		default:
		}
		select {
		case <-m.res:
		case <-c.done:
		case <-timer.C:
		}
	case <-c.done:
	case <-timer.C:
	}
	_ = c.Close()
}

func newConn(ws *websocket.Conn, logger *slog.Logger) *Conn {
	ws.SetReadLimit(readLimit)
	c := &Conn{ws: ws, logger: logger, wake: make(chan struct{}, 1), done: make(chan struct{})}
	ws.SetPongHandler(func(data string) error {
		c.lastSeen.Store(time.Now().UnixNano())
		// Only an echo of the outstanding ping contributes a latency sample.
		if len(data) == 8 {
			c.pingMu.Lock()
			if !c.pingSent.IsZero() && binary.BigEndian.Uint64([]byte(data)) == c.pingID {
				c.rttNanos.Store(int64(time.Since(c.pingSent)))
				c.pingSent = time.Time{}
			}
			c.pingMu.Unlock()
		}
		return ws.SetReadDeadline(time.Now().Add(pongWait))
	})
	// Initial deadline so a peer that never responds is detected promptly.
	_ = ws.SetReadDeadline(time.Now().Add(pongWait))
	c.lastSeen.Store(time.Now().UnixNano())
	for i := range c.lanes {
		c.lanes[i] = make(chan queuedWrite, qosLaneCap)
	}
	guard.Go(c.logger, "bus: write loop", func() { _ = c.Close() }, c.writeLoop)
	return c
}

// StartPingLoop sends a ping every period and refreshes the read
// deadline, keeping the connection alive and letting the peer's pong reset
// our deadline. It returns when ctx is done. Pings ride the control lane so
// keepalives are never stuck behind a data backlog. A period <= 0 or one that
// would outrun pongWait falls back to the package default: pinging slower than
// the read deadline kills a healthy connection by starvation.
func (c *Conn) StartPingLoop(ctx context.Context, period time.Duration) {
	if period <= 0 || period >= pongWait {
		period = pingPeriod
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.enqueue(nil, QoSControl); err != nil {
				c.logger.Debug("ping failed", "err", err)
				return
			}
		}
	}
}

// writeLoop is the conn's single writer: it drains the QoS lanes in priority
// order, so a control message queued behind a data backlog is written first.
// Senders block on their own result channel — delivery errors still reach
// the caller that asked, so the outbox's failure semantics are unchanged.
func (c *Conn) writeLoop() {
	for {
		var m queuedWrite
		var ok bool
		for l := 0; l < qosLanes && !ok; l++ {
			select {
			case m = <-c.lanes[l]:
				ok = true
			default:
			}
		}
		if !ok {
			select {
			case <-c.wake:
				continue
			case <-c.done:
				c.failQueued()
				return
			}
		}
		// Bound the write so a wedged peer cannot stall the writer (and
		// thereby every queued sender) forever.
		_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
		var err error
		switch {
		case m.closeMsg:
			err = c.ws.WriteMessage(websocket.CloseMessage, m.data)
			m.res <- err
			_ = c.ws.Close()
			c.failQueued()
			return
		case m.data == nil:
			var ping [8]byte
			c.pingMu.Lock()
			c.pingID++
			binary.BigEndian.PutUint64(ping[:], c.pingID)
			c.pingSent = time.Now()
			c.pingMu.Unlock()
			err = c.ws.WriteMessage(websocket.PingMessage, ping[:])
		case m.binary:
			err = c.ws.WriteMessage(websocket.BinaryMessage, m.data)
		default:
			err = c.ws.WriteMessage(websocket.TextMessage, m.data)
		}
		m.res <- err
		if err != nil {
			// A dead socket makes every subsequent write fail too; close so
			// pending senders get their error instead of queueing forever.
			_ = c.ws.Close()
			c.failQueued()
			return
		}
	}
}

// failQueued answers every sender still parked in a lane, then closes done
// so late arrivals fail fast instead of queueing behind a dead writer.
func (c *Conn) failQueued() {
	for l := 0; l < qosLanes; l++ {
	drain:
		for {
			select {
			case m := <-c.lanes[l]:
				m.res <- errors.New("bus: connection closed")
			default:
				break drain
			}
		}
	}
	c.doneOnce.Do(func() { close(c.done) })
}

// enqueue marshals v, parks it on its QoS lane and blocks until the writer
// reports the real write result — the same synchronous contract the old
// send-mutex version had. A nil data payload writes a ping frame.
func (c *Conn) enqueue(data []byte, lane int) error {
	return c.enqueueFrame(data, false, lane)
}

func (c *Conn) enqueueFrame(data []byte, binaryFrame bool, lane int) error {
	// Sealed links encrypt every application frame; a nil payload is the
	// keepalive ping, which stays a WS control frame outside the cipher.
	if aead := c.sessionCipher(); aead != nil && data != nil {
		tag := sessTagText
		if binaryFrame {
			tag = sessTagData
		}
		sealed, err := sealSessFrame(aead, tag, data)
		if err != nil {
			return err
		}
		data, binaryFrame = sealed, true
	}
	m := queuedWrite{data: data, binary: binaryFrame, res: make(chan error, 1)}
	select {
	case c.lanes[lane] <- m:
	case <-c.done:
		return errors.New("bus: connection closed")
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	select {
	case err := <-m.res:
		return err
	case <-c.done:
		// done raced the writer's answer — prefer the real result if it
		// already landed, so a delivered frame is not reported lost.
		select {
		case err := <-m.res:
			return err
		default:
		}
		return errors.New("bus: connection closed")
	}
}

// Send marshals v to JSON and queues it on its QoS lane — an Envelope's own
// type picks the lane, so callers get docs/protocol.md priority without any change.
func (c *Conn) Send(v any) error {
	lane := QoSBulk
	var data []byte
	var err error
	if env, ok := v.(Envelope); ok {
		lane = qosForType(env.Type)
		// Envelope marshal splices the payload RawMessage in verbatim —
		// json.Marshal would compact-escape the whole base64 body again.
		data, err = marshalEnvelope(env)
	} else {
		data, err = json.Marshal(v)
	}
	if err != nil {
		return err
	}
	return c.enqueue(data, lane)
}

// SendData writes v as a binary data frame (CapBinaryData): a 2-byte
// big-endian header length, the JSON header (the envelope marshalled with its
// bulk field already cleared), then the raw body bytes. It removes the base64
// expansion and its codec cost from the data plane — a 1 MiB chunk is ~1 MiB
// on the wire instead of 1.4, and neither side runs the codec. Callers must
// only use it when the peer advertised CapBinaryData; a JSON-fallback caller
// never reaches here.
func (c *Conn) SendData(v any, body []byte) error {
	lane := QoSBulk
	var header []byte
	var err error
	if env, ok := v.(Envelope); ok {
		lane = qosForType(env.Type)
		header, err = marshalEnvelope(env)
	} else {
		header, err = json.Marshal(v)
	}
	if err != nil {
		return err
	}
	if len(header) > 0xffff {
		return errors.New("bus: data frame header exceeds 64 KiB")
	}
	frame := make([]byte, 2+len(header)+len(body))
	binary.BigEndian.PutUint16(frame, uint16(len(header)))
	copy(frame[2:], header)
	copy(frame[2+len(header):], body)
	return c.enqueueFrame(frame, true, lane)
}

// ReadJSON reads one message into v. Text frames decode as JSON. A binary
// frame is a data frame (CapBinaryData): 2-byte header length + JSON header +
// raw body; the header decodes into v and — when v is an *Envelope — the body
// lands in Envelope.BinaryPayload for the dispatcher to attach to its
// payload struct. Callers must set a read deadline for a timeout. A
// successful read is inbound proof-of-life either way, so it refreshes the
// liveness stamp the same way a received pong does.
func (c *Conn) ReadJSON(v any) error {
	mt, data, err := c.ws.ReadMessage()
	if err != nil {
		return err
	}
	c.lastSeen.Store(time.Now().UnixNano())
	if aead := c.sessionCipher(); aead != nil {
		// Armed conns carry only sealed binary frames — a plaintext frame
		// here is a downgrade attempt or corruption; fail closed either way.
		if mt != websocket.BinaryMessage {
			return fmt.Errorf("bus: plaintext frame on encrypted connection (opcode %d)", mt)
		}
		tag, plain, err := openSessFrame(aead, data)
		if err != nil {
			return err
		}
		if tag == sessTagText {
			return json.Unmarshal(plain, v)
		}
		return c.readDataFrame(plain, v)
	}
	if mt == websocket.BinaryMessage {
		return c.readDataFrame(data, v)
	}
	return json.Unmarshal(data, v)
}

// readDataFrame decodes one data frame body (CapBinaryData): 2-byte header
// length + JSON header + raw body.
func (c *Conn) readDataFrame(data []byte, v any) error {
	if len(data) < 2 {
		return errors.New("bus: short data frame")
	}
	hlen := int(binary.BigEndian.Uint16(data))
	if len(data) < 2+hlen {
		return errors.New("bus: truncated data frame header")
	}
	if err := json.Unmarshal(data[2:2+hlen], v); err != nil {
		return err
	}
	if env, ok := v.(*Envelope); ok {
		env.BinaryPayload = data[2+hlen:]
	}
	return nil
}

// SeenWithin reports whether the conn produced inbound proof-of-life within
// the last d. A conn silent longer than that is treated as dead even if its
// socket has not noticed yet (the half-dead-TCP case, P1-7).
func (c *Conn) SeenWithin(d time.Duration) bool {
	last := c.lastSeen.Load()
	return last > 0 && time.Since(time.Unix(0, last)) < d
}

// Live reports whether this conn is still demonstrably alive: inbound
// proof-of-life within the keepalive bound. Same-id duplicate sessions use
// it for arbitration — a live incumbent keeps the peer edge instead of being
// swapped out every time a sibling process dials.
func (c *Conn) Live() bool {
	return c.SeenWithin(pongWait)
}

// LiveWithin is SeenWithin under a caller-chosen bound: the registry's
// arbitration window is a Core-level knob (tests shrink it; zero means
// "never trust the incumbent"), so arbitration consults this form.
func (c *Conn) LiveWithin(d time.Duration) bool {
	return c.SeenWithin(d)
}

// RTT returns the last measured ping/pong round trip on this link, or 0
// before the first sample. It is the edge weight the mesh's weighted
// shortest-path routing consumes (docs/protocol.md).
func (c *Conn) RTT() time.Duration {
	return time.Duration(c.rttNanos.Load())
}

// Close closes the underlying socket and fails the writer loop so queued
// senders unblock with an error instead of waiting forever.
func (c *Conn) Close() error {
	c.failQueued()
	return c.ws.Close()
}

// ResetReadDeadline restores the normal keepalive read deadline (pongWait).
// Callers should invoke this once a hello handshake succeeds.
func (c *Conn) ResetReadDeadline() error {
	return c.ws.SetReadDeadline(time.Now().Add(pongWait))
}

// Server listens for inbound node connections.
type Server struct {
	addr     string
	logger   *slog.Logger
	onConn   func(*Conn) // called once the socket is up; must block while the conn is alive
	upgrader websocket.Upgrader

	maxConns      int
	maxConnsPerIP int
	mu            sync.Mutex
	active        int
	activePerIP   map[string]int

	helloTimeout time.Duration // per-server hello deadline; tests can shorten it

	// Bind state. Listen binds the socket itself and blocks for the server's
	// lifetime, so a caller that needs the chosen address (":0" in a test) or
	// a "now accepting" signal has no other place to read them from.
	boundAddr string
	ready     chan struct{}
	readyOnce sync.Once
	onBound   func(string)
}

// NewServer creates a WebSocket server on addr. onConn is invoked once the
// socket upgrades — the hello handshake that binds a peer identity happens
// inside it, on the conn's read loop. onConn must block while the connection
// is alive so the server can accurately enforce connection limits.
func NewServer(addr string, logger *slog.Logger, onConn func(*Conn)) *Server {
	return &Server{
		addr:   addr,
		logger: logger,
		onConn: onConn,
		upgrader: websocket.Upgrader{
			// Node-to-node Go clients send no Origin header; a browser would.
			// Reject any Origin so a cross-site page cannot open a WebSocket to
			// this node's control channel (the PWA talks HTTP on the panel port,
			// never here).
			CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" },
			// Bound the upgrade handshake itself: the server's
			// ReadHeaderTimeout only covers the request headers, so without
			// this a stalled handshake write could hold a handler slot
			// (and its counted connection) indefinitely.
			HandshakeTimeout: 5 * time.Second,
		},
		activePerIP:  make(map[string]int),
		helloTimeout: defaultHelloTimeout,
		ready:        make(chan struct{}),
	}
}

// Addr returns the address the listener actually bound to, or the configured
// address while no listener has bound yet.
//
// It exists for the port-0 case: a caller that asks the kernel for an
// ephemeral port needs to learn which one it got, and Listen blocks serving,
// so reading it back afterwards is not an option.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.addr
}

// Ready is closed once the listener is bound and accepting connections.
//
// A caller that starts Listen in a goroutine must wait on this instead of
// sleeping a guessed interval: the bind completes whenever the scheduler gets
// to it, and a fixed sleep is a race on a loaded machine. Callers that also
// need bind failures must select on this and on their own Listen-error
// channel — a failed bind never closes Ready.
func (s *Server) Ready() <-chan struct{} { return s.ready }

// OnBound registers a callback invoked once the listener is bound, with the
// address that was actually bound ("127.0.0.1:0" reports the chosen port).
//
// Unlike Ready, this carries the address to a caller that advertises itself
// (the Core's listen address feeds hello payloads and discovery beacons).
// The callback runs on Listen's goroutine before Ready closes and before the
// accept loop starts, so it must not block — and anything it stores is
// visible to a caller once Ready fires.
func (s *Server) OnBound(fn func(addr string)) {
	s.mu.Lock()
	s.onBound = fn
	s.mu.Unlock()
}

// SetLimits configures the global and per-IP concurrent connection limits.
// A limit <= 0 means unlimited.
func (s *Server) SetLimits(maxConns, maxConnsPerIP int) {
	s.mu.Lock()
	s.maxConns = maxConns
	s.maxConnsPerIP = maxConnsPerIP
	s.mu.Unlock()
}

// Listen blocks serving WebSocket requests until ctx is done.
//
// The bind happens here, synchronously, before anything is announced or
// served. ListenAndServe would do the same bind internally but reports the
// failure only after the fact, which meant the "websocket listening" line was
// printed first: a daemon whose port was already held logged that it was
// listening, then logged the bind failure, and repeated both every retry. The
// announcement is now true when it is printed, and a bind error comes back to
// the caller as a return value instead of racing a goroutine.
func (s *Server) Listen(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handle)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}

	// Publish the bound address before the accept loop starts: the socket
	// already accepts (the kernel queues the handshake), so a dialer that
	// reacts to Ready/OnBound cannot race the listener.
	//
	// OnBound runs before Ready closes so Ready is a full barrier: a caller
	// that waits for it and then reads whatever the callback stored (the
	// Core's advertised address) can never observe the old value. Closing
	// Ready first made that read a data race in practice.
	bound := ln.Addr().String()
	s.mu.Lock()
	s.boundAddr = bound
	onBound := s.onBound
	s.mu.Unlock()
	if onBound != nil {
		onBound(bound)
	}
	s.readyOnce.Do(func() { close(s.ready) })

	errCh := make(chan error, 1)
	guard.Go(s.logger, "bus: accept loop", nil, func() {
		s.logger.Info("websocket listening", "addr", bound)
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	})

	select {
	case <-ctx.Done():
		s.logger.Info("websocket server stopping")
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return srv.Shutdown(shCtx)
	case err := <-errCh:
		return err
	}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}

	s.mu.Lock()
	if s.maxConns > 0 && s.active >= s.maxConns {
		s.mu.Unlock()
		s.logger.Warn("connection limit reached", "remote", r.RemoteAddr)
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	if s.maxConnsPerIP > 0 && s.activePerIP[ip] >= s.maxConnsPerIP {
		s.mu.Unlock()
		s.logger.Warn("per-IP connection limit reached", "remote", r.RemoteAddr, "ip", ip)
		http.Error(w, "too many connections from this IP", http.StatusServiceUnavailable)
		return
	}
	s.active++
	s.activePerIP[ip]++
	s.mu.Unlock()

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.dec(ip)
		s.logger.Warn("upgrade failed", "err", err)
		return
	}
	conn := newConn(ws, s.logger)
	// The first message from a peer is hello; give it a short, bounded window
	// to authenticate before the normal pong/keepalive deadline takes over.
	_ = conn.ws.SetReadDeadline(time.Now().Add(s.helloTimeout))
	s.logger.Info("inbound connection", "remote", r.RemoteAddr)
	// The Core loop drives reads via a Reader; onConn must block while the
	// connection is alive so the server can accurately account for limits.
	// Guarded synchronously (not guard.Go): a panic in one connection's read
	// loop is logged and closes only that connection — a hostile or buggy peer
	// must not be able to crash the whole node.
	guard.Call(s.logger, "bus: conn read loop "+r.RemoteAddr, func() { _ = conn.Close() }, func() {
		s.onConn(conn)
	})
	s.dec(ip)
}

func (s *Server) dec(ip string) {
	s.mu.Lock()
	s.active--
	if s.active < 0 {
		s.active = 0
	}
	s.activePerIP[ip]--
	if s.activePerIP[ip] <= 0 {
		delete(s.activePerIP, ip)
	}
	s.mu.Unlock()
}

// Client dials a peer and returns a connected Conn (after hello exchange is
// handled by the caller).
type Client struct {
	url    string
	logger *slog.Logger
	dialer *websocket.Dialer
}

// NewClient creates a client for a ws:// or wss:// endpoint.
func NewClient(url string, logger *slog.Logger) *Client {
	return &Client{
		url:    url,
		logger: logger,
		dialer: &websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  &tls.Config{InsecureSkipVerify: false},
		},
	}
}

// Dial establishes a connection. Callers should then send hello and start
// reading.
func (c *Client) Dial(ctx context.Context) (*Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, _, err := c.dialer.DialContext(dialCtx, c.url, nil)
	if err != nil {
		return nil, err
	}
	return newConn(ws, c.logger), nil
}
