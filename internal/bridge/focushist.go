package bridge

import (
	"context"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Focus history (focus_history.reverse, revision 19). pkg/rex/server keeps
// each caller's places; the bridge records the place before and after every
// call of that caller that can move focus, and moves Herdr's focus back.

// focusMoving are the methods whose calls record focus history.
var focusMoving = map[string]bool{
	"session.focus_block": true, "session.focus_window": true, "session.focus_direction": true,
	"session.focus_next_pane": true, "session.focus_previous_pane": true,
	"session.focus_next_window": true, "session.focus_previous_window": true,
	"session.new_split": true, "session.new_window": true, "session.new_layer": true,
	"session.set_layer_state": true, "session.swap_blocks": true, "session.move_block": true,
	"session.zoom_block": true, "block.close": true, "session.close_window": true, "session.close_layer": true,
}

func (b *Bridge) setClientWS(clientID, ws string) {
	if clientID == "" || ws == "" {
		return
	}
	b.mu.Lock()
	b.clientWS[clientID] = ws
	b.mu.Unlock()
}

func (b *Bridge) clientWorkspace(clientID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clientWS[clientID]
}

func (b *Bridge) clearClientWS(clientID, ws string) {
	if clientID == "" || ws == "" {
		return
	}
	b.mu.Lock()
	if b.clientWS[clientID] == ws {
		delete(b.clientWS, clientID)
	}
	b.mu.Unlock()
}

func (b *Bridge) recordClientAttach(ctx context.Context, c *rexsvr.Client, sid string) {
	if c == nil {
		return
	}
	ws, err := b.herdrID(sid, "session")
	if err != nil {
		return
	}
	b.setClientWS(c.ID, ws)
}

func (b *Bridge) recordClientWorkspace(ctx context.Context, c *rexsvr.Client, ws string) {
	if c == nil || ws == "" {
		return
	}
	b.setClientWS(c.ID, ws)
	if at, ok := b.focusPlace(ctx, ws); ok {
		b.srv.RecordFocus(c, at)
	}
}

// trackFocus records the session's focus around h.
func trackFocus(h handler) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		ws, err := b.herdrID(p.str("session_id"), "session")
		if err != nil {
			return h(ctx, b, c, p)
		}
		if at, ok := b.focusPlace(ctx, ws); ok {
			b.srv.RecordFocus(c, at)
		}
		res, err := h(ctx, b, c, p)
		if err == nil {
			b.setClientWS(c.ID, ws)
			if at, ok := b.focusPlace(ctx, ws); ok {
				b.srv.RecordFocus(c, at)
			}
		}
		return res, err
	}
}

// focusPlace is where focus is in workspace ws: its active tab and that
// tab's focused pane, from the cached snapshot. Callers that changed Herdr
// have settled, so the cache already holds the change.
func (b *Bridge) focusPlace(ctx context.Context, ws string) (rexsvr.Place, bool) {
	s, err := b.current(ctx)
	if err != nil {
		return rexsvr.Place{}, false
	}
	return b.placeIn(s, ws)
}

func (b *Bridge) placeIn(s *jsonapi.Snapshot, ws string) (rexsvr.Place, bool) {
	for _, w := range s.Workspaces {
		if w.ID != ws || w.ActiveTabID == "" {
			continue
		}
		for _, l := range s.Layouts {
			if l.TabID == w.ActiveTabID && l.FocusedPaneID != "" {
				return rexsvr.Place{
					SessionID: b.IDs.Rex("session", ws),
					WindowID:  b.IDs.Rex("window", w.ActiveTabID),
					BlockID:   b.IDs.Rex("block", l.FocusedPaneID),
				}, true
			}
		}
	}
	return rexsvr.Place{}, false
}

// hFocusHistory steps back to the newest place in the caller's history that
// the filters allow, other than where focus is, and focuses it. The place it
// goes to becomes the newest, so two calls without cursor go back and forth,
// as on the real server.
func hFocusHistory(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	f := rexsvr.PlaceFilter{
		SessionID: p.str("session_id"), NotSessionID: p.str("not_session_id"),
		WindowID: p.str("window_id"), NotWindowID: p.str("not_window_id"),
	}
	if f.SessionID != "" {
		if _, err := b.herdrID(f.SessionID, "session"); err != nil {
			return nil, err
		}
		if !c.Attached(f.SessionID) {
			return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
		}
	}
	s, err := b.fresh(ctx)
	if err != nil {
		return nil, err
	}
	// Where focus is now for this client: its last active session, else the
	// filtered/attached session, falling back to Herdr's focused workspace.
	var current rexsvr.Place
	var haveCurrent bool
	if ws := b.clientWorkspace(c.ID); ws != "" && workspace(s, ws) != nil {
		current, haveCurrent = b.placeIn(s, ws)
	}
	if !haveCurrent && f.SessionID != "" {
		if ws, err := b.herdrID(f.SessionID, "session"); err == nil {
			current, haveCurrent = b.placeIn(s, ws)
		}
	}
	if !haveCurrent {
		for _, w := range s.Workspaces {
			if c.Attached(b.IDs.Rex("session", w.ID)) {
				current, haveCurrent = b.placeIn(s, w.ID)
				if haveCurrent {
					break
				}
			}
		}
	}
	if !haveCurrent {
		for _, w := range s.Workspaces {
			if w.Focused {
				current, _ = b.placeIn(s, w.ID)
			}
		}
	}
	exists := func(at rexsvr.Place) bool {
		pane, ok1 := b.IDs.Herdr(at.BlockID)
		tab, ok2 := b.IDs.Herdr(at.WindowID)
		ws, ok3 := b.IDs.Herdr(at.SessionID)
		if !ok1 || !ok2 || !ok3 {
			return false
		}
		for _, x := range s.Panes {
			if x.ID == pane {
				return x.TabID == tab && x.WorkspaceID == ws
			}
		}
		return false
	}
	at, cursor, ok := b.srv.ReverseFocus(c, current, f, int(p.num("cursor")), exists)
	if !ok {
		return reversed{}, nil
	}
	pane, _ := b.IDs.Herdr(at.BlockID)
	tab, _ := b.IDs.Herdr(at.WindowID)
	ws, _ := b.IDs.Herdr(at.SessionID)
	l, err := b.H.Layout(ctx, tab)
	if err != nil {
		return nil, err
	}
	if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": tab}, nil); err != nil {
		return nil, err
	}
	if err := b.focusPaneWithZoom(ctx, tab, pane, l); err != nil {
		return nil, err
	}
	if fl, isFl := b.floatOf(tab, pane); isFl {
		if fl.Minimized {
			b.setMinimized(tab, fl.LayerID, false)
		}
		b.raise(tab, fl.LayerID)
	}
	b.settle(ctx, ws)
	b.setClientWS(c.ID, ws)
	b.srv.RecordReverseFocus(c, at)
	return reversed{true, cursor, at.SessionID, at.WindowID, at.BlockID}, nil
}

// reversed is the focus_history.reverse result, in the real server's field
// order.
type reversed struct {
	Reversed  bool   `json:"reversed"`
	Cursor    int    `json:"cursor,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
}

// hUndoClose answers client.undo_close. Herdr closes panes, tabs and
// workspaces for good, so the bridge never holds a close to undo, whatever
// undoable said; the real server answers the same when nothing is left.
func hUndoClose(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if _, ok := p["client_id"]; ok {
		return nil, rex.NewError(rex.CodeBadRequest, "client.undo_close acts on the calling client; leave out client_id", 400)
	}
	return nil, rex.NewError(rex.CodeNotFound, "nothing to undo", 404)
}

// hTransferWindow answers session.transfer_window. Herdr can move a pane to
// another workspace, but not a tab with its layout, so the bridge refuses.
func hTransferWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("session_id") != "" && p.str("session_id") == p.str("to_session_id") {
		return nil, rex.NewError(rex.CodeBadRequest, "to_session_id must differ from session_id", 400)
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdr cannot move a tab to another workspace", 400)
}
