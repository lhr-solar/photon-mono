package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A link stall holds the camera's pictures back and then delivers them in a rush.
// Stamped by receive time, 2 s of footage lands within 120 ms and plays fast;
// video-restamp spreads it back into the stall by the camera's RTP clock. A camera
// restart starts a new stream, which no burst of the old one reaches into.
func TestVideoRestampSpreadsCatchUpBurst(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenVideoStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const t0 = uint64(1784843212000)
	const rtp0 = uint32(4_294_000_000) // wraps inside the stream
	type pic struct {
		rtp  uint32
		recv uint64
	}
	var pics []pic
	// 10 pictures arrive on time, 33 ms apart.
	for i := 0; i < 10; i++ {
		pics = append(pics, pic{rtp0 + uint32(i)*2970, t0 + uint64(i)*33})
	}
	// The next 60 (2 s of footage) were held back and arrive within 120 ms.
	for i := 10; i < 70; i++ {
		pics = append(pics, pic{rtp0 + uint32(i)*2970, t0 + 2400 + uint64(i-10)*2})
	}
	// The camera restarts and its RTP clock starts anywhere: here 9.9 s on from
	// the last picture, a step that alone looks like footage, yet only 7.6 s of
	// arrival time later (a picture cannot arrive before it was taken).
	restart := t0 + 10_000
	restartRTP := uint32((uint64(rtp0) + 69*2970 + 891_000) % (1 << 32)) // wraps
	for i := 0; i < 5; i++ {
		pics = append(pics, pic{restartRTP + uint32(i)*2970, restart + uint64(i)*33})
	}
	if _, err := store.AppendStamped(annexBNAL(7, 0x01), pics[0].recv, 0, pics[0].recv, clockProvReceive); err != nil {
		t.Fatalf("append config: %v", err)
	}
	for i, p := range pics {
		nal := uint8(1)
		if i == 0 || i == 70 {
			nal = nalTypeIDR
		}
		if _, err := store.AppendStamped(annexBNAL(nal, byte(i)), p.recv, p.rtp, p.recv, clockProvReceive); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	segDir := filepath.Join(dir, "video", "segments")
	res, err := restampVideo(segDir, 10*time.Second, false)
	if err != nil {
		t.Fatalf("restamp: %v", err)
	}
	if res.Streams != 2 {
		t.Fatalf("streams %d, want 2 (one camera restart)", res.Streams)
	}
	if res.Restamped != len(pics) {
		t.Fatalf("restamped %d of %d pictures", res.Restamped, len(pics))
	}

	var recs []videoNALRecord
	matches, _ := filepath.Glob(filepath.Join(segDir, "*.idx"))
	for _, m := range matches {
		f, ok := readIndexFile(m)
		if !ok {
			t.Fatalf("read %s", m)
		}
		recs = append(recs, f.records...)
	}
	if len(recs) != len(pics)+1 {
		t.Fatalf("records %d, want %d", len(recs), len(pics)+1)
	}
	if recs[0].TimestampMs != recs[1].TimestampMs {
		t.Fatalf("config NAL at %d should take its picture's time %d", recs[0].TimestampMs, recs[1].TimestampMs)
	}
	got := recs[1:]
	// Pictures that arrived at the camera's pace keep their times: the on-time
	// head and the restarted stream.
	for _, i := range []int{0, 5, 9, 70, 72, 74} {
		if got[i].TimestampMs != pics[i].recv {
			t.Fatalf("on-time picture %d moved from %d to %d", i, pics[i].recv, got[i].TimestampMs)
		}
	}
	// The burst ends where it arrived and goes back into the stall at 90% of the
	// camera's 33 ms spacing: 59 steps of 29 ms before its last picture.
	if got[69].TimestampMs != pics[69].recv {
		t.Fatalf("last burst picture at %d, want its arrival %d", got[69].TimestampMs, pics[69].recv)
	}
	if want := pics[69].recv - 59*29; got[10].TimestampMs != want {
		t.Fatalf("first burst picture at %d, want %d", got[10].TimestampMs, want)
	}
	for i := 1; i < len(got); i++ {
		if got[i].TimestampMs > pics[i].recv {
			t.Fatalf("picture %d moved later than it arrived", i)
		}
		if i != 70 && got[i].TimestampMs < got[i-1].TimestampMs {
			t.Fatalf("picture %d goes back in time", i)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "video", "video.vpt")); !os.IsNotExist(err) {
		t.Fatalf("video.vpt should be removed so the server rebuilds it")
	}

	// The server reopens the re-timed store and finds the pictures at their new times.
	store, err = OpenVideoStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer store.Close()
}

// A dry run reports but leaves the store as it was.
func TestVideoRestampDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenVideoStore(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	const t0 = uint64(1784843212000)
	for i := 0; i < 20; i++ {
		recv := t0 + 1000 + uint64(i) // all arrive in one burst
		nal := uint8(1)
		if i == 0 {
			nal = nalTypeIDR
		}
		if _, err := store.AppendStamped(annexBNAL(nal, byte(i)), recv, uint32(i*3000), recv, clockProvReceive); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	store.Close()
	segDir := filepath.Join(dir, "video", "segments")
	matches, _ := filepath.Glob(filepath.Join(segDir, "*.idx"))
	before, _ := os.ReadFile(matches[0])
	res, err := restampVideo(segDir, 10*time.Second, true)
	if err != nil {
		t.Fatalf("restamp: %v", err)
	}
	if res.Moved == 0 {
		t.Fatalf("dry run should report the pictures it would move")
	}
	after, _ := os.ReadFile(matches[0])
	if string(before) != string(after) {
		t.Fatalf("dry run changed the index")
	}
}
