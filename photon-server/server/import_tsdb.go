package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"server/dbc"
)

// import-tsdb writes runs from the old client TSDB (photon-backend's data/tsdb)
// into InfluxDB. That store kept decoded signal values, not CAN frames, so there
// is nothing for backfill to replay: `photon-export --dump` reads a session out
// of it, and this command turns each time's values back into frame rows, with
// the same rollup_1s, signal_def and session rows a live run gets. Signals are
// matched by message and signal name against -dbc-dir, and their values are
// rescaled when the DBC's factor or offset changed since. Only the signals the
// old store had at a time are written: a frame is not rebuilt, so no signal is
// made up.
//
// The stream on stdin is one or more dumps back to back (see photon-export's
// dumpSession for the format).

const (
	tsdbDumpMagic = "PTD1"
	tsdbDumpEnd   = 0xFFFFFFFF
	// importFlushRows is how many frame rows build up before they go to the writer.
	importFlushRows = 4096
)

// tsdbDumpSignal is one signal of a dump, as the old store described it.
type tsdbDumpSignal struct {
	id             uint32
	kind           uint8 // 0 integer, 1 float, 2 double
	bits           uint8
	signed         bool
	factor, offset float64
	message, name  string
}

// importTarget is where one old signal goes: a field of a layout, or the mux
// selector of that layout (field -1).
type importTarget struct {
	msg   *importMessage
	field int
	sig   *dbc.Signal
	// sameRaw: the raw value can be written as it is (same scale, integer).
	sameRaw bool
}

// importMessage is a message's state while one time's values are gathered.
// The old store stamped every frame of a CANP batch with the batch's
// millisecond, so one time can hold several frames of a message: the k-th
// value of a signal at that time belongs to the k-th frame, since the dump
// keeps each signal's values in the order they arrived.
type importMessage struct {
	layout  *frameLayout
	frames  []importFrame // the frames at the current time; only [:n] are in use
	n       int
	count   []int // values seen at the current time, per field; the selector is last
	touched bool
}

// importFrame is one frame being rebuilt: its values, parallel to layout.fields,
// and its mux selector when the old store had it.
type importFrame struct {
	vals   []fieldValue
	sel    uint64
	hasSel bool
}

// frame returns the k-th frame at the current time, adding frames as needed.
func (im *importMessage) frame(k int) *importFrame {
	for len(im.frames) <= k {
		im.frames = append(im.frames, importFrame{vals: make([]fieldValue, len(im.layout.fields))})
	}
	if k >= im.n {
		im.n = k + 1
	}
	return &im.frames[k]
}

// importResult is what importing one dump wrote.
type importResult struct {
	SID       string
	OldID     string
	Samples   int64
	Rows      int64
	BadClock  int64
	Unmapped  []string // old signals with no match in the DBC
	OtherPage int64    // values left out because their mux page was not the frame's
}

func importTSDBMain(args []string, getenv func(string) string, in io.Reader, out io.Writer) int {
	defaults, err := ParseConfigWithEnv(getenv, nil, io.Discard)
	if err != nil {
		fmt.Fprintf(os.Stderr, "import-tsdb: %v\n", err)
		return 2
	}
	fs := flag.NewFlagSet("photon-server import-tsdb", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dbcDir := fs.String("dbc-dir", defaults.CAN.DBCDir, "folder of DBC files that name the messages and signals")
	influxURL := fs.String("influx-url", defaults.InfluxURL, "InfluxDB 3 URL to write to (env PHOTON_INFLUX_URL)")
	influxDB := fs.String("influx-db", defaults.InfluxDB, "InfluxDB database (env PHOTON_INFLUX_DB)")
	influxToken := fs.String("influx-token", "", "InfluxDB token (default: env PHOTON_INFLUX_TOKEN or INFLUXDB3_AUTH_TOKEN)")
	dryRun := fs.Bool("dry-run", false, "read and count, without writing to InfluxDB")
	writers := fs.Int("influx-writers", 2, "InfluxDB writes in flight at once (it takes one request on one core)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: photon-export --store DIR --session ID --all-signals --dump | photon-server import-tsdb [flags]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *influxToken == "" {
		*influxToken = defaults.InfluxToken
	}
	catalog, err := dbc.Load(*dbcDir, defaults.CAN.SampleRates)
	if err != nil {
		fmt.Fprintf(os.Stderr, "import-tsdb: %v\n", err)
		return 2
	}

	var sink lineSink = dryRunSink{}
	var w *writeFanout
	if !*dryRun {
		if strings.EqualFold(*influxURL, "off") {
			fmt.Fprintln(os.Stderr, "import-tsdb: -influx-url is off (use -dry-run to only count)")
			return 2
		}
		w, err = newBulkWriters(*influxURL, *influxDB, *influxToken, *writers)
		if err != nil {
			fmt.Fprintf(os.Stderr, "import-tsdb: %v\n", err)
			return 2
		}
		sink = w
	}

	started := time.Now()
	rev := started.UnixMilli()
	r := bufio.NewReaderSize(in, 1<<20)
	var failed error
	var total importResult
	sessions := 0
	for {
		res, err := importDump(r, catalog, sink, rev)
		if errors.Is(err, io.EOF) {
			break
		}
		if res.SID != "" {
			sessions++
			fmt.Fprintf(out, "%s -> run %s: %d samples, %d rows, %d bad clock, %d off-page",
				res.OldID, res.SID, res.Samples, res.Rows, res.BadClock, res.OtherPage)
			if len(res.Unmapped) > 0 {
				fmt.Fprintf(out, ", %d signals not in the DBC: %s", len(res.Unmapped), strings.Join(res.Unmapped, " "))
			}
			fmt.Fprintln(out)
			total.Samples += res.Samples
			total.Rows += res.Rows
		}
		if err != nil {
			failed = err
			break
		}
	}
	if w != nil {
		w.Close(5 * time.Minute)
		fmt.Fprintf(out, "total: %d sessions, %d samples, %d rows; written %d, dropped %d, elapsed %s\n",
			sessions, total.Samples, total.Rows, w.Written(), w.Dropped(), time.Since(started).Round(time.Millisecond))
		if !w.finished() {
			fmt.Fprintln(os.Stderr, "import-tsdb: InfluxDB did not take every row within 5 minutes; rerun, it is safe")
			return 1
		}
		if w.Dropped() > 0 {
			fmt.Fprintf(os.Stderr, "import-tsdb: %d rows were refused or failed; rerun, it is safe\n", w.Dropped())
			return 1
		}
	} else {
		fmt.Fprintf(out, "dry run: %d sessions, %d samples, %d rows; nothing was written\n", sessions, total.Samples, total.Rows)
	}
	if failed != nil {
		fmt.Fprintf(os.Stderr, "import-tsdb: %v\n", failed)
		return 1
	}
	return 0
}

// dumpReader reads the little-endian fields of a dump.
type dumpReader struct {
	r   *bufio.Reader
	buf [8]byte
	err error
}

func (d *dumpReader) read(n int) []byte {
	if d.err != nil {
		return d.buf[:n]
	}
	if _, err := io.ReadFull(d.r, d.buf[:n]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		d.err = err
	}
	return d.buf[:n]
}

func (d *dumpReader) u8() uint8   { return d.read(1)[0] }
func (d *dumpReader) u16() uint16 { return binary.LittleEndian.Uint16(d.read(2)) }
func (d *dumpReader) u32() uint32 { return binary.LittleEndian.Uint32(d.read(4)) }
func (d *dumpReader) u64() uint64 { return binary.LittleEndian.Uint64(d.read(8)) }
func (d *dumpReader) f64() float64 {
	return math.Float64frombits(d.u64())
}

func (d *dumpReader) str() string {
	n := int(d.u16())
	if d.err != nil {
		return ""
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(d.r, b); err != nil {
		d.err = io.ErrUnexpectedEOF
		return ""
	}
	return string(b)
}

// importDump reads one dump from r and writes its rows to sink. It returns
// io.EOF, with an empty result, when r holds no further dump.
func importDump(r *bufio.Reader, catalog *dbc.Catalog, sink lineSink, rev int64) (importResult, error) {
	var res importResult
	magic := make([]byte, 4)
	if _, err := io.ReadFull(r, magic); err != nil {
		if errors.Is(err, io.EOF) {
			return res, io.EOF
		}
		return res, fmt.Errorf("reading a dump header: %w", err)
	}
	if string(magic) != tsdbDumpMagic {
		return res, fmt.Errorf("not a photon-export dump (magic %q)", magic)
	}
	d := &dumpReader{r: r}
	res.OldID = d.str()
	_ = d.str() // the old DBC label; the values are matched by name instead
	minMs := int64(d.u64())
	_ = d.u64()
	n := int(d.u32())
	if d.err != nil {
		return res, d.err
	}

	// Match each old signal to a field of the DBC by message and signal name.
	byName := make(map[string]*dbc.Message, len(catalog.Messages))
	for _, m := range catalog.Messages {
		byName[m.Name] = m
	}
	layouts := buildLayouts(catalog)
	msgs := make(map[uint32]*importMessage)
	targets := make(map[uint32]importTarget, n)
	for range n {
		var s tsdbDumpSignal
		s.id = d.u32()
		s.kind = d.u8()
		s.bits = d.u8()
		s.signed = d.u8() != 0
		s.factor = d.f64()
		s.offset = d.f64()
		s.message = d.str()
		s.name = d.str()
		if d.err != nil {
			return res, d.err
		}
		m := byName[s.message]
		if m == nil {
			res.Unmapped = append(res.Unmapped, s.message+"."+s.name)
			continue
		}
		im := msgs[m.ID]
		if im == nil {
			l := layouts[m.ID]
			im = &importMessage{layout: l, count: make([]int, len(l.fields)+1)}
			msgs[m.ID] = im
		}
		t := importTarget{msg: im, field: -2}
		if im.layout.sel != nil && im.layout.sel.Name == s.name {
			t.field, t.sig = -1, im.layout.sel
		}
		for i := range im.layout.fields {
			if im.layout.fields[i].sig.Name == s.name {
				t.field, t.sig = i, im.layout.fields[i].sig
				break
			}
		}
		if t.field == -2 {
			res.Unmapped = append(res.Unmapped, s.message+"."+s.name)
			continue
		}
		t.sameRaw = s.kind == 0 && t.sig.Kind == dbc.Integer && s.factor == t.sig.Factor && s.offset == t.sig.Offset
		targets[s.id] = t
	}

	// The run is named by when its first sample was taken, as a live run is
	// named by when it started.
	first := minMs
	var pending struct {
		id    uint32
		t     int64
		raw   int64
		value float64
		ok    bool
	}
	readRow := func() bool {
		id := d.u32()
		if d.err != nil || id == tsdbDumpEnd {
			return false
		}
		pending.id = id
		pending.t = int64(d.u64())
		pending.raw = int64(d.u64())
		pending.value = d.f64()
		pending.ok = d.err == nil
		return pending.ok
	}
	if !readRow() {
		if d.err != nil {
			return res, d.err
		}
		return res, nil // an empty session: nothing to write
	}
	if first <= 0 || pending.t < first {
		first = pending.t
	}
	res.SID = sessionID(time.UnixMilli(first))
	counter := rowCounter{next: sink, rows: &res.Rows}
	s := newFrameSessionID(res.SID, counter)
	s.rev = rev
	s.appendSignalDefs(catalog, first)

	var touched []*importMessage
	emit := func(t int64) {
		tNS := t * nsPerMs
		for _, im := range touched {
			for k := 0; k < im.n; k++ {
				f := &im.frames[k]
				page := int16(-1)
				hasTap := false
				var tap uint64
				if f.hasSel {
					page, tap, hasTap = int16(f.sel), f.sel, true
				} else {
					for i := range f.vals {
						if f.vals[i].Set && im.layout.fields[i].sig.Mux >= 0 {
							page = im.layout.fields[i].sig.Mux
							tap, hasTap = uint64(page), true
							break
						}
					}
				}
				for i := range f.vals {
					if f.vals[i].Set && im.layout.fields[i].sig.Mux >= 0 && im.layout.fields[i].sig.Mux != page {
						res.OtherPage++
					}
				}
				// Frames of one time go 1 ns apart (frameLayout.bump), as live ones do.
				s.appendValues(im.layout, page, hasTap, tap, f.vals, tNS)
				clear(f.vals)
				f.hasSel = false
			}
			im.n = 0
			clear(im.count)
			im.touched = false
		}
		touched = touched[:0]
		if s.n >= importFlushRows {
			s.flush()
		}
	}

	cur := pending.t
	for {
		if pending.t != cur {
			emit(cur)
			cur = pending.t
		}
		res.Samples++
		if pending.t*nsPerMs < frameMinValidNS {
			res.BadClock++
		} else if t, ok := targets[pending.id]; ok {
			im := t.msg
			if !im.touched {
				im.touched = true
				touched = append(touched, im)
			}
			slot := t.field
			if slot == -1 {
				slot = len(im.count) - 1
			}
			f := im.frame(im.count[slot])
			im.count[slot]++
			if t.field == -1 {
				f.sel, f.hasSel = uint64(pending.raw), true
			} else {
				f.vals[t.field] = importValue(t, pending.raw, pending.value)
			}
		}
		if !readRow() {
			break
		}
	}
	emit(cur)
	s.finish()
	if d.err != nil {
		return res, fmt.Errorf("dump %s: %w", res.OldID, d.err)
	}
	return res, nil
}

// importValue turns an old sample into the value the DBC's field takes: the raw
// value when the scale is unchanged, else the physical value rescaled.
func importValue(t importTarget, raw int64, value float64) fieldValue {
	sig := t.sig
	if sig.Kind == dbc.Integer {
		if t.sameRaw {
			return fieldValue{Set: true, Int: raw}
		}
		f := sig.Factor
		if f == 0 {
			f = 1
		}
		return fieldValue{Set: true, Int: int64(math.Round((value - sig.Offset) / f))}
	}
	f := sig.Factor
	if f == 0 {
		f = 1
	}
	return fieldValue{Set: true, Float: (value - sig.Offset) / f}
}
