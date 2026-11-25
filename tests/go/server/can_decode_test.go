package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"server/dbc"
)

// The spec as the server package sees it; tests run in photon-server/server.
const testDBCDir = "../dbc/spec/dbc"

type canpTestFrame struct {
	id    uint32
	data  []byte
	ageMS uint16
}

// canp3Batch encodes one CANP v3 batch the way the car's sender does.
func canp3Batch(tsMS uint64, frames ...canpTestFrame) []byte {
	out := binary.BigEndian.AppendUint32(nil, canpMagic)
	out = binary.BigEndian.AppendUint16(out, canpVersion)
	out = binary.BigEndian.AppendUint16(out, uint16(len(frames)))
	out = binary.BigEndian.AppendUint32(out, 7) // seq
	out = binary.BigEndian.AppendUint64(out, tsMS)
	for _, f := range frames {
		rec := make([]byte, canpRecordSize)
		binary.BigEndian.PutUint32(rec[0:4], f.id)
		rec[4] = byte(len(f.data))
		copy(rec[5:13], f.data)
		binary.BigEndian.PutUint16(rec[13:15], f.ageMS)
		out = append(out, rec...)
	}
	return out
}

type walkedFrame struct {
	id   uint32
	bus  string
	data string
	tNS  int64
}

func walk(buf []byte) []walkedFrame {
	var got []walkedFrame
	walkCANP3(buf, func(id uint32, bus string, data []byte, tNS int64) {
		got = append(got, walkedFrame{id, bus, string(data), tNS})
	})
	return got
}

func TestWalkCANP3(t *testing.T) {
	buf := canp3Batch(10_000,
		canpTestFrame{id: 0x061 | canpBus0Bit, data: []byte{1, 2, 3, 4, 5, 6}, ageMS: 250},
		canpTestFrame{id: 0x640, data: []byte{9}},
		canpTestFrame{id: 0x1806E6F4 | canpExtended, data: []byte{1, 2, 3, 4, 5, 6, 7, 8}, ageMS: 20_000},
	)
	buf = append(buf, canp3Batch(20_000, canpTestFrame{id: 0x123, data: nil})...)

	got := walk(buf)
	want := []walkedFrame{
		{0x061, "can0", "\x01\x02\x03\x04\x05\x06", 9_750 * 1e6},                             // bit 12 cleared; 250 ms old
		{0x640, "can1", "\x09", 10_000 * 1e6},                                                // dlc 1 gives one byte
		{0x1806E6F4 | canpExtended, "can", "\x01\x02\x03\x04\x05\x06\x07\x08", 10_000 * 1e6}, // age past the timestamp is ignored
		{0x123, "can1", "", 20_000 * 1e6},                                                    // second batch
	}
	if len(got) != len(want) {
		t.Fatalf("got %d frames, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("frame %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A dlc above 8 must not read into the dt field.
func TestWalkCANP3ClampsDLC(t *testing.T) {
	buf := canp3Batch(1, canpTestFrame{id: 0x10, data: make([]byte, 8)})
	buf[canpHeaderSize+4] = 15
	if got := walk(buf); len(got) != 1 || len(got[0].data) != 8 {
		t.Fatalf("got %+v, want one frame with 8 data bytes", got)
	}
}

func TestCANDecodingOffByDefault(t *testing.T) {
	cfg, err := ParseConfigWithEnv(func(string) string { return "" }, nil, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CAN.Decode {
		t.Errorf("CAN decoding is on by default")
	}
	if startCANDecoder(cfg.CAN, nil) != nil {
		t.Errorf("startCANDecoder returned a decoder with decoding off")
	}
	cfg.CAN.Decode, cfg.CAN.DBCDir = true, ""
	if cfg.Validate() == nil {
		t.Errorf("Validate accepted decoding with no DBC directory")
	}
}

func TestStartCANDecoderBadDir(t *testing.T) {
	cfg := DefaultCANConfig()
	cfg.Decode, cfg.DBCDir = true, filepath.Join(t.TempDir(), "missing")
	if startCANDecoder(cfg, nil) != nil {
		t.Errorf("startCANDecoder returned a decoder for a missing DBC directory")
	}
}

// The configured sample rates must cover every multi-sample message in the
// spec. When the spec gains a sensor message, this fails until
// DefaultCANConfig has its rate.
func TestDefaultSampleRatesCoverSpec(t *testing.T) {
	cfg := DefaultCANConfig()
	c, err := dbc.Load(testDBCDir, cfg.SampleRates)
	if err != nil {
		t.Fatal(err)
	}
	groups := 0
	for _, m := range c.Messages {
		for _, g := range m.Groups {
			groups++
			if g.PeriodNS == 0 {
				t.Errorf("%s.%s has no sample rate; add it to DefaultCANConfig", m.Name, g.Field)
			}
		}
	}
	if groups == 0 {
		t.Fatalf("the spec has no sample groups")
	}
}

// End to end: a v3 buffer through the decoder the server builds, counted in canStats.
func TestCANDecoderCountsFrames(t *testing.T) {
	cfg := DefaultCANConfig()
	cfg.Decode, cfg.DBCDir = true, testDBCDir
	can := startCANDecoder(cfg, nil)
	if can == nil {
		t.Fatal("startCANDecoder returned nil for the spec")
	}
	before := canStats.frames.Load()
	imu := make([]byte, 32)
	// A real car time: the decoder drops frames stamped before 2020 (bad clock).
	buf := canp3Batch(1_700_000_000_000,
		canpTestFrame{id: 0x061 | canpBus0Bit, data: make([]byte, 6)}, // PedalsStatus: one row
		canpTestFrame{id: 0x640, data: imu[:8]},                       // UprightFRAccelerationData, short: v3 carries 8 of its 32 bytes
		canpTestFrame{id: 0x7FD | canpBus0Bit, data: make([]byte, 8)}, // Sig_Wave
	)
	can.decode(buf)
	s := can.dec.Stats
	if s.Frames != 3 || s.UnknownID != 0 || s.Short != 1 {
		t.Errorf("stats = %+v, want 3 frames, 0 unknown, 1 short", s)
	}
	if canStats.frames.Load() != before+3 || !canStats.enabled.Load() {
		t.Errorf("canStats not published: frames %d → %d", before, canStats.frames.Load())
	}
}

// The old sender sometimes ended a batch early and began the next one in its
// place, so its header promises more frames than come before the next header. The
// whole frames before the cut are kept, and the next batch is read too, instead of
// losing the rest of the buffer.
func TestWalkCANP3KeepsFramesOfACutShortBatch(t *testing.T) {
	full := canp3Batch(1_000,
		canpTestFrame{id: 0x101, data: []byte{1}},
		canpTestFrame{id: 0x102, data: []byte{2}},
		canpTestFrame{id: 0x103, data: []byte{3}},
	)
	// Cut after the first frame and half of the second.
	cut := full[:canpHeaderSize+canpRecordSize+10]
	next := canp3Batch(2_000, canpTestFrame{id: 0x201, data: []byte{9}}, canpTestFrame{id: 0x202, data: []byte{8}})
	buf := append(append([]byte{}, cut...), next...)

	var ids []uint32
	repairs := walkCANP3(buf, func(id uint32, _ string, _ []byte, _ int64) { ids = append(ids, id) })
	if len(ids) != 3 || ids[0] != 0x101 || ids[1] != 0x201 || ids[2] != 0x202 {
		t.Fatalf("frames %#x, want 0x101 then the next batch's 0x201, 0x202", ids)
	}
	if repairs != 1 {
		t.Fatalf("repairs = %d, want 1", repairs)
	}
}

// Bytes that are not a batch header are skipped up to the next header.
func TestWalkCANP3SkipsStrayBytesToTheNextHeader(t *testing.T) {
	buf := append([]byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0x01, 0x02}, canp3Batch(5, canpTestFrame{id: 0x77, data: []byte{7}})...)
	got := walk(buf)
	if len(got) != 1 || got[0].id != 0x77 {
		t.Fatalf("got %+v, want the one frame after the stray bytes", got)
	}
	if got := walk([]byte("no batch here at all, just bytes")); len(got) != 0 {
		t.Fatalf("got %+v from bytes with no header", got)
	}
}

// A buffer that ends inside a batch keeps the batch's whole frames.
func TestWalkCANP3KeepsWholeFramesWhenTheBufferEndsInABatch(t *testing.T) {
	b := canp3Batch(5, canpTestFrame{id: 0x1, data: []byte{1}}, canpTestFrame{id: 0x2, data: []byte{2}})
	got := walk(b[:len(b)-5])
	if len(got) != 1 || got[0].id != 0x1 {
		t.Fatalf("got %+v, want the first frame only", got)
	}
}
