package server

import (
	"slices"
	"sync"
)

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

const (
	// maxFocusEntries bounds each client's history.
	maxFocusEntries = 256
	// maxFocusClients bounds how many clients' histories are kept.
	maxFocusClients = 256
)

// focusHistory is each client's focus changes, numbered from one counter
// for the whole server, as the real server's cursors are.
type focusHistory struct {
	mu      sync.Mutex
	n       int
	entries map[string][]focusEntry
	order   []string
}

func focusPrincipalKey(c *Client) string {
	if c == nil || len(c.principal) == 0 {
		return ""
	}
	return "principal:" + principalKey(c.principal)
}

func (h *focusHistory) touchLocked(k string) {
	if i := slices.Index(h.order, k); i >= 0 {
		h.order = append(h.order[:i], h.order[i+1:]...)
	}
	h.order = append(h.order, k)
	for len(h.order) > maxFocusClients {
		old := h.order[0]
		h.order = h.order[1:]
		delete(h.entries, old)
	}
}

// RecordFocus notes that c moved focus to p. Recording the place focus is
// already at adds nothing.
func (s *Server) RecordFocus(c *Client, p Place) {
	if c == nil {
		return
	}
	ck := c.ID
	pk := focusPrincipalKey(c)
	if ck == "" && pk == "" {
		return
	}
	h := &s.focus
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string][]focusEntry{}
	}
	addClient := false
	if ck != "" {
		h.touchLocked(ck)
		es := h.entries[ck]
		addClient = len(es) == 0 || es[len(es)-1].place != p
	}
	addPrincipal := false
	if pk != "" {
		h.touchLocked(pk)
		es := h.entries[pk]
		addPrincipal = len(es) == 0 || es[len(es)-1].place != p
	}
	if !addClient && !addPrincipal {
		return
	}
	h.n++
	entry := focusEntry{h.n, p}
	if addClient {
		es := append(h.entries[ck], entry)
		if len(es) > maxFocusEntries {
			es = es[len(es)-maxFocusEntries:]
		}
		h.entries[ck] = es
	}
	if addPrincipal {
		es := append(h.entries[pk], entry)
		if len(es) > maxFocusEntries {
			es = es[len(es)-maxFocusEntries:]
		}
		h.entries[pk] = es
	}
}

// RecordReverseFocus records the destination of focus_history.reverse. When c
// has not built its own per-client history yet (so ReverseFocus fell back to
// its principal's history), it updates only the principal stream so subsequent
// cursor-based steps continue walking that history instead of seeding a
// one-entry client history that masks it.
func (s *Server) RecordReverseFocus(c *Client, p Place) {
	if c == nil {
		return
	}
	ck := c.ID
	pk := focusPrincipalKey(c)
	if ck == "" && pk == "" {
		return
	}
	h := &s.focus
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string][]focusEntry{}
	}
	addClient := false
	if ck != "" && len(h.entries[ck]) > 0 {
		h.touchLocked(ck)
		es := h.entries[ck]
		addClient = es[len(es)-1].place != p
	}
	addPrincipal := false
	if pk != "" {
		h.touchLocked(pk)
		es := h.entries[pk]
		addPrincipal = len(es) == 0 || es[len(es)-1].place != p
	}
	if !addClient && !addPrincipal {
		return
	}
	h.n++
	entry := focusEntry{h.n, p}
	if addClient {
		es := append(h.entries[ck], entry)
		if len(es) > maxFocusEntries {
			es = es[len(es)-maxFocusEntries:]
		}
		h.entries[ck] = es
	}
	if addPrincipal {
		es := append(h.entries[pk], entry)
		if len(es) > maxFocusEntries {
			es = es[len(es)-maxFocusEntries:]
		}
		h.entries[pk] = es
	}
}

// ReverseFocus finds where focus_history.reverse goes: the newest entry of
// c older than cursor (or than now, when cursor is 0) that the filter allows
// and that is not current, the place focus is at. ok is false when there is
// none. The caller moves focus there and records it.
func (s *Server) ReverseFocus(c *Client, current Place, f PlaceFilter, cursor int, exists func(Place) bool) (Place, int, bool) {
	if c == nil {
		return Place{}, 0, false
	}
	h := &s.focus
	h.mu.Lock()
	defer h.mu.Unlock()
	var es []focusEntry
	if c.ID != "" {
		es = h.entries[c.ID]
	}
	if len(es) == 0 {
		if pk := focusPrincipalKey(c); pk != "" {
			es = h.entries[pk]
		}
	}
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
