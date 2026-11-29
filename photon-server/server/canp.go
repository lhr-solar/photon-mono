package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const (
	canpMagic      = 0x43414E31 // "CAN1"
	canpVersion    = 3
	canpHeaderSize = 20
	canpFrameSize  = 29
)

var canpMagicBytes = binary.BigEndian.AppendUint32(nil, canpMagic)

func batchLength(hdr []byte) (int, error) {
	magic := binary.BigEndian.Uint32(hdr[0:4])
	ver := binary.BigEndian.Uint16(hdr[4:6])
	count := binary.BigEndian.Uint16(hdr[6:8])

	if magic != canpMagic {
		return 0, fmt.Errorf("bad magic %08x", magic)
	}

	if ver != canpVersion {
		return 0, fmt.Errorf("bad version %d", ver)
	}

	if count == 0 {
		return 0, fmt.Errorf("batch count empty: %d", count)
	}

	return canpHeaderSize + canpFrameSize*int(count), nil
}

/*
canpReader reads an ingress connection straight into pool buffers and submits
each buffer's whole batches to the parser, so every byte is copied once.

	cur: [ whole batches | read, not checked yet | free         ]
	     0             keep    scan            fill       len(cur)

Bytes between keep and scan were skipped. cur[:keep] is submitted when the
buffer is full or latency after its first whole batch, whichever comes first;
the batch still arriving at cur[scan:fill] moves to the front of a fresh
buffer.
*/
type canpReader struct {
	r        io.Reader
	w        io.Writer // the connection, for acks; nil once an ack could not be written
	lastSeq  uint32    // seq of the newest whole batch received (or dropped as a repeat)
	haveSeq  bool
	ackedSeq uint32
	ackedAt  time.Time
	pool     *batchPool
	latency  time.Duration // longest a whole batch waits in cur before it is submitted
	cur      []byte
	keep     int
	scan     int
	fill     int
	due      time.Time // when cur must be submitted; zero while it holds no whole batch
}

// readDeadliner is a connection the reader can wake from when latency is up
// and no more bytes arrive. Without one, a batch waits for the next read.
type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

func newCanpReader(r io.Reader, pool *batchPool, latency time.Duration) *canpReader {
	c := &canpReader{r: r, pool: pool, latency: latency}
	if w, ok := r.(io.Writer); ok {
		c.w = w
	}
	return c
}

// A car sender keeps every batch until the server acknowledges it, and sends
// again what was not acknowledged after a reconnect. The ack is "ACK1" and the
// big-endian seq of the newest whole batch received, written back on the same
// connection about every canpAckEvery. A sender that does not read acks (older
// builds) lets them pile up in its socket; the write then misses its short
// deadline, and acks stop for that connection.
const (
	canpAckEvery    = 200 * time.Millisecond
	canpAckDeadline = 50 * time.Millisecond
)

var canpAckMagic = []byte("ACK1")

// batchSeen remembers the newest whole batches by seq and send time (the
// header's bytes 8-20), across the connections of one server (it lives in the
// batch pool): a batch sent again after a reconnect has the same bytes and is
// dropped, while a restarted sender, whose seq starts over, has new times. It
// holds batchSeenMax, about an hour of batches at the car's rate, more than the
// car keeps to send again.
const batchSeenMax = 1 << 17

type batchSeen struct {
	mu   sync.Mutex
	set  map[[12]byte]struct{}
	ring [][12]byte
	next int
	// partial is, for a batch a connection ended partway through, how many of its
	// frames were kept. The car sends the whole batch again (it was not
	// acknowledged), and only the frames after those are kept then.
	partial map[[12]byte]int
}

// notePartial records that frames of the batch key were kept from a cut-off send.
func (b *batchSeen) notePartial(key [12]byte, frames int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.partial == nil {
		b.partial = make(map[[12]byte]int)
	}
	if len(b.partial) > 1024 { // only the last few reconnects matter
		clear(b.partial)
	}
	if frames > b.partial[key] {
		b.partial[key] = frames
	}
}

// takePartial returns (and forgets) the frames of batch key kept from a cut-off send.
func (b *batchSeen) takePartial(key [12]byte) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.partial[key]
	delete(b.partial, key)
	return k
}

// add records key and reports whether it is new.
func (b *batchSeen) add(key [12]byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.set == nil {
		b.set = make(map[[12]byte]struct{})
		b.ring = make([][12]byte, batchSeenMax)
	}
	if _, ok := b.set[key]; ok {
		return false
	}
	old := b.ring[b.next]
	if old != ([12]byte{}) {
		delete(b.set, old)
	}
	b.ring[b.next] = key
	b.next = (b.next + 1) % len(b.ring)
	b.set[key] = struct{}{}
	return true
}

// maybeAck writes an ack when a new batch has come since the last one and
// canpAckEvery has passed.
func (c *canpReader) maybeAck() {
	if c.w == nil || !c.haveSeq || (c.lastSeq == c.ackedSeq && !c.ackedAt.IsZero()) {
		return
	}
	now := time.Now()
	if now.Sub(c.ackedAt) < canpAckEvery {
		return
	}
	var msg [8]byte
	copy(msg[:4], canpAckMagic)
	binary.BigEndian.PutUint32(msg[4:], c.lastSeq)
	wd, hasDeadline := c.w.(interface{ SetWriteDeadline(time.Time) error })
	if hasDeadline {
		_ = wd.SetWriteDeadline(now.Add(canpAckDeadline))
	}
	if _, err := c.w.Write(msg[:]); err != nil {
		c.w = nil // the sender does not read acks
		return
	}
	if hasDeadline {
		_ = wd.SetWriteDeadline(time.Time{})
	}
	c.ackedSeq, c.ackedAt = c.lastSeq, now
}

// run reads until the connection ends or ctx is done, and returns why.
func (c *canpReader) run(ctx context.Context) error {
	buf, err := c.pool.get(ctx)
	if err != nil {
		return err
	}
	c.cur = buf
	defer c.finish()
	for {
		n, err := c.r.Read(c.cur[c.fill:])
		if n > 0 {
			c.fill += n
			ingressStats.reads.Add(1)
			ingressStats.lastReceiveMS.Store(time.Now().UnixMilli())
			c.check()
			c.maybeAck()
			if c.keep > 0 && c.due.IsZero() {
				c.setDue(time.Now().Add(c.latency))
			}
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return err
		}
		if err := c.flush(ctx); err != nil {
			return err
		}
	}
}

// setDue arms (or, with zero, disarms) the submit deadline on the connection.
func (c *canpReader) setDue(t time.Time) {
	c.due = t
	if d, ok := c.r.(readDeadliner); ok {
		_ = d.SetReadDeadline(t)
	}
}

// check moves scan over what is complete in cur[scan:fill]: whole batches join
// cur[:keep] and bad bytes are skipped. It stops at a batch still arriving.
func (c *canpReader) check() {
	for c.fill-c.scan >= canpHeaderSize {
		b := c.cur[c.scan:c.fill]
		n, err := batchLength(b)
		if err != nil {
			if i := bytes.Index(b[1:], canpMagicBytes); i >= 0 {
				c.skip(1 + i)
			} else {
				c.skip(len(b) - len(canpMagicBytes) + 1)
			}
			continue
		}
		if len(b) < n {
			return
		}
		if cut := cutShortAt(b[:n]); cut > 0 {
			ingressStats.cutBatches.Add(1)
			c.keepFrames(cut)
			continue
		}
		// A whole batch: one already received (sent again after a reconnect) is
		// dropped; either way it is acknowledged.
		var key [12]byte
		copy(key[:], b[8:20])
		c.lastSeq, c.haveSeq = binary.BigEndian.Uint32(b[8:12]), true
		if !c.pool.seen.add(key) {
			ingressStats.dupBatches.Add(1)
			c.scan += n
			continue
		}
		if k := c.pool.seen.takePartial(key); k > 0 {
			c.keepAfter(n, k)
			continue
		}
		c.keepFrames(n)
	}
}

// keepFrames moves the first end bytes of the batch at scan onto cur[:keep]:
// its header with the count fixed and its whole frames. The partial frame is skipped.
func (c *canpReader) keepFrames(end int) {
	frames := (end - canpHeaderSize) / canpFrameSize
	if frames > 0 {
		kept := canpHeaderSize + frames*canpFrameSize
		if c.keep != c.scan {
			copy(c.cur[c.keep:], c.cur[c.scan:c.scan+kept])
		}
		binary.BigEndian.PutUint16(c.cur[c.keep+6:], uint16(frames))
		c.keep += kept
		c.scan += kept
		end -= kept
		ingressStats.batches.Add(1)
	}
	c.skip(end)
}

// keepAfter keeps the whole batch of n bytes at scan without its first k frames,
// which a connection that ended partway through the same batch already kept.
func (c *canpReader) keepAfter(n, k int) {
	count := (n - canpHeaderSize) / canpFrameSize
	if k >= count {
		ingressStats.dupBatches.Add(1)
		c.scan += n
		return
	}
	rest := c.cur[c.scan+canpHeaderSize+k*canpFrameSize : c.scan+n]
	copy(c.cur[c.keep:], c.cur[c.scan:c.scan+canpHeaderSize])
	binary.BigEndian.PutUint16(c.cur[c.keep+6:], uint16(count-k))
	m := copy(c.cur[c.keep+canpHeaderSize:], rest)
	c.keep += canpHeaderSize + m
	c.scan += n
	ingressStats.batches.Add(1)
}

func (c *canpReader) skip(n int) {
	ingressStats.skippedBytes.Add(uint64(n))
	c.scan += n
}

// flush submits the whole batches once the buffer is full or they are due,
// and leaves room for the next read.
func (c *canpReader) flush(ctx context.Context) error {
	full := c.fill == len(c.cur)
	timeUp := c.keep > 0 && !time.Now().Before(c.due)
	if !full && !timeUp {
		return nil // room to read more, and nothing due yet
	}
	if c.keep == 0 && c.scan > 0 { // Full of skipped bytes ahead of a batch still arriving
		c.fill = copy(c.cur, c.cur[c.scan:c.fill])
		c.scan = 0
		return nil
	}
	next, err := c.pool.get(ctx)
	if err != nil {
		return err
	}
	if c.keep == 0 {
		// One batch fills the whole buffer and is still not whole
		// cut off extra and put into a new buffer
		cut := cutShortAt(c.cur[:c.fill])
		if cut == 0 {
			c.split(next)
			return nil
		}
		ingressStats.cutBatches.Add(1)
		c.keepFrames(cut)
		c.check()
	}
	n := copy(next, c.cur[c.scan:c.fill])
	if c.keep > 0 {
		c.submit()
	} else {
		c.pool.put(c.cur)
	}
	c.cur, c.keep, c.scan, c.fill = next, 0, 0, n
	c.setDue(time.Time{})
	return nil
}

// split submits the header and whole frames of a batch bigger than a buffer, and
// starts next with a copy of the header counting the frames still to come.
func (c *canpReader) split(next []byte) {
	frames := (c.fill - canpHeaderSize) / canpFrameSize
	kept := canpHeaderSize + frames*canpFrameSize
	count := binary.BigEndian.Uint16(c.cur[6:8])
	copy(next, c.cur[:canpHeaderSize])
	binary.BigEndian.PutUint16(next[6:8], count-uint16(frames))
	n := copy(next[canpHeaderSize:], c.cur[kept:c.fill])
	binary.BigEndian.PutUint16(c.cur[6:8], uint16(frames))
	c.keep = kept
	ingressStats.batches.Add(1)
	c.submit()
	c.cur, c.keep, c.scan, c.fill = next, 0, 0, canpHeaderSize+n
	c.setDue(time.Time{})
}

// submit hands cur[:keep] to the parser, which puts the buffer back when done.
func (c *canpReader) submit() {
	ingressStats.bytes.Add(uint64(c.keep))
	c.pool.submit(c.cur[:c.keep])
	observeQueueDepth(len(c.pool.ready))
}

// finish ends the connection: a batch it stopped partway through keeps its
// whole frames, and the last buffer is submitted or put back.
func (c *canpReader) finish() {
	c.check()
	for c.fill-c.scan >= canpHeaderSize {
		b := c.cur[c.scan:c.fill]
		end := len(b)
		if cut := cutShortAt(b); cut > 0 {
			end = cut
		}
		ingressStats.cutBatches.Add(1)
		if _, err := batchLength(b); err == nil {
			var key [12]byte
			copy(key[:], b[8:20])
			c.pool.seen.notePartial(key, (end-canpHeaderSize)/canpFrameSize)
		}
		c.keepFrames(end)
		c.check()
	}
	c.skip(c.fill - c.scan)
	if c.keep > 0 {
		c.submit()
	} else {
		c.pool.put(c.cur)
	}
	c.cur = nil
}

// returns where a new batch header starts inside batch, or 0 if none does
func cutShortAt(batch []byte) int {
	for k := 1; k < len(batch); k++ {
		i := bytes.Index(batch[k:], canpMagicBytes)
		if i < 0 {
			return 0
		}
		k += i
		if looksLikeHeader(batch[k:min(k+canpHeaderSize, len(batch))]) {
			return k
		}
	}
	return 0
}

// checks whatever part of a header starting with the magic is in h
func looksLikeHeader(h []byte) bool {
	if len(h) >= 6 && binary.BigEndian.Uint16(h[4:6]) != canpVersion {
		return false
	}
	return len(h) < 8 || binary.BigEndian.Uint16(h[6:8]) != 0
}
