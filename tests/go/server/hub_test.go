package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"server/dbc"
)

// testCatalog is the car's DBC set, loaded once.
var testCatalog = sync.OnceValues(func() (*dbc.Catalog, error) {
	return dbc.Load("../dbc/spec/dbc", DefaultCANConfig().SampleRates)
})

func loadTestCatalog(t *testing.T) *dbc.Catalog {
	t.Helper()
	c, err := testCatalog()
	if err != nil {
		t.Fatalf("load DBCs: %v", err)
	}
	return c
}

// newTestHub returns a LAN hub whose password is "secret" and whose live run is
// "run-test".
func newTestHub(t *testing.T) *hub {
	t.Helper()
	return newHub(&Config{Password: "secret"}, NewClientGate("secret"), func() string { return "run-test" }, newLiveRing(liveRingMinFrames), nil, nil)
}

// serveHub serves h on a test server and returns the WebSocket URL of /v2.
func serveHub(t *testing.T, h *hub, cf bool) string {
	t.Helper()
	srv := httptest.NewServer(h.handler(cf))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http") + "/v2"
}

// dialHub opens a WebSocket to url with the given request headers.
func dialHub(t *testing.T, url string, hdr http.Header) *wsConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := wsDial(ctx, url, hdr)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	// The catalog is bigger than the default 1 MiB limit allows for later growth.
	conn.SetReadLimit(4 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// sendJSON writes v as one text message.
func sendJSON(t *testing.T, conn *wsConn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, wsText, b); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// readMsg returns the next message, which must be text.
func readMsg(t *testing.T, conn *wsConn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != wsText {
		t.Fatalf("got a binary message, want text")
	}
	return data
}

// readInto decodes the next message into v.
func readInto(t *testing.T, conn *wsConn, v any) {
	t.Helper()
	data := readMsg(t, conn)
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode %q: %v", data, err)
	}
}

// closeError reads until the connection ends and returns the error that ended it.
func closeError(t *testing.T, conn *wsConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			return err
		}
	}
}

// expectCloseStatus checks that the connection ends with the given close status.
func expectCloseStatus(t *testing.T, conn *wsConn, want wsStatusCode) {
	t.Helper()
	err := closeError(t, conn)
	if got := wsCloseStatus(err); got != want {
		t.Fatalf("connection ended with status %d (%v), want %d", got, err, want)
	}
}

// hello is a hello message with the given protocol and token.
func hello(protocol int, token string) map[string]any {
	return map[string]any{"type": "hello", "protocol": protocol, "client": "test", "token": token}
}

// helloAck is the hello_ack the server sends, as the tests read it.
type helloAck struct {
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

// wireCatalog is the catalog message as the tests read it.
type wireCatalog struct {
	Type     string   `json:"type"`
	SHA      string   `json:"sha"`
	Buses    []string `json:"buses"`
	Messages []struct {
		ID      uint32 `json:"id"`
		Name    string `json:"name"`
		Bus     int    `json:"bus"`
		Signals []struct {
			Index   int     `json:"index"`
			Name    string  `json:"name"`
			Unit    string  `json:"unit"`
			Min     float64 `json:"min"`
			Max     float64 `json:"max"`
			Integer bool    `json:"integer"`
			Mux     int16   `json:"mux"`
		} `json:"signals"`
	} `json:"messages"`
}

func TestV2HelloAckThenCatalog(t *testing.T) {
	h := newTestHub(t)
	cat := loadTestCatalog(t)
	h.SetCatalog(cat)
	conn := dialHub(t, serveHub(t, h, false), nil)

	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)
	if ack.Type != "hello_ack" || ack.Protocol != 2 || ack.Server != "photon-server" {
		t.Fatalf("hello_ack = %+v", ack)
	}
	if ack.User != "lan:127.0.0.1" {
		t.Fatalf("user = %q, want lan:127.0.0.1", ack.User)
	}
	if ack.CatalogSHA != cat.SHA || ack.LiveRun != "run-test" || ack.ServerTimeNS == 0 {
		t.Fatalf("hello_ack = %+v, want catalog_sha %q and live_run run-test", ack, cat.SHA)
	}
	wantFeatures := []string{"acks", "catalog", "live", "runs", "tiles"}
	if !slices.Equal(ack.Levels, []int{0, 10, 100, 1000, 10000, 60000, 600000}) || !slices.Equal(ack.Features, wantFeatures) {
		t.Fatalf("levels %v features %v, want the tile levels and %v", ack.Levels, ack.Features, wantFeatures)
	}

	var msg wireCatalog
	readInto(t, conn, &msg)
	if msg.Type != "catalog" || msg.SHA != cat.SHA {
		t.Fatalf("catalog type %q sha %q, want catalog %q", msg.Type, msg.SHA, cat.SHA)
	}
	if len(msg.Buses) != len(cat.Buses) {
		t.Fatalf("buses %v, want %v", msg.Buses, cat.Buses)
	}
	for i := range cat.Buses {
		if msg.Buses[i] != cat.Buses[i] {
			t.Fatalf("buses %v, want %v", msg.Buses, cat.Buses)
		}
	}
	if len(msg.Messages) != len(cat.Messages) {
		t.Fatalf("%d messages, want %d", len(msg.Messages), len(cat.Messages))
	}

	// Every message and signal matches the DBC, and signal indexes run 0..N-1.
	index := 0
	for i, m := range cat.Messages {
		got := msg.Messages[i]
		if got.ID != m.ID || got.Name != m.Name {
			t.Fatalf("message %d = %+v, want %s (id %d)", i, got, m.Name, m.ID)
		}
		wantBus := -1
		for b, name := range cat.Buses {
			if name == m.Bus {
				wantBus = b
			}
		}
		if got.Bus != wantBus {
			t.Fatalf("message %s bus %d, want %d", m.Name, got.Bus, wantBus)
		}
		if len(got.Signals) != len(m.Signals) {
			t.Fatalf("message %s has %d signals, want %d", m.Name, len(got.Signals), len(m.Signals))
		}
		for j := range m.Signals {
			s, gs := &m.Signals[j], got.Signals[j]
			if gs.Index != index {
				t.Fatalf("%s.%s index %d, want %d", m.Name, s.Name, gs.Index, index)
			}
			index++
			wantInteger := s.Kind == dbc.Integer && s.Factor == 1 && s.Offset == 0
			if gs.Name != s.Name || gs.Unit != s.Unit || gs.Min != s.Min || gs.Max != s.Max || gs.Integer != wantInteger || gs.Mux != s.Mux {
				t.Fatalf("%s.%s = %+v, want the DBC's %+v (integer %v)", m.Name, s.Name, gs, s, wantInteger)
			}
		}
	}
	if index == 0 {
		t.Fatal("catalog has no signals")
	}

	// A known message from the spec: wire ID 81 is BPSCommand, on CarCAN.
	found := false
	for _, m := range msg.Messages {
		if m.ID != 81 {
			continue
		}
		found = true
		if m.Name != "BPSCommand" || m.Bus < 0 || msg.Buses[m.Bus] != "CarCAN" {
			t.Fatalf("wire ID 81 = %+v, want BPSCommand on CarCAN", m)
		}
	}
	if !found {
		t.Fatal("no message with wire ID 81")
	}
}

func TestV2BadTokenCloses1008(t *testing.T) {
	h := newTestHub(t)
	conn := dialHub(t, serveHub(t, h, false), nil)

	sendJSON(t, conn, hello(2, "wrong"))
	expectCloseStatus(t, conn, wsStatusPolicyViolation)
	if n := h.authFailures.Load(); n != 1 {
		t.Fatalf("auth failures = %d, want 1", n)
	}
}

// A client that never says hello is dropped once helloTimeout passes.
func TestV2NoHelloClosesAfterTimeout(t *testing.T) {
	h := newTestHub(t)
	h.helloTimeout = 100 * time.Millisecond
	conn := dialHub(t, serveHub(t, h, false), nil)

	start := time.Now()
	closeError(t, conn)
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("connection stayed open for %v after a %v hello timeout", elapsed, h.helloTimeout)
	}
}

func TestV2ProtocolOneGetsErrorThenClose(t *testing.T) {
	h := newTestHub(t)
	conn := dialHub(t, serveHub(t, h, false), nil)

	sendJSON(t, conn, hello(1, "secret"))
	var e struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	readInto(t, conn, &e)
	if e.Type != "error" || e.Code != "protocol" || e.Message != "protocol 2 required" {
		t.Fatalf("error = %+v, want protocol 2 required", e)
	}
	expectCloseStatus(t, conn, wsStatusPolicyViolation)
}

func TestV2PingEchoesT(t *testing.T) {
	h := newTestHub(t) // no catalog, so nothing else arrives after hello_ack
	conn := dialHub(t, serveHub(t, h, false), nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)

	sendJSON(t, conn, map[string]any{"type": "ping", "t_ms": 1700000000123})
	var pong struct {
		Type string          `json:"type"`
		TMS  json.RawMessage `json:"t_ms"`
	}
	readInto(t, conn, &pong)
	if pong.Type != "pong" || string(pong.TMS) != "1700000000123" {
		t.Fatalf("pong = %s %s, want pong 1700000000123", pong.Type, pong.TMS)
	}
}

func TestV2UnknownTypeGetsError(t *testing.T) {
	h := newTestHub(t)
	conn := dialHub(t, serveHub(t, h, false), nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)

	sendJSON(t, conn, map[string]any{"type": "no_such_type"})
	var e struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	readInto(t, conn, &e)
	if e.Type != "error" || e.Code != "unknown_type" {
		t.Fatalf("reply = %+v, want error unknown_type", e)
	}
}

func TestV2BinaryAfterHelloGetsError(t *testing.T) {
	h := newTestHub(t)
	conn := dialHub(t, serveHub(t, h, false), nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, wsBinary, []byte{1, 2, 3}); err != nil {
		t.Fatalf("write: %v", err)
	}
	var e struct {
		Code string `json:"code"`
	}
	readInto(t, conn, &e)
	if e.Code != "unexpected_binary" {
		t.Fatalf("code = %q, want unexpected_binary", e.Code)
	}
}

// A new catalog reaches every client past hello. The same SHA again does not.
func TestV2SetCatalogPushesNewSHA(t *testing.T) {
	h := newTestHub(t)
	cat := loadTestCatalog(t)
	conn := dialHub(t, serveHub(t, h, false), nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)

	h.SetCatalog(cat)
	var first struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	readInto(t, conn, &first)
	if first.Type != "catalog" || first.SHA != cat.SHA {
		t.Fatalf("first catalog = %+v, want %q", first, cat.SHA)
	}

	h.SetCatalog(cat) // same SHA: nothing is sent
	sendJSON(t, conn, map[string]any{"type": "ping", "t_ms": 1})
	var pong struct {
		Type string `json:"type"`
	}
	readInto(t, conn, &pong)
	if pong.Type != "pong" {
		t.Fatalf("after an unchanged catalog got %q, want pong", pong.Type)
	}

	alt := *cat
	alt.SHA = "alt-sha-test"
	h.SetCatalog(&alt)
	var second struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	}
	readInto(t, conn, &second)
	if second.Type != "catalog" || second.SHA != "alt-sha-test" {
		t.Fatalf("second catalog = %+v, want alt-sha-test", second)
	}
}

// After the catalog is cleared, a new client gets no catalog.
func TestV2ClearedCatalogIsNotSent(t *testing.T) {
	h := newTestHub(t)
	h.SetCatalog(loadTestCatalog(t))
	h.SetCatalog(nil)
	conn := dialHub(t, serveHub(t, h, false), nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)
	if ack.CatalogSHA != "" {
		t.Fatalf("catalog_sha = %q after clearing, want empty", ack.CatalogSHA)
	}
	sendJSON(t, conn, map[string]any{"type": "ping", "t_ms": 2})
	var pong struct {
		Type string `json:"type"`
	}
	readInto(t, conn, &pong)
	if pong.Type != "pong" {
		t.Fatalf("got %q after hello_ack, want pong", pong.Type)
	}
}

// Behind Cloudflare Access a request needs a valid token, or it gets HTTP 403.
func TestV2CFNeedsAccessToken(t *testing.T) {
	h := newTestHub(t)
	jwks := newTestJWKS(t)
	h.verifier = newTestVerifier(t, jwks)
	url := serveHub(t, h, true)

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"no header", ""},
		{"bad token", "not-a-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{}
			if tc.token != "" {
				hdr.Set("Cf-Access-Jwt-Assertion", tc.token)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, resp, err := wsDial(ctx, url, hdr)
			if err == nil {
				t.Fatal("dial succeeded without a valid Access token")
			}
			if resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("dial error %v, want HTTP 403", err)
			}
		})
	}
}

// Behind Cloudflare Access the hello needs no LAN token; the user is the email.
func TestV2CFHelloAckUsesEmail(t *testing.T) {
	h := newTestHub(t)
	jwks := newTestJWKS(t)
	jwks.set("kid-1", &testKey1().PublicKey)
	h.verifier = newTestVerifier(t, jwks)
	tok := signToken(t, testKey1(), "kid-1", goodClaims(time.Now(), "dev@example.com"))

	conn := dialHub(t, serveHub(t, h, true), http.Header{"Cf-Access-Jwt-Assertion": []string{tok}})
	sendJSON(t, conn, hello(2, ""))
	var ack helloAck
	readInto(t, conn, &ack)
	if ack.Type != "hello_ack" || ack.User != "dev@example.com" {
		t.Fatalf("hello_ack = %+v, want user dev@example.com", ack)
	}
}

// Each message and signal of the catalog has exactly the display fields. integer is
// true only for a signal whose scaled value is always whole: an integer with factor
// 1 and offset 0.
func TestV2CatalogFieldSet(t *testing.T) {
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(catalogJSON(liveCatalog(t)), &doc); err != nil {
		t.Fatal(err)
	}
	if got := sortedKeys(doc.Messages[0]); !slices.Equal(got, []string{"bus", "id", "name", "signals"}) {
		t.Fatalf("message fields %v, want bus id name signals", got)
	}
	wantInteger := map[string]bool{"A": true, "B": true, "C": false, "Neg": false, "D": true, "F": false,
		"Page": true, "P0": true, "P1": true, "Timestamp": true, "Acc1": false, "Acc2": false, "G": true}
	index := 0
	seen := 0
	for _, m := range doc.Messages {
		for _, sv := range m["signals"].([]any) {
			s := sv.(map[string]any)
			if got := sortedKeys(s); !slices.Equal(got, []string{"index", "integer", "max", "min", "mux", "name", "period_ms", "unit"}) {
				t.Fatalf("signal fields %v, want index integer max min mux name period_ms unit", got)
			}
			if int(s["index"].(float64)) != index {
				t.Fatalf("signal %v has index %v, want %d", s["name"], s["index"], index)
			}
			index++
			name := s["name"].(string)
			if want, ok := wantInteger[name]; ok {
				seen++
				if s["integer"].(bool) != want {
					t.Fatalf("signal %s integer %v, want %v", name, s["integer"], want)
				}
			}
		}
	}
	if seen != len(wantInteger) {
		t.Fatalf("checked %d of %d named signals", seen, len(wantInteger))
	}
}

// A range that is not a number is sent as 0 to 0; the rest of the catalog is still
// sent.
func TestV2CatalogRangeNotFinite(t *testing.T) {
	cat := loadDBC(t, "BO_ 1 N: 8 Node\n SG_ X : 0|8@1+ (1,0) [nan|inf] \"\" Node\n SG_ Y : 8|8@1+ (1,0) [0|255] \"\" Node\n\n", nil)
	var doc catalogMsg
	if err := json.Unmarshal(catalogJSON(cat), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Type != "catalog" || len(doc.Messages) != 1 || len(doc.Messages[0].Signals) != 2 {
		t.Fatalf("catalog = %+v, want one message of two signals", doc)
	}
	x, y := doc.Messages[0].Signals[0], doc.Messages[0].Signals[1]
	if x.Min != 0 || x.Max != 0 || y.Min != 0 || y.Max != 255 {
		t.Fatalf("ranges X %v..%v, Y %v..%v; want 0..0 and 0..255", x.Min, x.Max, y.Min, y.Max)
	}
}

// period_ms is a signal's sample period when it is in a sample group, else its
// message's cycle time, and 0 when neither is known.
func TestV2CatalogPeriodMS(t *testing.T) {
	cat := loadDBC(t, "BO_ 300 Samp: 8 Node\n"+
		" SG_ Timestamp : 0|16@1+ (1,0) [0|0] \"\" Node\n"+
		" SG_ Acc1 : 16|16@1+ (0.5,0) [0|0] \"\" Node\n"+
		" SG_ Acc2 : 32|16@1+ (0.5,0) [0|0] \"\" Node\n"+
		" SG_ Plain : 48|8@1+ (1,0) [0|255] \"\" Node\n\n"+
		"BO_ 301 Cyc: 8 Node\n SG_ C : 0|8@1+ (1,0) [0|255] \"\" Node\n\n"+
		"BO_ 302 Bare: 8 Node\n SG_ D : 0|8@1+ (1,0) [0|255] \"\" Node\n\n"+
		"BO_ 303 Other: 8 Node\n"+
		" SG_ Timestamp : 0|16@1+ (1,0) [0|0] \"\" Node\n"+
		" SG_ Acc1 : 16|16@1+ (0.5,0) [0|0] \"\" Node\n"+
		" SG_ Acc2 : 32|16@1+ (0.5,0) [0|0] \"\" Node\n\n"+
		"BA_ \"GenMsgCycleTime\" BO_ 300 100;\n"+
		"BA_ \"GenMsgCycleTime\" BO_ 301 20;\n"+
		"BA_ \"GenMsgCycleTime\" BO_ 303 100;\n",
		[]dbc.SampleRate{{Messages: "Samp", Hz: 500}})
	var doc catalogMsg
	if err := json.Unmarshal(catalogJSON(cat), &doc); err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, m := range doc.Messages {
		for _, s := range m.Signals {
			got[m.Name+"."+s.Name] = s.PeriodMS
		}
	}
	want := map[string]float64{
		"Samp.Timestamp":  100, // not in a group: the cycle time
		"Samp.Acc1":       2,   // a group at 500 Hz: 2 ms between samples, not the frame's 100 ms
		"Samp.Acc2":       2,
		"Samp.Plain":      100,
		"Cyc.C":           20,
		"Bare.D":          0, // no cycle time
		"Other.Timestamp": 100,
		"Other.Acc1":      0, // a group with no rate: unknown, even with a cycle time
		"Other.Acc2":      0,
	}
	if len(got) != len(want) {
		t.Fatalf("catalog has %d signals, want %d: %v", len(got), len(want), got)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s period_ms = %v, want %v", name, got[name], w)
		}
	}
}

// sortedKeys returns the keys of m, sorted.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
