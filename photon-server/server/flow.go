package main

import (
	"sync"
	"time"
)

/*
Flow control for one client. Behind Cloudflare the server writes to cloudflared on
loopback, which takes bytes as fast as they come, so the server's own queues never
fill: a slow browser link fills the buffers downstream instead, and live data waits
there behind tiles and video. A client that says acks in its hello sends
{"type":"ack","seq":N} for the last binary message it handled, and the server
measures what is still on the way:

  - bytes in flight: binary bytes written and not acked. Over v2FlowWindow, the
    writer holds tiles and video back (live and control still go), so the backlog
    waits in the server's queues, where the send order and the stall limits work.
  - queueing delay: how long the oldest unacked message has been out, less the
    shortest round trip seen lately. The live pusher thins live data when it stays
    high, and pauses when it is very high (live.go).
*/

const (
	v2FlowWindow = 256 << 10        // binary bytes in flight before tiles and video wait
	v2RTTWindow  = 30 * time.Second // how long the shortest round trip is remembered
)

// flowMark is one binary message written: its seq, the bytes written up to and
// including it, and when it went.
type flowMark struct {
	seq uint32
	end uint64
	at  time.Time
}

// flowState is what one client has been sent and has acked. The writer calls
// wrote, the reader calls ack, and the writer and the pusher read it. The zero value
// is off: nothing is held back and there is no delay.
type flowState struct {
	mu      sync.Mutex
	on      bool       // the client sends acks
	sent    uint64     // binary bytes written
	acked   uint64     // binary bytes up to the last acked message
	pending []flowMark // binary messages written and not acked, oldest first
	notify  chan struct{}

	minRTT   time.Duration // the shortest round trip in the current window
	minRTTAt time.Time     // when minRTT was measured; zero before the first ack
}

// enable turns flow control on, for a client whose hello said it sends acks.
func (f *flowState) enable() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.on = true
	if f.notify == nil {
		f.notify = make(chan struct{})
	}
}

// wrote records a binary message of n bytes with seq, written at.
func (f *flowState) wrote(seq uint32, n int, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.on {
		return
	}
	f.sent += uint64(n)
	f.pending = append(f.pending, flowMark{seq: seq, end: f.sent, at: at})
}

// ack records that the client has handled every binary message up to seq. Seqs
// wrap, so a mark is acked when it is at or before seq in send order. A seq that
// matches nothing pending (repeated, or from before a wrap) changes nothing.
func (f *flowState) ack(seq uint32, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.on {
		return
	}
	n := 0
	for n < len(f.pending) && int32(f.pending[n].seq-seq) <= 0 {
		n++
	}
	if n == 0 {
		return
	}
	last := f.pending[n-1]
	f.acked = last.end
	f.pending = f.pending[n:]
	if rtt := now.Sub(last.at); f.minRTTAt.IsZero() || rtt <= f.minRTT || now.Sub(f.minRTTAt) > v2RTTWindow {
		f.minRTT, f.minRTTAt = max(rtt, 0), now
	}
	close(f.notify)
	f.notify = make(chan struct{})
}

// held reports whether tiles and video wait: flow control is on and at least
// v2FlowWindow bytes are in flight.
func (f *flowState) held() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.on && f.sent-f.acked >= v2FlowWindow
}

// inFlight is the binary bytes written and not acked.
func (f *flowState) inFlight() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent - f.acked
}

// delay is the queueing delay at now: how long the oldest unacked message has been
// out, less the shortest recent round trip. ok is false while flow control is off
// or no round trip has been measured yet.
func (f *flowState) delay(now time.Time) (d time.Duration, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.on || f.minRTTAt.IsZero() {
		return 0, false
	}
	if len(f.pending) == 0 {
		return 0, true
	}
	return max(now.Sub(f.pending[0].at)-f.minRTT, 0), true
}

// acks returns a channel that closes on the next ack, or nil while flow control
// is off (a nil channel never fires in a select).
func (f *flowState) acks() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notify
}
