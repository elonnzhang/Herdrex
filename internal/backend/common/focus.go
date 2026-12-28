package common

import (
	"context"
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// focusMoving lists the calls that can move focus. Register records the
// caller's focus before and after each, for focus_history.reverse.
var focusMoving = map[string]bool{
	"session.focus_block":           true,
	"session.focus_window":          true,
	"session.focus_direction":       true,
	"session.focus_next_pane":       true,
	"session.focus_previous_pane":   true,
	"session.focus_next_window":     true,
	"session.focus_previous_window": true,
	"session.new_split":             true,
	"session.open_items":            true,
	"session.new_window":            true,
	"session.new_layer":             true,
	"session.set_layer_state":       true,
	"session.swap_blocks":           true,
	"session.move_block":            true,
	"session.zoom_block":            true,
	"session.close_window":          true,
	"session.close_layer":           true,
	"block.close":                   true,
	"session.transfer_window":       true,
}

// trackFocus wraps the handler of a focus-moving call. It needs a registered
// Common; a backend without one records no history.
func trackFocus(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		var p struct {
			SessionID   string `json:"session_id"`
			ToSessionID string `json:"to_session_id"`
		}
		if json.Unmarshal(raw, &p) != nil || p.SessionID == "" {
			return h(ctx, c, raw)
		}
		if at, err := cm.focusIn(ctx, c, p.SessionID); err == nil && at.BlockID != "" {
			cm.Srv.RecordFocus(c, at)
		}
		res, err := h(ctx, c, raw)
		if err == nil {
			cm.setClientSession(c.ID, p.SessionID)
			if at, err := cm.focusIn(ctx, c, p.SessionID); err == nil && at.BlockID != "" {
				cm.Srv.RecordFocus(c, at)
			}
			// A window moved to another session takes focus there too.
			if p.ToSessionID != "" && p.ToSessionID != p.SessionID {
				if at, err := cm.focusIn(ctx, c, p.ToSessionID); err == nil && at.BlockID != "" {
					cm.Srv.RecordFocus(c, at)
				}
			}
		}
		return res, err
	}
}

// trackTransfer wraps session.transfer_window: the blocks of the window it
// moved are in to_session_id now, where only its clients may own them.
func trackTransfer(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		res, err := h(ctx, c, raw)
		var p struct {
			ToSessionID string `json:"to_session_id"`
		}
		if err == nil && json.Unmarshal(raw, &p) == nil {
			cm.adoptBlocks(ctx, c, p.ToSessionID)
		}
		return res, err
	}
}

// trackBootstrap wraps session.bootstrap, which attaches as session.attach
// does: focus_history.reverse looks first in the session it selected, else
// the last one it attached.
func trackBootstrap(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		res, err := h(ctx, c, raw)
		r, ok := res.(*api.SessionBootstrapResult)
		if err != nil || !ok || r == nil {
			return res, err
		}
		sid := ""
		if r.SelectedSession != nil {
			sid = r.SelectedSession.Session.SessionID
		} else if n := len(r.AttachedSessions); n > 0 {
			sid = r.AttachedSessions[n-1].Session.SessionID
		}
		cm.setClientSession(c.ID, sid)
		return res, err
	}
}

// trackCreate wraps session.create: the new session is where the caller's
// focus is, and its first focus starts the caller's history there.
func trackCreate(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		res, err := h(ctx, c, raw)
		r, ok := res.(*api.SessionCreateResult)
		if err != nil || !ok || r == nil || r.SessionID == "" {
			return res, err
		}
		cm.setClientSession(c.ID, r.SessionID)
		if at, err := cm.focusIn(ctx, c, r.SessionID); err == nil && at.BlockID != "" {
			cm.Srv.RecordFocus(c, at)
		}
		return res, err
	}
}

// trackAttach wraps session.attach: the session a client attached to is
// where focus_history.reverse looks first until it moves focus elsewhere.
func trackAttach(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		res, err := h(ctx, c, raw)
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err == nil && json.Unmarshal(raw, &p) == nil {
			cm.setClientSession(c.ID, p.SessionID)
		}
		return res, err
	}
}

func commonOf(b server.Backend) *Common {
	if x, ok := b.(interface{ common() *Common }); ok {
		return x.common()
	}
	return nil
}

func (c *Common) common() *Common { return c }

func (c *Common) setClientSession(clientID, sid string) {
	if clientID == "" || sid == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clientSession == nil {
		c.clientSession = map[string]string{}
	}
	c.clientSession[clientID] = sid
}

// FocusPlacer is implemented by a backend that finds where focus is in a
// session for less than a view costs. FocusPlace must agree with the view's
// active_window_id and that window's focused_block_id.
type FocusPlacer interface {
	FocusPlace(ctx context.Context, sessionID string) (server.Place, error)
}

// focusIn is where focus is in a session: its active window and that
// window's focused block, from the implementation's FocusPlace or its view.
func (c *Common) focusIn(ctx context.Context, caller *server.Client, sid string) (server.Place, error) {
	if f, ok := c.Self.(FocusPlacer); ok {
		return f.FocusPlace(ctx, sid)
	}
	v, err := c.Self.SessionView(ctx, caller, &api.SessionViewParams{SessionID: sid})
	if err != nil {
		return server.Place{}, err
	}
	return placeIn(v, sid), nil
}

func placeIn(v *api.View, sid string) server.Place {
	at := server.Place{SessionID: sid}
	if v == nil || v.ActiveWindowID == nil {
		return at
	}
	at.WindowID = *v.ActiveWindowID
	for _, w := range v.Windows {
		if w.WindowID != nil && *w.WindowID == at.WindowID && w.FocusedBlockID != nil {
			at.BlockID = *w.FocusedBlockID
		}
	}
	return at
}

// ServerFocusHistoryReverse is the revision 68 name of FocusHistoryReverse.
func (c *Common) ServerFocusHistoryReverse(ctx context.Context, caller *server.Client, p *api.ServerFocusHistoryReverseParams) (*api.ServerFocusHistoryReverseResult, error) {
	return c.FocusHistoryReverse(ctx, caller, p)
}

// FocusHistoryReverse steps back to the newest place in the caller's history
// that the filters allow, other than where focus is, and focuses it through
// the implementation's session.focus_block, which must also activate the
// block's window.
func (c *Common) FocusHistoryReverse(ctx context.Context, caller *server.Client, p *api.FocusHistoryReverseParams) (*api.FocusHistoryReverseResult, error) {
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	f := server.PlaceFilter{
		SessionID: str(p.SessionID), NotSessionID: str(p.NotSessionID),
		WindowID: str(p.WindowID), NotWindowID: str(p.NotWindowID),
	}
	if f.SessionID != "" && !caller.Attached(f.SessionID) {
		return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	cursor := 0
	if p.Cursor != nil {
		if *p.Cursor < 0 {
			return nil, badRequest("cursor must not be negative")
		}
		cursor = int(*p.Cursor)
	}

	// Where focus is now for the caller: its last active session, else the
	// filtered session, else the first attached one.
	c.mu.Lock()
	candidates := []string{c.clientSession[caller.ID], f.SessionID}
	c.mu.Unlock()
	if sessions, err := c.Self.SessionList(ctx, caller); err == nil {
		for _, s := range sessions.Sessions {
			if caller.Attached(s.SessionID) {
				candidates = append(candidates, s.SessionID)
			}
		}
	}
	var current server.Place
	for _, sid := range candidates {
		if sid == "" {
			continue
		}
		if at, err := c.focusIn(ctx, caller, sid); err == nil && at.BlockID != "" {
			current = at
			break
		}
	}
	// A caller attached nowhere, such as the CLI, is where its newest
	// history entry, or its principal's, says: focus now in that session.
	if current.BlockID == "" {
		if last, _, ok := c.Srv.ReverseFocus(caller, server.Place{}, server.PlaceFilter{}, 0, func(server.Place) bool { return true }); ok {
			if at, err := c.focusIn(ctx, caller, last.SessionID); err == nil && at.BlockID != "" {
				current = at
			}
		}
	}

	// ReverseFocus calls exists under its history lock, so exists reads
	// only views fetched beforehand. A session it has no view of yet counts
	// as missing; the search runs again once that view is fetched.
	views := map[string]*api.View{}
	var (
		at, missing server.Place
		next        int
		ok          bool
	)
	for {
		missing = server.Place{}
		at, next, ok = c.Srv.ReverseFocus(caller, current, f, cursor, func(at server.Place) bool {
			v, seen := views[at.SessionID]
			if !seen {
				if missing.SessionID == "" {
					missing = at
				}
				return false
			}
			return v != nil && hasBlock(v, at.WindowID, at.BlockID)
		})
		if missing.SessionID == "" {
			break
		}
		v, _ := c.Self.SessionView(ctx, caller, &api.SessionViewParams{SessionID: missing.SessionID})
		views[missing.SessionID] = v
	}
	if !ok {
		return &api.FocusHistoryReverseResult{}, nil
	}
	if _, err := c.Self.SessionFocusBlock(ctx, caller, &api.SessionFocusBlockParams{SessionID: at.SessionID, BlockID: &at.BlockID}); err != nil {
		return nil, err
	}
	c.setClientSession(caller.ID, at.SessionID)
	c.Srv.RecordReverseFocus(caller, at)
	res := &api.FocusHistoryReverseResult{Reversed: true, SessionID: &at.SessionID, WindowID: &at.WindowID, BlockID: &at.BlockID}
	if next != 0 {
		n := int64(next)
		res.Cursor = &n
	}
	return res, nil
}

// hasBlock reports whether a view holds the block in the window, or in any
// window when windowID is empty.
func hasBlock(v *api.View, windowID, blockID string) bool {
	for _, w := range v.Windows {
		if windowID != "" && (w.WindowID == nil || *w.WindowID != windowID) {
			continue
		}
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID != nil && *b.BlockID == blockID {
					return true
				}
			}
		}
	}
	return false
}

// blocksOf lists the blocks in a view.
func blocksOf(v *api.View) []string {
	var out []string
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID != nil {
					out = append(out, *b.BlockID)
				}
			}
		}
	}
	return out
}
