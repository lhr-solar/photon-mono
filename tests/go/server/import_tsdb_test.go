package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"server/dbc"
)

// dumpSig is one signal of a test dump, as photon-export --dump writes it.
type dumpSig struct {
	id             uint32
	kind           uint8
	factor, offset float64
	message, name  string
}

// dumpSample is one row of a test dump.
type dumpSample struct {
	id    uint32
	t     uint64
	raw   int64
	value float64
}

// buildDump writes one dump in photon-export's --dump format.
func buildDump(oldID string, minMs uint64, sigs []dumpSig, rows []dumpSample) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	str := func(s string) {
		_ = binary.Write(&b, le, uint16(len(s)))
		b.WriteString(s)
	}
	b.WriteString("PTD1")
	str(oldID)
	str("carcan_telemcan")
	_ = binary.Write(&b, le, minMs)
	_ = binary.Write(&b, le, minMs+1000)
	_ = binary.Write(&b, le, uint32(len(sigs)))
	for _, s := range sigs {
		_ = binary.Write(&b, le, s.id)
		b.WriteByte(s.kind)
		b.WriteByte(8)
		b.WriteByte(0)
		_ = binary.Write(&b, le, s.factor)
		_ = binary.Write(&b, le, s.offset)
		str(s.message)
		str(s.name)
	}
	for _, r := range rows {
		_ = binary.Write(&b, le, r.id)
		_ = binary.Write(&b, le, r.t)
		_ = binary.Write(&b, le, r.raw)
		_ = binary.Write(&b, le, math.Float64bits(r.value))
	}
	_ = binary.Write(&b, le, uint32(0xFFFFFFFF))
	return b.Bytes()
}

func importTestCatalog(t *testing.T) *dbc.Catalog {
	t.Helper()
	cat, err := dbc.Load(writeFrameTestDBC(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// frameRows returns the frame rows among lines.
func frameRows(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, "frame,") {
			out = append(out, l)
		}
	}
	return out
}

func TestImportTSDBWritesOnlyTheValuesItHas(t *testing.T) {
	cat := importTestCatalog(t)
	t0 := uint64(time.Date(2026, 7, 19, 17, 21, 5, 0, time.UTC).UnixMilli())
	sigs := []dumpSig{
		{id: 1, factor: 1, message: "Plain", name: "Zeta"},
		{id: 2, factor: 1, message: "Plain", name: "Alpha"},
		{id: 3, factor: 1, message: "Gone", name: "Nothing"},
	}
	rows := []dumpSample{
		{id: 1, t: t0, raw: 7, value: 7},
		{id: 2, t: t0, raw: -3, value: -3},
		{id: 1, t: t0 + 10, raw: 8, value: 8}, // Alpha not stored here: it must not read as 0
		{id: 3, t: t0 + 10, raw: 1, value: 1},
	}
	sink := &recordSink{}
	res, err := importDump(bufio.NewReader(bytes.NewReader(buildDump("20260719-172105-00", t0, sigs, rows))), cat, sink, 42)
	if err != nil {
		t.Fatal(err)
	}
	if res.SID != "20260719T172105Z" {
		t.Errorf("run ID %q, want 20260719T172105Z (the first sample's time)", res.SID)
	}
	if res.Samples != 4 || len(res.Unmapped) != 1 || res.Unmapped[0] != "Gone.Nothing" {
		t.Errorf("samples %d unmapped %v, want 4 and [Gone.Nothing]", res.Samples, res.Unmapped)
	}
	lines := sink.lines(t)
	frames := frameRows(lines)
	want := []string{
		"frame,session=20260719T172105Z,msg=Plain Alpha=-3i,Zeta=7i " + strconv.FormatInt(int64(t0)*1_000_000, 10),
		"frame,session=20260719T172105Z,msg=Plain Zeta=8i " + strconv.FormatInt(int64(t0+10)*1_000_000, 10),
	}
	if strings.Join(frames, "\n") != strings.Join(want, "\n") {
		t.Errorf("frame rows:\n%s\nwant:\n%s", strings.Join(frames, "\n"), strings.Join(want, "\n"))
	}
	joined := strings.Join(lines, "\n")
	for _, w := range []string{"signal_def,", "rollup_1s,session=20260719T172105Z,msg=Plain ", "session,id=20260719T172105Z ", ",rev=42i"} {
		if !strings.Contains(joined, w) {
			t.Errorf("no %q among the rows:\n%s", w, joined)
		}
	}
}

func TestImportTSDBRescalesAndKeepsMuxPages(t *testing.T) {
	cat := importTestCatalog(t)
	t0 := uint64(time.Date(2026, 9, 12, 20, 29, 3, 0, time.UTC).UnixMilli())
	sigs := []dumpSig{
		// The old DBC had Zeta at 0.5 per bit: 10 raw was 5, which is 5 raw now.
		{id: 1, factor: 0.5, message: "Plain", name: "Zeta"},
		{id: 2, factor: 1, message: "Muxed", name: "Page"},
		{id: 3, factor: 1, message: "Muxed", name: "First"},
		{id: 4, factor: 1, message: "Muxed", name: "Common"},
	}
	rows := []dumpSample{
		{id: 1, t: t0, raw: 10, value: 5},
		{id: 2, t: t0, raw: 1, value: 1},
		{id: 3, t: t0, raw: 9, value: 9},
		{id: 4, t: t0, raw: 4, value: 4},
		{id: 3, t: 1000, raw: 1, value: 1}, // before the car's clock was set
	}
	sink := &recordSink{}
	res, err := importDump(bufio.NewReader(bytes.NewReader(buildDump("x", t0, sigs, rows))), cat, sink, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.BadClock != 1 {
		t.Errorf("bad clock %d, want 1", res.BadClock)
	}
	ns := strconv.FormatInt(int64(t0)*1_000_000, 10)
	want := map[string]bool{
		"frame,session=" + res.SID + ",msg=Plain Zeta=5i " + ns:                  true,
		"frame,session=" + res.SID + ",msg=Muxed,tap=1 Common=4i,First=9i " + ns: true,
	}
	frames := frameRows(sink.lines(t))
	if len(frames) != len(want) {
		t.Fatalf("frame rows:\n%s", strings.Join(frames, "\n"))
	}
	for _, f := range frames {
		if !want[f] {
			t.Errorf("unexpected frame row %q", f)
		}
	}
}

func TestImportTSDBReadsDumpsBackToBack(t *testing.T) {
	cat := importTestCatalog(t)
	t0 := uint64(time.Date(2026, 7, 12, 21, 52, 52, 0, time.UTC).UnixMilli())
	sigs := []dumpSig{{id: 1, factor: 1, message: "Plain", name: "Zeta"}}
	var in bytes.Buffer
	in.Write(buildDump("a", t0, sigs, []dumpSample{{id: 1, t: t0, raw: 1, value: 1}}))
	in.Write(buildDump("b", t0+60_000, sigs, []dumpSample{{id: 1, t: t0 + 60_000, raw: 2, value: 2}}))
	r := bufio.NewReader(&in)
	var sids []string
	for {
		res, err := importDump(r, cat, &recordSink{}, 1)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sids = append(sids, res.SID)
	}
	if strings.Join(sids, ",") != "20260712T215252Z,20260712T215352Z" {
		t.Errorf("runs %v", sids)
	}
}

func TestImportTSDBRejectsATruncatedDump(t *testing.T) {
	cat := importTestCatalog(t)
	t0 := uint64(time.Date(2026, 7, 12, 21, 52, 52, 0, time.UTC).UnixMilli())
	full := buildDump("a", t0, []dumpSig{{id: 1, factor: 1, message: "Plain", name: "Zeta"}},
		[]dumpSample{{id: 1, t: t0, raw: 1, value: 1}, {id: 1, t: t0 + 1, raw: 2, value: 2}})
	_, err := importDump(bufio.NewReader(bytes.NewReader(full[:len(full)-10])), cat, &recordSink{}, 1)
	if err == nil {
		t.Fatal("a cut dump was accepted")
	}
}

func TestImportTSDBRebuildsSeveralFramesAtOneMillisecond(t *testing.T) {
	cat := importTestCatalog(t)
	t0 := uint64(time.Date(2026, 7, 19, 1, 8, 30, 0, time.UTC).UnixMilli())
	sigs := []dumpSig{
		{id: 1, factor: 1, message: "Plain", name: "Zeta"},
		{id: 2, factor: 1, message: "Plain", name: "Alpha"},
	}
	// Three frames of one batch, all stamped t0: the dump lists each signal's
	// values in arrival order, Zeta's first since its id is lower.
	rows := []dumpSample{
		{id: 1, t: t0, raw: 1, value: 1}, {id: 1, t: t0, raw: 2, value: 2}, {id: 1, t: t0, raw: 3, value: 3},
		{id: 2, t: t0, raw: -1, value: -1}, {id: 2, t: t0, raw: -2, value: -2},
	}
	sink := &recordSink{}
	res, err := importDump(bufio.NewReader(bytes.NewReader(buildDump("x", t0, sigs, rows))), cat, sink, 1)
	if err != nil {
		t.Fatal(err)
	}
	ns := int64(t0) * 1_000_000
	want := []string{
		"frame,session=" + res.SID + ",msg=Plain Alpha=-1i,Zeta=1i " + strconv.FormatInt(ns, 10),
		"frame,session=" + res.SID + ",msg=Plain Alpha=-2i,Zeta=2i " + strconv.FormatInt(ns+1, 10),
		"frame,session=" + res.SID + ",msg=Plain Zeta=3i " + strconv.FormatInt(ns+2, 10),
	}
	got := frameRows(sink.lines(t))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("frame rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
