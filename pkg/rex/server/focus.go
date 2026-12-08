package server

import "sync"

// Place is where focus was: a block in a window of a session.
type Place struct{ SessionID, WindowID, BlockID string }

// PlaceFilter limits the places focus_history.reverse may go back to. Empty
// fields allow any.
type PlaceFilter struct {
	SessionID, NotSessionID, WindowID, NotWindowID string
}

func (f PlaceFilter) allows(p Place) bool {
	return (f.SessionID == "" || p.SessionID == f.SessionID) && p.SessionID != f.NotSessionID &&
		(f.WindowID == "" || p.WindowID == f.WindowID) && p.WindowID != f.NotWindowID
}

type focusEntry struct {
	n     int
	place Place
}

// maxFocusEntries bounds each caller's history.
const maxFocusEntries = 256

// focusHistory is each principal's focus changes, numbered from one counter
// for the whole server, as the real server's cursors are.
type focusHistory struct {
	mu      sync.Mutex
	n       int
	entries map[string][]focusEntry
}

// RecordFocus notes that c moved focus to p. Recording the place focus is
// already at adds nothing.
func (s *Server) RecordFocus(c *Client, p Place) {
	h := &s.focus
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string][]focusEntry{}
	}
	k := principalKey(c.principal)
	es := h.entries[k]
	if len(es) > 0 && es[len(es)-1].place == p {
		return
	}
	h.n++
	es = append(es, focusEntry{h.n, p})
	if len(es) > maxFocusEntries {
		es = es[len(es)-maxFocusEntries:]
	}
	h.entries[k] = es
}

// ReverseFocus finds where focus_history.reverse goes: the newest entry of
// c's principal older than cursor (or than now, when cursor is 0) that the
// filter allows and that is not current, the place focus is at. ok is false
// when there is none. The caller moves focus there and records it.
func (s *Server) ReverseFocus(c *Client, current Place, f PlaceFilter, cursor int, exists func(Place) bool) (Place, int, bool) {
	h := &s.focus
	h.mu.Lock()
	defer h.mu.Unlock()
	es := h.entries[principalKey(c.principal)]
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		if cursor > 0 && e.n >= cursor {
			continue
		}
		if e.place != current && f.allows(e.place) && exists(e.place) {
			return e.place, e.n, true
		}
	}
	return Place{}, 0, false
}
