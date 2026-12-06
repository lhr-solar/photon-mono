package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// exportServer serves h over HTTP and returns its base URL.
func exportServer(t *testing.T, h *hub) string {
	t.Helper()
	srv := httptest.NewServer(h.handler(false))
	t.Cleanup(srv.Close)
	return srv.URL
}

// exportTicketFor logs in to the server at base over /v2 and asks for a ticket.
func exportTicketFor(t *testing.T, base string) string {
	t.Helper()
	conn := dialHub(t, "ws"+strings.TrimPrefix(base, "http")+"/v2", nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)
	readMsg(t, conn) // the catalog
	sendJSON(t, conn, map[string]any{"type": "export_ticket_request"})
	var reply struct {
		Type   string `json:"type"`
		Ticket string `json:"ticket"`
		TTLMS  int64  `json:"ttl_ms"`
	}
	readInto(t, conn, &reply)
	if reply.Type != "export_ticket" || len(reply.Ticket) != 32 || reply.TTLMS != 60000 {
		t.Fatalf("export ticket reply %+v", reply)
	}
	return reply.Ticket
}

// getExport fetches /export.csv with query q and returns the status, body and
// Content-Disposition.
func getExport(t *testing.T, base string, q url.Values) (int, string, string) {
	t.Helper()
	resp, err := http.Get(base + "/export.csv?" + q.Encode())
	if err != nil {
		// An aborted response comes back as a read error on the client side.
		return 0, err.Error(), ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "read error: " + err.Error(), resp.Header.Get("Content-Disposition")
	}
	return resp.StatusCode, string(body), resp.Header.Get("Content-Disposition")
}

func TestExportTicketIsSingleUseAndExpires(t *testing.T) {
	e := newExportTickets()
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	a := e.issue("lan:1.2.3.4")
	if user, err := e.redeem(a); err != nil || user != "lan:1.2.3.4" {
		t.Fatalf("first redeem: %q %v", user, err)
	}
	if _, err := e.redeem(a); err == nil {
		t.Fatal("a ticket was used twice")
	}
	b := e.issue("u")
	now = now.Add(exportTicketTTL)
	if _, err := e.redeem(b); err == nil {
		t.Fatal("an expired ticket was accepted")
	}
	if _, err := e.redeem(""); err == nil {
		t.Fatal("an empty ticket was accepted")
	}
	if _, err := e.redeem("not-issued"); err == nil {
		t.Fatal("a ticket that was never issued was accepted")
	}
}

func TestExportTicketsStayCapped(t *testing.T) {
	e := newExportTickets()
	for i := 0; i < exportTicketMax*2; i++ {
		e.issue("u")
	}
	if n := len(e.m); n > exportTicketMax {
		t.Fatalf("%d tickets held, cap %d", n, exportTicketMax)
	}
}

func TestExportNeedsATicket(t *testing.T) {
	f := &fakeQueries{span: spanReply(1000, 2000)}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	_, ts := plainSignal(t)
	q := url.Values{"session": {"run-old"}, "level": {"0"}, "sig": {ts.msg.Name + "." + ts.sig.Name}}
	if status, _, _ := getExport(t, base, q); status != http.StatusUnauthorized {
		t.Fatalf("no ticket: status %d, want 401", status)
	}
	q.Set("ticket", "made-up")
	if status, _, _ := getExport(t, base, q); status != http.StatusUnauthorized {
		t.Fatalf("made-up ticket: status %d, want 401", status)
	}
	q.Set("ticket", exportTicketFor(t, base))
	if status, body, _ := getExport(t, base, q); status != http.StatusOK {
		t.Fatalf("good ticket: status %d %s", status, body)
	}
	if status, _, _ := getExport(t, base, q); status != http.StatusUnauthorized {
		t.Fatalf("reused ticket: status %d, want 401", status)
	}
	if len(f.queries()) != 1 {
		t.Fatalf("%d queries, want 1 (the refused requests must not query)", len(f.queries()))
	}
}

func TestExportRawCSVOfTwoSignals(t *testing.T) {
	_, a := plainSignal(t)
	_, b := muxSignal(t)
	startMS := time.Now().Add(-2*time.Hour).UnixMilli() / 1000 * 1000
	baseNS := startMS * nsPerMs
	f := &fakeQueries{span: spanReply(startMS, startMS+10_000), reply: func(_ context.Context, q fakeQuery) (int, string) {
		return http.StatusOK, rawRows(2, baseNS)
	}}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	q := url.Values{
		"session": {"run-old"}, "level": {"0"}, "ticket": {exportTicketFor(t, base)},
		"sig": {a.msg.Name + "." + a.sig.Name, b.msg.Name + "." + b.sig.Name, a.msg.Name + "." + a.sig.Name},
	}
	status, body, disp := getExport(t, base, q)
	if status != http.StatusOK {
		t.Fatalf("status %d %s", status, body)
	}
	if disp != `attachment; filename="run-old.csv"` {
		t.Errorf("Content-Disposition %q", disp)
	}
	row := func(ts tileSignal, k int) string {
		return fmt.Sprintf("%d,%s,%s,%s,%s", startMS+int64(k), ts.msg.Name, ts.sig.Name, csvField(ts.sig.Unit),
			strconvG(physical(ts, float64(k))))
	}
	want := strings.Join([]string{"t_ms,message,signal,unit,value", row(a, 0), row(a, 1), row(b, 0), row(b, 1)}, "\n") + "\n"
	if body != want {
		t.Fatalf("CSV\n%s\nwant\n%s", body, want)
	}
	qs := f.queries()
	if len(qs) != 2 {
		t.Fatalf("%d queries, want one per signal (a repeated sig is read once)", len(qs))
	}
	fromNS, toNS := baseNS, (startMS+10_000)*nsPerMs+rollupNS
	wantSQL := strings.Replace(wantTileSQL(a, 0, fromNS, toNS), " LIMIT 200000", "", 1)
	if qs[0].SQL != wantSQL {
		t.Fatalf("SQL\n%s\nwant (a tile query over the run, without the row limit)\n%s", qs[0].SQL, wantSQL)
	}
	if qs[1].Params["tap"] == "" {
		t.Errorf("the muxed signal's query has no tap: %v", qs[1].Params)
	}
}

func TestExportLevelsReadRollupThenFrames(t *testing.T) {
	_, ts := plainSignal(t)
	startMS := time.Now().Add(-2*time.Hour).UnixMilli() / 1000 * 1000
	baseNS := startMS * nsPerMs
	rollupRows := ""
	f := &fakeQueries{span: spanReply(startMS, startMS+10_000), reply: func(_ context.Context, q fakeQuery) (int, string) {
		if isRollupQuery(q) {
			return http.StatusOK, rollupReply(rollupRows)
		}
		return http.StatusOK, rollupReply(fmt.Sprintf("%d,1,3,2\n", baseNS))
	}}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	name := ts.msg.Name + "." + ts.sig.Name
	export := func(level int) string {
		t.Helper()
		status, body, _ := getExport(t, base, url.Values{"session": {"run-old"}, "level": {fmt.Sprint(level)},
			"sig": {name}, "ticket": {exportTicketFor(t, base)}})
		if status != http.StatusOK {
			t.Fatalf("level %d: status %d %s", level, status, body)
		}
		return body
	}
	lo, hi := physicalRange(ts, 1, 3)
	wantRow := fmt.Sprintf("%d,%s,%s,%s,%s,%s,%s\n", startMS, ts.msg.Name, ts.sig.Name, csvField(ts.sig.Unit),
		strconvG(physical(ts, 2)), strconvG(lo), strconvG(hi))
	header := "t_ms,message,signal,unit,value,min,max\n"

	// 100 ms buckets come from the frame rows.
	if body := export(2); body != header+wantRow {
		t.Fatalf("level 2 CSV\n%s", body)
	}
	if q := f.queries(); isRollupQuery(q[len(q)-1]) || !strings.Contains(q[len(q)-1].SQL, "INTERVAL '100 milliseconds'") {
		t.Fatalf("level 2 query %s", q[len(q)-1].SQL)
	}
	// 1 s buckets: rollup_1s has none, so the frame rows answer.
	n := len(f.queries())
	if body := export(3); body != header+wantRow {
		t.Fatalf("level 3 CSV with no rollup rows\n%s", body)
	}
	if q := f.queries()[n:]; len(q) != 2 || !isRollupQuery(q[0]) || isRollupQuery(q[1]) {
		t.Fatalf("level 3 queries: %d, want rollup then frame", len(q))
	}
	// With rollup rows, they answer alone.
	rollupRows = fmt.Sprintf("%d,1,3,2\n", baseNS)
	n = len(f.queries())
	if body := export(3); body != header+wantRow {
		t.Fatalf("level 3 CSV from rollup\n%s", body)
	}
	if q := f.queries()[n:]; len(q) != 1 || !isRollupQuery(q[0]) {
		t.Fatalf("level 3 with rollup rows: %d queries", len(q))
	}
	disp := ""
	_, _, disp = getExport(t, base, url.Values{"session": {"run-old"}, "level": {"3"}, "sig": {name},
		"ticket": {exportTicketFor(t, base)}})
	if disp != `attachment; filename="run-old-1000ms.csv"` {
		t.Errorf("Content-Disposition %q", disp)
	}
}

func TestExportRejectsBadRequests(t *testing.T) {
	f := &fakeQueries{span: spanReply(1000, 2000)}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	_, ts := plainSignal(t)
	good := ts.msg.Name + "." + ts.sig.Name
	for _, c := range []struct {
		name string
		q    url.Values
		want int
	}{
		{"no session", url.Values{"level": {"0"}, "sig": {good}}, http.StatusBadRequest},
		{"bad level", url.Values{"session": {"r"}, "level": {"9"}, "sig": {good}}, http.StatusBadRequest},
		{"no signals", url.Values{"session": {"r"}, "level": {"0"}}, http.StatusBadRequest},
		{"unknown signal", url.Values{"session": {"r"}, "level": {"0"}, "sig": {"Nope.Nothing"}}, http.StatusBadRequest},
	} {
		c.q.Set("ticket", exportTicketFor(t, base))
		if status, body, _ := getExport(t, base, c.q); status != c.want {
			t.Errorf("%s: status %d (%s), want %d", c.name, status, strings.TrimSpace(body), c.want)
		}
	}
	if len(f.queries()) != 0 {
		t.Fatalf("bad requests sent %d queries", len(f.queries()))
	}
}

func TestExportUnknownRunIs404(t *testing.T) {
	f := &fakeQueries{span: `{"start":null,"end":null}` + "\n"}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	_, ts := plainSignal(t)
	status, _, _ := getExport(t, base, url.Values{"session": {"nope"}, "level": {"0"},
		"sig": {ts.msg.Name + "." + ts.sig.Name}, "ticket": {exportTicketFor(t, base)}})
	if status != http.StatusNotFound {
		t.Fatalf("status %d, want 404", status)
	}
}

func TestExportAllSignalsQueriesEachOnce(t *testing.T) {
	f := &fakeQueries{span: spanReply(1000, 2000)}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	status, body, _ := getExport(t, base, url.Values{"session": {"r"}, "level": {"0"}, "signals": {"all"},
		"ticket": {exportTicketFor(t, base)}})
	if status != http.StatusOK || body != "t_ms,message,signal,unit,value\n" {
		t.Fatalf("status %d body %q", status, body)
	}
	if got, want := len(f.queries()), len(catalogSignals(loadTestCatalog(t))); got != want {
		t.Fatalf("%d queries, want one per catalog signal (%d)", got, want)
	}
}

func TestExportFailedQueryAbortsTheDownload(t *testing.T) {
	_, ts := plainSignal(t)
	f := &fakeQueries{span: spanReply(1000, 2000), reply: func(context.Context, fakeQuery) (int, string) {
		return http.StatusInternalServerError, "boom"
	}}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	base := exportServer(t, h)
	status, body, _ := getExport(t, base, url.Values{"session": {"r"}, "level": {"0"},
		"sig": {ts.msg.Name + "." + ts.sig.Name}, "ticket": {exportTicketFor(t, base)}})
	// The 200 header is already out when the query fails; the body must not end cleanly.
	if status == http.StatusOK && !strings.Contains(body, "read error") && !strings.Contains(body, "EOF") {
		t.Fatalf("a failed query gave a clean download: %q", body)
	}
}

func TestExportTicketWithHistoryOff(t *testing.T) {
	h := newTestHub(t)
	base := strings.TrimSuffix(strings.Replace(serveHub(t, h, false), "ws", "http", 1), "/v2")
	conn := dialHub(t, "ws"+strings.TrimPrefix(base, "http")+"/v2", nil)
	sendJSON(t, conn, hello(2, "secret"))
	var ack helloAck
	readInto(t, conn, &ack)
	sendJSON(t, conn, map[string]any{"type": "export_ticket_request"})
	var reply struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	readInto(t, conn, &reply)
	if reply.Type != "error" || reply.Code != "history_off" {
		t.Fatalf("reply %+v, want error history_off", reply)
	}
}

func TestExportCSVFieldQuoting(t *testing.T) {
	for in, want := range map[string]string{"V": "V", "": "", "a,b": `"a,b"`, `say "hi"`: `"say ""hi"""`} {
		if got := csvField(in); got != want {
			t.Errorf("csvField(%q) = %q, want %q", in, got, want)
		}
	}
}

// strconvG formats v as the export writes values.
func strconvG(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func TestExportBehindCloudflareChecksAccess(t *testing.T) {
	f := &fakeQueries{span: spanReply(1000, 2000)}
	h := newTileHub(t, f, fixedLive(tileTestRun))
	srv := httptest.NewServer(h.handler(true))
	t.Cleanup(srv.Close)
	ticket := h.tickets.issue("someone@example.com")
	_, ts := plainSignal(t)
	status, _, _ := getExport(t, srv.URL, url.Values{"session": {"r"}, "level": {"0"},
		"sig": {ts.msg.Name + "." + ts.sig.Name}, "ticket": {ticket}})
	if status != http.StatusForbidden {
		t.Fatalf("status %d, want 403 without a Cloudflare Access token", status)
	}
	if _, err := h.tickets.redeem(ticket); err != nil {
		t.Fatal("a request refused by the Access check used up the ticket")
	}
}
