package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// video-restamp re-times stored video by the camera's own clock. Pictures stamped
// by when the server received them (clock provenance "receive") play too fast
// wherever a lossy link held the camera's stream back and then delivered it in a
// rush: seconds of footage land within a fraction of a second. Every picture keeps
// its RTP timestamp, the camera's 90 kHz capture clock, so the store can be
// re-timed: a burst's pictures go back, at the camera's spacing, into the stall
// they were taken in (see retime). A camera restart, an RTP jump backwards or of
// more than -max-jump, starts a new stream. Only receive-stamped
// pictures are changed; RTCP- or manually-timed ones are right already.
//
// The .idx files are rewritten in place (config NALs take the time of the picture
// after them), and the .kf sidecars and video.vpt are removed so the server
// rebuilds them from the new times at its next start. Stop the server first.

// A picture of a continuing stream arriving more than restampEarlyMs before its RTP
// time says it was taken, or more than restampLateMs after, belongs to a restarted
// camera. Clock jitter stays well inside the first; link stalls inside the second.
const (
	restampEarlyMs = 2000
	restampLateMs  = 60000
	// Burst pictures are spread to at least this percentage of their camera
	// spacing: footage plays at most 100/restampMinPace times real speed, and
	// arrivals within that of the camera's pace are left as they are.
	restampMinPace = 90
	// A camera step longer than this between two pictures is pictures lost.
	restampSkipMs = 1000
	// No picture moves more than this.
	restampMaxShiftMs = 15000
	// A stream whose camera time runs this much (percent) faster than its
	// arrivals for over a minute is no live camera (a recording sent at speed on
	// a test bench) and is left as it is.
	restampMaxRatioPct = 115
)

// restampStream is one continuous camera stream: its pictures in order, and their
// RTP time since its first picture (90 kHz ticks, unwrapped).
type restampStream struct {
	refs        []restampRef
	ticks       []int64
	arrivals    []int64
	prevRTP     uint32
	acc         int64
	minOff      int64 // soonest arrival less RTP time so far
	lastArrival int64
}

func (s *restampStream) add(ref restampRef, rtp uint32, d, arrival int64) {
	s.acc += d
	s.prevRTP = rtp
	s.refs = append(s.refs, ref)
	s.ticks = append(s.ticks, s.acc)
	s.arrivals = append(s.arrivals, arrival)
	s.minOff = min(s.minOff, arrival-s.acc/90)
	s.lastArrival = arrival
}

// retime spreads catch-up bursts back to the camera's pace. Working back from
// the stream's last picture, each picture goes no later than it arrived and at
// least restampMinPace of its camera step before the next, so pictures held back
// by a link stall return into the stall they were taken in. Nothing moves later,
// and pictures that arrived at the camera's pace (within restampMinPace) stay put,
// so camera clock drift does not accumulate. A single camera step over
// restampSkipMs is pictures lost on the link, not footage to fit in.
func (s *restampStream) retime() []int64 {
	n := len(s.refs)
	out := make([]int64, n)
	if n == 0 {
		return out
	}
	out[n-1] = s.arrivals[n-1]
	for i := n - 2; i >= 0; i-- {
		step := (s.ticks[i+1] - s.ticks[i]) / 90
		if step > restampSkipMs {
			step = 0
		}
		v := min(s.arrivals[i], out[i+1]-step*restampMinPace/100)
		// Stalls longer than restampMaxShiftMs are holes in the footage anyway.
		out[i] = min(max(v, s.arrivals[i]-restampMaxShiftMs), out[i+1])
	}
	return out
}

// fastSeconds counts the seconds of times that hold more than 1.3 s of camera
// time: footage that plays visibly fast.
func (s *restampStream) fastSeconds(times []int64) int {
	held := map[int64]int64{}
	for i := 0; i+1 < len(times); i++ {
		if step := (s.ticks[i+1] - s.ticks[i]) / 90; step <= restampSkipMs {
			held[floorDiv(times[i], 1000)] += step
		}
	}
	n := 0
	for _, ms := range held {
		if ms > 1300 {
			n++
		}
	}
	return n
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

type restampRef struct {
	file, rec int
}

func videoRestampMain(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("photon-server video-restamp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	videoDir := fs.String("video-dir", "./data/video", "the server's video store (holds segments/ and video.vpt)")
	maxJump := fs.Duration("max-jump", 10*time.Second, "an RTP step larger than this (or backwards) starts a new camera stream")
	dryRun := fs.Bool("dry-run", false, "report what would change, without writing")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	dir := filepath.Join(*videoDir, "segments")
	res, err := restampVideo(dir, *maxJump, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "video-restamp: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "segments %d, pictures %d (receive-stamped %d), camera streams %d\n",
		res.Segments, res.Pictures, res.Restamped, res.Streams)
	fmt.Fprintf(out, "pictures moved over 0.5 s: %d; largest move %.1f s\n", res.Moved, float64(res.MaxMoveMs)/1000)
	fmt.Fprintf(out, "moves: earlier >5s %d, 1-5s %d, 0.25-1s %d | within 0.25s %d | later 0.25-1s %d, 1-5s %d, >5s %d\n",
		res.Hist[0], res.Hist[1], res.Hist[2], res.Hist[3], res.Hist[4], res.Hist[5], res.Hist[6])
	fmt.Fprintf(out, "seconds playing fast (over 1.3 s of camera time): %d before, %d after\n", res.FastBefore, res.FastAfter)
	fmt.Fprintf(out, "left as they are: %d streams, %d pictures (camera clock over %d%% of arrivals: test-bench recordings)\n",
		res.SkippedStreams, res.SkippedPictures, restampMaxRatioPct)
	sort.Slice(res.Worst, func(i, j int) bool {
		return res.Worst[i].CameraMs-res.Worst[i].ArrivalMs > res.Worst[j].CameraMs-res.Worst[j].ArrivalMs
	})
	for _, w := range res.Worst[:min(8, len(res.Worst))] {
		fmt.Fprintf(out, "  stream from %s: %d pictures, camera %.1f s over %.1f s of arrivals\n",
			time.UnixMilli(w.StartMs).UTC().Format("2006-01-02 15:04:05"), w.Pictures, float64(w.CameraMs)/1000, float64(w.ArrivalMs)/1000)
	}
	if *dryRun {
		fmt.Fprintln(out, "dry run: nothing was written")
		return 0
	}
	fmt.Fprintf(out, "rewrote %d index files; removed %d keyframe files and video.vpt (rebuilt at the next start)\n",
		res.Rewritten, res.KFRemoved)
	return 0
}

type restampResult struct {
	Segments, Pictures, Restamped, Streams, Moved, Rewritten, KFRemoved int
	MaxMoveMs                                                           int64
	// Moves in buckets: earlier by >5 s, 1-5 s, 0.25-1 s, within 0.25 s, later by
	// 0.25-1 s, 1-5 s, >5 s.
	Hist [7]int
	// Seconds holding over 1.3 s of camera time, before and after.
	FastBefore, FastAfter int
	// Streams left as they are (camera time far ahead of arrivals throughout).
	SkippedStreams, SkippedPictures int
	Worst                           []restampStreamInfo
}

type restampStreamInfo struct {
	StartMs             int64
	Pictures            int
	CameraMs, ArrivalMs int64
}

func restampVideo(dir string, maxJump time.Duration, dryRun bool) (restampResult, error) {
	var res restampResult
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res, err
	}
	var ids []uint64
	for _, e := range entries {
		if id, ok := parseSegmentName(e.Name(), ".idx"); ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	files := make([]videoIndexFile, 0, len(ids))
	for _, id := range ids {
		f, ok := readIndexFile(videoIndexPath(dir, id))
		if !ok {
			return res, fmt.Errorf("cannot read %s", videoIndexPath(dir, id))
		}
		files = append(files, f)
	}
	res.Segments = len(files)

	newTS := make([][]uint64, len(files))
	for i := range files {
		newTS[i] = make([]uint64, len(files[i].records))
		for k, r := range files[i].records {
			newTS[i][k] = r.TimestampMs
		}
	}
	// A picture's arrival is its stored time: the receive time plus any manual
	// clock correction, which re-timing keeps.
	arrival := func(r videoNALRecord) int64 { return int64(r.TimestampMs) }
	jump := maxJump.Milliseconds() * 90

	// Streams are followed side by side: a camera restart, or a second source
	// briefly sending into the same store, opens another one rather than cutting
	// the first into pieces.
	var open []*restampStream
	finish := func(s *restampStream) {
		res.Streams++
		if n := len(s.refs); n > 1 {
			res.Worst = append(res.Worst, restampStreamInfo{
				StartMs: s.arrivals[0], Pictures: n,
				CameraMs: (s.ticks[n-1] - s.ticks[0]) / 90, ArrivalMs: s.arrivals[n-1] - s.arrivals[0],
			})
		}
		if n := len(s.refs); n > 1 {
			cam, arr := (s.ticks[n-1]-s.ticks[0])/90, s.arrivals[n-1]-s.arrivals[0]
			if arr > 60000 && cam*100 > arr*restampMaxRatioPct {
				res.SkippedStreams++
				res.SkippedPictures += n
				return
			}
		}
		times := s.retime()
		res.FastBefore += s.fastSeconds(s.arrivals)
		res.FastAfter += s.fastSeconds(times)
		for i, ts := range times {
			ref := s.refs[i]
			old := int64(files[ref.file].records[ref.rec].TimestampMs)
			d := ts - old
			if d > 500 || d < -500 {
				res.Moved++
			}
			res.MaxMoveMs = max(res.MaxMoveMs, d, -d)
			switch {
			case d < -5000:
				res.Hist[0]++
			case d < -1000:
				res.Hist[1]++
			case d < -250:
				res.Hist[2]++
			case d <= 250:
				res.Hist[3]++
			case d <= 1000:
				res.Hist[4]++
			case d <= 5000:
				res.Hist[5]++
			default:
				res.Hist[6]++
			}
			newTS[ref.file][ref.rec] = uint64(ts)
		}
	}
	for fi := range files {
		for ri, r := range files[fi].records {
			if r.Flags&VideoFlagConfig != 0 {
				continue
			}
			res.Pictures++
			if r.ClockProv != clockProvReceive || r.RTPTimestamp == 0 {
				continue
			}
			res.Restamped++
			a := arrival(r)
			var best *restampStream
			var bestD int64
			for _, s := range open {
				d := int64(int32(r.RTPTimestamp - s.prevRTP))
				if d < 0 || d > jump {
					continue
				}
				// A restart's RTP clock starts anywhere, so a step that looks
				// small can still be one: then the picture would have arrived
				// before it was taken, or after a delay no link holds it for.
				lag := a - (s.acc+d)/90 - s.minOff
				if lag < -restampEarlyMs || lag > restampLateMs {
					continue
				}
				if best == nil || d < bestD {
					best, bestD = s, d
				}
			}
			if best == nil {
				best = &restampStream{minOff: a}
				open = append(open, best)
				bestD = 0
			}
			best.add(restampRef{fi, ri}, r.RTPTimestamp, bestD, a)
			// Close streams that have gone quiet.
			kept := open[:0]
			for _, s := range open {
				if a-s.lastArrival > 2*maxJump.Milliseconds() {
					finish(s)
					continue
				}
				kept = append(kept, s)
			}
			open = kept
		}
	}
	for _, s := range open {
		finish(s)
	}

	// Config NALs take the time of the picture after them, in their segment (else
	// the one before), so a keyframe's SPS and PPS stay with it.
	for fi := range files {
		recs := files[fi].records
		next := uint64(0)
		for ri := len(recs) - 1; ri >= 0; ri-- {
			if recs[ri].Flags&VideoFlagConfig == 0 {
				next = newTS[fi][ri]
				continue
			}
			if next != 0 {
				newTS[fi][ri] = next
			}
		}
	}

	if dryRun {
		return res, nil
	}
	for fi, id := range ids {
		changed := false
		recs := files[fi].records
		for ri := range recs {
			if recs[ri].TimestampMs != newTS[fi][ri] {
				recs[ri].TimestampMs = newTS[fi][ri]
				changed = true
			}
		}
		if !changed {
			continue
		}
		header := files[fi].header
		header.startMs, header.endMs = firstRecordTS(recs), lastRecordTS(recs)
		if err := rewriteIndex(videoIndexPath(dir, id), header, recs); err != nil {
			return res, err
		}
		res.Rewritten++
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".kf") {
			if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
				res.KFRemoved++
			}
		}
	}
	_ = os.Remove(filepath.Join(filepath.Dir(dir), "video.vpt"))
	return res, nil
}
