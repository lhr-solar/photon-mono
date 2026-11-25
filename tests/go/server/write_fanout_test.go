package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Rows written through two writers all reach InfluxDB, and a run's session rows
// arrive in the order they were written: a later one overwrites an earlier one.
func TestWriteFanoutKeepsSessionRowsInOrder(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	f, err := newBulkWriters(srv.URL, "photon", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	const batches = 50
	for i := 0; i < batches; i++ {
		var rows strings.Builder
		for k := 0; k < 20; k++ {
			fmt.Fprintf(&rows, "frame,session=S,msg=M v=%di %d\n", k, i*100+k)
		}
		fmt.Fprintf(&rows, "session,id=S start=0i,end=%di,rev=1i 0\n", i)
		f.Write([]byte(rows.String()), 21)
	}
	f.Close(10 * time.Second)
	if !f.finished() || f.Dropped() != 0 {
		t.Fatalf("finished %v, dropped %d", f.finished(), f.Dropped())
	}
	if got, want := f.Written(), int64(batches*21); got != want {
		t.Fatalf("written %d, want %d", got, want)
	}

	mu.Lock()
	defer mu.Unlock()
	frames := 0
	var ends []string
	for _, b := range bodies {
		for _, line := range strings.Split(strings.TrimSpace(b), "\n") {
			switch {
			case strings.HasPrefix(line, "frame,"):
				frames++
			case strings.HasPrefix(line, "session,"):
				ends = append(ends, line)
			}
		}
	}
	if frames != batches*20 {
		t.Fatalf("%d frame rows arrived, want %d", frames, batches*20)
	}
	if len(ends) != batches {
		t.Fatalf("%d session rows arrived, want %d", len(ends), batches)
	}
	for i, line := range ends {
		if !strings.Contains(line, fmt.Sprintf("end=%di,", i)) {
			t.Fatalf("session row %d is %q: out of order", i, line)
		}
	}
}
