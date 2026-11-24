package main

import (
	"errors"
	"fmt"
)

// The store has no read path of its own any more: the protocol v2 readers read
// the video store and the live ring. These helpers let the store tests check
// what was written, by scanning the chunk that holds the message.

func (s *StreamStore) Read(id MessageID) (Message, bool, error) {
	s.mu.Lock()
	c := s.chunkForLocked(id)
	archived := c != nil && !c.plain()
	s.mu.Unlock()
	if c == nil {
		return Message{}, false, nil
	}
	if archived {
		return Message{}, false, fmt.Errorf("message %d is in %s, which is archived", id, c.file)
	}
	if c.missing {
		return Message{}, false, fmt.Errorf("message %d is in %s, which is not on disk", id, c.file)
	}
	var (
		msg   Message
		found bool
	)
	_, err := scanRecordFile(c.path, 0, c.bytes, scanBufferBytes, func(_ int64, rid MessageID, _ uint32, payload []byte) error {
		if rid == id {
			msg = Message{ID: rid, Payload: append([]byte(nil), payload...)}
			found = true
			return errStopScan
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopScan) {
		return Message{}, false, err
	}
	if !found && id >= c.firstID && id <= c.lastID {
		// The manifest says the chunk holds this message, and the scan did not find it.
		return Message{}, false, fmt.Errorf("message %d is in %s, but the chunk is damaged there", id, c.file)
	}
	return msg, found, nil
}

func (s *StreamStore) ReadOrWait(id MessageID) (Message, error) {
	for {
		s.mu.Lock()
		for id >= s.nextID && !s.closed {
			s.cond.Wait()
		}
		closed := s.closed
		s.mu.Unlock()
		if closed && id >= s.nextID {
			return Message{}, errors.New("stream store is closed")
		}
		msg, ok, err := s.Read(id)
		if err != nil || ok {
			return msg, err
		}
	}
}

func (s *StreamStore) StartIDForNewClient() MessageID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextID
}
