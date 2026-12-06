package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"server/dbc"
)

// Server-side counterpart to the native telemetry benchmark. These call the
// production ring, subscription decoder and encoder without disk or sockets.
// Run through tests/go/run.py; bare go test does not load the overlaid tests.
const liveBenchBaseNS = int64(1_700_000_000_000_000_000)

type liveBenchWorkload struct {
	name              string
	catalogMessages   int // eight signals per message
	activeMessages    int // evenly spread through the catalog
	signalsPerMessage int
	rounds            int // frames per catalog message
}

var liveBenchWorkloads = []liveBenchWorkload{
	{"single", 1, 1, 1, 1},
	{"dashboard", 16, 2, 8, 8},
	{"dense", 16, 16, 8, 8},
	{"sparse", 512, 8, 1, 8},
	{"burst", 16, 2, 8, 256}, // 4096 selected values, the current output message cap
}

type liveBenchFixture struct {
	raw      []byte
	frames   []liveFrame
	selected []liveFrame
	want     []liveSample
	sub      *liveSub
}

func newLiveBenchFixture(tb testing.TB, w liveBenchWorkload) liveBenchFixture {
	tb.Helper()
	var text strings.Builder
	for msg := 0; msg < w.catalogMessages; msg++ {
		fmt.Fprintf(&text, "BO_ %d Message%03d: 8 Node\n", 0x100+msg, msg)
		for signal := 0; signal < 8; signal++ {
			fmt.Fprintf(&text, " SG_ S%d : %d|8@1+ (0.5,-10) [-10|117.5] \"V\" Node\n", signal, signal*8)
		}
		text.WriteByte('\n')
	}
	dir := tb.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Bench.dbc"), []byte(text.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	cat, err := dbc.Load(dir, nil)
	if err != nil {
		tb.Fatal(err)
	}
	signals := catalogSignals(cat)
	stride := w.catalogMessages / w.activeMessages
	indexes := make([]int64, 0, w.activeMessages*w.signalsPerMessage)
	indexOf := make(map[[2]uint32]uint32)
	for i, signal := range signals {
		msg := int(signal.msg.ID) - 0x100
		pos := int(signal.sig.Start) / 8
		if msg%stride == 0 && pos < w.signalsPerMessage {
			indexes = append(indexes, int64(i))
			indexOf[[2]uint32{signal.msg.ID, uint32(pos)}] = uint32(i)
		}
	}
	sub, err := newLiveSub(cat, signals, indexes)
	if err != nil {
		tb.Fatal(err)
	}
	f := liveBenchFixture{sub: sub}
	for round := 0; round < w.rounds; round++ {
		batch := make([]testFrame, 0, w.catalogMessages)
		for msg := 0; msg < w.catalogMessages; msg++ {
			frame := liveFrame{tNS: liveBenchBaseNS + int64(round)*nsPerMs, id: uint32(0x100 + msg), n: 8}
			for pos := range frame.data {
				frame.data[pos] = byte((msg*17+round*3+pos*11)%200 + 1)
			}
			batch = append(batch, testFrame{id: frame.id, data: frame.data[:]})
			f.frames = append(f.frames, frame)
			if msg%stride != 0 {
				continue
			}
			f.selected = append(f.selected, frame)
			for pos := 0; pos < w.signalsPerMessage; pos++ {
				index, ok := indexOf[[2]uint32{frame.id, uint32(pos)}]
				if !ok {
					tb.Fatal("missing benchmark signal")
				}
				f.want = append(f.want, liveSample{
					TNS: frame.tNS, Signal: index, Value: float64(frame.data[pos])*0.5 - 10,
				})
			}
		}
		f.raw = append(f.raw, frameBatch(uint64(liveBenchBaseNS/nsPerMs)+uint64(round), batch...)...)
	}
	if len(f.selected) > v2LiveFrames || len(f.frames) > liveScanMax || len(f.want) == 0 {
		tb.Fatal("fixture exceeds one production ring scan or produces no samples")
	}
	return f
}

func checkLiveBenchSamples(tb testing.TB, got, want []liveSample) {
	tb.Helper()
	if !slices.Equal(got, want) {
		tb.Fatalf("sample output differs: got %d, want %d", len(got), len(want))
	}
}

func checkLiveBenchMessages(tb testing.TB, messages [][]byte, want []liveSample) {
	tb.Helper()
	var got []liveSample
	for _, message := range messages {
		samples, err := decodeLiveSamples(message)
		if err != nil {
			tb.Fatal(err)
		}
		if len(samples) == 0 || len(samples) > v2LiveSamplesMax {
			tb.Fatalf("encoded message has %d samples", len(samples))
		}
		got = append(got, samples...)
	}
	checkLiveBenchSamples(tb, got, want)
}

func decodeLiveBenchFrames(sub *liveSub, frames []liveFrame, dst []liveSample) []liveSample {
	dst = dst[:0]
	for _, frame := range frames {
		dst = sub.decode(frame, dst)
	}
	return dst
}

// Keep fixture correctness in the ordinary test suite too, independent of
// whether anyone runs the timing benchmarks. Expectations are calculated from
// the input bytes and DBC scale, not by calling the production signal decoder.
func TestLiveBenchmarkFixtures(t *testing.T) {
	for _, w := range liveBenchWorkloads {
		t.Run(w.name, func(t *testing.T) {
			f := newLiveBenchFixture(t, w)
			r := newLiveRing(max(liveScanMax, 2*len(f.frames)))
			buf := make([]liveFrame, 0, v2LiveFrames)
			var cursor uint64
			for range 2 { // advancing a real cursor must also deliver the second batch
				r.appendBuffer(f.raw)
				got, next, oldest, _ := r.read(cursor, buf, f.sub.has)
				if cursor < oldest || next != cursor+uint64(len(f.frames)) || !slices.Equal(got, f.selected) {
					t.Fatalf("ring read: frames=%d, next=%d, oldest=%d, cursor=%d", len(got), next, oldest, cursor)
				}
				cursor = next
				samples := decodeLiveBenchFrames(f.sub, got, nil)
				checkLiveBenchSamples(t, samples, f.want)
				checkLiveBenchMessages(t, liveSampleMessages(samples), f.want)
			}
		})
	}
}

func reportLiveBench(b *testing.B, frames, samples int) {
	b.ReportMetric(float64(frames), "frames/op")
	if samples > 0 {
		b.ReportMetric(float64(samples), "samples/op")
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(samples), "ns/sample")
	}
}

func BenchmarkLiveRingAppend(b *testing.B) {
	for _, n := range []int{1, 128, v2LiveFrames} {
		b.Run(fmt.Sprintf("frames_%d", n), func(b *testing.B) {
			frames := make([]testFrame, n)
			for i := range frames {
				frames[i] = testFrame{id: 0x100 + uint32(i%64), data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
			}
			raw := frameBatch(uint64(liveBenchBaseNS/nsPerMs), frames...)
			r := newLiveRing(liveRingFrames(&Config{Ingest: poolSizing{Rate: DefaultIngestRate}, LiveSeconds: DefaultLiveSeconds}))
			// Warm/wrap the default-sized ring before timing.
			for r.head < uint64(len(r.slots)) {
				r.appendBuffer(raw)
			}
			start := r.head
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				r.appendBuffer(raw)
			}
			if r.head != start+uint64(b.N)*uint64(n) || r.timeAt(r.head-1) != liveBenchBaseNS {
				b.Fatal("ring append skipped input frames")
			}
			b.ReportMetric(float64(r.bytes()), "ring-bytes")
			reportLiveBench(b, n, 0)
		})
	}
}

func BenchmarkLiveRingRead(b *testing.B) {
	for _, selection := range []string{"dense", "sparse", "no_match"} {
		b.Run(selection, func(b *testing.B) {
			frames := make([]testFrame, liveScanMax)
			for i := range frames {
				frames[i] = testFrame{id: 0x100 + uint32(i%64), data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
			}
			r := newLiveRing(liveScanMax)
			r.appendBuffer(frameBatch(uint64(liveBenchBaseNS/nsPerMs), frames...))
			keep := func(id uint32) bool { return selection == "dense" || selection == "sparse" && id == 0x100 }
			buf := make([]liveFrame, 0, v2LiveFrames)
			var got []liveFrame
			var next, oldest uint64
			b.ReportAllocs()
			for b.Loop() {
				got, next, oldest, _ = r.read(0, buf, keep)
			}
			wantFrames, wantScanned := 0, liveScanMax
			switch selection {
			case "dense":
				wantFrames, wantScanned = v2LiveFrames, v2LiveFrames
			case "sparse":
				wantFrames = liveScanMax / 64
			}
			if len(got) != wantFrames || next != uint64(wantScanned) || oldest != 0 {
				b.Fatalf("read frames=%d next=%d oldest=%d", len(got), next, oldest)
			}
			b.ReportMetric(float64(wantScanned), "slots/op")
			reportLiveBench(b, wantFrames, 0)
		})
	}
}

func BenchmarkLiveDecode(b *testing.B) {
	for _, w := range liveBenchWorkloads {
		b.Run(w.name, func(b *testing.B) {
			f := newLiveBenchFixture(b, w)
			samples := make([]liveSample, 0, len(f.want))
			b.ReportAllocs()
			for b.Loop() {
				samples = decodeLiveBenchFrames(f.sub, f.selected, samples)
			}
			checkLiveBenchSamples(b, samples, f.want)
			reportLiveBench(b, len(f.selected), len(f.want))
		})
	}
}

func BenchmarkLiveEncode(b *testing.B) {
	for _, w := range liveBenchWorkloads {
		b.Run(w.name, func(b *testing.B) {
			f := newLiveBenchFixture(b, w)
			var messages [][]byte
			b.ReportAllocs()
			for b.Loop() {
				messages = liveSampleMessages(f.want)
			}
			checkLiveBenchMessages(b, messages, f.want)
			b.ReportMetric(float64(len(messages)), "messages/op")
			reportLiveBench(b, len(f.selected), len(f.want))
		})
	}
}

func BenchmarkLivePipeline(b *testing.B) {
	for _, w := range liveBenchWorkloads {
		b.Run(w.name, func(b *testing.B) {
			f := newLiveBenchFixture(b, w)
			r := newLiveRing(max(liveScanMax, 2*len(f.frames)))
			r.appendBuffer(f.raw)
			cursor := r.head
			buf := make([]liveFrame, 0, v2LiveFrames)
			samples := make([]liveSample, 0, len(f.want))
			var messages [][]byte
			b.SetBytes(int64(len(f.raw)))
			b.ReportAllocs()
			for b.Loop() {
				r.appendBuffer(f.raw)
				frames, next, _, _ := r.read(cursor, buf, f.sub.has)
				cursor = next
				samples = decodeLiveBenchFrames(f.sub, frames, samples)
				messages = liveSampleMessages(samples)
			}
			if cursor != uint64(b.N+1)*uint64(len(f.frames)) || cursor != r.head {
				b.Fatal("pipeline cursor skipped input frames")
			}
			checkLiveBenchSamples(b, samples, f.want)
			checkLiveBenchMessages(b, messages, f.want)
			b.ReportMetric(float64(len(messages)), "messages/op")
			reportLiveBench(b, len(f.frames), len(f.want))
		})
	}
}

// Serial deliveries isolate per-client CPU/allocation scaling. This is not a
// concurrent socket or lock-contention benchmark.
func BenchmarkLiveFanout(b *testing.B) {
	f := newLiveBenchFixture(b, liveBenchWorkloads[1]) // dashboard subscription
	r := newLiveRing(liveScanMax)
	r.appendBuffer(f.raw)
	for _, clients := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("clients_%d", clients), func(b *testing.B) {
			buffers := make([][]liveFrame, clients)
			samples := make([][]liveSample, clients)
			messages := make([][][]byte, clients)
			for i := range clients {
				buffers[i] = make([]liveFrame, 0, v2LiveFrames)
				samples[i] = make([]liveSample, 0, len(f.want))
			}
			b.ReportAllocs()
			for b.Loop() {
				for i := range clients {
					frames, _, _, _ := r.read(0, buffers[i], f.sub.has)
					samples[i] = decodeLiveBenchFrames(f.sub, frames, samples[i])
					messages[i] = liveSampleMessages(samples[i])
				}
			}
			for i := range clients {
				checkLiveBenchSamples(b, samples[i], f.want)
				checkLiveBenchMessages(b, messages[i], f.want)
			}
			b.ReportMetric(float64(clients), "clients/op")
			reportLiveBench(b, clients*len(f.frames), clients*len(f.want))
		})
	}
}
