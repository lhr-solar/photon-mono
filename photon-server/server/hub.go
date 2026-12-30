package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"server/dbc"
)

const (
	wireProtocol     = 2
	readLimit        = 64 << 10 // largest message a client may send
	wireWriteTimeout = 5 * time.Second
	sendQueue        = 64 // control messages queued for a client before it is too slow
	liveQueue        = 4  // live messages queued for a client; the pusher waits when full
	tileQueue        = 4  // tile pieces queued for a client; the tile sender waits when full
	bulkQueue        = 16 // bulk messages queued for a client (video, later)
	// liveBurst is how many live messages the writer sends in a row while tile
	// pieces wait. Then one tile piece goes, so a busy live stream cannot starve
	// tiles into tileSendStall, and live waits behind at most one tile piece.
	liveBurst        = 8
	wireHelloTimeout = 5 * time.Second
	wireIdleTimeout  = 5 * time.Second // a client silent this long is dropped
	stopTimeout      = 2 * time.Second
)

// currentHub is the running client hub, for the metadata. It is nil when
// the client listeners are not running.
var currentHub atomic.Pointer[hub]

// hub is the client server: its listeners, the clients past hello, and
// the catalog they are sent.
type hub struct {
	gate         *ClientGate
	verifier     *accessVerifier     // Cloudflare Access check; nil when that listener is off
	allowedUsers map[string]struct{} // optional explicit LHR email allowlist (no @domain wildcards)
	apiKeys      *apiKeyStore        // per-user API keys for /v2 subscriptions; nil when off
	webDir       string              // static bundle served at /; empty for none
	mcpURL      string
	trustCFIP   bool           // count loopback clients by CF-Connecting-IP (-trust-cf-ip)
	liveRun     func() string  // the frame session ID, or "" when there is none
	ring        *liveRing      // the recent CAN frames that live clients read
	liveWindow  time.Duration  // how far back a new subscription starts (-live-seconds); 0 = the oldest frame
	querier     *influxQuerier // history queries; nil when InfluxDB is off
	coverage    runCoverage    // seconds with data per run, for the runs list
	tiles       *tileCache     // the sealed tiles of the live run
	tilesServed atomic.Uint64  // tile requests answered
	tileStalls  atomic.Uint64  // streaming tiles stopped because the client read nothing
	spans       runSpans       // the spans of runs, read from the session table
	runDBCs     runDBCCache    // run ID -> dbc_sha and historical signal_def scaling
	tickets     *exportTickets // one-time tickets for /export.csv

	video       *VideoStore   // the video clients read; nil when there is none
	videoFrames atomic.Uint64 // video frames queued for clients
	videoBytes  atomic.Uint64 // payload bytes of those frames
	videoSkips  atomic.Uint64 // live video skips: a client fell behind or took no piece for videoStall

	helloTimeout time.Duration
	idleTimeout  time.Duration

	lanListening atomic.Bool
	cfListening  atomic.Bool
	authFailures atomic.Uint64 // hello, token and Access JWT rejections
	gaps         atomic.Uint64 // gap messages sent to live clients that fell behind
	liveSamples  atomic.Uint64 // decoded samples sent to live clients
	livePauses   atomic.Uint64 // times live data paused for a client's backed-up link

	mu         sync.Mutex
	clients    map[*wireClient]struct{} // clients past hello
	catalog    []byte                   // the current catalog message, or nil
	catalogSHA string
	cat        *dbc.Catalog // the catalog in use, or nil when decoding is off
	signals    []tileSignal // the signals of cat in catalog index order
}

// newHub builds the client hub. Its LAN login is the gate's password.
// Cloudflare Access is checked only when both cfg.CFTeam and cfg.CFAud are set.
// liveRun gives the frame session ID for hello_ack, or "" when there is none; nil
// means "". ring is the live frame ring the clients read; it must not be nil.
// querier answers the history requests; nil means history is off. video is the
// store the clients' video comes from; nil means there is no video.
func newHub(cfg *Config, gate *ClientGate, liveRun func() string, ring *liveRing, querier *influxQuerier, video *VideoStore) *hub {
	h := &hub{
		gate:         gate,
		webDir:       cfg.WebDir,
		mcpURL:       resolveMcpURL(),
		trustCFIP:    cfg.TrustCFIP,
		liveRun:      liveRun,
		ring:         ring,
		liveWindow:   cfg.LiveSeconds,
		querier:      querier,
		video:        video,
		tiles:        newTileCache(),
		spans:        runSpans{m: make(map[string]cachedSpan)},
		tickets:      newExportTickets(),
		helloTimeout: wireHelloTimeout,
		idleTimeout:  wireIdleTimeout,
		clients:      make(map[*wireClient]struct{}),
	}
	if h.liveRun == nil {
		h.liveRun = func() string { return "" }
	}
	if cfg.CFTeam != "" && cfg.CFAud != "" {
		h.verifier = newAccessVerifier(cfg.CFTeam, cfg.CFAud)
	}
	return h
}

// emptyCatalog tells clients that decoding is off: no DBCs, no signals.
var emptyCatalog = []byte(`{"type":"catalog","sha":"","buses":[],"messages":[]}`)

// SetCatalog makes c the catalog that clients get. Every client past hello is
// sent it when its SHA is new. A nil c means decoding is off: clients that had
// a catalog get an empty one, and later hellos get none. A new catalog clears
// every client's subscription, since its signal indexes change meaning.
func (h *hub) SetCatalog(c *dbc.Catalog) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c == nil {
		if h.catalog != nil {
			for cl := range h.clients {
				cl.enqueue(emptyCatalog)
			}
		}
		h.catalog, h.catalogSHA = nil, ""
		h.cat, h.signals = nil, nil
		h.dropSubscriptions()
		return
	}
	if h.catalog != nil && c.SHA == h.catalogSHA {
		return
	}
	msg := catalogJSON(c)
	if msg == nil {
		return
	}
	h.catalog, h.catalogSHA = msg, c.SHA
	h.cat, h.signals = c, catalogSignals(c)
	h.dropSubscriptions()
	for cl := range h.clients {
		cl.enqueue(msg)
	}
}

// handler serves the WebSocket at /v2 and, when there is a web dir, the bundle
// at /. cf says whether the listener sits behind Cloudflare Access.
func (h *hub) handler(cf bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2", func(w http.ResponseWriter, r *http.Request) {
		h.serveWS(w, r, cf)
	})
	mux.HandleFunc("GET /export.csv", func(w http.ResponseWriter, r *http.Request) {
		h.serveExport(w, r, cf)
	})
	mux.HandleFunc("POST /api/keys", func(w http.ResponseWriter, r *http.Request) {
		h.serveCreateAPIKey(w, r, cf)
	})
	mux.HandleFunc("GET /api/keys", func(w http.ResponseWriter, r *http.Request) {
		h.serveListAPIKeys(w, r, cf)
	})
	mux.HandleFunc("DELETE /api/keys/{id}", func(w http.ResponseWriter, r *http.Request) {
		h.serveRevokeAPIKey(w, r, cf)
	})
	mcp := mcpProxy(h.mcpURL)
	for _, p := range mcpPaths {
		mux.Handle(p, mcp)
	}
	if h.webDir != "" {
		mux.Handle("/", http.FileServer(http.Dir(h.webDir)))
	}
	return mux
}

// serveWS runs one client connection from upgrade to close: admission, the
// login and hello, then messages until the client leaves or goes quiet.
func (h *hub) serveWS(w http.ResponseWriter, r *http.Request, cf bool) {
	ip := clientIP(r, h.trustCFIP)
	if err := h.gate.AdmitIP(ip); err != nil {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer h.gate.ReleaseIP(ip)

	email := ""
	keyUser := ""
	if tok := bearerToken(r); strings.HasPrefix(tok, apiKeyPrefix) {
		rec, ok := h.apiKeys.Verify(tok)
		if !ok {
			h.authFailures.Add(1)
			log.Printf("[photon-server] client api key rejected from %s", ip)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		keyUser = "key:" + rec.Owner + ":" + rec.ID
	} else if cf {
		var err error
		if email, err = h.verifyAccess(r); err != nil {
			h.authFailures.Add(1)
			log.Printf("[photon-server] client access rejected from %s: %v", ip, err)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}

	conn, err := wsAccept(w, r)
	if err != nil {
		return // Accept has already answered the request
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimit)

	user, acks, ok := h.admitHello(r.Context(), conn, ip, email, keyUser, cf)
	if !ok {
		return
	}
	c := newWireClient(conn)
	c.hub = h
	c.user = user
	if acks {
		c.flow.enable()
	}
	h.register(c, user)
	go c.writeLoop()
	go c.pushLive(h)
	defer close(c.done)
	defer h.unregister(c)
	c.readLoop(r.Context(), h.idleTimeout)
}

// verifyAccess checks the Cloudflare Access token on r and returns its email.
// When an explicit LHR allowlist is configured, the verified email must be on it.
func (h *hub) verifyAccess(r *http.Request) (string, error) {
	if h.verifier == nil {
		return "", errors.New("cloudflare access is not configured")
	}
	email, err := h.verifier.Verify(r.Header.Get("Cf-Access-Jwt-Assertion"))
	if err != nil {
		return "", err
	}
	if len(h.allowedUsers) > 0 {
		norm, ok := normalizeAllowedEmail(email)
		if !ok {
			return "", errors.New("user email is not valid")
		}
		if _, ok := h.allowedUsers[norm]; !ok {
			return "", errors.New("user is not on the LHR allowlist")
		}
	}
	return email, nil
}

// admitHello reads the first message, which must be a hello that passes the
// login, and returns the user it names and whether the client sends acks. A
// connection that fails is closed here.
func (h *hub) admitHello(ctx context.Context, conn *wsConn, ip, email, keyUser string, cf bool) (user string, acks, ok bool) {
	rctx, cancel := context.WithTimeout(ctx, h.helloTimeout)
	typ, data, err := conn.Read(rctx)
	cancel()
	var hello struct {
		Type     string `json:"type"`
		Protocol int    `json:"protocol"`
		Token    string `json:"token"`
		Acks     bool   `json:"acks"`
	}
	if err != nil || typ != wsText || json.Unmarshal(data, &hello) != nil || hello.Type != "hello" {
		h.reject(conn, ip, "hello expected")
		return "", false, false
	}
	if hello.Protocol != wireProtocol {
		_ = writeText(conn, encodeJSON(wireError{Type: "error", Code: "protocol", Message: "protocol 2 required"}))
		h.reject(conn, ip, "protocol 2 required")
		return "", false, false
	}
	if keyUser != "" {
		return keyUser, hello.Acks, true
	}
	if cf {
		return email, hello.Acks, true
	}
	if strings.HasPrefix(hello.Token, apiKeyPrefix) {
		if rec, ok := h.apiKeys.Verify(hello.Token); ok {
			return "key:" + rec.Owner + ":" + rec.ID, hello.Acks, true
		}
	}
	if err := h.gate.CheckToken(ip, hello.Token); err != nil {
		h.reject(conn, ip, "bad token")
		return "", false, false
	}
	return "lan:" + ip, hello.Acks, true
}

// reject closes a connection that failed its hello or its login, with policy
// violation 1008 and the reason.
func (h *hub) reject(conn *wsConn, ip, reason string) {
	h.authFailures.Add(1)
	log.Printf("[photon-server] client connection from %s closed: %s", ip, reason)
	_ = conn.Close(wsStatusPolicyViolation, reason)
}

// register makes c a client past hello. Its hello_ack and then the current
// catalog, if there is one, are queued under h.mu, so a catalog that changes
// later cannot overtake them.
func (h *hub) register(c *wireClient, user string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// "acks": the server takes ack messages, so a client may send them (flow.go).
	features := []string{"acks", "catalog", "live", "runs", "tiles"}
	if h.video != nil {
		features = append(features, "video")
	}
	c.enqueue(encodeJSON(wireHelloAck{
		Type:         "hello_ack",
		Protocol:     wireProtocol,
		Server:       "photon-server",
		User:         user,
		ServerTimeNS: time.Now().UnixNano(),
		CatalogSHA:   h.catalogSHA,
		LiveRun:      h.liveRun(),
		Levels:       tileLevelMS,
		Features:     features,
	}))
	if h.catalog != nil {
		c.enqueue(h.catalog)
	}
	h.clients[c] = struct{}{}
}

func (h *hub) unregister(c *wireClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, c)
}

// closeClients closes every client past hello. Each one's reader ends when the
// peer answers the close or the close wait runs out, and its handler then
// returns; this waits for those handlers until ctx is done, then drops the
// connections that are left.
func (h *hub) closeClients(ctx context.Context) {
	h.mu.Lock()
	clients := make([]*wireClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		_ = c.conn.Close(wsStatusGoingAway, "server stopping")
	}
	for _, c := range clients {
		select {
		case <-c.done:
		case <-ctx.Done():
		}
	}
	for _, c := range clients {
		_ = c.conn.CloseNow()
	}
}

// wireClient is one connection past hello. From registration on, only its writer
// goroutine writes to conn; everything else queues on one of the four queues.
type wireClient struct {
	conn    *wsConn
	hub     *hub          // the hub the client is on; set before its reader starts
	user    string        // who logged in, as hello_ack names them
	control chan outMsg   // replies and catalogs; sent first
	live    chan outMsg   // LiveSamples and Gap; the pusher waits when full
	tileQ   chan outMsg   // tile pieces, and a tile_error that must follow them; after live
	bulk    chan outMsg   // bulk data such as video; sent when the others are empty
	liveRun int           // live messages sent since the last tile piece; the writer's own
	done    chan struct{} // closed when the connection's handler returns
	closing sync.Once     // closes a client whose control queue is full, once

	sub   atomic.Pointer[liveSub] // the message IDs the client subscribed to, or nil
	resub chan struct{}           // says the subscription changed; cap 1

	flow flowState // what the client has acked, when its hello said acks (flow.go)
	// What the pusher does about a backed-up link, for the observer (live_thin.go).
	liveThinNS atomic.Int64 // the thinning interval; 0 sends every sample
	livePaused atomic.Bool  // live data waits for the link

	tileMu sync.Mutex
	tiles  map[uint32]*tileRequest // tile requests in flight, by qid

	videoMu sync.Mutex   // guards vid
	vid     *videoPusher // the client's video pusher, or nil
}

// outMsg is one message waiting for the writer. For a binary message the writer
// stamps the seq field of the header, so data must be a whole message. buf, when
// set, is the pool buffer data is in; the writer gives it back once the message is
// written.
type outMsg struct {
	typ  wsMessageType
	data []byte
	buf  *pieceBuf
}

// release gives back the pool buffer of m, if it has one.
func (m outMsg) release() {
	if m.buf != nil {
		m.buf.release()
	}
}

// newWireClient wraps a connection that has passed hello. Nothing is queued yet.
func newWireClient(conn *wsConn) *wireClient {
	return &wireClient{
		conn:    conn,
		control: make(chan outMsg, sendQueue),
		live:    make(chan outMsg, liveQueue),
		tileQ:   make(chan outMsg, tileQueue),
		bulk:    make(chan outMsg, bulkQueue),
		done:    make(chan struct{}),
		resub:   make(chan struct{}, 1),
		tiles:   make(map[uint32]*tileRequest),
	}
}

// enqueue queues a text message on the control queue. A client whose queue is
// full cannot keep up, so it is closed, and nothing waits for that to finish.
func (c *wireClient) enqueue(msg []byte) {
	if msg == nil {
		return
	}
	select {
	case c.control <- outMsg{typ: wsText, data: msg}:
	default:
		c.closing.Do(func() {
			go func() { _ = c.conn.Close(wsStatusPolicyViolation, "too slow") }()
		})
	}
}

// enqueueLive queues a live message, waiting for room in the live queue. It
// returns false, without queueing, once the client is done.
func (c *wireClient) enqueueLive(m outMsg) bool {
	select {
	case c.live <- m:
		return true
	case <-c.done:
		return false
	}
}

// enqueueError queues an error message with a code and a readable message.
func (c *wireClient) enqueueError(code, message string) {
	c.enqueue(encodeJSON(wireError{Type: "error", Code: code, Message: message}))
}

// next returns the message to send next: control first, then live, then tile
// pieces, then bulk. After liveBurst live messages in a row, a waiting tile piece
// goes before the next live one. While the client has flowWindow bytes in flight,
// tile pieces and bulk wait for an ack; control and live still go. It waits while
// nothing can be sent, and returns false once the client is done. Only the writer
// calls it.
func (c *wireClient) next() (outMsg, bool) {
	for {
		select {
		case m := <-c.control:
			return m, true
		default:
		}
		held := c.flow.held()
		if !held && c.liveRun >= liveBurst {
			select {
			case m := <-c.tileQ:
				c.liveRun = 0
				return m, true
			default:
			}
		}
		select {
		case m := <-c.live:
			c.liveRun++
			return m, true
		default:
		}
		if held {
			select {
			case m := <-c.control:
				return m, true
			case m := <-c.live:
				c.liveRun++
				return m, true
			case <-c.flow.acks():
				continue // look again: the ack may have made room
			case <-c.done:
				return outMsg{}, false
			}
		}
		select {
		case m := <-c.tileQ:
			c.liveRun = 0
			return m, true
		default:
		}
		select {
		case m := <-c.control:
			return m, true
		case m := <-c.live:
			c.liveRun++
			return m, true
		case m := <-c.tileQ:
			c.liveRun = 0
			return m, true
		case m := <-c.bulk:
			return m, true
		case <-c.done:
			return outMsg{}, false
		}
	}
}

// writeLoop sends queued messages until the handler returns. Each binary message
// gets the next seq, in the order the messages go out. A failed write means the
// connection is gone, so it is closed, which also ends the reads. A pooled buffer
// is given back once its message is written, or once the writer stops with the
// message still queued.
func (c *wireClient) writeLoop() {
	defer c.releaseQueued()
	var seq uint32
	for {
		m, ok := c.next()
		if !ok {
			return
		}
		if m.typ == wsBinary {
			binary.LittleEndian.PutUint32(m.data[4:8], seq)
			// Recorded before the write, so an ack that comes back at once finds it.
			c.flow.wrote(seq, len(m.data), time.Now())
			seq++
		}
		err := writeWS(c.conn, m.typ, m.data)
		m.release()
		if err != nil {
			_ = c.conn.CloseNow()
			return
		}
	}
}

// releaseQueued gives back the pool buffers of the live, tile and bulk messages
// still queued. Messages queued after this may keep their buffers; they are then
// left to the garbage collector.
func (c *wireClient) releaseQueued() {
	for {
		select {
		case m := <-c.live:
			m.release()
		case m := <-c.tileQ:
			m.release()
		case m := <-c.bulk:
			m.release()
		default:
			return
		}
	}
}

// readLoop handles messages from a client past hello until it leaves or sends
// nothing for idle. Any message, a ping included, counts as activity.
func (c *wireClient) readLoop(ctx context.Context, idle time.Duration) {
	for {
		rctx, cancel := context.WithTimeout(ctx, idle)
		typ, data, err := c.conn.Read(rctx)
		cancel()
		if err != nil {
			return
		}
		c.handle(typ, data)
	}
}

// handle answers one message from a client past hello. Unknown types get an error
// that says so.
func (c *wireClient) handle(typ wsMessageType, data []byte) {
	if typ == wsBinary {
		c.enqueueError("unexpected_binary", "binary messages are not supported yet")
		return
	}
	var msg struct {
		Type string          `json:"type"`
		TMS  json.RawMessage `json:"t_ms"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		c.enqueueError("bad_json", "message is not a JSON object")
		return
	}
	switch msg.Type {
	case "ping":
		c.enqueue(encodeJSON(wirePong{Type: "pong", TMS: msg.TMS}))
	case "ack":
		c.handleAck(data)
	case "subscribe":
		c.subscribe(data)
	case "runs_list":
		c.startRuns()
	case "tile_request":
		c.startTile(data)
	case "tile_cancel":
		c.cancelTile(data)
	case "video_subscribe":
		c.subscribeVideo(data)
	case "video_seek":
		c.seekVideo(data)
	case "export_ticket_request":
		c.startExportTicket()
	case "":
		c.enqueueError("unknown_type", "message has no type")
	default:
		c.enqueueError("unknown_type", msg.Type+" is not supported yet")
	}
}

// handleAck takes an ack: the seq of the last binary message the client handled.
// An ack without a seq is an error; one from a client whose hello did not say acks
// changes nothing.
func (c *wireClient) handleAck(data []byte) {
	var msg struct {
		Seq *uint32 `json:"seq"`
	}
	if err := json.Unmarshal(data, &msg); err != nil || msg.Seq == nil {
		c.enqueueError("bad_ack", "ack needs the seq of a binary message")
		return
	}
	c.flow.ack(*msg.Seq, time.Now())
}

// wireHelloAck is the reply to a good hello.
type wireHelloAck struct {
	Type         string   `json:"type"`
	Protocol     int      `json:"protocol"`
	Server       string   `json:"server"`
	User         string   `json:"user"`
	ServerTimeNS int64    `json:"server_time_ns"`
	CatalogSHA   string   `json:"catalog_sha"`
	LiveRun      string   `json:"live_run"`
	Levels       []int    `json:"levels"`
	Features     []string `json:"features"`
}

// wirePong echoes the t_ms of a ping exactly as the client sent it.
type wirePong struct {
	Type string          `json:"type"`
	TMS  json.RawMessage `json:"t_ms"`
}

// wireError is an error the client can act on, by its code.
type wireError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// encodeJSON returns v as JSON, or nil after logging why it cannot be encoded.
func encodeJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("[photon-server] client message not encoded: %v", err)
		return nil
	}
	return b
}

// writeText sends one text message on conn, giving up after wireWriteTimeout.
func writeText(conn *wsConn, msg []byte) error {
	return writeWS(conn, wsText, msg)
}

// writeWS sends one message of type typ on conn, giving up after wireWriteTimeout.
func writeWS(conn *wsConn, typ wsMessageType, msg []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), wireWriteTimeout)
	defer cancel()
	return conn.Write(ctx, typ, msg)
}

// startClients opens the client listeners: the LAN one on cfg.Host:cfg.ClientPort,
// and the Cloudflare one on 127.0.0.1:cfg.CFPort when Access is configured. A
// listener that cannot start is logged and left off. Cancelling ctx ends every
// connection. The returned stop shuts the listeners and closes the clients.
func startClients(ctx context.Context, cfg *Config, h *hub) (stop func()) {
	var servers []*http.Server
	serve := func(name, addr string, cf bool) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Printf("[photon-server] client %s listener not started on %s: %v", name, addr, err)
			return
		}
		srv := &http.Server{
			Handler:           h.handler(cf),
			BaseContext:       func(net.Listener) context.Context { return ctx },
			ReadHeaderTimeout: 10 * time.Second,
		}
		servers = append(servers, srv)
		go func() { _ = srv.Serve(ln) }()
		if cf {
			h.cfListening.Store(true)
		} else {
			h.lanListening.Store(true)
		}
		log.Printf("[photon-server] client %s listening on %s (WebSocket /v2)", name, addr)
	}

	if cfg.ClientPort != 0 {
		serve("LAN", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.ClientPort)), false)
	} else {
		log.Printf("[photon-server] client LAN listener off (-client-port is 0)")
	}
	switch {
	case cfg.CFPort == 0:
		log.Printf("[photon-server] client Cloudflare listener off (-cf-port is 0)")
	case h.verifier == nil:
		log.Printf("[photon-server] client Cloudflare listener off (set -cf-team and -cf-aud)")
	default:
		serve("Cloudflare", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.CFPort)), true)
	}

	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), stopTimeout)
		defer cancel()
		for _, srv := range servers {
			_ = srv.Shutdown(stopCtx)
		}
		h.closeClients(stopCtx)
	}
}

// clientIP is the address the gate counts a connection against. Behind the
// Cloudflare tunnel (cloudflared on this host) every browser's peer is
// 127.0.0.1, so one browser retrying a wrong password held the login cooldown
// on everyone. With trustCF (-trust-cf-ip), a loopback client is counted by the
// visitor's own address from CF-Connecting-IP, which Cloudflare sets and
// overwrites. It is off by default: any other loopback client (an SSH -R
// tunnel, a local proxy) could set the header and dodge the cooldown.
func clientIP(r *http.Request, trustCF bool) string {
	ip := remoteHost(r.RemoteAddr)
	if !trustCF {
		return ip
	}
	if parsed := net.ParseIP(ip); parsed == nil || !parsed.IsLoopback() {
		return ip
	}
	if cf := net.ParseIP(strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip"))); cf != nil {
		return cf.String()
	}
	return ip
}

// remoteHost is the host part of an HTTP peer address.
func remoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}
