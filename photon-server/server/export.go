package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GET /export.csv streams signals of one run as CSV, for the LOGS drawer's
// Export CSV. A browser download cannot carry the WebSocket hello's token, so a
// logged-in client first asks for a ticket over /v2 (export_ticket_request) and
// puts it in the URL. A ticket is good once, for exportTicketTTL. Behind
// Cloudflare the Access check runs on the download as well.
//
// Query: session (the run), level (a tile level: 0 is every raw sample, a higher
// level one row per bucket of tileLevelMS[level]), and signals=all or one sig= per
// "Message.Signal". The CSV is long format, in the signals' units:
//
//	level 0:  t_ms,message,signal,unit,value
//	level >0: t_ms,message,signal,unit,value,min,max   (value is the bucket mean)
//
// Signals are read one after another, each streamed from InfluxDB, so memory
// stays flat whatever the run's size. Each query takes a slot of the
// -influx-queries cap like a tile does.

const (
	exportTicketTTL = 60 * time.Second
	// exportTicketMax caps the tickets held at once; issuing past it drops the
	// expired ones, then the oldest.
	exportTicketMax = 256
)

var errBadTicket = errors.New("export ticket missing, used or expired")

// exportTickets holds the tickets handed out and not yet used.
type exportTickets struct {
	mu  sync.Mutex
	m   map[string]exportTicket
	now func() time.Time
}

type exportTicket struct {
	user    string
	expires time.Time
}

func newExportTickets() *exportTickets {
	return &exportTickets{m: make(map[string]exportTicket), now: time.Now}
}

// issue returns a new ticket for user.
func (e *exportTickets) issue(user string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	t := hex.EncodeToString(b[:])
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	if len(e.m) >= exportTicketMax {
		var oldest string
		var oldestAt time.Time
		for k, v := range e.m {
			if !now.Before(v.expires) {
				delete(e.m, k)
				continue
			}
			if oldest == "" || v.expires.Before(oldestAt) {
				oldest, oldestAt = k, v.expires
			}
		}
		if len(e.m) >= exportTicketMax && oldest != "" {
			delete(e.m, oldest)
		}
	}
	e.m[t] = exportTicket{user: user, expires: now.Add(exportTicketTTL)}
	return t
}

// redeem uses up ticket and returns the user it was issued to.
func (e *exportTickets) redeem(ticket string) (string, error) {
	if ticket == "" {
		return "", errBadTicket
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.m[ticket]
	if !ok {
		return "", errBadTicket
	}
	delete(e.m, ticket)
	if !e.now().Before(v.expires) {
		return "", errBadTicket
	}
	return v.user, nil
}

// wireExportTicket is the reply to export_ticket_request.
type wireExportTicket struct {
	Type   string `json:"type"`
	Ticket string `json:"ticket"`
	TTLMS  int64  `json:"ttl_ms"`
}

// startExportTicket answers export_ticket_request.
func (c *wireClient) startExportTicket() {
	if c.hub.querier == nil {
		c.enqueueError("history_off", "history is off on this server")
		return
	}
	c.enqueue(encodeJSON(wireExportTicket{
		Type:   "export_ticket",
		Ticket: c.hub.tickets.issue(c.user),
		TTLMS:  exportTicketTTL.Milliseconds(),
	}))
}

// exportRequest is a checked /export.csv request.
type exportRequest struct {
	run     string
	level   int
	signals []tileSignal
}

// parseExport checks the query of an /export.csv request against the catalog.
func (h *hub) parseExport(r *http.Request) (exportRequest, int, error) {
	q := r.URL.Query()
	req := exportRequest{run: q.Get("session")}
	if req.run == "" || strings.ContainsAny(req.run, "\r\n\"") {
		return req, http.StatusBadRequest, errors.New("session is missing")
	}
	level, err := strconv.Atoi(q.Get("level"))
	if err != nil || level < 0 || level >= len(tileLevelMS) {
		return req, http.StatusBadRequest, fmt.Errorf("level must be 0 to %d", len(tileLevelMS)-1)
	}
	req.level = level

	h.mu.Lock()
	signals := h.signals
	h.mu.Unlock()
	if len(signals) == 0 {
		return req, http.StatusServiceUnavailable, errors.New("decoding is off: there is no catalog")
	}
	if q.Get("signals") == "all" {
		req.signals = signals
		return req, http.StatusOK, nil
	}
	want := q["sig"]
	if len(want) == 0 {
		return req, http.StatusBadRequest, errors.New("name signals with sig=Message.Signal, or signals=all")
	}
	byName := make(map[string]tileSignal, len(signals))
	for _, ts := range signals {
		byName[ts.msg.Name+"."+ts.sig.Name] = ts
	}
	seen := make(map[string]bool, len(want))
	for _, name := range want {
		if seen[name] {
			continue
		}
		seen[name] = true
		ts, ok := byName[name]
		if !ok {
			return req, http.StatusBadRequest, fmt.Errorf("no signal %q in the catalog", name)
		}
		req.signals = append(req.signals, ts)
	}
	return req, http.StatusOK, nil
}

// serveExport answers GET /export.csv. cf says the listener sits behind
// Cloudflare Access.
func (h *hub) serveExport(w http.ResponseWriter, r *http.Request, cf bool) {
	if cf {
		if _, err := h.verifyAccess(r); err != nil {
			h.authFailures.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	user, err := h.tickets.redeem(r.URL.Query().Get("ticket"))
	if err != nil {
		h.authFailures.Add(1)
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	if h.querier == nil {
		http.Error(w, "history is off on this server", http.StatusServiceUnavailable)
		return
	}
	req, status, err := h.parseExport(r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	span, known, err := h.runSpanOf(r.Context(), req.run)
	if err != nil {
		http.Error(w, "InfluxDB: "+err.Error(), http.StatusBadGateway)
		return
	}
	if !known {
		http.Error(w, "no run "+req.run, http.StatusNotFound)
		return
	}
	fromNS, toNS := span.startNS, span.endNS+rollupNS

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportFileName(req.run, req.level)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	bw := bufio.NewWriterSize(w, 64<<10)
	if req.level == 0 {
		_, _ = bw.WriteString("t_ms,message,signal,unit,value\n")
	} else {
		_, _ = bw.WriteString("t_ms,message,signal,unit,value,min,max\n")
	}
	rows := 0
	for _, ts := range req.signals {
		n, err := h.exportSignal(r.Context(), bw, req.run, req.level, ts, fromNS, toNS)
		rows += n
		if err != nil {
			// The status line is gone: end the response badly so the browser shows a
			// failed download instead of a short file that looks whole.
			log.Printf("[photon-server] export %s for %s stopped at %s.%s after %d rows: %v",
				req.run, user, ts.msg.Name, ts.sig.Name, rows, err)
			_ = bw.Flush()
			panic(http.ErrAbortHandler)
		}
	}
	_ = bw.Flush()
	log.Printf("[photon-server] export %s level %d: %d signals, %d rows for %s", req.run, req.level, len(req.signals), rows, user)
}

// exportFileName is the download's name: the run, and the rate when not raw.
func exportFileName(run string, level int) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, run)
	if level == 0 {
		return safe + ".csv"
	}
	return fmt.Sprintf("%s-%dms.csv", safe, tileLevelMS[level])
}

// exportSQL is the query for one signal of an export over [fromNS, toNS): the raw
// samples at level 0 (with no row limit, unlike a tile), else the buckets of the
// level, from rollup_1s when rollup is set.
func exportSQL(ts tileSignal, run string, level int, fromNS, toNS int64, rollup bool) (string, map[string]string) {
	if level == 0 {
		col := quoteIdent(ts.sig.Name)
		params, where := tileFilter(ts, run, fromNS, toNS, col+" IS NOT NULL")
		return fmt.Sprintf("SELECT CAST(time AS BIGINT) AS t_ns, %s AS v FROM %s WHERE %s ORDER BY time", col,
			quoteIdent(frameTable(ts.msg.Name)), where), params
	}
	if rollup {
		return rollupTileSQL(ts, run, level, fromNS, toNS)
	}
	return tileSQL(ts, run, level, fromNS, toNS)
}

// exportSignal writes the rows of one signal and returns how many it wrote. A
// level of a second or more reads rollup_1s, and falls back to the frame rows when
// the run has none, as tiles do.
func (h *hub) exportSignal(ctx context.Context, bw *bufio.Writer, run string, level int, ts tileSignal, fromNS, toNS int64) (int, error) {
	h.mu.Lock()
	liveSHA := h.catalogSHA
	h.mu.Unlock()
	sig := h.signalForRun(ctx, run, liveSHA, ts)
	prefix := ","
	prefix += csvField(ts.msg.Name) + "," + csvField(ts.sig.Name) + "," + csvField(ts.sig.Unit) + ","
	rows := 0
	var scratch [3]float64
	var line []byte
	write := func(row []string) error {
		ns, err := strconv.ParseInt(row[0], 10, 64)
		if err != nil {
			return fmt.Errorf("InfluxDB row has a bad time %q", row[0])
		}
		vals := scratch[:len(row)-1]
		for i, s := range row[1:] {
			if s == "" {
				return nil // NULL: no sample at this time
			}
			if vals[i], err = strconv.ParseFloat(s, 64); err != nil {
				return fmt.Errorf("InfluxDB row has a bad value %q", s)
			}
		}
		toPhysical(sig, level, vals)
		for _, v := range vals {
			if !finite(v) {
				return nil
			}
		}
		line = strconv.AppendFloat(line[:0], nsToMS(ns), 'f', -1, 64)
		line = append(line, prefix...)
		if level == 0 {
			line = strconv.AppendFloat(line, vals[0], 'g', -1, 64)
		} else {
			// The tile columns are lo, hi, mean; the CSV puts the mean first.
			line = strconv.AppendFloat(line, vals[2], 'g', -1, 64)
			line = append(line, ',')
			line = strconv.AppendFloat(line, vals[0], 'g', -1, 64)
			line = append(line, ',')
			line = strconv.AppendFloat(line, vals[1], 'g', -1, 64)
		}
		line = append(line, '\n')
		rows++
		_, err = bw.Write(line)
		return err
	}
	if level > 0 && usesRollup(level) {
		sql, params := exportSQL(ts, run, level, fromNS, toNS, true)
		err := h.querier.stream(ctx, sql, params, tileColumns(level), write)
		if err != nil && !errors.Is(err, errNoData) {
			return rows, err
		}
		if rows > 0 {
			return rows, bw.Flush()
		}
	}
	sql, params := exportSQL(ts, run, level, fromNS, toNS, false)
	err := h.querier.stream(ctx, sql, params, tileColumns(level), write)
	if err != nil && !errors.Is(err, errNoData) {
		return rows, err
	}
	return rows, bw.Flush()
}

// csvField quotes s for a CSV field when it needs it.
func csvField(s string) string {
	if !strings.ContainsAny(s, ",\"\r\n") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}
