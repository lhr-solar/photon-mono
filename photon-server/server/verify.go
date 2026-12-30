package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// verifySummary reports what verifySegments checked across all run folders.
type verifySummary struct {
	Runs    int
	Chunks  int
	Records int64
	Bytes   int64
	Errors  []string
}

// verifySegments audits every run folder under segmentsDir, verifying manifest
// chunks, .segz SHA-256 digests, record headers, IEEE CRC32 checksums, strictly
// increasing message IDs, and absence of corrupt trailing bytes.
func verifySegments(segmentsDir string) (verifySummary, error) {
	var sum verifySummary
	runs, err := listRunFolders(segmentsDir)
	if err != nil {
		return sum, err
	}
	for _, run := range runs {
		w := readRunManifest(segmentsDir, run)
		if w == nil {
			sum.Errors = append(sum.Errors, fmt.Sprintf("run %s: missing or invalid manifest.json", run))
			continue
		}
		sum.Runs++
		var prevID MessageID
		for _, c := range w.chunks {
			if !c.readable() {
				continue
			}
			sum.Chunks++
			recs, nbytes, lastID, cerr := verifyChunk(c, prevID)
			if cerr != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("run %s chunk %s: %v", run, c.readPath(), cerr))
				continue
			}
			sum.Records += recs
			sum.Bytes += nbytes
			if recs > 0 {
				prevID = lastID
			}
		}
	}
	return sum, nil
}

// verifyChunk validates one .seg or .segz chunk file.
func verifyChunk(c *chunk, prevID MessageID) (records int64, totalBytes int64, lastID MessageID, err error) {
	path := c.readPath()
	lastID = prevID
	if strings.HasSuffix(path, chunkzExt) {
		z, err := newChunkzReader(path, nil, nil)
		if err != nil {
			return 0, 0, lastID, fmt.Errorf("open segz: %w", err)
		}
		defer z.Close()
		h := sha256.New()
		tee := io.TeeReader(io.LimitReader(z, z.size), h)
		br := bufio.NewReaderSize(tee, scanBufferBytes)
		off, serr := scanRecordStream(br, 0, z.size, func(_ int64, id MessageID, _ uint32, _ []byte) error {
			if id <= lastID {
				return fmt.Errorf("non-increasing message id %d after %d", id, lastID)
			}
			lastID = id
			records++
			return nil
		})
		if serr != nil {
			return records, off, lastID, serr
		}
		// Drain any unread bytes (should be 0 when off == z.size) so SHA-256 covers the full stream.
		if _, derr := io.Copy(io.Discard, br); derr != nil {
			return records, off, lastID, derr
		}
		if off != z.size {
			return records, off, lastID, fmt.Errorf("corrupt or truncated record at byte %d of %d", off, z.size)
		}
		gotSHA := hex.EncodeToString(h.Sum(nil))
		hdrSHA := hex.EncodeToString(z.sum[:])
		if gotSHA != hdrSHA {
			return records, off, lastID, fmt.Errorf("sha256 mismatch vs segz header: got %s want %s", gotSHA, hdrSHA)
		}
		if c.archive.sha256 != "" && !strings.EqualFold(gotSHA, c.archive.sha256) {
			return records, off, lastID, fmt.Errorf("sha256 mismatch vs manifest: got %s want %s", gotSHA, c.archive.sha256)
		}
		if c.records > 0 && records != int64(c.records) {
			return records, z.size, lastID, fmt.Errorf("record count %d differs from manifest %d", records, c.records)
		}
		if c.bytes > 0 && z.size != c.bytes {
			return records, z.size, lastID, fmt.Errorf("byte size %d differs from manifest %d", z.size, c.bytes)
		}
		return records, z.size, lastID, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, lastID, err
	}
	off, serr := scanRecordFile(path, 0, info.Size(), scanBufferBytes, func(_ int64, id MessageID, _ uint32, _ []byte) error {
		if id <= lastID {
			return fmt.Errorf("non-increasing message id %d after %d", id, lastID)
		}
		lastID = id
		records++
		return nil
	})
	if serr != nil {
		return records, off, lastID, serr
	}
	if off != info.Size() {
		return records, off, lastID, fmt.Errorf("corrupt or truncated record at byte %d of %d", off, info.Size())
	}
	if c.state != chunkStateActive {
		if c.records > 0 && records != int64(c.records) {
			return records, info.Size(), lastID, fmt.Errorf("record count %d differs from manifest %d", records, c.records)
		}
		if c.bytes > 0 && info.Size() != c.bytes {
			return records, info.Size(), lastID, fmt.Errorf("byte size %d differs from manifest %d", info.Size(), c.bytes)
		}
	}
	return records, info.Size(), lastID, nil
}

// verifyMain runs "photon-server verify" and returns 0 when all chunks pass,
// 1 on any corruption or read error, and 2 on a usage error.
func verifyMain(args []string, getenv func(string) string, out io.Writer) int {
	defaults, err := ParseConfigWithEnv(getenv, nil, io.Discard)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		return 2
	}
	fs := flag.NewFlagSet("photon-server verify", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data-dir", defaults.DataDir, "storage directory the server writes (env PHOTON_DATA_DIR)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	segmentsDir := (&Config{DataDir: *dataDir}).SegmentsDir()
	sum, err := verifySegments(segmentsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "verified %d runs, %d chunks, %d records, %d bytes\n", sum.Runs, sum.Chunks, sum.Records, sum.Bytes)
	for _, e := range sum.Errors {
		fmt.Fprintf(os.Stderr, "verify ERROR: %s\n", e)
	}
	if len(sum.Errors) > 0 {
		return 1
	}
	return 0
}
