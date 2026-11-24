package main

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// buildSenderReport assembles a minimal RTCP SR (RFC 3550 §6.4.1).
func buildSenderReport(ntpMsw, ntpLsw, rtpTs uint32) []byte {
	pkt := make([]byte, 28)
	pkt[0] = rtpVersion << 6
	pkt[1] = rtcpPayloadTypeSR
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)/4-1))
	binary.BigEndian.PutUint32(pkt[4:8], 0xDEADBEEF) // SSRC
	binary.BigEndian.PutUint32(pkt[8:12], ntpMsw)
	binary.BigEndian.PutUint32(pkt[12:16], ntpLsw)
	binary.BigEndian.PutUint32(pkt[16:20], rtpTs)
	return pkt
}

// unixMsToNTP is the inverse of ntpToUnixMs, used to build test inputs.
func unixMsToNTP(ms uint64) (uint32, uint32) {
	secs := ms / 1000
	frac := ms % 1000
	return uint32(secs + ntpUnixEpochDelta), uint32((frac << 32) / 1000)
}

func TestNTPToUnixMs(t *testing.T) {
	// 1784843212345 ms is inside the corpus's July 2026 range.
	const want = uint64(1784843212345)
	msw, lsw := unixMsToNTP(want)
	got := ntpToUnixMs(msw, lsw)
	// The 32-bit fraction quantises to about 0.23 ns, so a whole millisecond
	// must survive exactly.
	if got != want {
		t.Fatalf("ntpToUnixMs = %d, want %d", got, want)
	}
	if ntpToUnixMs(0, 0) != 0 {
		t.Fatal("a pre-unix-epoch NTP timestamp must be rejected as 0, not wrap")
	}
}

func TestParseRTCPSenderReports(t *testing.T) {
	const wallMs = uint64(1784843212000)
	msw, lsw := unixMsToNTP(wallMs)
	pkt := buildSenderReport(msw, lsw, 900000)

	reports := parseRTCPSenderReports(pkt)
	if len(reports) != 1 {
		t.Fatalf("expected 1 sender report, got %d", len(reports))
	}
	if reports[0].NtpMs != wallMs {
		t.Fatalf("ntpMs %d, want %d", reports[0].NtpMs, wallMs)
	}
	if reports[0].RtpTs != 900000 {
		t.Fatalf("rtpTs %d, want 900000", reports[0].RtpTs)
	}

	// A compound packet: SR followed by a second SR.
	msw2, lsw2 := unixMsToNTP(wallMs + 5000)
	compound := append(append([]byte(nil), pkt...), buildSenderReport(msw2, lsw2, 900000+5*90000)...)
	if got := parseRTCPSenderReports(compound); len(got) != 2 {
		t.Fatalf("compound packet yielded %d reports, want 2", len(got))
	}

	// A receiver report (PT 201) carries no timing pair.
	rr := append([]byte(nil), pkt...)
	rr[1] = 201
	if got := parseRTCPSenderReports(rr); len(got) != 0 {
		t.Fatalf("a receiver report must yield no sender timing, got %+v", got)
	}

	// Garbage must not be mistaken for a report.
	if got := parseRTCPSenderReports([]byte{0x00, 0x01, 0x02}); len(got) != 0 {
		t.Fatalf("short garbage yielded %+v", got)
	}
	bad := append([]byte(nil), pkt...)
	bad[0] = 0x00 // version 0
	if got := parseRTCPSenderReports(bad); len(got) != 0 {
		t.Fatal("a bad RTP version must be rejected")
	}
}

// The whole point of §8.5: video timestamps must come from the sender's clock,
// not the receiver's, so they are comparable to telemetry timestamps.
func TestRTPClockMapsSenderTimeNotReceiveTime(t *testing.T) {
	clock := NewRTPClock()

	// Before any sender report there is nothing to map with, and the fallback
	// must be labelled rather than passed off as aligned.
	ms, prov := clock.WallMs(900000, 5_000_000)
	if ms != 5_000_000 || prov != clockProvReceive {
		t.Fatalf("pre-SR fallback gave ms=%d prov=%d, want receive time 5000000", ms, prov)
	}
	if clock.Provenance() != clockProvReceive {
		t.Fatal("provenance must be 'receive' before any sender report")
	}

	// SR: RTP 900000 was wall clock 1784843212000.
	const srWall = uint64(1784843212000)
	const srRtp = uint32(900000)
	clock.ApplySR(srWall, srRtp, srWall+40)

	// 90 kHz: one second later is +90000 ticks.
	ms, prov = clock.WallMs(srRtp+90000, srWall+1200)
	if prov != clockProvRTCP {
		t.Fatalf("provenance %d, want rtcp (%d)", prov, clockProvRTCP)
	}
	if ms != srWall+1000 {
		t.Fatalf("mapped ms %d, want %d (sender time), not %d (receive time)",
			ms, srWall+1000, srWall+1200)
	}
	// A 200 ms receive delay must not appear in the mapped timestamp.
	if ms == srWall+1200 {
		t.Fatal("mapped timestamp equals receive time; the RTP mapping is not being applied")
	}

	// Exactly at the sender report.
	if ms, _ := clock.WallMs(srRtp, srWall+40); ms != srWall {
		t.Fatalf("at the SR instant mapped ms %d, want %d", ms, srWall)
	}

	// A stale report must stop being trusted rather than extrapolate forever.
	// The report was seen at srWall+40, so staleness is measured from there.
	staleRecv := srWall + 40 + rtcpStaleMs + 1
	ms, prov = clock.WallMs(srRtp+90000, staleRecv)
	if prov != clockProvReceive {
		t.Fatalf("a sender report older than %d ms must fall back to receive time, got prov %d",
			rtcpStaleMs, prov)
	}
	if ms != staleRecv {
		t.Fatalf("stale fallback gave %d, want the receive time %d", ms, staleRecv)
	}
	// One millisecond inside the window is still trusted, so the boundary is a
	// real boundary rather than an always-stale or never-stale check. The packet's
	// RTP time matches when it arrives (otherwise it looks like a new stream).
	if _, p := clock.WallMs(srRtp+uint32(rtcpStaleMs)*90, srWall+40+rtcpStaleMs); p != clockProvRTCP {
		t.Fatalf("a report exactly at the staleness limit must still map, got prov %d", p)
	}
}

// A NAL can legitimately carry an RTP timestamp earlier than the last sender
// report: sender reports are periodic and frames are not aligned to them.
// Unsigned subtraction turns a small negative delta into ~13 h at 90 kHz.
func TestRTPClockMapsTimestampsBeforeTheSenderReport(t *testing.T) {
	clock := NewRTPClock()
	const srWall = uint64(1784843212000)
	const srRtp = uint32(900000)
	clock.ApplySR(srWall, srRtp, srWall)

	ms, prov := clock.WallMs(srRtp-90000, srWall-960)
	if prov != clockProvRTCP {
		t.Fatalf("a pre-SR RTP timestamp must still map, got prov %d", prov)
	}
	if ms != srWall-1000 {
		t.Fatalf("backwards mapping gave %d, want %d; a wrapped unsigned delta would give about %d",
			ms, srWall-1000, srWall+(1<<32)/90)
	}
}

// RTP timestamps wrap every ~13 h at 90 kHz; the mapping must survive it. The
// delta has to be taken in 32-bit width, because a 64-bit subtraction of the
// widened values reads the wrap as a 13 h jump backwards.
func TestRTPClockSurvivesTimestampWraparound(t *testing.T) {
	clock := NewRTPClock()
	const srWall = uint64(1784843212000)
	// 256 ticks below the wrap. A var, not a const: the deliberate overflow
	// below is a compile error on a constant.
	srRtp := uint32(0xFFFFFF00)
	clock.ApplySR(srWall, srRtp, srWall)

	wrapped := srRtp + 90000
	if wrapped >= srRtp {
		t.Fatalf("test input does not actually wrap: %d -> %d", srRtp, wrapped)
	}
	got, prov := clock.WallMs(wrapped, srWall+1000)
	if prov != clockProvRTCP {
		t.Fatalf("prov %d, want rtcp", prov)
	}
	if got != srWall+1000 {
		t.Fatalf("across the 32-bit wrap mapped ms %d, want %d; a 64-bit delta would give about %d",
			got, srWall+1000, srWall-(1<<32)/90)
	}
}

func TestRTPClockManualOffsetPersists(t *testing.T) {
	dir := t.TempDir()
	clock := NewRTPClock()
	clock.Load(dir)
	if clock.ManualOffset() != 0 {
		t.Fatalf("a fresh clock must have no manual offset, got %d", clock.ManualOffset())
	}
	if err := clock.SetManualOffset(-137); err != nil {
		t.Fatalf("set: %v", err)
	}
	if clock.ManualOffset() != -137 {
		t.Fatalf("manual offset %d, want -137", clock.ManualOffset())
	}
	// Provenance must report 'manual' when a nudge is the only alignment we
	// have, so a caller can tell it apart from a real RTCP mapping.
	if clock.Provenance() != clockProvManual {
		t.Fatalf("provenance %d, want manual (%d)", clock.Provenance(), clockProvManual)
	}

	path := filepath.Join(dir, "video", "video_clock.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("manual offset must persist to a manifest: %v", err)
	}
	var f videoClockFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if f.OffsetMs != -137 {
		t.Fatalf("persisted offset %d, want -137", f.OffsetMs)
	}
	if f.Provenance != "manual" {
		t.Fatalf("persisted provenance %q, want \"manual\"", f.Provenance)
	}

	reloaded := NewRTPClock()
	reloaded.Load(dir)
	if reloaded.ManualOffset() != -137 {
		t.Fatalf("reloaded offset %d, want -137", reloaded.ManualOffset())
	}

	// An RTCP mapping outranks a manual nudge.
	reloaded.ApplySR(1784843212000, 900000, videoNowMS())
	if reloaded.Provenance() != clockProvRTCP {
		t.Fatalf("with a live sender report provenance must be rtcp, got %d", reloaded.Provenance())
	}
}

func TestRTPClockManualOffsetAppliesToWallMs(t *testing.T) {
	clock := NewRTPClock()
	if err := clock.SetManualOffset(-50); err != nil {
		t.Fatal(err)
	}
	ms, prov := clock.WallMs(1, 5_000_000)
	if ms != 4_999_950 {
		t.Fatalf("receive+manual mapped %d, want 4999950", ms)
	}
	if prov != clockProvReceive {
		t.Fatalf("provenance %d, want receive", prov)
	}
	clock.ApplySR(1_000_000, 90000, 1_000_040)
	ms, prov = clock.WallMs(180000, 1_000_040)
	if ms != 1_000_950 {
		t.Fatalf("rtcp+manual mapped %d, want 1000950 (1s after SR minus 50 ms nudge)", ms)
	}
	if prov != clockProvRTCP {
		t.Fatalf("provenance %d, want rtcp — the nudge sits on top of the mapping", prov)
	}
}

// The .idx record has to carry the RTP timestamp and the raw receive time
// alongside the derived wall clock, or a recording's skew is unknowable after
// the fact (§8.5 item 1).
func TestNALRecordV2CarriesRTPAndReceiveTime(t *testing.T) {
	rec := videoNALRecord{
		TimestampMs:  1784843212345,
		Offset:       0x1122334455667788,
		Size:         4096,
		Flags:        VideoFlagKeyframe,
		NALType:      nalTypeIDR,
		ClockProv:    clockProvRTCP,
		RTPTimestamp: 0xAABBCCDD,
		ReceiveMs:    1784843212389,
	}
	var buf [videoNALRecordSizeV2]byte
	encodeNALRecord(buf[:], rec)
	back := decodeNALRecord(buf[:], videoNALRecordSizeV2)
	if back != rec {
		t.Fatalf("v2 round trip mismatch:\n got %+v\nwant %+v", back, rec)
	}

	// v1 records are 24 bytes and only ever held receive time; reading one must
	// say so rather than leaving RTP fields as plausible-looking zeros.
	v1 := buf[:videoNALRecordSizeV1]
	old := decodeNALRecord(v1, videoNALRecordSizeV1)
	if old.TimestampMs != rec.TimestampMs || old.Offset != rec.Offset || old.Size != rec.Size {
		t.Fatalf("v1 prefix must still decode: %+v", old)
	}
	if old.ClockProv != clockProvReceive {
		t.Fatalf("a v1 record must report receive provenance, got %d", old.ClockProv)
	}
	if old.ReceiveMs != rec.TimestampMs {
		t.Fatalf("a v1 record's receive time is its only timestamp, got %d", old.ReceiveMs)
	}
	if old.RTPTimestamp != 0 {
		t.Fatalf("a v1 record cannot carry an RTP timestamp, got %d", old.RTPTimestamp)
	}
}

// Sender reports arrive seconds after the stream starts, so the head of every
// recording is receive-stamped. The RTP timestamp stored alongside it is what
// makes that fixable instead of permanent.
func TestClockBackfillRestampsReceiveStampedHead(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenVideoStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	clock := NewRTPClock()
	store.SetClock(clock)

	const srWall = uint64(1784843212000)
	const srRtp = uint32(900000)
	// Receive time runs 250 ms behind sender time in this scenario.
	const delay = uint64(250)

	// Three NALs arrive before any sender report.
	for i := 0; i < 3; i++ {
		rtp := srRtp + uint32(i)*3000 // 33.3 ms steps at 90 kHz
		recv := srWall + uint64(i)*33 + delay
		flags := uint8(0)
		nalType := uint8(1)
		if i == 0 {
			flags = VideoFlagKeyframe
			nalType = nalTypeIDR
		}
		if _, err := store.AppendStamped(annexBNAL(nalType, byte(i)), recv, rtp, recv, clockProvReceive); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		_ = flags
	}

	rowsBefore := store.PointerRows()
	if len(rowsBefore) != 1 {
		t.Fatalf("expected 1 GOP row, got %d", len(rowsBefore))
	}
	if rowsBefore[0].StartMs != srWall+delay {
		t.Fatalf("pre-backfill row startMs %d, want the receive-stamped %d",
			rowsBefore[0].StartMs, srWall+delay)
	}

	// Now the sender report lands and the fourth NAL is RTCP-mapped, which
	// triggers the back-fill.
	clock.ApplySR(srWall, srRtp, srWall+delay)
	rtp4 := srRtp + 3*3000
	wall4, prov4 := clock.WallMs(rtp4, srWall+99+delay)
	if prov4 != clockProvRTCP {
		t.Fatalf("the fourth NAL should map via RTCP, got prov %d", prov4)
	}
	if _, err := store.AppendStamped(annexBNAL(1, 0x04), wall4, rtp4, srWall+99+delay, prov4); err != nil {
		t.Fatalf("append 4: %v", err)
	}

	rows := store.PointerRows()
	if len(rows) != 1 {
		t.Fatalf("expected 1 GOP row after backfill, got %d", len(rows))
	}
	if rows[0].StartMs != srWall {
		t.Fatalf("post-backfill row startMs %d, want the sender-clock %d; the receive-stamped head "+
			"was not re-derived from its RTP timestamps", rows[0].StartMs, srWall)
	}
	if rows[0].EndMs != srWall+100 {
		t.Fatalf("post-backfill row endMs %d, want %d", rows[0].EndMs, srWall+100)
	}

	// The correction must be durable, not just in memory.
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := OpenVideoStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	after := reopened.PointerRows()
	if len(after) != 1 || after[0].StartMs != srWall {
		t.Fatalf("the backfill did not survive a restart: %+v", after)
	}

}

// A camera that restarts sends a new stream with an unrelated RTP timestamp base.
// Its packets must not be mapped with the old stream's sender report (which put
// them hours off); they fall back to receive time until the new report arrives.
// A sender whose clock is simply off by more than the jump limit keeps RTCP
// timing, because the check compares offsets.
func TestRTPClockNewStreamFallsBackUntilItsSenderReport(t *testing.T) {
	c := NewRTPClock()
	const now = uint64(1_800_000_000_000)
	// The car's clock runs 90 s ahead of ours; that is not a new stream.
	c.ApplySR(now+90_000, 1000, now)
	if ms, prov := c.WallMs(1000+90*500, now+500); prov != clockProvRTCP || ms != now+90_500 {
		t.Fatalf("same stream: %d (%d), want %d via RTCP", ms, prov, now+90_500)
	}
	// New stream: random base far from the old one.
	if ms, prov := c.WallMs(3_000_000_000, now+1000); prov != clockProvReceive || ms != now+1000 {
		t.Fatalf("new stream: %d (%d), want receive time %d", ms, prov, now+1000)
	}
	// Its own sender report restores RTCP timing.
	c.ApplySR(now+92_000, 3_000_000_000, now+2000)
	if ms, prov := c.WallMs(3_000_000_000+90*100, now+2100); prov != clockProvRTCP || ms != now+92_100 {
		t.Fatalf("after the new report: %d (%d), want %d via RTCP", ms, prov, now+92_100)
	}
}
