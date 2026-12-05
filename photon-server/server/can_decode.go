package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"server/dbc"
)

// canDecoder decodes the frames in ingested batches. appendLoop owns it, so
// only that goroutine touches the Decoder.
type canDecoder struct {
	dec       *dbc.Decoder
	catalog   *dbc.Catalog // the DBCs dec decodes with
	published dbc.Stats    // what decode has already added to canStats

	emit     func(id uint32, bus string, data []byte, tNS int64) // goodClock, bound once
	maxNS    int64                                               // latest frame time accepted in this buffer
	badClock uint64                                              // frames dropped for a bad car clock
	repaired uint64                                              // cut-short batches and stray bytes walked past

	// can0Bit is set when the DBC marks can0 messages with bit 12, as the
	// HighNoon 2026 DBC does; the decoder then puts the bit back on can0 frames.
	can0Bit bool

	// Frame rows go to session when it is not nil. defsSent is whether this
	// decoder's signal_def rows are queued.
	session  *frameSession
	layouts  map[uint32]*frameLayout
	defsSent bool

	// route, when set, picks the session of each frame by its time instead of
	// session (backfill -split-gap: a stored record can hold batches of several
	// drives), and flushAll flushes every session it has handed out.
	route    func(tNS int64) *frameSession
	flushAll func()
	routed   map[*frameSession]bool // routed sessions whose signal_def rows are queued
}

// newCANDecoder loads the DBCs in cfg. The Decoder's rows still go nowhere; its
// Stats count them. Frame rows go to session, when there is one.
func newCANDecoder(cfg CANConfig, session *frameSession) (*canDecoder, error) {
	catalog, err := dbc.Load(cfg.DBCDir, cfg.SampleRates)
	if err != nil {
		return nil, err
	}
	log.Printf("[photon-server] CAN decoding %d messages from %s", len(catalog.Messages), cfg.DBCDir)
	c := &canDecoder{dec: dbc.NewDecoder(catalog, newSOCSink(discardRows{})), catalog: catalog, session: session}
	if session != nil {
		c.layouts = buildLayouts(catalog)
	}
	for _, m := range catalog.Messages {
		if m.ID&canpExtended == 0 && m.ID&canpBus0Bit != 0 {
			c.can0Bit = true
			break
		}
	}
	c.emit = c.goodClock
	return c, nil
}

// startCANDecoder loads the DBCs when cfg.Decode is on. It returns nil, with a
// log line, when decoding is off or the DBCs do not load; ingest carries on
// either way.
func startCANDecoder(cfg CANConfig, session *frameSession) *canDecoder {
	if !cfg.Decode {
		return nil
	}
	can, err := newCANDecoder(cfg, session)
	if err != nil {
		log.Printf("[photon-server] CAN decoding off: %v", err)
		return nil
	}
	canStats.enabled.Store(true)
	return can
}

// decode handles one pool buffer of whole batches, then adds the new counts to
// canStats. They add up across decoders, so turning decoding off and on again
// keeps the totals.
func (c *canDecoder) decode(buf []byte) {
	c.decodeAt(buf, time.Now())
}

// decodeAt is decode with the server clock given as now. A frame stamped more
// than frameMaxFuture after now is a bad clock. Backfill passes the time a
// buffer was written, so replayed frames get the same check as live ones.
func (c *canDecoder) decodeAt(buf []byte, now time.Time) {
	c.maxNS = now.Add(frameMaxFuture).UnixNano()
	if n := walkCANP3(buf, c.emit); n > 0 {
		if c.repaired == 0 {
			log.Printf("[photon-server] CAN decode: repaired a cut-short batch or skipped stray bytes; the whole frames are kept (counted from here on)")
		}
		c.repaired += uint64(n)
	}
	if c.session != nil {
		c.session.flush()
	}
	if c.flushAll != nil {
		c.flushAll()
	}
	s, p := c.dec.Stats, c.published
	canStats.frames.Add(s.Frames - p.Frames)
	canStats.rows.Add(s.Rows - p.Rows)
	canStats.unknownID.Add(s.UnknownID - p.UnknownID)
	canStats.short.Add(s.Short - p.Short)
	canStats.unknownMux.Add(s.UnknownMux - p.UnknownMux)
	c.published = s
}

const (
	// frameMinValidNS (2020-01-01) drops frames sent before the car's clock
	// was set, which would otherwise be stored near 1970.
	frameMinValidNS = int64(1577836800) * 1_000_000_000
	// frameMaxFuture drops frames this far ahead of the server clock.
	frameMaxFuture = 60 * time.Second
)

// clockOK reports whether a frame's car timestamp tNS can be trusted: it is not
// from before the car's clock was set, and not after maxNS (the server clock
// plus frameMaxFuture, as the caller computed it).
func clockOK(tNS, maxNS int64) bool {
	return tNS >= frameMinValidNS && tNS <= maxNS
}

// goodClock decodes a frame unless its car timestamp is before the car's
// clock was set or too far in the future. The first bad one is logged.
func (c *canDecoder) goodClock(id uint32, bus string, data []byte, tNS int64) {
	if !clockOK(tNS, c.maxNS) {
		if c.badClock == 0 {
			log.Printf("[photon-server] CAN decode: skipping frames with a bad car clock (first at %s)",
				time.Unix(0, tNS).UTC().Format(time.RFC3339))
		}
		c.badClock++
		canStats.badClock.Add(1)
		return
	}
	// Look the frame up the way the live path does (LookupWire): a can0 frame
	// keeps its bit 12 when the DBC uses it (HighNoon 2026) and falls back to the
	// plain ID when the DBC defines the message without it (a 2027 spec), so the
	// rows and the live values always name the same message.
	wire := id
	if bus == "can0" {
		wire |= canpBus0Bit
	}
	if m := c.catalog.LookupWire(wire); m != nil {
		id = m.ID
	} else if c.can0Bit && bus == "can0" {
		id = wire
	}
	c.dec.Decode(id, bus, data, tNS)
	if c.route != nil {
		l := c.layouts[id]
		if l == nil {
			return
		}
		s := c.route(tNS)
		if s == nil {
			return
		}
		if !c.routed[s] {
			if c.routed == nil {
				c.routed = make(map[*frameSession]bool)
			}
			c.routed[s] = true
			s.appendSignalDefs(c.catalog, tNS/nsPerMs)
		}
		s.appendFrame(l, data, tNS)
		return
	}
	if c.session == nil {
		return
	}
	l := c.layouts[id]
	if l == nil {
		return
	}
	if !c.defsSent {
		c.defsSent = true
		c.session.appendSignalDefs(c.catalog, tNS/nsPerMs)
	}
	c.session.appendFrame(l, data, tNS)
}

// canSettings is the CAN configuration the running server uses. The observer
// changes it; appendLoop picks up each new decoder between buffers.
type canSettings struct {
	mu      sync.Mutex
	cfg     CANConfig
	session *frameSession    // frame rows for every decoder; nil when InfluxDB is off
	swap    chan *canDecoder // the next decoder for appendLoop; nil turns decoding off

	// onCatalog is told the catalog in use after each change: nil when decoding is off.
	onCatalog func(*dbc.Catalog)
}

// newCANSettings starts from cfg, the decoder startCANDecoder made and the
// session the frame rows go to. When the DBCs failed to load, decoding is
// reported as off.
func newCANSettings(cfg CANConfig, running *canDecoder, session *frameSession) *canSettings {
	cfg.Decode = running != nil
	return &canSettings{cfg: cfg, session: session, swap: make(chan *canDecoder, 1)}
}

// canChange is a request to change some CAN settings; nil fields stay as they are.
type canChange struct {
	Decode *bool   `json:"decode,omitempty"`
	DBCDir *string `json:"dbc_dir,omitempty"`
}

// current is a copy of the settings in use.
func (s *canSettings) current() CANConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// apply makes a change, or returns why it cannot without changing anything. A
// change that turns decoding on, or keeps it on, loads the DBCs first, so a bad
// folder never reaches appendLoop.
func (s *canSettings) apply(change canChange) (CANConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cfg
	if change.Decode != nil {
		next.Decode = *change.Decode
	}
	if change.DBCDir != nil {
		next.DBCDir = strings.TrimSpace(*change.DBCDir)
	}
	if next.Decode && next.DBCDir == "" {
		return s.cfg, fmt.Errorf("no DBC directory set")
	}

	var can *canDecoder
	if next.Decode {
		var err error
		if can, err = newCANDecoder(next, s.session); err != nil {
			return s.cfg, err
		}
	}
	// Replace a decoder appendLoop has not picked up yet; only the latest counts.
	select {
	case <-s.swap:
	default:
	}
	s.swap <- can
	s.cfg = next
	canStats.enabled.Store(next.Decode)
	log.Printf("[photon-server] CAN settings changed: decode=%v dbc_dir=%q", next.Decode, next.DBCDir)
	if s.onCatalog != nil {
		var cat *dbc.Catalog
		if can != nil {
			cat = can.catalog
		}
		s.onCatalog(cat)
	}
	return next, nil
}

// canStats is what the observer shows of decoding. appendLoop writes it after
// each buffer; the metadata writer reads it.
var canStats struct {
	enabled    atomic.Bool
	frames     atomic.Uint64
	rows       atomic.Uint64
	unknownID  atomic.Uint64
	short      atomic.Uint64
	unknownMux atomic.Uint64
	badClock   atomic.Uint64 // frames dropped for a bad car clock
}

const (
	canpRecordSize = 29     // can_id u32, dlc u8, data[8], dt u16[8]
	canpBus0Bit    = 0x1000 // set on standard IDs from can0 (and GPS); clear on can1
	canpExtended   = 0x80000000
)

// walkCANP3 calls emit for every frame in buf, a run of whole CANP v3 batches as
// canpReader submits them. This is the one part that knows the v3 record
// layout; the sender's next format replaces it.
//
// The v3 sender marks can0 by setting bit 12 of a standard ID, and sets bit 31
// on extended IDs, which say nothing of their bus. Each record's dt[0] is its
// age in milliseconds before the batch timestamp.
//
// canpReader submits whole batches, but stored records from before it cut short
// batches (the old sender sometimes ended a batch early and began the next one in
// its place) hold batches that end where another header starts, and the odd run of
// bytes that is no batch at all. A cut-short batch keeps the whole frames before
// the next header, and bytes that are not a header are skipped up to the next one,
// so one bad batch does not lose the rest of the buffer. It returns how many such
// repairs it made.
func walkCANP3(buf []byte, emit func(id uint32, bus string, data []byte, tNS int64)) (repairs int) {
	for len(buf) >= canpHeaderSize {
		n, err := batchLength(buf)
		if err != nil {
			// Not at a header: go on at the next one, if any.
			repairs++
			k := cutShortAt(buf)
			if k <= 0 {
				return repairs
			}
			buf = buf[k:]
			continue
		}
		end := min(n, len(buf))
		if cut := cutShortAt(buf[:end]); cut > 0 {
			// Cut short: another batch starts inside this one.
			repairs++
			end = cut
		} else if n > len(buf) {
			// The buffer ends inside the batch: keep its whole frames.
			repairs++
		}
		tsMS := binary.BigEndian.Uint64(buf[12:20])
		for rec := buf[canpHeaderSize:end]; len(rec) >= canpRecordSize; rec = rec[canpRecordSize:] {
			id := binary.BigEndian.Uint32(rec[0:4])
			dlc := min(int(rec[4]), 8)
			age := uint64(binary.BigEndian.Uint16(rec[13:15]))

			bus := "can1"
			switch {
			case id&canpExtended != 0:
				bus = "can"
			case id&canpBus0Bit != 0:
				bus = "can0"
				id &^= canpBus0Bit
			}
			t := tsMS
			if age <= t {
				t -= age
			}
			emit(id, bus, rec[5:5+dlc], int64(t)*1_000_000)
		}
		buf = buf[end:]
	}
	return repairs
}

type discardRows struct{}

func (discardRows) Row(string, string, int64, []string, []float64) {}
func (discardRows) Raw(string, uint32, []byte, int64, string)      {}
