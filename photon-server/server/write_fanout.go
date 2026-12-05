package main

import (
	"bytes"
	"time"
)

// writeFanout spreads the rows of a bulk job (backfill, import-tsdb) over several
// dbWriters, so InfluxDB works on more than one write at a time: it takes one
// request on one core. frame and rollup_1s rows go to the writers in turn, a
// Write's rows at a time; each row has its own key, so their order does not
// matter. session and signal_def rows all go to the first writer, in order: a
// later session row of a run must land after the earlier one, as it overwrites it.
type writeFanout struct {
	ws   []*dbWriter
	next int
	keep []byte // session and signal_def rows of the Write being split
	rest []byte // the other rows of it
}

func newWriteFanout(ws []*dbWriter) *writeFanout { return &writeFanout{ws: ws} }

func (f *writeFanout) Write(rows []byte, n int) {
	if len(f.ws) == 1 {
		f.ws[0].Write(rows, n)
		return
	}
	f.keep, f.rest = f.keep[:0], f.rest[:0]
	keepN, restN := 0, 0
	for len(rows) > 0 {
		end := bytes.IndexByte(rows, '\n')
		if end < 0 {
			end = len(rows) - 1
		}
		line := rows[:end+1]
		rows = rows[end+1:]
		if bytes.HasPrefix(line, []byte("session,")) || bytes.HasPrefix(line, []byte("signal_def,")) {
			f.keep = append(f.keep, line...)
			keepN++
		} else {
			f.rest = append(f.rest, line...)
			restN++
		}
	}
	if keepN > 0 {
		f.ws[0].Write(f.keep, keepN)
	}
	if restN > 0 {
		f.ws[f.next].Write(f.rest, restN)
		f.next = (f.next + 1) % len(f.ws)
	}
}

// Close gives every writer up to wait, in parallel, to deliver its rows.
func (f *writeFanout) Close(wait time.Duration) {
	done := make(chan struct{}, len(f.ws))
	for _, w := range f.ws {
		go func(w *dbWriter) {
			w.Close(wait)
			done <- struct{}{}
		}(w)
	}
	for range f.ws {
		<-done
	}
}

// Written and Dropped are the writers' totals.
func (f *writeFanout) Written() int64 {
	var n int64
	for _, w := range f.ws {
		n += w.Written()
	}
	return n
}

func (f *writeFanout) Dropped() int64 {
	var n int64
	for _, w := range f.ws {
		n += w.Dropped()
	}
	return n
}

// finished says whether every writer delivered its last buffer (Close returns
// before that only when its wait ran out).
func (f *writeFanout) finished() bool {
	for _, w := range f.ws {
		select {
		case <-w.done:
		default:
			return false
		}
	}
	return true
}

// newBulkWriters makes the writers of a bulk job: n dbWriters in Block mode
// (waiting for InfluxDB rather than dropping rows) behind one fan-out.
func newBulkWriters(url, db, token string, n int) (*writeFanout, error) {
	if n < 1 {
		n = 1
	}
	ws := make([]*dbWriter, 0, n)
	for range n {
		w, err := newDBWriter(url, db, token, dbWriterOptions{Flush: DefaultInfluxFlush, Block: true})
		if err != nil {
			for _, made := range ws {
				made.Close(0)
			}
			return nil, err
		}
		ws = append(ws, w)
	}
	return newWriteFanout(ws), nil
}
