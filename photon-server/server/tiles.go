package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"log"
	"server/dbc"
)

// tileLevelMS is the bucket size of each tile level, in ms. Level 0 is the raw
// samples. hello_ack sends it, so the client has the same tile geometry.
var tileLevelMS = []int{0, 10, 100, 1000, 10000, 60000, 600000}

const (
	// tileRawSpanMS is how much time a level 0 tile covers.
	tileRawSpanMS = 10000
	// tileBuckets is how many buckets a tile above level 0 covers.
	tileBuckets = 1024
	// tileSealLagMS is how long before now a tile of the live run must end to be
	// sealed (final, and cached by the hub and the client). The car keeps batches
	// until they are acknowledged and sends them again after a dropout, up to
	// about 18 minutes late, so a tile is not final before that.
	tileSealLagMS = 20 * 60 * 1000
	// tileRawRows caps the raw samples of one level 0 tile: 10 s at 20 kHz, far above
	// any one signal's rate. A tile that reaches it is an error, not data.
	tileRawRows = 200000
	// maxTileRequests is how many tile requests one client may have in flight.
	maxTileRequests = 32
)

// tileSpanMS is how much time one tile of level covers, in ms.
func tileSpanMS(level int) int64 {
	if level == 0 {
		return tileRawSpanMS
	}
	return int64(tileLevelMS[level]) * tileBuckets
}

// tileMaxIndex is the first tile index whose end, in ns, would not fit an int64.
func tileMaxIndex(level int) int64 {
	return math.MaxInt64 / (tileSpanMS(level) * nsPerMs)
}

// tileSignal is one catalog signal and the message it belongs to.
type tileSignal struct {
	msg *dbc.Message
	sig *dbc.Signal
}

// tileJob is a tile request that has passed its checks.
type tileJob struct {
	qid    uint32
	run    string
	ts     tileSignal
	sha    string // the catalog the signal index belongs to
	signal int64  // the signal's catalog index
	level  int
	index  int64
}

// tileRequest is a tile request in flight, with what it needs to be cancelled. A
// request is told apart by its pointer, so a finished request cannot remove a
// later one that reuses its qid.
type tileRequest struct {
	cancel context.CancelFunc
}

// wireTileError answers a tile request that failed.
type wireTileError struct {
	Type    string `json:"type"`
	QID     uint32 `json:"qid"`
	Message string `json:"message"`
}

// wireRun is one session in the runs list. Rev rises each time the run's history
// is rewritten by a backfill, so a client can tell its cached tiles are stale.
type wireRun struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Source  string `json:"source"`
	Device  string `json:"device"`
	DBCSHA  string `json:"dbc_sha"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Rev     int64  `json:"rev"`
	Live    bool   `json:"live"`
	// Coverage is the share of the run's seconds that have data, 0 to 1, from the
	// rollup_1s rows. A run far below 1 is missing frames (link dropouts, or an old
	// recording that kept little). It is left out for the live run, and when it is
	// not known.
	Coverage float64 `json:"coverage,omitempty"`
}

// runsMsg is the reply to runs_list.
type runsMsg struct {
	Type string    `json:"type"`
	Runs []wireRun `json:"runs"`
}

// sessionQuery lists the sessions, newest first, with their revs.
const sessionQuery = `SELECT id, dbc_label, dbc_sha, start, "end", rev FROM session ORDER BY start DESC`

// sessionQueryNoRev is sessionQuery for a database whose session rows were all
// written before rev existed. Every run then has rev 0.
const sessionQueryNoRev = `SELECT id, dbc_label, dbc_sha, start, "end" FROM session ORDER BY start DESC`

// listRuns returns the reply to runs_list: every session InfluxDB has, newest
// first. It is an error reply when the query fails.
func (h *hub) listRuns(ctx context.Context) []byte {
	runs := []wireRun{}
	if h.querier != nil {
		rows, err := h.querier.query(ctx, sessionQuery, nil)
		if errors.Is(err, errNoData) {
			// A rev column that does not exist yet reads as no data, so ask again
			// without it. If the session table is missing too, this is no data as well.
			rows, err = h.querier.query(ctx, sessionQueryNoRev, nil)
		}
		if err != nil && !errors.Is(err, errNoData) {
			return encodeJSON(wireError{Type: "error", Code: "runs", Message: err.Error()})
		}
		live := h.liveRun()
		secs := h.coverage.get(h.querier)
		byID := make(map[string]int, len(rows))
		merged := false
		for _, row := range rows {
			r, err := sessionRun(row, live)
			if err != nil {
				return encodeJSON(wireError{Type: "error", Code: "runs", Message: err.Error()})
			}
			// A run can have more than one session row when an earlier frame (from a
			// resend or a backfill) moves its start time, since session rows are keyed
			// by their start timestamp in InfluxDB. Combine them the way runSpanQuery does.
			if idx, dup := byID[r.ID]; dup {
				merged = true
				cur := &runs[idx]
				newer := r.Rev > cur.Rev || (r.Rev == cur.Rev && r.EndMS > cur.EndMS)
				if r.StartMS < cur.StartMS {
					cur.StartMS = r.StartMS
				}
				if r.EndMS > cur.EndMS {
					cur.EndMS = r.EndMS
				}
				if newer {
					cur.Rev = r.Rev
					cur.DBCSHA = r.DBCSHA
				}
				continue
			}
			byID[r.ID] = len(runs)
			runs = append(runs, r)
		}
		if merged {
			slices.SortStableFunc(runs, func(a, b wireRun) int {
				return cmp.Compare(b.StartMS, a.StartMS)
			})
		}
		for i := range runs {
			r := &runs[i]
			h.runDBCs.rememberRun(r.ID, r.DBCSHA)
			if n, ok := secs[r.ID]; ok && !r.Live && r.EndMS >= r.StartMS {
				r.Coverage = runCoverageShare(n, r.StartMS, r.EndMS)
			}
		}
	}
	return encodeJSON(runsMsg{Type: "runs", Runs: runs})
}

// coverageQuery counts, per run, the seconds in which some message arrived: the
// activity table has one row per run and second (see activityTable).
const coverageQuery = `SELECT session, count(*) AS secs FROM activity GROUP BY session`

// coverageMaxAge is how long the seconds-with-data counts are reused before they
// are counted again. The count reads every rollup row (well under a second for
// months of runs when InfluxDB is idle), and the clients refresh the list every 30 s.
const coverageMaxAge = time.Minute

// coverageTimeout bounds one count. It runs in the background, so a busy InfluxDB
// (a backfill writing) only delays the coverage, never the runs list.
const coverageTimeout = 2 * time.Minute

// runCoverage caches the seconds with data per run, shared by every client.
type runCoverage struct {
	mu       sync.Mutex
	at       time.Time
	secs     map[string]int64
	counting bool
}

// get returns the seconds with data per run as last counted (nil before the first
// count), at once. When the counts are older than coverageMaxAge it starts a new
// count in the background, one at a time; a failed count keeps the old ones.
func (c *runCoverage) get(q *influxQuerier) map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.counting && (c.secs == nil || time.Since(c.at) >= coverageMaxAge) {
		c.counting = true
		go c.count(q)
	}
	return c.secs
}

// count runs the coverage query and stores its result.
func (c *runCoverage) count(q *influxQuerier) {
	ctx, cancel := context.WithTimeout(context.Background(), coverageTimeout)
	defer cancel()
	rows, err := q.query(ctx, coverageQuery, nil)
	var secs map[string]int64
	if err == nil {
		secs = make(map[string]int64, len(rows))
		for _, row := range rows {
			id, err1 := rowString(row, "session")
			n, err2 := rowInt(row, "secs")
			if err1 == nil && err2 == nil {
				secs[id] = n
			}
		}
	} else if !errors.Is(err, errNoData) {
		log.Printf("[photon-server] runs: coverage query failed: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counting = false
	if secs != nil {
		c.secs = secs
	}
	// A failed count also waits coverageMaxAge before the next try.
	c.at = time.Now()
}

// runCoverageShare is n seconds with data over a run from startMS to endMS, at most
// 1 and rounded to a thousandth. A run of under a second counts as one second.
func runCoverageShare(n, startMS, endMS int64) float64 {
	span := (endMS-startMS)/1000 + 1
	share := float64(n) / float64(span)
	if share > 1 {
		share = 1
	}
	return math.Round(share*1000) / 1000
}

// sessionRun reads one row of the session table. For now the label is the ID, and
// the car is the only source.
func sessionRun(row map[string]any, live string) (wireRun, error) {
	var r wireRun
	var err error
	if r.ID, err = rowString(row, "id"); err != nil {
		return wireRun{}, err
	}
	if r.DBCSHA, err = rowString(row, "dbc_sha"); err != nil {
		return wireRun{}, err
	}
	if r.StartMS, err = rowInt(row, "start"); err != nil {
		return wireRun{}, err
	}
	if r.EndMS, err = rowInt(row, "end"); err != nil {
		return wireRun{}, err
	}
	// A session written before rev existed has no rev, or a null one when other
	// sessions have it. Such a run has rev 0.
	if row["rev"] != nil {
		if r.Rev, err = rowInt(row, "rev"); err != nil {
			return wireRun{}, err
		}
	}
	r.Label, r.Source, r.Live = r.ID, "car", r.ID == live
	return r, nil
}

// tileTarget checks a tile request against the catalog, and returns the signal
// and the sha of the catalog it came from.
func (h *hub) tileTarget(signal int64, level int, index int64) (tileSignal, string, error) {
	if level < 0 || level >= len(tileLevelMS) {
		return tileSignal{}, "", fmt.Errorf("level %d is not in 0 to %d", level, len(tileLevelMS)-1)
	}
	if index < 0 || index >= tileMaxIndex(level) {
		return tileSignal{}, "", fmt.Errorf("tile index %d is out of range", index)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cat == nil {
		return tileSignal{}, "", errors.New("no catalog")
	}
	if signal < 0 || signal >= int64(len(h.signals)) {
		return tileSignal{}, "", fmt.Errorf("unknown signal %d", signal)
	}
	return h.signals[signal], h.catalogSHA, nil
}

// tileSend hands one encoded piece of a tile on. last is set for the tile's last
// piece. The send owns the piece: it queues it, so the writer gives it back, or it
// gives it back itself. It returns false when the piece is not sent, which ends the
// tile.
type tileSend func(piece *pieceBuf, last bool) bool

// errTileStopped means a piece was not sent: the request was cancelled, or the
// client is gone.
var errTileStopped = errors.New("tile request stopped")

// streamTile reads the samples of the tile of job from InfluxDB, and hands its
// pieces to send as they fill. A tile with nothing written in its window is one
// empty piece. The window is first clamped to the run's span, so a tile outside the
// run is answered without a query. A tile of a second or more is read from
// rollup_1s. A run written before rollup_1s existed has no rollup rows, so when that
// query gives none, the frame rows answer instead; for an empty tile that costs a
// second query. It returns errTileStopped when send refuses a piece.
func (h *hub) streamTile(ctx context.Context, job tileJob, sealed bool, send tileSend) error {
	spanNS := tileSpanMS(job.level) * nsPerMs
	fromNS, toNS, inRun, err := h.clampToRun(ctx, job.run, job.index*spanNS, (job.index+1)*spanNS)
	if err != nil {
		return err
	}
	// When a historical run was recorded under an older DBC (e.g. 2026 vs 2027),
	// look up its original factor/offset from signal_def so values scale accurately.
	job.ts.sig = h.signalForRun(ctx, job.run, job.sha, job.ts)
	b := newTileBuilder(job, sealed, send)
	if !inRun {
		return b.end()
	}
	if usesRollup(job.level) {
		sql, params := rollupTileSQL(job.ts, job.run, job.level, fromNS, toNS)
		err := h.querier.stream(ctx, sql, params, tileColumns(job.level), b.addRow)
		if err != nil && !errors.Is(err, errNoData) {
			return err
		}
		if b.rows > 0 {
			return b.end()
		}
	}
	sql, params := tileSQL(job.ts, job.run, job.level, fromNS, toNS)
	err = h.querier.stream(ctx, sql, params, tileColumns(job.level), b.addRow)
	if err != nil && !errors.Is(err, errNoData) {
		return err
	}
	return b.end()
}

// usesRollup reports whether tiles of level are read from rollup_1s: the levels
// whose bucket is a second or more. Finer levels read the frame rows.
func usesRollup(level int) bool {
	return tileLevelMS[level] >= 1000
}

// runSpanQuery is the span of one run: the first start and the last end of its
// session rows. It has one row, with NULLs when the run has no session row.
const runSpanQuery = `SELECT min(start) AS start, max("end") AS "end" FROM session WHERE id = $run`

// runSpan is the span of a run on the frame clock, in ns: from the second of its
// first frame, to the time of its last.
type runSpan struct {
	startNS, endNS int64
}

// cachedSpan is a run's span as it was read. open says the run was live then: its
// end is not known, and the run's end is now while it is live.
type cachedSpan struct {
	runSpan
	open bool
}

// runSpanMax caps the runs whose spans are kept. The cache empties when it is full,
// and the next request for a run reads its span again.
const runSpanMax = 256

// signalDefQuery looks up one signal's historical scaling from signal_def.
const signalDefQuery = `SELECT factor, offset FROM signal_def WHERE dbc_sha = $sha AND signal = $sig LIMIT 1`

type signalScale struct {
	factor float64
	offset float64
	found  bool
}

type signalScaleKey struct {
	sha    string
	signal string
}

// runDBCCache remembers each run's dbc_sha (from runs_list) and caches historical
// signal_def scaling factors for runs recorded under a different DBC than the live one.
type runDBCCache struct {
	mu     sync.Mutex
	runs   map[string]string
	scales map[signalScaleKey]signalScale
}

func (c *runDBCCache) rememberRun(run, sha string) {
	if run == "" || sha == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs == nil {
		c.runs = make(map[string]string)
	}
	if len(c.runs) >= runSpanMax {
		clear(c.runs)
	}
	c.runs[run] = sha
}

func (c *runDBCCache) runSHA(run string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.runs[run]
}

// signalForRun returns the dbc.Signal scaling to use for ts in run. When run's
// recorded dbc_sha matches liveSHA (or is unknown), ts.sig is returned directly
// with zero queries. When it differs, signal_def is consulted and cached.
func (h *hub) signalForRun(ctx context.Context, run, liveSHA string, ts tileSignal) *dbc.Signal {
	runSHA := h.runDBCs.runSHA(run)
	if runSHA == "" || runSHA == liveSHA || h.querier == nil {
		return ts.sig
	}
	key := signalScaleKey{sha: runSHA, signal: ts.msg.Name + "." + ts.sig.Name}
	h.runDBCs.mu.Lock()
	sc, ok := h.runDBCs.scales[key]
	h.runDBCs.mu.Unlock()
	if !ok {
		rows, err := h.querier.query(ctx, signalDefQuery, map[string]string{"sha": runSHA, "sig": key.signal})
		if err == nil && len(rows) > 0 {
			f, err1 := rowFloat(rows[0], "factor")
			o, err2 := rowFloat(rows[0], "offset")
			if err1 == nil && err2 == nil {
				sc = signalScale{factor: f, offset: o, found: true}
			}
		}
		if err == nil || errors.Is(err, errNoData) {
			h.runDBCs.mu.Lock()
			if h.runDBCs.scales == nil {
				h.runDBCs.scales = make(map[signalScaleKey]signalScale)
			}
			if len(h.runDBCs.scales) >= 4096 {
				clear(h.runDBCs.scales)
			}
			h.runDBCs.scales[key] = sc
			h.runDBCs.mu.Unlock()
		}
	}
	if !sc.found {
		return ts.sig
	}
	cp := *ts.sig
	cp.Factor = sc.factor
	cp.Offset = sc.offset
	return &cp
}

// runSpans caches the spans of runs that the hub has read from the session table.
type runSpans struct {
	mu sync.Mutex
	m  map[string]cachedSpan
}

// store keeps the span of run.
func (r *runSpans) store(run string, c cachedSpan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.m) >= runSpanMax {
		clear(r.m)
	}
	r.m[run] = c
}

// runSpanOf returns the span of run, and whether InfluxDB has a session row for it.
// A finished run's span is read once and kept. The live run keeps its start, and its
// end is now.
func (h *hub) runSpanOf(ctx context.Context, run string) (runSpan, bool, error) {
	live := run != "" && run == h.liveRun()
	h.spans.mu.Lock()
	c, cached := h.spans.m[run]
	h.spans.mu.Unlock()
	if cached && c.open == live {
		return spanOf(c, live), true, nil
	}
	rows, err := h.querier.query(ctx, runSpanQuery, map[string]string{"run": run})
	if errors.Is(err, errNoData) {
		return runSpan{}, false, nil
	}
	if err != nil {
		return runSpan{}, false, err
	}
	if len(rows) == 0 || rows[0]["start"] == nil || rows[0]["end"] == nil {
		return runSpan{}, false, nil
	}
	startMS, err := rowInt(rows[0], "start")
	if err != nil {
		return runSpan{}, false, err
	}
	endMS, err := rowInt(rows[0], "end")
	if err != nil {
		return runSpan{}, false, err
	}
	c = cachedSpan{runSpan: runSpan{startNS: rollupSecond(startMS * nsPerMs), endNS: endMS * nsPerMs}, open: live}
	h.spans.store(run, c)
	return spanOf(c, live), true, nil
}

// spanOf is the span of a cached run; a live run ends now.
func spanOf(c cachedSpan, live bool) runSpan {
	if live {
		return runSpan{startNS: c.startNS, endNS: time.Now().UnixNano()}
	}
	return c.runSpan
}

// clampToRun returns the part of [fromNS, toNS) that the run can hold, as the bounds
// of its query: its span, from the second of its first frame to one second past its
// last. inRun is false when none of the window is in the run. A run with no session
// row is not clamped. The live run is clamped at its end only: its start may be
// older than the frames it gets, and an empty tile of the live run may be cached, so
// its window must not be cut short at the start.
func (h *hub) clampToRun(ctx context.Context, run string, fromNS, toNS int64) (lo, hi int64, inRun bool, err error) {
	span, known, err := h.runSpanOf(ctx, run)
	if err != nil {
		return 0, 0, false, err
	}
	if !known {
		return fromNS, toNS, true, nil
	}
	lo, hi = max(fromNS, span.startNS), min(toNS, span.endNS+rollupNS)
	if run == h.liveRun() {
		lo = fromNS
	}
	return lo, hi, lo < hi, nil
}

// tileBuilder turns the rows of one tile into its Tile pieces. It holds the samples
// of one piece at a time, and sends the piece as soon as it is full.
type tileBuilder struct {
	qid, signal uint32
	sig         *dbc.Signal // the signal, whose values are scaled to its unit
	level       int
	sealed      bool
	perPiece    int        // samples in a full piece
	cur         tileData   // the samples of the piece being filled; its slices are reused
	off         int        // index in the tile of the first sample of cur
	rows        int        // rows read from InfluxDB, NULL rows included
	scratch     [3]float64 // the values of one row
	send        tileSend
}

// newTileBuilder returns a builder for the tile of job. Its pieces are sealed when
// sealed is set.
func newTileBuilder(job tileJob, sealed bool, send tileSend) *tileBuilder {
	n := tilePieceSamples(job.level)
	b := &tileBuilder{
		qid:      job.qid,
		signal:   uint32(job.signal),
		sig:      job.ts.sig,
		level:    job.level,
		sealed:   sealed,
		perPiece: n,
		cur:      tileData{level: uint8(job.level), index: job.index, tMS: make([]float64, 0, n)},
		send:     send,
	}
	if job.level == 0 {
		b.cur.raw = make([]float64, 0, n)
	} else {
		b.cur.lo = make([]float64, 0, n)
		b.cur.hi = make([]float64, 0, n)
		b.cur.mean = make([]float64, 0, n)
	}
	return b
}

// addRow reads one row of the reply: its time, then its values, in the order of
// tileColumns. A row with a NULL value, or a value that is not finite, is no sample.
func (b *tileBuilder) addRow(row []string) error {
	b.rows++
	if b.level == 0 && b.rows >= tileRawRows {
		// The LIMIT cut the tile short, so an incomplete tile must not pass (or be
		// cached) as a whole one. The client asks for a coarser level instead.
		return fmt.Errorf("tile has more than %d raw samples; use a coarser level", tileRawRows)
	}
	ns, err := strconv.ParseInt(row[0], 10, 64)
	if err != nil {
		return fmt.Errorf("InfluxDB row has a bad time %q", row[0])
	}
	vals := b.scratch[:len(row)-1]
	for i, s := range row[1:] {
		if s == "" {
			return nil // NULL: no sample at this time
		}
		if vals[i], err = strconv.ParseFloat(s, 64); err != nil {
			return fmt.Errorf("InfluxDB row has a bad value %q", s)
		}
	}
	toPhysical(b.sig, b.level, vals)
	for _, v := range vals {
		if !finite(v) {
			return nil
		}
	}
	return b.add(nsToMS(ns), vals)
}

// add appends a sample to the piece being filled. A piece that becomes full is sent
// at once.
func (b *tileBuilder) add(tMS float64, vals []float64) error {
	b.cur.tMS = append(b.cur.tMS, tMS)
	if b.level == 0 {
		b.cur.raw = append(b.cur.raw, vals[0])
	} else {
		b.cur.lo = append(b.cur.lo, vals[0])
		b.cur.hi = append(b.cur.hi, vals[1])
		b.cur.mean = append(b.cur.mean, vals[2])
	}
	if len(b.cur.tMS) == b.perPiece {
		return b.flush(false)
	}
	return nil
}

// end sends the samples still held as the tile's last piece. The piece may be empty.
func (b *tileBuilder) end() error {
	return b.flush(true)
}

// flush sends the samples held as one piece, with the last flag when last is set,
// and then empties the buffers for the next piece.
func (b *tileBuilder) flush(last bool) error {
	flags := byte(0)
	if b.sealed {
		flags |= tileSealed
	}
	if last {
		flags |= tileLast
	}
	n := len(b.cur.tMS)
	pb := tilePieces.get()
	pb.b = appendTilePiece(pb.b, b.qid, b.signal, flags, uint32(b.off), &b.cur)
	if !b.send(pb, last) {
		return errTileStopped
	}
	b.off += n
	b.cur.tMS, b.cur.raw = b.cur.tMS[:0], b.cur.raw[:0]
	b.cur.lo, b.cur.hi, b.cur.mean = b.cur.lo[:0], b.cur.hi[:0], b.cur.mean[:0]
	return nil
}

// toPhysical scales the values of one row from raw to the signal's unit, as
// dbc.Signal.Value does: v*factor + offset. vals is the raw value of a level 0 row,
// or the raw min, max and mean of a bucket. With a negative factor the scaled min
// and max trade places, so min is still the lower one.
func toPhysical(sig *dbc.Signal, level int, vals []float64) {
	for i := range vals {
		vals[i] = vals[i]*sig.Factor + sig.Offset
	}
	if level > 0 && sig.Factor < 0 {
		vals[0], vals[1] = vals[1], vals[0]
	}
}

// tileColumns is the names of the columns of a tile query's reply, in order.
func tileColumns(level int) []string {
	if level == 0 {
		return []string{"t_ns", "v"}
	}
	return []string{"t_ns", "lo", "hi", "mean"}
}

// tileSQL returns the query for the samples of one tile of ts in run, from the frame
// rows, and its parameters. Level 0 gives each raw sample. A higher level gives one
// row per bucket, with its min, max and mean. The time bounds are literals, since
// parameters cannot carry them.
func tileSQL(ts tileSignal, run string, level int, fromNS, toNS int64) (string, map[string]string) {
	col := quoteIdent(ts.sig.Name)
	params, where := tileFilter(ts, run, fromNS, toNS, col+" IS NOT NULL")
	if level == 0 {
		return fmt.Sprintf("SELECT CAST(time AS BIGINT) AS t_ns, %s AS v FROM %s WHERE %s ORDER BY time LIMIT %d",
			col, quoteIdent(frameTable(ts.msg.Name)), where, tileRawRows), params
	}
	frame := `SELECT CAST(date_bin(INTERVAL '%[1]d milliseconds', time, TIMESTAMP '1970-01-01T00:00:00Z') AS BIGINT) AS t_ns, ` +
		`min(%[2]s) AS lo, max(%[2]s) AS hi, avg(CAST(%[2]s AS DOUBLE)) AS mean FROM %[4]s WHERE %[3]s GROUP BY 1 ORDER BY 1`
	return fmt.Sprintf(frame, tileLevelMS[level], col, where, quoteIdent(frameTable(ts.msg.Name))), params
}

// rollupTileSQL returns the query for the samples of one tile of ts in run, of a
// level of a second or more, from the rollup_1s rows: one row per bucket, with the
// min of the seconds' minimums, the max of their maximums, and the mean of all the
// values, which is the sum over the count. Its parameters are those of tileSQL.
func rollupTileSQL(ts tileSignal, run string, level int, fromNS, toNS int64) (string, map[string]string) {
	name := ts.sig.Name
	params, where := tileFilter(ts, run, fromNS, toNS, quoteIdent(name+"_n")+" IS NOT NULL")
	rollup := `SELECT CAST(date_bin(INTERVAL '%[1]d milliseconds', time, TIMESTAMP '1970-01-01T00:00:00Z') AS BIGINT) AS t_ns, ` +
		`min(%[2]s) AS lo, max(%[3]s) AS hi, sum(%[4]s) / sum(%[5]s) AS mean FROM %[7]s WHERE %[6]s GROUP BY 1 ORDER BY 1`
	return fmt.Sprintf(rollup, tileLevelMS[level],
		quoteIdent(name+"_min"), quoteIdent(name+"_max"), quoteIdent(name+"_sum"), quoteIdent(name+"_n"), where,
		quoteIdent(rollupTable(ts.msg.Name))), params
}

// tileFilter returns the parameters and the WHERE clause of a tile query: the run,
// the message, and the page for a multiplexed signal, the window, and present, which
// must hold for a row to count.
func tileFilter(ts tileSignal, run string, fromNS, toNS int64, present string) (map[string]string, string) {
	params := map[string]string{"run": run, "msg": ts.msg.Name}
	where := "session = $run AND msg = $msg"
	if ts.sig.Mux >= 0 {
		where += " AND tap = $tap"
		params["tap"] = strconv.Itoa(int(ts.sig.Mux))
	}
	where += fmt.Sprintf(" AND time >= to_timestamp_nanos(%d) AND time < to_timestamp_nanos(%d) AND %s", fromNS, toNS, present)
	return params, where
}

// quoteIdent quotes an InfluxDB column name.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// nsToMS is a Unix time in ns, as ms. Whole ms are exact; the rest is a fraction.
func nsToMS(ns int64) float64 {
	return float64(ns/nsPerMs) + float64(ns%nsPerMs)/nsPerMs
}

// requestContext returns a context for one request, which ends when the client is
// done. The caller calls cancel when the request finishes.
func (c *wireClient) requestContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// startRuns answers a runs_list in its own goroutine, so InfluxDB does not hold up
// the reader.
func (c *wireClient) startRuns() {
	ctx, cancel := c.requestContext()
	go func() {
		defer cancel()
		reply := c.hub.listRuns(ctx)
		if ctx.Err() == nil {
			c.enqueue(reply)
		}
	}()
}

// startTile handles a tile_request. The request is checked here. A valid one is
// answered in its own goroutine, so the reader does not wait for InfluxDB.
func (c *wireClient) startTile(data []byte) {
	var req struct {
		QID    uint32 `json:"qid"`
		Run    string `json:"run"`
		Signal int64  `json:"signal"`
		Level  int    `json:"level"`
		Index  int64  `json:"index"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		c.enqueueError("bad_tile_request", "tile_request needs qid, run, signal, level and index")
		return
	}
	h := c.hub
	if h.querier == nil {
		c.tileError(req.QID, "history is off")
		return
	}
	ts, sha, err := h.tileTarget(req.Signal, req.Level, req.Index)
	if err != nil {
		c.tileError(req.QID, err.Error())
		return
	}
	ctx, cancel := c.requestContext()
	me := &tileRequest{cancel: cancel}
	if why := c.addTile(req.QID, me); why != "" {
		cancel()
		c.tileError(req.QID, why)
		return
	}
	job := tileJob{qid: req.QID, run: req.Run, ts: ts, sha: sha, signal: req.Signal, level: req.Level, index: req.Index}
	go c.serveTile(ctx, me, job)
}

// addTile records a request as in flight. It returns why the request is refused,
// or "" when it is accepted.
func (c *wireClient) addTile(qid uint32, me *tileRequest) string {
	c.tileMu.Lock()
	defer c.tileMu.Unlock()
	if _, busy := c.tiles[qid]; busy {
		return fmt.Sprintf("qid %d is already in use", qid)
	}
	if len(c.tiles) >= maxTileRequests {
		return "too many tile requests"
	}
	c.tiles[qid] = me
	return ""
}

// finishTile forgets a request once it is answered or cancelled.
func (c *wireClient) finishTile(qid uint32, me *tileRequest) {
	c.tileMu.Lock()
	defer c.tileMu.Unlock()
	if c.tiles[qid] == me {
		delete(c.tiles, qid)
	}
}

// cancelTile handles a tile_cancel: the request with that qid is cancelled, and
// sends nothing more. An unknown qid is ignored.
func (c *wireClient) cancelTile(data []byte) {
	var req struct {
		QID uint32 `json:"qid"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		c.enqueueError("bad_tile_cancel", "tile_cancel needs a qid")
		return
	}
	c.tileMu.Lock()
	me := c.tiles[req.QID]
	delete(c.tiles, req.QID)
	c.tileMu.Unlock()
	if me != nil {
		me.cancel()
	}
}

// tileError queues a tile_error for qid on the control queue. It is for a request
// that has no pieces in flight.
func (c *wireClient) tileError(qid uint32, msg string) {
	c.enqueue(tileErrorMessage(qid, msg))
}

// tileErrorMessage returns the tile_error for qid.
func tileErrorMessage(qid uint32, msg string) []byte {
	return encodeJSON(wireTileError{Type: "tile_error", QID: qid, Message: msg})
}

// serveTile answers one checked tile request, and sends nothing once ctx ends. The
// tile is read from InfluxDB and sent piece by piece, as its rows arrive. A sealed
// tile of the live run is kept in the hub's cache once it has been read whole; any
// other tile is read from InfluxDB every time.
func (c *wireClient) serveTile(ctx context.Context, me *tileRequest, job tileJob) {
	defer me.cancel()
	h := c.hub
	// A request leaves the in-flight table just before its last piece is queued, so
	// a client that reads that piece may reuse the qid at once.
	finish := func() { c.finishTile(job.qid, me) }
	defer finish()
	live := h.liveRun()
	nowMS := time.Now().UnixMilli()
	endMS := (job.index + 1) * tileSpanMS(job.level)
	sealed := job.run != live || endMS < nowMS-tileSealLagMS
	cacheable := sealed && job.run != "" && job.run == live
	key := tileKey{run: job.run, sha: job.sha, signal: uint32(job.signal), level: uint8(job.level), index: job.index}

	if cacheable {
		if msgs, ok := h.tiles.get(live, key); ok {
			h.tilesServed.Add(1)
			c.sendCached(ctx, job.qid, msgs, finish)
			return
		}
	}

	// kept holds the pieces as they are sent, for the cache. A tile that would not
	// fit in the cache is not kept, so a request never holds more than the cache could.
	var kept [][]byte
	keptBytes := 0
	stalled := false // the client took no piece for tileSendStall
	send := func(piece *pieceBuf, last bool) bool {
		if cacheable {
			if keptBytes+len(piece.b) > tileCacheMax {
				cacheable, kept = false, nil
			} else {
				keptBytes += len(piece.b)
				// The cache keeps its own copies: the writer stamps seq into the piece it sends.
				kept = append(kept, append([]byte(nil), piece.b...))
			}
		}
		if last {
			// The tile has been read whole, so it is cached before its last piece is
			// queued: a client that reads that piece can ask for the tile at once.
			if cacheable {
				h.tiles.put(live, key, endMS, kept, nowMS)
			}
			h.tilesServed.Add(1)
			finish()
		}
		ok, timedOut := c.enqueueTileWithin(ctx, outMsg{typ: wsBinary, data: piece.b, buf: piece}, tileSendStall)
		stalled = timedOut
		if !ok {
			piece.release() // not queued, so no writer will give it back
		}
		return ok
	}
	err := h.streamTile(ctx, job, sealed, send)
	if stalled {
		// The query held an InfluxDB slot while the client read nothing; it was
		// stopped so other requests can run. The error skips the full tile queue.
		finish()
		h.tileStalls.Add(1)
		c.tileError(job.qid, "tile stopped: the client did not read it")
		return
	}
	if err == nil || errors.Is(err, errTileStopped) || ctx.Err() != nil {
		return
	}
	// The read failed, and some pieces may already be queued. The error goes through
	// the tile queue, behind them, so the client has read those pieces before it
	// reads the error and drops them.
	finish()
	_ = c.enqueueTile(ctx, outMsg{typ: wsText, data: tileErrorMessage(job.qid, err.Error())})
}

// sendCached queues cached pieces with the request's qid in them. Each piece is
// copied first, so the cached one is never changed. beforeLast runs just before the
// last piece is queued.
func (c *wireClient) sendCached(ctx context.Context, qid uint32, msgs [][]byte, beforeLast func()) {
	for i, m := range msgs {
		if i == len(msgs)-1 {
			beforeLast()
		}
		pb := tilePieces.get()
		pb.b = append(pb.b, m...)
		binary.LittleEndian.PutUint32(pb.b[wireHeaderSize:], qid)
		if !c.enqueueTile(ctx, outMsg{typ: wsBinary, data: pb.b, buf: pb}) {
			pb.release()
			return
		}
	}
}

// tileSendStall is how long a streaming tile waits for room in the client's tile
// queue. The query holds one of the few InfluxDB slots meanwhile, so a client that
// stops reading must not keep it for the whole query timeout.
var tileSendStall = 5 * time.Second

// enqueueTileWithin is enqueueTile that gives up after wait; timedOut reports that.
func (c *wireClient) enqueueTileWithin(ctx context.Context, m outMsg, wait time.Duration) (ok, timedOut bool) {
	if ctx.Err() != nil {
		return false, false
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case c.tileQ <- m:
		return true, false
	case <-ctx.Done():
		return false, false
	case <-c.done:
		return false, false
	case <-t.C:
		return false, true
	}
}

// enqueueTile queues one message on the tile queue, waiting for room. It returns
// false, without queueing, once ctx ends or the client is done. A tile piece goes
// this way so that a cancelled request sends nothing more once it has ended.
func (c *wireClient) enqueueTile(ctx context.Context, m outMsg) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case c.tileQ <- m:
		return true
	case <-ctx.Done():
		return false
	case <-c.done:
		return false
	}
}
