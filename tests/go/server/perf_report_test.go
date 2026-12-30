package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// Run with:
//   PHOTON_PERF_REPORT=1 python tests/go/run.py test -v -count=1 -run "^TestPerfReport" ./server
//
// Measures end-to-end production paths without mocks:
//   1. p50/p95/p99/max ingestion latency (enqueue -> decode -> liveRing) under sustained & bursty load
//   2. Peak Go heap / RSS-proxy memory under sustained + bursty load with fixed pool/ring budgets
//   3. Throughput and raw/live/DB frame retention when InfluxDB slows down
//   4. Lossless .seg -> .segz compression ratio & throughput via chunkz.go on the Brainerd recording

// loadBrainerdBatches reads clean CANP v3 batches from the recorded Brainerd track clip.
func loadBrainerdBatches(t *testing.T) (batches [][]byte, totalFrames int) {
	t.Helper()
	seg, err := os.ReadFile(benchClip)
	if err != nil {
		t.Skipf("clip not available: %v", err)
	}
	var raw []byte
	for len(seg) >= frameHeaderBytes && binary.BigEndian.Uint32(seg) == frameMagic {
		n := int(binary.BigEndian.Uint32(seg[4:8]))
		if len(seg) < frameHeaderBytes+n {
			break
		}
		raw = append(raw, seg[frameHeaderBytes:frameHeaderBytes+n]...)
		seg = seg[frameHeaderBytes+n:]
	}
	for i := 0; ; {
		k := bytes.Index(raw[i:], canpMagicBytes)
		if k < 0 || len(raw)-i-k < canpHeaderSize {
			break
		}
		i += k
		n, err := batchLength(raw[i:])
		if err != nil || len(raw)-i < n {
			i++
			continue
		}
		if c := cutShortAt(raw[i : i+n]); c > 0 {
			n = canpHeaderSize + (c-canpHeaderSize)/canpFrameSize*canpFrameSize
			b := make([]byte, n)
			copy(b, raw[i:i+n])
			binary.BigEndian.PutUint16(b[6:8], uint16((n-canpHeaderSize)/canpFrameSize))
			batches = append(batches, b)
			totalFrames += (n - canpHeaderSize) / canpFrameSize
			i += c
			continue
		}
		b := append([]byte(nil), raw[i:i+n]...)
		batches = append(batches, b)
		totalFrames += (n - canpHeaderSize) / canpFrameSize
		i += n
	}
	if len(batches) == 0 {
		t.Skip("no CANP batches in clip")
	}
	return batches, totalFrames
}

// restampBatch copies a CANP v3 batch with a fresh current timestamp (ms) so clockOK accepts it.
func restampBatch(dst, src []byte, tsMS uint64) []byte {
	dst = append(dst[:0], src...)
	binary.BigEndian.PutUint64(dst[12:20], tsMS)
	return dst
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func TestPerfReportIngestLatencyAndMemory(t *testing.T) {
	if os.Getenv("PHOTON_PERF_REPORT") != "1" {
		t.Skip("set PHOTON_PERF_REPORT=1 to run performance report")
	}
	batches, _ := loadBrainerdBatches(t)

	// Fast blackhole InfluxDB endpoint so DB does not distort baseline latency.
	fastDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer fastDB.Close()

	dataDir := t.TempDir()
	store, err := OpenStreamStore(dataDir, "perf-lat")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	s := poolSizing{Rate: DefaultIngestRate, Latency: DefaultIngestLatency, Stall: DefaultIngestStall}
	pool := newBatchPool(s.count(), s.bufferSize())
	ring := newLiveRing(liveRingMinFrames)

	w, err := newDBWriter(fastDB.URL, "photon", "", dbWriterOptions{Flush: 250 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	session := newFrameSession(time.Now(), w)
	canCfg := DefaultCANConfig()
	canCfg.Decode = true
	canCfg.DBCDir = "../dbc/highnoon2026"
	dec, err := newCANDecoder(canCfg, session)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		appendLoop(store, pool, dec, nil, ring, session)
	}()

	// Sample memory continuously in the background.
	var peakHeapAlloc, peakHeapInuse, peakSys atomic.Uint64
	stopMem := make(chan struct{})
	memDone := make(chan struct{})
	go func() {
		defer close(memDone)
		var ms runtime.MemStats
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopMem:
				return
			case <-tick.C:
				runtime.ReadMemStats(&ms)
				for {
					cur := peakHeapAlloc.Load()
					if ms.HeapAlloc <= cur || peakHeapAlloc.CompareAndSwap(cur, ms.HeapAlloc) {
						break
					}
				}
				for {
					cur := peakHeapInuse.Load()
					if ms.HeapInuse <= cur || peakHeapInuse.CompareAndSwap(cur, ms.HeapInuse) {
						break
					}
				}
				for {
					cur := peakSys.Load()
					if ms.Sys <= cur || peakSys.CompareAndSwap(cur, ms.Sys) {
						break
					}
				}
			}
		}
	}()

	// Pack ~16 KiB buffers (matching canpReader's real batching) and measure
	// enqueue -> liveRing visibility latency across sustained (~1.1 MiB/s) + bursty (~3.5 MiB/s) phases.
	runPhase := func(name string, targetBytesPerSec float64, duration time.Duration) ([]time.Duration, int64, int64) {
		var lats []time.Duration
		var sentBytes, sentFrames int64
		start := time.Now()
		idx := 0
		for time.Since(start) < duration {
			buf, err := pool.get(context.Background())
		if err != nil {
			t.Fatalf("pool.get: %v", err)
		}
			buf = buf[:0]
			batchFrames := 0
			nowMS := uint64(time.Now().UnixMilli())
			for len(buf)+len(batches[idx%len(batches)]) <= cap(buf) {
				b := batches[idx%len(batches)]
				idx++
				prevLen := len(buf)
				buf = append(buf, b...)
				binary.BigEndian.PutUint64(buf[prevLen+12:prevLen+20], nowMS)
				batchFrames += (len(b) - canpHeaderSize) / canpFrameSize
			}
			_, beforeSeq := ring.stats()
			wantSeq := beforeSeq + uint64(batchFrames)
			t0 := time.Now()
			sentBytes += int64(len(buf))
			sentFrames += int64(batchFrames)
			pool.ready <- buf

			// Wait until appendLoop has decoded and appended this buffer to liveRing.
			for {
				_, curSeq := ring.stats()
				if curSeq >= wantSeq {
					break
				}
				runtime.Gosched()
			}
			lats = append(lats, time.Since(t0))

			if targetBytesPerSec > 0 {
				wantElapsed := time.Duration(float64(sentBytes) / targetBytesPerSec * float64(time.Second))
				if sleep := wantElapsed - time.Since(start); sleep > 0 {
					time.Sleep(sleep)
				}
			}
		}
		slices.Sort(lats)
		elapsed := time.Since(start)
		t.Logf("[%s] buffers=%d frames=%d bytes=%.2f MiB throughput=%.2f MiB/s (%.0f frames/s) | latency p50=%v p95=%v p99=%v max=%v",
			name, len(lats), sentFrames, float64(sentBytes)/(1<<20),
			float64(sentBytes)/(1<<20)/elapsed.Seconds(), float64(sentFrames)/elapsed.Seconds(),
			percentile(lats, 0.50), percentile(lats, 0.95), percentile(lats, 0.99), lats[len(lats)-1])
		return lats, sentBytes, sentFrames
	}

	_, susBytes, susFrames := runPhase("sustained-1.1MiB/s", 1.1*(1<<20), 3*time.Second)
	_, burstBytes, burstFrames := runPhase("burst-unpaced", 0, 2*time.Second)

	close(pool.ready)
	<-done
	session.Close(5 * time.Second)
	close(stopMem)
	<-memDone

	stats := store.Stats()
	t.Logf("[memory] pool=%.2f MiB ring=%.2f MiB | peak HeapAlloc=%.2f MiB peak HeapInuse=%.2f MiB peak Sys=%.2f MiB",
		float64(s.count()*s.bufferSize())/(1<<20), float64(ring.bytes())/(1<<20),
		float64(peakHeapAlloc.Load())/(1<<20), float64(peakHeapInuse.Load())/(1<<20), float64(peakSys.Load())/(1<<20))
	t.Logf("[durability] total_sent=%.2f MiB (%d frames) | store latestID=%d diskBytes=%d | db written=%d dropped=%d",
		float64(susBytes+burstBytes)/(1<<20), susFrames+burstFrames,
		stats.LatestID, stats.DiskBytes, w.Written(), w.Dropped())
}

func TestPerfReportSlowDatabase(t *testing.T) {
	if os.Getenv("PHOTON_PERF_REPORT") != "1" {
		t.Skip("set PHOTON_PERF_REPORT=1 to run performance report")
	}
	batches, _ := loadBrainerdBatches(t)

	// Simulate a severely degraded InfluxDB (800 ms per write request).
	slowDB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(800 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer slowDB.Close()

	dataDir := t.TempDir()
	store, err := OpenStreamStore(dataDir, "perf-slowdb")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	s := poolSizing{Rate: DefaultIngestRate, Latency: DefaultIngestLatency, Stall: DefaultIngestStall}
	pool := newBatchPool(s.count(), s.bufferSize())
	ring := newLiveRing(liveRingMinFrames)

	// Use a small maxBytes (2 MiB) or production 10 MiB? Use production dbMaxBatchBytes (10 MiB)!
	w, err := newDBWriter(slowDB.URL, "photon", "", dbWriterOptions{Flush: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	session := newFrameSession(time.Now(), w)
	canCfg := DefaultCANConfig()
	canCfg.Decode = true
	canCfg.DBCDir = "../dbc/highnoon2026"
	dec, err := newCANDecoder(canCfg, session)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		appendLoop(store, pool, dec, nil, ring, session)
	}()

	// Push 3 seconds of unpaced burst telemetry while InfluxDB stalls 800 ms/POST.
	var sentBuffers, sentFrames, sentBytes int64
	start := time.Now()
	idx := 0
	for time.Since(start) < 3*time.Second {
		buf, err := pool.get(context.Background())
		if err != nil {
			t.Fatalf("pool.get: %v", err)
		}
		buf = buf[:0]
		nowMS := uint64(time.Now().UnixMilli())
		for len(buf)+len(batches[idx%len(batches)]) <= cap(buf) {
			b := batches[idx%len(batches)]
			idx++
			prevLen := len(buf)
			buf = append(buf, b...)
			binary.BigEndian.PutUint64(buf[prevLen+12:prevLen+20], nowMS)
			sentFrames += int64((len(b) - canpHeaderSize) / canpFrameSize)
		}
		sentBuffers++
		sentBytes += int64(len(buf))
		pool.ready <- buf
	}
	close(pool.ready)
	<-done
	elapsed := time.Since(start)
	session.Close(2 * time.Second)

	_, ringSeq := ring.stats()
	stats := store.Stats()
	rawLost := sentBuffers - int64(stats.LatestID)
	liveLost := sentFrames - int64(ringSeq)
	t.Logf("[slow-db 800ms/POST] ingest_throughput=%.2f MiB/s (%.0f frames/s) over %v",
		float64(sentBytes)/(1<<20)/elapsed.Seconds(), float64(sentFrames)/elapsed.Seconds(), elapsed.Round(time.Millisecond))
	t.Logf("[slow-db retention] raw_buffers_sent=%d persisted=%d raw_lost=%d | live_frames_sent=%d ring_appended=%d live_lost=%d | db_written=%d db_dropped_shed=%d",
		sentBuffers, stats.LatestID, rawLost, sentFrames, ringSeq, liveLost, w.Written(), w.Dropped())
	if rawLost != 0 || liveLost != 0 {
		t.Fatalf("expected 0 raw/live loss under slow DB, got rawLost=%d liveLost=%d", rawLost, liveLost)
	}
}

func TestPerfReportLosslessCompression(t *testing.T) {
	if os.Getenv("PHOTON_PERF_REPORT") != "1" {
		t.Skip("set PHOTON_PERF_REPORT=1 to run performance report")
	}
	info, err := os.Stat(benchClip)
	if err != nil {
		t.Skipf("clip not available: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "brainerd.segz")
	start := time.Now()
	ci, err := compressChunk(benchClip, dst)
	if err != nil {
		t.Fatalf("compressChunk: %v", err)
	}
	elapsed := time.Since(start)
	ratio := float64(ci.Size) / float64(ci.ZBytes)
	savedPct := (1.0 - float64(ci.ZBytes)/float64(ci.Size)) * 100.0
	t.Logf("[chunkz Brainerd-30s] orig=%d bytes (%.2f MiB) -> segz=%d bytes (%.2f MiB) | ratio=%.2fx (%.1f%% smaller) | speed=%.1f MiB/s (includes full SHA-256 lossless round-trip verify) | file=%d",
		ci.Size, float64(ci.Size)/(1<<20), ci.ZBytes, float64(ci.ZBytes)/(1<<20),
		ratio, savedPct, float64(ci.Size)/(1<<20)/elapsed.Seconds(), info.Size())
}
