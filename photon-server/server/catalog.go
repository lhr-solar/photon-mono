package main

import (
	"encoding/json"
	"log"
	"slices"

	"server/dbc"
)

// catalogMsg is the catalog control message of the client protocol. It is for display
// only: the client never decodes with it.
type catalogMsg struct {
	Type     string             `json:"type"`
	SHA      string             `json:"sha"`
	Buses    []string           `json:"buses"`
	Messages []catalogMessage `json:"messages"`
}

type catalogMessage struct {
	ID      uint32            `json:"id"`
	Name    string            `json:"name"`
	Bus     int               `json:"bus"`
	Signals []catalogSignal `json:"signals"`
}

type catalogSignal struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Unit     string  `json:"unit"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
	Integer  bool    `json:"integer"`
	Mux      int16   `json:"mux"`
	PeriodMS float64 `json:"period_ms"`
}

// catalogJSON encodes c as the catalog message. Messages and their signals keep
// the order of c, and a signal's index counts over all of them, so the index is
// the signal's position in the catalog. A message's bus is its index in buses. A
// signal's range is the DBC's; one that is not a finite number is sent as 0 to 0,
// with a log line. integer says the scaled value is always a whole number. It
// returns nil, after logging why, when c cannot be encoded.
func catalogJSON(c *dbc.Catalog) []byte {
	msg := catalogMsg{
		Type:     "catalog",
		SHA:      c.SHA,
		Buses:    append([]string{}, c.Buses...),
		Messages: make([]catalogMessage, 0, len(c.Messages)),
	}
	index := 0
	rangeLogged := false
	for _, m := range c.Messages {
		cm := catalogMessage{
			ID:      m.ID,
			Name:    m.Name,
			Bus:     busIndex(c.Buses, m.Bus),
			Signals: make([]catalogSignal, 0, len(m.Signals)),
		}
		for i := range m.Signals {
			sig := &m.Signals[i]
			lo, hi := sig.Min, sig.Max
			if !finite(lo) || !finite(hi) {
				if !rangeLogged {
					log.Printf("[photon-server] catalog %s: %s.%s has a range that is not a number; sent as 0 to 0", c.SHA, m.Name, sig.Name)
					rangeLogged = true
				}
				lo, hi = 0, 0
			}
			cm.Signals = append(cm.Signals, catalogSignal{
				Index:    index,
				Name:     sig.Name,
				Unit:     sig.Unit,
				Min:      lo,
				Max:      hi,
				Integer:  sig.Kind == dbc.Integer && sig.Factor == 1 && sig.Offset == 0,
				Mux:      sig.Mux,
				PeriodMS: signalPeriodMS(m, i),
			})
			index++
		}
		msg.Messages = append(msg.Messages, cm)
	}
	out, err := json.Marshal(msg)
	if err != nil {
		log.Printf("[photon-server] catalog %s not encoded: %v", c.SHA, err)
		return nil
	}
	return out
}

// signalPeriodMS is how often signal i of m is sampled, in ms: the period of its
// sample group when it is in one, else the message's cycle time. A group's period
// is the time between its samples, not the frame's, so a group with no known rate
// gives 0 even when the message has a cycle time. 0 also means the cycle time is
// unknown.
func signalPeriodMS(m *dbc.Message, i int) float64 {
	for _, g := range m.Groups {
		if slices.Contains(g.Signals, i) {
			return float64(g.PeriodNS) / 1e6
		}
	}
	return float64(m.CycleMS)
}

// catalogSignals lists the signals of c in catalog index order: the order
// catalogJSON gives them, so position i is the signal whose index is i.
func catalogSignals(c *dbc.Catalog) []tileSignal {
	var out []tileSignal
	for _, m := range c.Messages {
		for i := range m.Signals {
			out = append(out, tileSignal{msg: m, sig: &m.Signals[i]})
		}
	}
	return out
}

// busIndex is the position of bus in buses, or -1 when it is not there.
func busIndex(buses []string, bus string) int {
	for i, b := range buses {
		if b == bus {
			return i
		}
	}
	return -1
}
