package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
	"time"
)

// The car keeps each batch until the server acknowledges it and sends again what
// was not acknowledged after a reconnect. The reader must drop a batch it already
// has (same seq and send time) and write "ACK1" + the newest seq back.
func TestCanpReaderDropsResentBatchesAndAcks(t *testing.T) {
	batch := func(seq uint32, ts uint64) []byte {
		b := testBatch(2, ts)
		binary.BigEndian.PutUint32(b[8:12], seq)
		return b
	}
	pool := newBatchPool(8, 4096)
	cli := runReader(t, pool, 5*time.Millisecond)

	acks := make(chan uint32, 16)
	go func() {
		var msg [8]byte
		for {
			if _, err := io.ReadFull(cli, msg[:]); err != nil {
				return
			}
			if !bytes.Equal(msg[:4], []byte("ACK1")) {
				return
			}
			acks <- binary.BigEndian.Uint32(msg[4:])
		}
	}()

	first, second := batch(5, 1_700_000_000_000), batch(6, 1_700_000_000_020)
	for _, b := range [][]byte{first, second, first} { // first again: a resend
		if _, err := cli.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(canpAckEvery + 50*time.Millisecond)
	if _, err := cli.Write(batch(7, 1_700_000_000_040)); err != nil {
		t.Fatal(err)
	}

	got := 0
	deadline := time.After(2 * time.Second)
	for got < 3*len(first) {
		select {
		case b := <-pool.ready:
			got += len(b)
			pool.put(b[:cap(b)])
		case <-deadline:
			t.Fatalf("received %d bytes of batches, want %d (three, the resend dropped)", got, 3*len(first))
		}
	}
	select {
	case b := <-pool.ready:
		t.Fatalf("an extra %d bytes reached the parser: the resent batch was not dropped", len(b))
	case <-time.After(100 * time.Millisecond):
	}
	if n := pool.seen.set; len(n) != 3 {
		t.Fatalf("seen holds %d batches, want 3", len(n))
	}

	last := uint32(0)
	timeout := time.After(2 * time.Second)
	for last != 7 {
		select {
		case last = <-acks:
		case <-timeout:
			t.Fatalf("newest ack %d, want 7", last)
		}
	}
}
