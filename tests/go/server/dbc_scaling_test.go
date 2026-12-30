package main

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

// When a historical run was recorded under an older DBC (different dbc_sha),
// signalForRun looks up its original factor/offset in signal_def and caches it
// instead of silently scaling with the newer live DBC.
func TestSignalForRunUsesHistoricalSignalDef(t *testing.T) {
	cat := loadTestCatalog(t)
	_, ts := findSignal(t, cat, func(s tileSignal) bool {
		return s.sig.Factor != 0
	})
	queries := 0
	f := &fakeQueries{reply: func(_ context.Context, q fakeQuery) (int, string) {
		if strings.Contains(q.SQL, "FROM signal_def") {
			queries++
			return http.StatusOK, `{"factor":0.5,"offset":10}` + "\n"
		}
		return http.StatusOK, ""
	}}
	h := newTileHubOn(t, f, fixedLive("live-run"), cat)
	h.runDBCs.rememberRun("old-2026-run", "sha-2026")
	h.runDBCs.rememberRun("cur-2027-run", cat.SHA)

	// Matching DBC SHA makes zero queries and returns live signal unchanged.
	same := h.signalForRun(context.Background(), "cur-2027-run", cat.SHA, ts)
	if same != ts.sig || queries != 0 {
		t.Fatalf("same-SHA queried %d times, want 0", queries)
	}

	// Different DBC SHA queries signal_def once, applies historical factor/offset, and caches.
	hist := h.signalForRun(context.Background(), "old-2026-run", cat.SHA, ts)
	if hist.Factor != 0.5 || hist.Offset != 10 {
		t.Fatalf("historical scale = (%v, %v), want (0.5, 10)", hist.Factor, hist.Offset)
	}
	hist2 := h.signalForRun(context.Background(), "old-2026-run", cat.SHA, ts)
	if hist2.Factor != 0.5 || hist2.Offset != 10 || queries != 1 {
		t.Fatalf("cached scale = (%v, %v) queries=%d, want (0.5, 10) queries=1", hist2.Factor, hist2.Offset, queries)
	}

	// CSV export for the same historical run also applies the cached signal_def scaling.
	f.reply = func(_ context.Context, q fakeQuery) (int, string) {
		if strings.Contains(q.SQL, "FROM ") {
			return http.StatusOK, "t_ns,v\n1000000000,4\n"
		}
		return http.StatusOK, ""
	}
	var csvOut bytes.Buffer
	bw := bufio.NewWriter(&csvOut)
	n, err := h.exportSignal(context.Background(), bw, "old-2026-run", 0, ts, 0, 2_000_000_000)
	if err != nil || n != 1 {
		t.Fatalf("exportSignal = (%d, %v), want (1, nil)", n, err)
	}
	// raw 4 * 0.5 + 10 = 12.
	if !strings.HasSuffix(strings.TrimSpace(csvOut.String()), ",12") {
		t.Fatalf("csv row = %q, want scaled value 12", csvOut.String())
	}
}
