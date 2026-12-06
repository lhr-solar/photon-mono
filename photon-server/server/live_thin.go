package main

import (
	"sort"
	"time"
)

/*
Live thinning, for a client whose link cannot carry the live data it subscribed
to. The pusher asks the client's flowState for the queueing delay (flow.go) and:

  - while it stays at or over v2ThinUp and is not falling, doubles the thinning
    interval, at most once per v2ThinHold: 0 (every sample), v2ThinMin, ... up to
    v2ThinMax;
  - after v2ThinCalm at or under v2ThinDown, halves it, and from below v2ThinMin
    goes back to every sample;
  - at or over v2LivePause, stops sending live data until the delay falls. The ring
    moves on meanwhile, so a long pause ends in a Gap, and the client fills the
    hole from tiles.

A thinned signal sends, for each interval, its lowest, highest and newest samples,
each at its own time: spikes and alarms still show, the latest value stays
current, and no message format changes. The client is told the interval with a
live_rate message.
*/

const (
	v2ThinUp    = 500 * time.Millisecond  // queueing delay that thins live data further
	v2ThinDown  = 150 * time.Millisecond  // queueing delay low enough to thin less
	v2ThinHold  = time.Second             // shortest time between two steps up
	v2ThinCalm  = 5 * time.Second         // how long the delay stays low before a step down
	v2ThinMin   = 10 * time.Millisecond   // the first thinning interval
	v2ThinMax   = time.Second             // the longest thinning interval
	v2LivePause = 2500 * time.Millisecond // queueing delay that stops live data
	// v2LivePauseCheck is how often a paused pusher looks at the delay again when
	// no ack comes.
	v2LivePauseCheck = 100 * time.Millisecond
)

// thinBucket holds one signal's samples in one interval: the lowest, highest and
// newest of them.
type thinBucket struct {
	idx            int64 // the interval: sample time / interval
	n              int
	lo, hi, newest liveSample
}

func (b *thinBucket) add(s liveSample, idx int64) {
	if b.n == 0 {
		b.idx, b.lo, b.hi, b.newest = idx, s, s, s
		b.n = 1
		return
	}
	b.n++
	if s.Value < b.lo.Value {
		b.lo = s
	}
	if s.Value > b.hi.Value {
		b.hi = s
	}
	if s.TNS >= b.newest.TNS {
		b.newest = s
	}
}

// emit appends the bucket's samples to out, each once, and empties the bucket.
func (b *thinBucket) emit(out []liveSample) []liveSample {
	if b.n == 0 {
		return out
	}
	out = append(out, b.lo)
	if b.hi != b.lo {
		out = append(out, b.hi)
	}
	if b.newest != b.lo && b.newest != b.hi {
		out = append(out, b.newest)
	}
	b.n = 0
	return out
}

// liveThin is one pusher's thinning: its interval, the buckets being filled, and
// what the interval steps are timed from. Only the pusher uses it.
type liveThin struct {
	interval  time.Duration // 0 sends every sample
	buckets   map[uint32]*thinBucket
	carry     []liveSample // samples of buckets closed by an interval change, not sent yet
	changed   time.Time    // when the interval last changed
	stepDelay time.Duration
	calmSince time.Time // when the delay went at or under v2ThinDown; zero while above
}

func newLiveThin() *liveThin {
	return &liveThin{buckets: make(map[uint32]*thinBucket)}
}

// reset drops the samples held, for a new subscription: its indexes may name other
// signals. The interval stays.
func (t *liveThin) reset() {
	clear(t.buckets)
	t.carry = t.carry[:0]
}

// holding reports whether samples are held that have not been sent.
func (t *liveThin) holding() bool {
	if len(t.carry) > 0 {
		return true
	}
	for _, b := range t.buckets {
		if b.n > 0 {
			return true
		}
	}
	return false
}

// adjust moves the interval for queueing delay d at now, and reports whether it
// changed. The buckets of the old interval are closed into carry, to be sent next.
func (t *liveThin) adjust(d time.Duration, now time.Time) bool {
	old := t.interval
	switch {
	case d >= v2ThinUp:
		t.calmSince = time.Time{}
		// A delay already falling since the last step is the backlog draining: wait.
		if now.Sub(t.changed) >= v2ThinHold && (old == 0 || d >= t.stepDelay) {
			if old == 0 {
				t.interval = v2ThinMin
			} else {
				t.interval = min(old*2, v2ThinMax)
			}
			t.stepDelay = d
		}
	case d <= v2ThinDown:
		if t.calmSince.IsZero() {
			t.calmSince = now
		}
		if old > 0 && now.Sub(t.calmSince) >= v2ThinCalm {
			t.interval = old / 2
			if t.interval < v2ThinMin {
				t.interval = 0
			}
			t.calmSince = now
		}
	default:
		t.calmSince = time.Time{}
	}
	if t.interval == old {
		return false
	}
	t.changed = now
	t.carry = t.closeAll(t.carry)
	return true
}

// apply returns out with the samples to send: what carry holds, then those of in
// (decoded in frame order) as the interval allows. With no interval, every sample
// of in. With one, each signal's samples go into buckets, and a bucket is sent once
// a sample of a later interval comes, or once nowNS (the newest frame time read)
// is past its end. The result is in time order.
func (t *liveThin) apply(in, out []liveSample, nowNS int64) []liveSample {
	if t.interval == 0 && len(t.carry) == 0 {
		return append(out, in...)
	}
	out = append(out, t.carry...)
	t.carry = t.carry[:0]
	if t.interval == 0 {
		out = append(out, in...)
		sortSamples(out)
		return out
	}
	iv := t.interval.Nanoseconds()
	for _, s := range in {
		b := t.buckets[s.Signal]
		if b == nil {
			b = &thinBucket{}
			t.buckets[s.Signal] = b
		}
		idx := s.TNS / iv
		if b.n > 0 && idx != b.idx {
			out = b.emit(out)
		}
		b.add(s, idx)
	}
	for _, b := range t.buckets {
		if b.n > 0 && (b.idx+1)*iv <= nowNS {
			out = b.emit(out)
		}
	}
	sortSamples(out)
	return out
}

// flush returns out with every held sample: carry and every bucket, in time
// order. The pusher calls it when no new frames came for an interval, so a signal
// that stops still sends its last samples.
func (t *liveThin) flush(out []liveSample) []liveSample {
	out = append(out, t.carry...)
	t.carry = t.carry[:0]
	out = t.closeAll(out)
	sortSamples(out)
	return out
}

// closeAll appends the samples of every bucket to out and empties the buckets.
func (t *liveThin) closeAll(out []liveSample) []liveSample {
	for _, b := range t.buckets {
		out = b.emit(out)
	}
	return out
}

// sortSamples puts samples in time order, keeping the order of equal times, so
// each signal's samples stay in their own order.
func sortSamples(s []liveSample) {
	sort.SliceStable(s, func(i, j int) bool { return s[i].TNS < s[j].TNS })
}

// v2LiveRate tells a client how its live data is thinned: interval_ms 0 is every
// sample; paused is set while live data waits for the client's link.
type v2LiveRate struct {
	Type       string `json:"type"`
	IntervalMS int64  `json:"interval_ms"`
	Paused     bool   `json:"paused"`
}
