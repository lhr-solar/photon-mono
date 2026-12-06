package main

import "testing"

// sampleTimes is the times of samples, in order.
func sampleTimes(s []liveSample) []int64 {
	out := make([]int64, len(s))
	for i := range s {
		out[i] = s[i].TNS
	}
	return out
}

func equalTimes(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Samples of one signal at the same time move 1 µs apart; another signal at that
// time keeps it; a later time is kept as it is.
func TestLiveTimesSeparateRepeatsPerSignal(t *testing.T) {
	const ms = int64(1_000_000)
	lt := liveTimes{}
	s := []liveSample{
		{TNS: 5 * ms, Signal: 1}, {TNS: 5 * ms, Signal: 2},
		{TNS: 5 * ms, Signal: 1}, {TNS: 5 * ms, Signal: 1},
		{TNS: 6 * ms, Signal: 1},
	}
	lt.separate(s)
	want := []int64{5 * ms, 5 * ms, 5*ms + liveTimeStep, 5*ms + 2*liveTimeStep, 6 * ms}
	if got := sampleTimes(s); !equalTimes(got, want) {
		t.Fatalf("times %v, want %v", got, want)
	}
}

// The next call carries on from where the last one left off.
func TestLiveTimesCarryAcrossCalls(t *testing.T) {
	const ms = int64(1_000_000)
	lt := liveTimes{}
	first := []liveSample{{TNS: 5 * ms, Signal: 1}, {TNS: 5 * ms, Signal: 1}}
	lt.separate(first)
	next := []liveSample{{TNS: 5 * ms, Signal: 1}}
	lt.separate(next)
	if got := next[0].TNS; got != 5*ms+2*liveTimeStep {
		t.Fatalf("time %d, want %d", got, 5*ms+2*liveTimeStep)
	}
}

// A sample older than its signal's last one keeps its time and leaves the signal's
// state alone: moving it forward would put it at the wrong time.
func TestLiveTimesLeaveOlderSamples(t *testing.T) {
	const ms = int64(1_000_000)
	lt := liveTimes{}
	s := []liveSample{{TNS: 9 * ms, Signal: 1}, {TNS: 3 * ms, Signal: 1}, {TNS: 9 * ms, Signal: 1}}
	lt.separate(s)
	want := []int64{9 * ms, 3 * ms, 9*ms + liveTimeStep}
	if got := sampleTimes(s); !equalTimes(got, want) {
		t.Fatalf("times %v, want %v", got, want)
	}
}

// Three frames of one message in the same ms (the BPS's cell taps come like this)
// all reach the client, 1 µs apart, so none is dropped as a repeat.
func TestLiveSameMillisecondFramesAllArrive(t *testing.T) {
	cat := liveCatalog(t)
	h := newLiveHub(t, 1<<16)
	h.SetCatalog(cat)
	ix := sigIndexer(t, cat)
	ts := nowMS()
	h.ring.appendBuffer(liveBatch(ts, repeatID(0x100, 3)))

	conn := liveConn(t, h)
	subscribeTo(t, conn, ix("Std100", "A"))
	recs := collectSamples(t, conn, 3)
	base := int64(ts) * 1_000_000
	want := []int64{base, base + liveTimeStep, base + 2*liveTimeStep}
	if got := sampleTimes(recs); !equalTimes(got, want) {
		t.Fatalf("times %v, want %v", got, want)
	}
}
