package main

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBackfillStreamEveryStorageBoundary(t *testing.T) {
	dir := writeFrameTestDBC(t)
	whole := append(frameBatch(testTSMS, testFrame{id: 100, data: plainData}, testFrame{id: 100, data: plainData}),
		frameBatch(testTSMS+1000, testFrame{id: 101, data: muxData(1)})...)
	want := &recordSink{}
	fs := newFrameSessionID("S1", want)
	dec := newTestDecoder(t, dir, fs)
	dec.decode(whole)
	fs.finish()
	for split := 1; split < len(whole); split++ {
		_, segDir := backfillDirs(t)
		writeRun(t, segDir, "S1",
			segmentRecord{id: 1, writeUnix: uint32(testTSMS / 1000), payload: whole[:split]},
			segmentRecord{id: 2, writeUnix: uint32(testTSMS / 1000), payload: whole[split:]})
		got := &recordSink{}
		r, err := runBackfill(backfillOptions{SegmentsDir: segDir, CAN: CANConfig{DBCDir: dir}, All: true}, got)
		if err != nil || len(r) != 1 || r[0].Frames != 3 {
			t.Fatalf("split %d: results %+v, err %v", split, r, err)
		}
		for _, prefix := range []string{"frame,", "rollup_1s,", "signal_def,"} {
			a, b := rowsWithPrefix(got.lines(t), prefix), rowsWithPrefix(want.lines(t), prefix)
			slices.Sort(a)
			slices.Sort(b)
			if !slices.Equal(a, b) {
				t.Fatalf("split %d, %s rows differ", split, prefix)
			}
		}
	}
}

func TestBackfillKeepsRepeatedMillisecondsAfterClockMovesOn(t *testing.T) {
	dir := writeFrameTestDBC(t)
	_, segDir := backfillDirs(t)
	writeRun(t, segDir, "S1",
		segmentRecord{id: 1, writeUnix: uint32(testTSMS / 1000), payload: frameBatch(testTSMS, testFrame{id: 100, data: plainData})},
		segmentRecord{id: 2, writeUnix: uint32(testTSMS / 1000), payload: frameBatch(testTSMS+2, testFrame{id: 100, data: plainData})},
		segmentRecord{id: 3, writeUnix: uint32(testTSMS / 1000), payload: frameBatch(testTSMS, testFrame{id: 100, data: plainData})})
	sink := &recordSink{}
	r, err := runBackfill(backfillOptions{SegmentsDir: segDir, CAN: CANConfig{DBCDir: dir}, All: true}, sink)
	if err != nil || len(r) != 1 || r[0].Frames != 3 {
		t.Fatalf("results %+v, err %v", r, err)
	}
	seen := map[string]bool{}
	for _, line := range rowsWithPrefix(sink.lines(t), "frame,") {
		_, stamp, _ := strings.Cut(line[strings.LastIndexByte(line, ' '):], " ")
		if seen[stamp] {
			t.Fatalf("same-millisecond frame would overwrite an earlier row at %s", stamp)
		}
		seen[stamp] = true
	}
	for _, ns := range []int64{int64(testTSMS) * nsPerMs, int64(testTSMS)*nsPerMs + 1, int64(testTSMS+2) * nsPerMs} {
		if !seen[strconv.FormatInt(ns, 10)] {
			t.Fatalf("missing frame timestamp %d in %v", ns, seen)
		}
	}
	// A repeat replay must allocate the same keys rather than append duplicates.
	again := &recordSink{}
	if _, err := runBackfill(backfillOptions{SegmentsDir: segDir, CAN: CANConfig{DBCDir: dir}, All: true}, again); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowsWithPrefix(sink.lines(t), "frame,"), rowsWithPrefix(again.lines(t), "frame,")) {
		t.Fatal("a repeated backfill changed frame keys or values")
	}
}

func TestBackfillStreamTinyReadsAndDamagedBatch(t *testing.T) {
	a := frameBatch(testTSMS, testFrame{id: 100, data: plainData}, testFrame{id: 100, data: plainData})
	b := frameBatch(testTSMS+1000, testFrame{id: 101, data: muxData(2)})
	// One complete packet, a partial packet, then a real new batch header.
	damaged := append(bytes.Clone(a[:canpHeaderSize+canpFrameSize+7]), b...)
	input := append([]byte("junk"), damaged...)
	var out []byte
	s := backfillStream{emit: func(b []byte, _ time.Time) { out = append(out, b...) }}
	for _, v := range input {
		s.feed([]byte{v}, time.UnixMilli(int64(testTSMS+1000)))
	}
	s.finish()
	fixed := bytes.Clone(a[:canpHeaderSize+canpFrameSize])
	binary.BigEndian.PutUint16(fixed[6:8], 1)
	if want := append(fixed, b...); !bytes.Equal(out, want) {
		t.Fatalf("reassembled bytes differ: got %x, want %x", out, want)
	}
	if s.repaired == 0 {
		t.Fatal("damaged input was not counted")
	}
}

func TestBackfillStreamDoesNotJoinRuns(t *testing.T) {
	dir := writeFrameTestDBC(t)
	_, segDir := backfillDirs(t)
	a := frameBatch(testTSMS, testFrame{id: 100, data: plainData}, testFrame{id: 100, data: plainData})
	cut := canpHeaderSize + canpFrameSize + 9
	writeRun(t, segDir, "S1", segmentRecord{id: 1, writeUnix: uint32(testTSMS / 1000), payload: a[:cut]})
	writeRun(t, segDir, "S2", segmentRecord{id: 2, writeUnix: uint32(testTSMS / 1000), payload: a[cut:]})
	r, err := runBackfill(backfillOptions{SegmentsDir: segDir, CAN: CANConfig{DBCDir: dir}, All: true}, &recordSink{})
	if err != nil || len(r) != 2 || r[0].Frames != 1 || r[1].Frames != 0 {
		t.Fatalf("results %+v, err %v; separate runs must not form a batch", r, err)
	}
}

func TestBackfillStreamMagicInCANDataIsNotAHeader(t *testing.T) {
	a := frameBatch(testTSMS, testFrame{id: 100, data: plainData})
	// Put the magic at the end of the packet's age bytes. The next record
	// completes an ordinary following batch, not a header inside this packet.
	copy(a[len(a)-4:], canpMagicBytes)
	b := frameBatch(testTSMS+1000, testFrame{id: 100, data: plainData})
	var out []byte
	s := backfillStream{emit: func(b []byte, _ time.Time) { out = append(out, b...) }}
	s.feed(a, time.UnixMilli(int64(testTSMS)))
	s.feed(b, time.UnixMilli(int64(testTSMS+1000)))
	s.finish()
	if want := append(bytes.Clone(a), b...); !bytes.Equal(out, want) {
		t.Fatal("ordinary packet bytes were mistaken for a batch header")
	}
}
