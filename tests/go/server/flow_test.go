package main

import (
	"encoding/json"
	"testing"
	"time"
)

// A client that does not ack is never held back and has no delay.
func TestFlowOffHoldsNothing(t *testing.T) {
	var f flowState
	f.wrote(0, v2FlowWindow*2, time.Now())
	f.ack(0, time.Now())
	if f.held() || f.inFlight() != 0 {
		t.Fatalf("held=%v inFlight=%d with flow control off", f.held(), f.inFlight())
	}
	if _, ok := f.delay(time.Now()); ok {
		t.Fatal("delay reported with flow control off")
	}
	if f.acks() != nil {
		t.Fatal("acks channel with flow control off")
	}
}

// Bytes in flight count up as messages are written and down as they are acked;
// at v2FlowWindow the client is held.
func TestFlowCountsBytesInFlight(t *testing.T) {
	var f flowState
	f.enable()
	now := time.Now()
	f.wrote(0, v2FlowWindow/2, now)
	f.wrote(1, v2FlowWindow/2, now)
	f.wrote(2, 100, now)
	if !f.held() || f.inFlight() != v2FlowWindow+100 {
		t.Fatalf("held=%v inFlight=%d, want held at %d", f.held(), f.inFlight(), v2FlowWindow+100)
	}
	f.ack(1, now)
	if f.held() || f.inFlight() != 100 {
		t.Fatalf("after ack 1: held=%v inFlight=%d, want 100", f.held(), f.inFlight())
	}
	f.ack(0, now) // older than what was acked: nothing changes
	if f.inFlight() != 100 {
		t.Fatalf("a stale ack changed inFlight to %d", f.inFlight())
	}
	f.ack(2, now)
	if f.inFlight() != 0 {
		t.Fatalf("after ack 2: inFlight=%d, want 0", f.inFlight())
	}
}

// An ack after the seq wraps still acks the messages before it.
func TestFlowAckAcrossSeqWrap(t *testing.T) {
	var f flowState
	f.enable()
	now := time.Now()
	for _, seq := range []uint32{0xFFFFFFFE, 0xFFFFFFFF, 0, 1} {
		f.wrote(seq, 10, now)
	}
	f.ack(0, now)
	if got := f.inFlight(); got != 10 {
		t.Fatalf("inFlight %d after acking across the wrap, want 10", got)
	}
}

// The delay is the oldest unacked message's age less the shortest round trip, and
// every ack closes the acks channel.
func TestFlowDelayAndAckSignal(t *testing.T) {
	var f flowState
	f.enable()
	t0 := time.Now()
	if _, ok := f.delay(t0); ok {
		t.Fatal("delay reported before any round trip was measured")
	}
	f.wrote(0, 10, t0)
	wake := f.acks()
	f.ack(0, t0.Add(50*time.Millisecond)) // a 50 ms round trip
	select {
	case <-wake:
	default:
		t.Fatal("the acks channel did not close on an ack")
	}
	if d, ok := f.delay(t0.Add(time.Second)); !ok || d != 0 {
		t.Fatalf("delay %s ok=%v with nothing in flight, want 0", d, ok)
	}
	t1 := t0.Add(time.Second)
	f.wrote(1, 10, t1)
	if d, _ := f.delay(t1.Add(600 * time.Millisecond)); d != 550*time.Millisecond {
		t.Fatalf("delay %s, want 550ms (600ms out less the 50ms round trip)", d)
	}
}

// While the client is held, tile pieces and bulk wait and live still goes; an ack
// that makes room lets the tile piece out.
func TestWriterHoldsTilesAndBulkUntilAcked(t *testing.T) {
	c := queueClient()
	c.flow.enable()
	c.flow.wrote(7, v2FlowWindow, time.Now())
	c.tileQ <- tagged("T")
	c.bulk <- tagged("B")
	c.live <- tagged("L")
	if m, _ := c.next(); string(m.data) != "L" {
		t.Fatalf("sent %q first while held, want live", m.data)
	}
	got := make(chan string, 1)
	go func() {
		m, _ := c.next()
		got <- string(m.data)
	}()
	select {
	case m := <-got:
		t.Fatalf("sent %q while held", m)
	case <-time.After(50 * time.Millisecond):
	}
	c.flow.ack(7, time.Now())
	select {
	case m := <-got:
		if m != "T" {
			t.Fatalf("sent %q after the ack, want the tile piece", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the ack did not wake the writer")
	}
}

// A hello with acks turns flow control on, and hello_ack offers acks.
func TestHelloAcksTurnsFlowOn(t *testing.T) {
	h := newLiveHub(t, 1024)
	conn := dialV2(t, serveHub(t, h, false), nil)
	sendV2(t, conn, map[string]any{"type": "hello", "protocol": 2, "token": "secret", "acks": true})
	var ack helloAck
	readInto(t, conn, &ack)
	offered := false
	for _, f := range ack.Features {
		offered = offered || f == "acks"
	}
	if !offered {
		t.Fatalf("hello_ack features %v, want acks", ack.Features)
	}
	waitUntil(t, "the client to register", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for c := range h.clients {
			c.flow.mu.Lock()
			on := c.flow.on
			c.flow.mu.Unlock()
			if on {
				return true
			}
		}
		return false
	})
}

// thinSamples is n samples of signal 1, one per ms from t0 ms, with values vs.
func thinSamples(t0 int64, vs ...float64) []liveSample {
	out := make([]liveSample, len(vs))
	for i, v := range vs {
		out[i] = liveSample{TNS: (t0 + int64(i)) * 1_000_000, Signal: 1, Value: v}
	}
	return out
}

// With no interval every sample goes through as it came.
func TestThinPassesEverySampleWithNoInterval(t *testing.T) {
	th := newLiveThin()
	in := thinSamples(0, 3, 1, 2)
	if got := th.apply(in, nil, 0); len(got) != 3 {
		t.Fatalf("%d samples, want 3", len(got))
	}
}

// A thinned signal sends the lowest, highest and newest sample of each interval,
// in time order, once a sample of the next interval comes.
func TestThinKeepsLowHighAndNewestPerInterval(t *testing.T) {
	th := newLiveThin()
	th.interval = 10 * time.Millisecond
	// ms 0..9: low 1 at ms 1, high 9 at ms 2, newest 4 at ms 9; then ms 10 starts the next.
	in := thinSamples(0, 5, 1, 9, 3, 3, 3, 3, 3, 3, 4, 7)
	got := th.apply(in, nil, 10*1_000_000)
	want := []float64{1, 9, 4}
	if len(got) != len(want) {
		t.Fatalf("got %v, want values %v", got, want)
	}
	for i, s := range got {
		if s.Value != want[i] {
			t.Fatalf("sample %d = %v, want %v (got %v)", i, s.Value, want[i], got)
		}
	}
	// The ms 10 sample waits in its bucket until flush.
	if !th.holding() {
		t.Fatal("the next interval's sample is not held")
	}
	if rest := th.flush(nil); len(rest) != 1 || rest[0].Value != 7 {
		t.Fatalf("flush gave %v, want the ms 10 sample", rest)
	}
}

// A bucket goes out once the newest frame time is past its end, even when its own
// signal sends nothing more.
func TestThinSendsABucketOnceTimeHasPassedIt(t *testing.T) {
	th := newLiveThin()
	th.interval = 10 * time.Millisecond
	if got := th.apply(thinSamples(0, 1, 2), nil, 5*1_000_000); len(got) != 0 {
		t.Fatalf("sent %v before the interval ended", got)
	}
	if got := th.apply(nil, nil, 10*1_000_000); len(got) != 2 {
		t.Fatalf("sent %v once time passed the interval, want both samples", got)
	}
}

// The interval steps up at once on a high delay, then no faster than v2ThinHold and
// not while the delay falls; it steps down after v2ThinCalm of low delay, and from
// v2ThinMin back to every sample.
func TestThinIntervalSteps(t *testing.T) {
	th := newLiveThin()
	t0 := time.Now()
	if !th.adjust(600*time.Millisecond, t0) || th.interval != v2ThinMin {
		t.Fatalf("interval %s after a high delay, want %s", th.interval, v2ThinMin)
	}
	if th.adjust(700*time.Millisecond, t0.Add(v2ThinHold/2)) {
		t.Fatal("stepped up again within v2ThinHold")
	}
	if th.adjust(550*time.Millisecond, t0.Add(v2ThinHold)) {
		t.Fatal("stepped up while the delay was falling")
	}
	if !th.adjust(700*time.Millisecond, t0.Add(2*v2ThinHold)) || th.interval != 2*v2ThinMin {
		t.Fatalf("interval %s, want %s", th.interval, 2*v2ThinMin)
	}
	calm := t0.Add(3 * v2ThinHold)
	th.adjust(100*time.Millisecond, calm)
	if th.adjust(100*time.Millisecond, calm.Add(v2ThinCalm/2)) {
		t.Fatal("stepped down before v2ThinCalm")
	}
	if !th.adjust(100*time.Millisecond, calm.Add(v2ThinCalm)) || th.interval != v2ThinMin {
		t.Fatalf("interval %s after a calm, want %s", th.interval, v2ThinMin)
	}
	if !th.adjust(100*time.Millisecond, calm.Add(2*v2ThinCalm)) || th.interval != 0 {
		t.Fatalf("interval %s after another calm, want every sample", th.interval)
	}
}

// Changing the interval closes the held buckets, so their samples still go out.
func TestThinIntervalChangeKeepsHeldSamples(t *testing.T) {
	th := newLiveThin()
	th.interval = 10 * time.Millisecond
	th.apply(thinSamples(0, 1, 2), nil, 0)
	th.adjust(time.Second, time.Now())
	if got := th.apply(nil, nil, 0); len(got) != 2 {
		t.Fatalf("got %v after the interval changed, want the two held samples", got)
	}
}

// liveRateMsg is a live_rate message as the client reads it.
type liveRateMsg struct {
	Type       string `json:"type"`
	IntervalMS int64  `json:"interval_ms"`
	Paused     bool   `json:"paused"`
}

// A client that acks once and then stops acking, while still reading, is thinned,
// then paused; acking again lets live data go on.
func TestLiveThinsThenPausesForAClientThatStopsAcking(t *testing.T) {
	cat := liveCatalog(t)
	h := newLiveHub(t, 1<<16)
	h.SetCatalog(cat)
	c, peer := pipeClient(t)
	c.flow.enable()
	runLive(c, h)
	subscribeTo(t, peer, sigIndexer(t, cat)("Std100", "A"))

	// The reader reads everything, keeps the last binary seq, and collects live_rate.
	type seen struct {
		seq   uint32
		rates []liveRateMsg
	}
	updates := make(chan seen, 1024)
	go func() {
		var s seen
		for {
			typ, data, err := peer.Read(t.Context())
			if err != nil {
				return
			}
			if typ == wsBinary {
				if hd, err := decodeV2Header(data); err == nil {
					s.seq = hd.Seq
				}
			} else {
				var r liveRateMsg
				if json.Unmarshal(data, &r) == nil && r.Type == "live_rate" {
					s.rates = append(append([]liveRateMsg(nil), s.rates...), r)
				}
			}
			select {
			case updates <- s:
			default:
			}
		}
	}()
	var last seen
	feed := func(until func(seen) bool, what string) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for !until(last) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; rates %v", what, last.rates)
			}
			h.ring.appendBuffer(liveBatch(nowMS(), repeatID(0x100, 4)))
			select {
			case last = <-updates:
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	feed(func(s seen) bool { return s.seq > 0 }, "the first samples")
	sendV2(t, peer, map[string]any{"type": "ack", "seq": last.seq}) // one round trip measured

	feed(func(s seen) bool {
		for _, r := range s.rates {
			if r.Paused {
				return true
			}
		}
		return false
	}, "live to pause")
	if r := last.rates[0]; r.Paused || r.IntervalMS == 0 {
		t.Fatalf("first live_rate %+v, want thinning before the pause", r)
	}
	if !c.livePaused.Load() {
		t.Fatal("the client is not counted as paused")
	}

	sendV2(t, peer, map[string]any{"type": "ack", "seq": last.seq})
	feed(func(s seen) bool { return !s.rates[len(s.rates)-1].Paused }, "live to resume")
}
