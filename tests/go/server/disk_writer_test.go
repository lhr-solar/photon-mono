package main

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// startAppendLoop runs appendLoop without a decoder or session, and returns a
// channel that closes when it returns.
func startAppendLoop(store *StreamStore, pool *batchPool, ring *liveRing) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		appendLoop(store, pool, nil, make(chan *canDecoder), ring, nil)
		close(done)
	}()
	return done
}

// submitBatch copies batch into a pool buffer and submits it, as a reader does.
func submitBatch(t *testing.T, pool *batchPool, batch []byte) {
	t.Helper()
	buf, err := pool.get(context.Background())
	if err != nil {
		t.Fatalf("pool.get: %v", err)
	}
	pool.submit(buf[:copy(buf, batch)])
}

// waitFor polls cond until it holds or timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// While the store is over its size limit, frames still reach the live ring; the
// buffer waits for the disk, and is stored and returned once the limit lifts.
func TestAppendLoopKeepsLiveWhileStorageFull(t *testing.T) {
	store, err := OpenStreamStore(t.TempDir(), "S1")
	if err != nil {
		t.Fatalf("OpenStreamStore: %v", err)
	}
	defer store.Close()
	if _, err := store.Append(liveBatch(nowMS(), []uint32{0x100})); err != nil {
		t.Fatalf("Append: %v", err)
	}
	store.SetMaxBytes(1) // over the limit from now on
	before := store.LatestID()

	pool := newBatchPool(4, 1<<12)
	ring := newLiveRing(liveRingMinFrames)
	done := startAppendLoop(store, pool, ring)

	batch := liveBatch(nowMS(), []uint32{0x101, 0x102})
	submitBatch(t, pool, batch)
	waitFor(t, 2*time.Second, "frames in the live ring", func() bool {
		_, head := ring.stats()
		return head == 2
	})
	if got := store.LatestID(); got != before {
		t.Fatalf("store took a batch while over its limit: LatestID %d, want %d", got, before)
	}
	if got := pool.inUse(); got != 1 {
		t.Fatalf("pool in use = %d, want 1 (the buffer waiting for the disk)", got)
	}

	store.SetMaxBytes(0)
	waitFor(t, 2*time.Second, "the buffer on disk and back in the pool", func() bool {
		return pool.inUse() == 0
	})
	msg, ok, err := store.Read(before + 1)
	if err != nil || !ok || !bytes.Equal(msg.Payload, batch) {
		t.Fatalf("Read(%d) = ok %v, err %v, payload equal %v", before+1, ok, err, bytes.Equal(msg.Payload, batch))
	}

	close(pool.ready)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("appendLoop did not return after pool.ready closed")
	}
}

// Buffers are stored in the order they were submitted, and appendLoop returns
// only once every one of them is on disk and back in the pool.
func TestAppendLoopStoresInOrderAndDrainsOnClose(t *testing.T) {
	store, err := OpenStreamStore(t.TempDir(), "S1")
	if err != nil {
		t.Fatalf("OpenStreamStore: %v", err)
	}
	defer store.Close()
	before := store.LatestID()

	const n = 8
	pool := newBatchPool(n, 1<<12)
	ring := newLiveRing(liveRingMinFrames)
	done := startAppendLoop(store, pool, ring)

	base := nowMS()
	batches := make([][]byte, n)
	for i := range batches {
		batches[i] = liveBatch(base+uint64(i), []uint32{0x100 + uint32(i)})
		submitBatch(t, pool, batches[i])
	}
	close(pool.ready)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("appendLoop did not return after pool.ready closed")
	}

	if got := pool.inUse(); got != 0 {
		t.Fatalf("pool in use = %d after appendLoop returned, want 0", got)
	}
	if _, head := ring.stats(); head != n {
		t.Fatalf("live ring head = %d, want %d", head, n)
	}
	for i, want := range batches {
		id := before + 1 + MessageID(i)
		msg, ok, err := store.Read(id)
		if err != nil || !ok {
			t.Fatalf("Read(%d) = ok %v, err %v", id, ok, err)
		}
		if !bytes.Equal(msg.Payload, want) {
			t.Fatalf("message %d holds batch out of order", id)
		}
	}
}
