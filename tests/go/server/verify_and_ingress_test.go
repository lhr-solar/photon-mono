package main

import (
	"bytes"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthenticateIngress(t *testing.T) {
	t.Run("disabled when token empty", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() { _, _ = c1.Write([]byte("CANP")) }()
		r, err := authenticateIngress(c2, "")
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(r, buf); err != nil || string(buf) != "CANP" {
			t.Fatalf("got %q, %v", buf, err)
		}
	})

	t.Run("valid token passes and preserves trailing CANP bytes", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() {
			_, _ = c1.Write([]byte("PHOTON_CAR secret-car-token-123\nCANP_PAYLOAD"))
		}()
		r, err := authenticateIngress(c2, "secret-car-token-123")
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		buf := make([]byte, 12)
		if _, err := io.ReadFull(r, buf); err != nil || string(buf) != "CANP_PAYLOAD" {
			t.Fatalf("got %q, %v", buf, err)
		}
	})

	t.Run("wrong token rejected", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() { _, _ = c1.Write([]byte("PHOTON_CAR wrong-token\n")) }()
		if _, err := authenticateIngress(c2, "secret-car-token-123"); err == nil {
			t.Fatal("expected auth failure for wrong token")
		}
	})

	t.Run("missing prefix rejected", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		go func() { _, _ = c1.Write([]byte("GET / HTTP/1.1\r\n")) }()
		if _, err := authenticateIngress(c2, "secret-car-token-123"); err == nil {
			t.Fatal("expected auth failure for scanner traffic")
		}
	})
}

func TestVerifySegmentsCleanAndCorrupt(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenStreamStore(dataDir, "20261230T010000Z")
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := store.Append([]byte("CANP-test-payload")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code := verifyMain([]string{"-data-dir", dataDir}, func(string) string { return "" }, &out)
	if code != 0 || !strings.Contains(out.String(), "verified 1 runs, 1 chunks, 5 records") {
		t.Fatalf("clean verify: code=%d out=%q", code, out.String())
	}

	// Compress the sealed chunk into .segz and verify again.
	runDir := filepath.Join(dataDir, "segments", "20261230T010000Z")
	segPath := filepath.Join(runDir, "000001.seg")
	segzPath := filepath.Join(runDir, "000001.segz")
	ci, err := compressChunk(segPath, segzPath)
	if err != nil {
		t.Fatalf("compressChunk: %v", err)
	}
	// Update manifest to point at compressed chunk.
	w := readRunManifest(filepath.Join(dataDir, "segments"), "20261230T010000Z")
	w.chunks[0].state = chunkStateCompressed
	w.chunks[0].archive = chunkArchive{
		fileZ:  "000001.segz",
		zpath:  segzPath,
		bytesZ: ci.ZBytes,
		sha256: hex.EncodeToString(ci.Sha256[:]),
	}
	if _, err := w.writeManifest(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(segPath)

	out.Reset()
	code = verifyMain([]string{"-data-dir", dataDir}, func(string) string { return "" }, &out)
	if code != 0 || !strings.Contains(out.String(), "verified 1 runs, 1 chunks, 5 records") {
		t.Fatalf("clean segz verify: code=%d out=%q", code, out.String())
	}

	// Corrupt one byte in the .segz file and verify catches it.
	raw, err := os.ReadFile(segzPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xFF
	if err := os.WriteFile(segzPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := verifyMain([]string{"-data-dir", dataDir}, func(string) string { return "" }, &out); code != 1 {
		t.Fatalf("corrupt segz verify code = %d, want 1", code)
	}
}

func TestVerifySegmentsCatchesCleanBoundaryTruncation(t *testing.T) {
	dataDir := t.TempDir()
	store, err := OpenStreamStore(dataDir, "20261230T020000Z")
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := store.Append([]byte("CANP-rec")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Truncate the sealed .seg file cleanly on a record boundary (drop the last record).
	segPath := filepath.Join(dataDir, "segments", "20261230T020000Z", "000001.seg")
	recSize := int64(frameHeaderBytes + len("CANP-rec"))
	if err := os.Truncate(segPath, 3*recSize); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := verifyMain([]string{"-data-dir", dataDir}, func(string) string { return "" }, &out); code != 1 {
		t.Fatalf("truncated sealed seg verify code = %d, want 1 (manifest expects 4 records)", code)
	}
}
