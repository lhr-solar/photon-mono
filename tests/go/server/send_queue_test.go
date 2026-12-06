package main

import (
	"strings"
	"testing"
)

// queueClient is a client with roomy queues, so a test can fill them before the
// writer's order is read back with next.
func queueClient() *v2Client {
	return &v2Client{
		control: make(chan outMsg, 64),
		live:    make(chan outMsg, 64),
		tileQ:   make(chan outMsg, 64),
		bulk:    make(chan outMsg, 64),
		done:    make(chan struct{}),
	}
}

// tagged is a message whose data names the queue it came from.
func tagged(tag string) outMsg { return outMsg{typ: wsText, data: []byte(tag)} }

// drain calls next until every queue is empty, and returns the tags in send order.
func drain(t *testing.T, c *v2Client) string {
	t.Helper()
	var got []string
	for len(c.control)+len(c.live)+len(c.tileQ)+len(c.bulk) > 0 {
		m, ok := c.next()
		if !ok {
			t.Fatal("next reported the client done")
		}
		got = append(got, string(m.data))
	}
	return strings.Join(got, "")
}

// One message on each queue goes out control, live, tile, bulk.
func TestWriterSendsControlLiveTilesBulk(t *testing.T) {
	c := queueClient()
	c.bulk <- tagged("B")
	c.tileQ <- tagged("T")
	c.live <- tagged("L")
	c.control <- tagged("C")
	if got := drain(t, c); got != "CLTB" {
		t.Fatalf("send order %q, want CLTB", got)
	}
}

// With live and tiles both waiting, a tile piece goes after every v2LiveBurst live
// messages, so tiles are not starved and live waits behind one piece at most.
func TestWriterLetsATilePieceThroughEveryLiveBurst(t *testing.T) {
	c := queueClient()
	for range 2*v2LiveBurst + 4 {
		c.live <- tagged("L")
	}
	for range 3 {
		c.tileQ <- tagged("T")
	}
	burst := strings.Repeat("L", v2LiveBurst)
	want := burst + "T" + burst + "T" + "LLLL" + "T"
	if got := drain(t, c); got != want {
		t.Fatalf("send order %q, want %q", got, want)
	}
}

// A control message still goes first, even when a tile piece is due.
func TestWriterSendsControlBeforeADueTilePiece(t *testing.T) {
	c := queueClient()
	c.liveRun = v2LiveBurst
	c.tileQ <- tagged("T")
	c.live <- tagged("L")
	c.control <- tagged("C")
	if got := drain(t, c); got != "CTL" {
		t.Fatalf("send order %q, want CTL", got)
	}
}
