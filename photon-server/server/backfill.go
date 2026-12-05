package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"time"
)

// backfillOptions says which recorded sessions to replay, and how to decode them.
type backfillOptions struct {
	SegmentsDir string
	CAN         CANConfig        // DBCDir and SampleRates; Decode is implied
	Sessions    []string         // session IDs to replay; with All false, only these
	All         bool             // replay every recorded session
	SkipRecent  time.Duration    // skip a session last written within this long ago: it may be live. Zero skips none
	Now         func() time.Time // nil means time.Now
	// SplitGap, when not zero, starts a new run wherever the car's clock moves
	// more than this between two records, named by the first frame after the
	// gap. It is for runs migrated from the old segment files without a
	// sessions.log, which hold many drives in one fallback run.
	SplitGap time.Duration
}

// backfillSession is one server run that has records in the segments.
type backfillSession struct {
	SID                   string
	FirstID, LastID       MessageID
	Records               int
	Bytes                 int64
	FirstWrite, LastWrite time.Time
}

// backfillResult is what replaying one session wrote.
type backfillResult struct {
	SID      string
	Records  int64 // records replayed
	Frames   int64 // frames decoded
	BadClock int64 // frames dropped for a bad car clock
	Repaired int64 // cut-short batches and stray bytes walked past (old stored records)
	Rows     int64 // rows handed to the sink
}

// listBackfillSessions lists the runs that have records, one per run folder, in
// the order they were written. It reads manifests, not records, except for an
// active chunk: its manifest has no counts until it is sealed, so it is read.
func listBackfillSessions(segmentsDir string) ([]backfillSession, error) {
	names, err := listRunFolders(segmentsDir)
	if err != nil {
		return nil, err
	}
	var sessions []backfillSession
	for _, name := range names {
		w := readRunManifest(segmentsDir, name)
		if w == nil {
			continue
		}
		s := backfillSession{SID: name}
		for _, c := range w.chunks {
			if !c.readable() {
				log.Printf("[photon-server] backfill: skipping %s, which is %q, not a readable chunk", c.path, c.state)
				continue
			}
			if _, err := os.Stat(c.readPath()); err != nil {
				log.Printf("[photon-server] backfill: skipping %s: %v", c.readPath(), err)
				continue
			}
			r := chunkCounts{
				records: c.records, bytes: c.bytes,
				firstID: c.firstID, lastID: c.lastID,
				firstWrite: c.firstWrite, lastWrite: c.lastWrite,
			}
			if c.state == chunkStateActive {
				counted, err := countChunk(c.path)
				if err != nil {
					return nil, err
				}
				r = counted
			}
			if r.records == 0 {
				continue
			}
			if s.Records == 0 {
				s.FirstID, s.FirstWrite = r.firstID, time.Unix(r.firstWrite, 0).UTC()
			}
			s.LastID, s.LastWrite = r.lastID, time.Unix(r.lastWrite, 0).UTC()
			s.Records += r.records
			s.Bytes += r.bytes
		}
		if s.Records > 0 {
			sessions = append(sessions, s)
		}
	}
	return sessions, nil
}

// chunkCounts is what a chunk holds: its records, their bytes, IDs and write
// times (unix seconds).
type chunkCounts struct {
	records               int
	bytes                 int64
	firstID, lastID       MessageID
	firstWrite, lastWrite int64
}

// countChunk reads an active chunk to count its whole records.
func countChunk(path string) (chunkCounts, error) {
	var r chunkCounts
	_, err := scanRecordFile(path, 0, -1, scanBufferBytes, func(_ int64, id MessageID, writeUnix uint32, payload []byte) error {
		if r.records == 0 {
			r.firstID, r.firstWrite = id, int64(writeUnix)
		}
		r.lastID, r.lastWrite = id, int64(writeUnix)
		r.records++
		r.bytes += int64(frameHeaderBytes + len(payload))
		return nil
	})
	return r, err
}

// runBackfill replays the selected sessions into sink, and reports what each
// one wrote. The run folders are read twice. The first pass lists the sessions, so
// an unknown name, or a session skipped as recent, is settled before anything is
// written. The second replays the selected records in one pass, with a fresh
// decoder per session, as the live server starts one per run. The rows are the
// same schema and values as live rows. Replay joins batches across old TCP-read
// records and gives repeated milliseconds stable nanosecond offsets, including
// when their frames arrive out of order. A rerun rewrites the same points. It
// does not close sink; the caller owns it.
func runBackfill(opts backfillOptions, sink lineSink) ([]backfillResult, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	// Every session replayed here gets this rev, so the runs list shows that its
	// history changed. A later backfill has a later start, so its rev is higher.
	rev := now().UnixMilli()
	sessions, err := listBackfillSessions(opts.SegmentsDir)
	if err != nil {
		return nil, err
	}
	for _, name := range opts.Sessions {
		if !slices.ContainsFunc(sessions, func(s backfillSession) bool { return s.SID == name }) {
			return nil, fmt.Errorf("no records for session %q in %s (see -list)", name, opts.SegmentsDir)
		}
	}

	// selected maps a session ID to its index in results.
	selected := make(map[string]int)
	var results []backfillResult
	cutoff := now().Add(-opts.SkipRecent)
	for _, s := range sessions {
		named := slices.Contains(opts.Sessions, s.SID)
		if !named && !opts.All {
			continue
		}
		if !named && opts.SkipRecent > 0 && s.LastWrite.After(cutoff) {
			log.Printf("[photon-server] backfill: skipping session %s, last written %s; it may still be live (name it with -session to replay it)",
				s.SID, s.LastWrite.Format(time.RFC3339))
			continue
		}
		selected[s.SID] = len(results)
		results = append(results, backfillResult{SID: s.SID})
	}
	if len(results) == 0 {
		return nil, nil
	}

	// A run replays as one session. With SplitGap its frames are routed one by
	// one to parts by their own time: a stored record can hold batches of several
	// drives, so a record cannot be given to one part whole. Each frame joins the
	// part whose span it is near, or starts one named by its time; every part's
	// session stays open until the run ends.
	type part struct {
		fs     *frameSession
		idx    int   // into results
		lo, hi int64 // frame times, ms
	}
	var (
		can      *canDecoder // the run being replayed; nil between runs
		parts    []*part     // its parts with SplitGap
		runFirst int         // the result of its first part
		curRun   string
		stream   *backfillStream
	)
	gap := opts.SplitGap.Milliseconds()
	newSession := func(i int) *frameSession {
		s := newFrameSessionID(results[i].SID, rowCounter{next: sink, rows: &results[i].Rows})
		s.rev = rev
		s.replayTimes = make(map[replayTimeKey]uint32)
		return s
	}
	finishRun := func() {
		if can == nil {
			return
		}
		stream.finish()
		can.repaired += stream.repaired
		if gap > 0 {
			for _, pt := range parts {
				pt.fs.finish()
			}
		} else {
			can.session.finish()
		}
		// The decoder's counts are the run's: they go on its first result.
		results[runFirst].Frames = int64(can.dec.Stats.Frames)
		results[runFirst].BadClock = int64(can.badClock)
		results[runFirst].Repaired = int64(can.repaired)
		can, stream, parts = nil, nil, parts[:0]
	}
	startRun := func(i int) error {
		cfg := opts.CAN
		cfg.Decode = true
		runFirst = i
		if gap <= 0 {
			c, err := newCANDecoder(cfg, newSession(i))
			if err != nil {
				return err
			}
			can = c
			return nil
		}
		c, err := newCANDecoder(cfg, nil)
		if err != nil {
			return err
		}
		c.layouts = buildLayouts(c.catalog)
		first := true // the run's own result is the first part's
		c.route = func(tNS int64) *frameSession {
			ms := tNS / nsPerMs
			for _, pt := range parts {
				if ms >= pt.lo-gap && ms <= pt.hi+gap {
					pt.lo, pt.hi = min(pt.lo, ms), max(pt.hi, ms)
					return pt.fs
				}
			}
			j := i
			if !first {
				j = len(results)
				results = append(results, backfillResult{})
			}
			first = false
			results[j].SID = sessionID(time.UnixMilli(ms))
			pt := &part{fs: newSession(j), idx: j, lo: ms, hi: ms}
			parts = append(parts, pt)
			return pt.fs
		}
		c.flushAll = func() {
			for _, pt := range parts {
				pt.fs.flush()
			}
		}
		can = c
		return nil
	}
	err = scanRuns(opts.SegmentsDir, func(run string, id MessageID, writeUnix uint32, payload []byte) error {
		i, ok := selected[run]
		if !ok {
			return nil
		}
		if run != curRun || can == nil {
			finishRun()
			curRun = run
			if err := startRun(i); err != nil {
				return err
			}
			stream = &backfillStream{emit: can.decodeAt}
		}
		results[runFirst].Records++
		// The live check runs from the clock at decode time, a moment after the
		// buffer was written. The write time is cut to whole seconds, so add one
		// to get back to that moment.
		stream.feed(payload, time.Unix(int64(writeUnix), 0).Add(time.Second))
		return nil
	})
	finishRun()
	return results, err
}

// rowCounter passes rows on to next, and adds their count to rows.
type rowCounter struct {
	next lineSink
	rows *int64
}

func (c rowCounter) Write(rows []byte, n int) {
	*c.rows += int64(n)
	c.next.Write(rows, n)
}

// Close does nothing: the caller of runBackfill owns the sink.
func (c rowCounter) Close(time.Duration) {}

// dryRunSink takes rows and drops them, for -dry-run.
type dryRunSink struct{}

func (dryRunSink) Write([]byte, int)   {}
func (dryRunSink) Close(time.Duration) {}

// sessionFlag collects -session values: the flag may repeat, and each value may
// be a comma list.
type sessionFlag []string

func (s *sessionFlag) String() string {
	if s == nil {
		return ""
	}
	return strings.Join(*s, ",")
}

func (s *sessionFlag) Set(v string) error {
	for _, name := range strings.Split(v, ",") {
		if name = strings.TrimSpace(name); name != "" {
			*s = append(*s, name)
		}
	}
	return nil
}

// backfillMain runs "photon-server backfill" with the arguments that follow it,
// and returns the exit code: 0 when done, 1 on an error or when rows were
// dropped, 2 on a usage error. Backfill only reads the data directory. Rows go
// to InfluxDB, which keeps one point per series and time, so rerunning a
// backfill rewrites the same points.
func backfillMain(args []string, getenv func(string) string, out io.Writer) int {
	// The defaults are the server's own, from the same environment variables.
	defaults, err := ParseConfigWithEnv(getenv, nil, io.Discard)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backfill: %v\n", err)
		return 2
	}

	fs := flag.NewFlagSet("photon-server backfill", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data-dir", defaults.DataDir, "storage directory the server writes (env PHOTON_DATA_DIR)")
	dbcDir := fs.String("dbc-dir", defaults.CAN.DBCDir, "folder of DBC files that decode the frames")
	influxURL := fs.String("influx-url", defaults.InfluxURL, "InfluxDB 3 URL to write to, or off (env PHOTON_INFLUX_URL)")
	influxDB := fs.String("influx-db", defaults.InfluxDB, "InfluxDB database (env PHOTON_INFLUX_DB)")
	influxToken := fs.String("influx-token", "", "InfluxDB token (default: env PHOTON_INFLUX_TOKEN or INFLUXDB3_AUTH_TOKEN)")
	var sessions sessionFlag
	fs.Var(&sessions, "session", "session ID to replay; repeat the flag or give a comma list")
	all := fs.Bool("all", false, "replay every recorded session")
	list := fs.Bool("list", false, "list the recorded sessions and exit")
	skipRecent := fs.Duration("skip-recent", 2*time.Minute, "skip a session last written this recently, since it may still be live")
	dryRun := fs.Bool("dry-run", false, "decode and count the rows, without writing to InfluxDB")
	writers := fs.Int("influx-writers", 2, "InfluxDB writes in flight at once (it takes one request on one core)")
	splitGap := fs.Duration("split-gap", 0, "start a new run where the car's clock jumps more than this between records (for migrated old segment files); 0 = off")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(*dataDir) == "" {
		fmt.Fprintln(os.Stderr, "backfill: the data directory is empty")
		return 2
	}
	if *influxToken == "" {
		*influxToken = defaults.InfluxToken
	}
	segmentsDir := (&Config{DataDir: *dataDir}).SegmentsDir()

	if *list {
		recorded, err := listBackfillSessions(segmentsDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "backfill: %v\n", err)
			return 1
		}
		if len(recorded) == 0 {
			fmt.Fprintf(out, "no recorded sessions in %s\n", segmentsDir)
		}
		for _, s := range recorded {
			fmt.Fprintf(out, "%s  records %d  %.1f MiB  first %s  last %s  ids %d-%d\n",
				s.SID, s.Records, float64(s.Bytes)/(1<<20), s.FirstWrite.Format(time.RFC3339),
				s.LastWrite.Format(time.RFC3339), s.FirstID, s.LastID)
		}
		return 0
	}

	if len(sessions) == 0 && !*all {
		fmt.Fprintln(os.Stderr, "backfill: name a session with -session, or pass -all; -list shows the recorded ones")
		return 2
	}
	if !*dryRun && strings.EqualFold(*influxURL, "off") {
		fmt.Fprintln(os.Stderr, "backfill: -influx-url is off, so there is nowhere to write the rows (use -dry-run to only count them)")
		return 2
	}

	opts := backfillOptions{
		SegmentsDir: segmentsDir,
		CAN:         defaults.CAN,
		Sessions:    sessions,
		All:         *all,
		SkipRecent:  *skipRecent,
		SplitGap:    *splitGap,
	}
	opts.CAN.Decode = true
	opts.CAN.DBCDir = *dbcDir

	if *dryRun {
		results, err := runBackfill(opts, dryRunSink{})
		printBackfillResults(out, results)
		if err != nil {
			fmt.Fprintf(os.Stderr, "backfill: %v\n", err)
			return 1
		}
		fmt.Fprintln(out, "dry run: nothing was written")
		return 0
	}

	// Block: a backfill waits for InfluxDB rather than dropping rows.
	w, err := newBulkWriters(*influxURL, *influxDB, *influxToken, *writers)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backfill: %v\n", err)
		return 2
	}
	started := time.Now()
	results, err := runBackfill(opts, w)
	w.Close(5 * time.Minute)
	printBackfillResults(out, results)
	fmt.Fprintf(out, "rows written %d, dropped %d, elapsed %s\n",
		w.Written(), w.Dropped(), time.Since(started).Round(time.Millisecond))

	// done closes once the sender has delivered its last buffer; Close returns
	// before that only when its wait ran out.
	finished := w.finished()
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "backfill: %v\n", err)
		return 1
	case !finished:
		fmt.Fprintln(os.Stderr, "backfill: InfluxDB did not take every row within 5 minutes; rerun the same command, it is safe")
		return 1
	case w.Dropped() > 0:
		fmt.Fprintf(os.Stderr, "backfill: %d rows were refused or failed after retries; rerun the same command, it is safe\n", w.Dropped())
		return 1
	}
	return 0
}

// printBackfillResults prints one line per session, then the totals.
func printBackfillResults(out io.Writer, results []backfillResult) {
	var total backfillResult
	for _, r := range results {
		fmt.Fprintf(out, "session %s: %d records, %d frames, %d bad clock, %d repaired, %d rows\n",
			r.SID, r.Records, r.Frames, r.BadClock, r.Repaired, r.Rows)
		total.Records += r.Records
		total.Frames += r.Frames
		total.BadClock += r.BadClock
		total.Repaired += r.Repaired
		total.Rows += r.Rows
	}
	fmt.Fprintf(out, "total: %d sessions, %d records, %d frames, %d bad clock, %d repaired, %d rows\n",
		len(results), total.Records, total.Frames, total.BadClock, total.Repaired, total.Rows)
}
