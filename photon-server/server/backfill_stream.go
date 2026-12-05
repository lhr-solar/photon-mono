package main

import (
	"bytes"
	"encoding/binary"
	"time"
)

// backfillStream joins historical TCP reads before decoding. Old VSD1 payloads
// are arbitrary read chunks, so even a header or one CAN packet can span them.
// It retains at most one incomplete CANP batch (the count is a uint16).
type backfillStream struct {
	buf      []byte
	now      time.Time
	emit     func([]byte, time.Time)
	repaired uint64
}

func (s *backfillStream) feed(payload []byte, now time.Time) {
	s.now = now
	s.buf = append(s.buf, payload...)
	s.drain(false)
}

func (s *backfillStream) finish() { s.drain(true) }

func (s *backfillStream) drain(final bool) {
	p := 0
	for len(s.buf)-p >= canpHeaderSize {
		b := s.buf[p:]
		n, err := batchLength(b)
		if err != nil {
			// Preserve a possible magic split across the next storage record.
			k := bytes.Index(b[1:], canpMagicBytes)
			if k < 0 {
				if final {
					p = len(s.buf)
				} else {
					p = max(p, len(s.buf)-len(canpMagicBytes)+1)
				}
				s.repaired++
				break
			}
			p += k + 1
			s.repaired++
			continue
		}
		end := min(n, len(b))
		cut, wait := replayCutoff(b, end, final)
		if wait {
			break
		}
		if cut > 0 {
			end = cut
			s.repaired++
		} else if n > len(b) {
			if !final {
				break
			}
			s.repaired++
		}
		// Keep complete, structurally valid packets of a genuinely cut batch.
		// Fix its count so the normal decoder never sees a storage fragment.
		frames := 0
		for k := canpHeaderSize; k+canpFrameSize <= end; k += canpFrameSize {
			if b[k+4] > 8 {
				s.repaired++
				continue
			}
			copy(b[canpHeaderSize+frames*canpFrameSize:], b[k:k+canpFrameSize])
			frames++
		}
		if frames > 0 {
			binary.BigEndian.PutUint16(b[6:8], uint16(frames))
			s.emit(b[:canpHeaderSize+frames*canpFrameSize], s.now)
		}
		p += end
	}
	if final {
		s.buf = s.buf[:0]
	} else if p > 0 {
		copy(s.buf, s.buf[p:])
		s.buf = s.buf[:len(s.buf)-p]
	}
}

// Unlike the live resynchronizer, a replay can wait for the complete next
// header. A CAN data field ending in the magic alone is not a new batch.
func replayCutoff(b []byte, end int, final bool) (cut int, wait bool) {
	for k := 1; k < end; {
		i := bytes.Index(b[k:end], canpMagicBytes)
		if i < 0 {
			return 0, false
		}
		k += i
		if len(b)-k < canpHeaderSize {
			return 0, !final
		}
		if _, err := batchLength(b[k:]); err == nil {
			return k, false
		}
		k++
	}
	return 0, false
}
