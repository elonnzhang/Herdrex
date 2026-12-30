package herdr

import (
	"context"
	"errors"
	"maps"
	"os"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Version is reported as server.version rex_version.
const Version = "herdrex/0.1"

// herdrID resolves a Rex id to a Herdr id.
func (b *Backend) herdrID(rexID, kind string) (string, error) {
	if h, ok := b.IDs.Native(rexID); ok && b.IDs.Rex(kind, h) == rexID {
		return h, nil
	}
	code := "not_found"
	if kind == "session" {
		code = "session_not_found"
	}
	return "", rex.NewError(code, "unknown "+kind+" "+rexID, 404)
}

// fresh reloads the snapshot and registers every id in it.
func (b *Backend) fresh(ctx context.Context) (*jsonapi.Snapshot, error) {
	s, err := b.H.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	b.registerIDs(s)
	return s, nil
}

func (b *Backend) status() *backend.ServerStatusResult {
	n := b.track.Sessions()
	rev, minRev := int64(rex.APIRevision), int64(rex.APIMinRevision)
	return &backend.ServerStatusResult{
		PID:            int64(os.Getpid()),
		InstanceID:     b.InstanceID(),
		HostID:         &b.IDs.HostID,
		StartedAt:      b.epoch.UTC().Format(time.RFC3339),
		SessionCount:   int64(n),
		APIRevision:    &rev,
		APIMinRevision: &minRev,
		Tailscale:      &backend.Tailscale{State: "disabled"},
		Config:         backend.ServerStatusResultConfig{Generation: b.ConfigGeneration()},
		Listeners:      b.Listeners,
	}
}

func (b *Backend) sessions(ctx context.Context) ([]backend.SessionInfo, error) {
	s, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	out := []backend.SessionInfo{}
	for _, w := range s.Workspaces {
		out = append(out, backend.SessionInfo{SessionID: b.IDs.Rex("session", w.ID), Label: w.Label})
	}
	return out, nil
}

func (b *Backend) view(ctx context.Context, sessionID string) (*backend.View, error) {
	wid, err := b.herdrID(sessionID, "session")
	if err != nil {
		return nil, err
	}
	watching := b.watching.Load()
	s, err := b.currentIndex(ctx)
	if err != nil {
		return nil, err
	}
	if watching && s.byID[wid] == nil {
		if err := b.Refresh(ctx); err != nil {
			return nil, err
		}
		s = b.indexed()
	}
	ws := s.byID[wid]
	if ws == nil {
		return nil, rex.NewError("session_not_found", "unknown session "+sessionID, 404)
	}
	// The snapshot may be the last refresh's, and Herdr may have closed a
	// tab or changed its panes since; the next refresh reports that.
	trees := map[string]*jsonapi.LayoutNode{}
	for _, t := range ws.tabs {
		l, err := b.H.Layout(ctx, t.ID)
		if he := (*jsonapi.Error)(nil); errors.As(err, &he) && he.Code == "layout_not_found" {
			continue
		}
		if err != nil {
			return nil, err
		}
		trees[t.ID] = l
	}
	b.mu.Lock()
	session := b.sessionLocked(s, ws, trees)
	b.mu.Unlock()
	v, _ := b.track.View(backend.NewModel([]backend.ModelSession{session}), sessionID)
	if v.Revision == 0 { // before the refresh that tells Rex of the workspace
		v.Revision = b.track.NextRev()
	}
	return &v, nil
}

// FocusPlace reads from the snapshot alone what the view gives as the active
// window and its focused block, without the view's layout.export per window.
func (b *Backend) FocusPlace(ctx context.Context, sessionID string) (rexsvr.Place, error) {
	wid, err := b.herdrID(sessionID, "session")
	if err != nil {
		return rexsvr.Place{}, err
	}
	s, err := b.current(ctx)
	if err != nil {
		return rexsvr.Place{}, err
	}
	ws := workspace(s, wid)
	if ws == nil {
		return rexsvr.Place{}, rex.NewError("session_not_found", "unknown session "+sessionID, 404)
	}
	at := rexsvr.Place{SessionID: sessionID}
	tab, pane := focusOf(s, ws)
	if tab != "" {
		at.WindowID = b.IDs.Rex("window", tab)
	}
	if pane != "" {
		at.BlockID = b.IDs.Rex("block", pane)
	}
	return at, nil
}

// focusOf is the workspace's active tab, when the snapshot holds it in the
// workspace, and that tab's focused pane, when it is one of the tab's.
func focusOf(s *jsonapi.Snapshot, ws *jsonapi.Workspace) (tab, pane string) {
	if ws.ActiveTabID == "" || !tabIn(s, ws.ActiveTabID, ws.ID) {
		return "", ""
	}
	for _, l := range s.Layouts {
		if l.TabID != ws.ActiveTabID {
			continue
		}
		for _, p := range s.Panes {
			if p.ID == l.FocusedPaneID && p.TabID == ws.ActiveTabID {
				return ws.ActiveTabID, p.ID
			}
		}
		return ws.ActiveTabID, ""
	}
	return ws.ActiveTabID, ""
}

// agree keeps the tab's panes that both the snapshot and the layout hold,
// in each of them. It returns a nil layout when they share none.
func agree(tab string, panes []jsonapi.Pane, l *jsonapi.LayoutNode) ([]jsonapi.Pane, *jsonapi.LayoutNode) {
	known := map[string]bool{}
	for _, p := range panes {
		known[p.ID] = p.TabID == tab
	}
	root := prune(l, known)
	if root == nil {
		return nil, nil
	}
	shown := map[string]bool{}
	for _, id := range leaves(root, nil) {
		shown[id] = true
	}
	if root != l || !shown[l.Focused] { // Focused and Zoomed live on the root
		r := *root
		r.Focused, r.Zoomed = l.Focused, l.Zoomed
		if !shown[l.Focused] {
			r.Focused, r.Zoomed = "", false
		}
		root = &r
	}
	var out []jsonapi.Pane
	for _, p := range panes {
		if p.TabID == tab && shown[p.ID] {
			out = append(out, p)
		}
	}
	return out, root
}

// prune drops the leaves not in keep, giving a lone sibling its parent's
// place, and returns nil when no leaf is left.
func prune(n *jsonapi.LayoutNode, keep map[string]bool) *jsonapi.LayoutNode {
	if n.First == nil {
		if keep[n.PaneID] {
			return n
		}
		return nil
	}
	first, second := prune(n.First, keep), prune(n.Second, keep)
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	case first == n.First && second == n.Second:
		return n
	}
	c := *n
	c.First, c.Second = first, second
	return &c
}

func (b *Backend) attach(ctx context.Context, c *rexsvr.Client, ids []string) ([]backend.AttachedSession, error) {
	out := []backend.AttachedSession{}
	seen := map[string]bool{}
	for _, sid := range ids {
		if seen[sid] {
			continue
		}
		seen[sid] = true
		v, err := b.view(ctx, sid)
		if re, ok := err.(*rex.Error); ok && re.Code == "session_not_found" {
			// Rex skips unknown and repeated IDs. The app sends IDs it
			// remembers, which may belong to another server.
			continue
		}
		if err != nil {
			return nil, err
		}
		b.Srv.Attach(c, sid)
		out = append(out, backend.AttachedSession{Session: backend.SessionInfo{SessionID: sid, Label: backend.Val(v.Label)}, View: *v})
	}
	return out, nil
}

func hAttachAll(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	scope := p.Str("event_scope")
	if scope != "all" && scope != "session" {
		return nil, rex.NewError(rex.CodeBadRequest, `event_scope must be "all" or "session"`, 400)
	}
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	if err := b.Srv.AttachAll(c, scope); err != nil {
		return nil, err
	}
	return map[string]any{"sessions": ss}, nil
}

func (b *Backend) SessionAttach(ctx context.Context, c *rexsvr.Client, p *backend.SessionAttachParams) (*backend.SessionAttachResult, error) {
	if _, err := b.herdrID(p.SessionID, "session"); err != nil {
		return nil, err
	}
	r, err := b.attach(ctx, c, []string{p.SessionID})
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, rex.NewError("session_not_found", "unknown session "+p.SessionID, 404)
	}
	return &backend.SessionAttachResult{ClientID: c.ID, View: r[0].View}, nil
}

func (b *Backend) SessionBootstrap(ctx context.Context, c *rexsvr.Client, p *backend.SessionBootstrapParams) (*backend.SessionBootstrapResult, error) {
	if len(p.DataTickets) > 8 {
		return nil, rex.NewError(rex.CodeBadRequest, "data_tickets must be an array of at most 8 entries", 400)
	}
	for _, dt := range p.DataTickets {
		if dt.CreatorName == "" || dt.DataRefID == "" {
			return nil, rex.NewError(rex.CodeBadRequest, "data_tickets entries need creator_name and data_ref_id strings, and an optional subprotocol string", 400)
		}
	}
	if p.EventScope != "all" && p.EventScope != "session" {
		return nil, rex.NewError(rex.CodeBadRequest, `event_scope must be "all" or "session"`, 400)
	}
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	out := &backend.SessionBootstrapResult{ClientID: c.ID, ServerStatus: *b.status(), AttachAll: backend.SessionAttachAllResult{Sessions: ss}}
	var attached []backend.AttachedSession
	if p.AttachSessionIDs != nil {
		if attached, err = b.attach(ctx, c, p.AttachSessionIDs); err != nil {
			return nil, err
		}
		out.AttachedSessions = attached
	} else {
		pick, found := backend.Val(p.PreferredSessionID), false
		for _, s := range ss {
			if s.SessionID == pick {
				found = true
			}
		}
		if !found && len(ss) > 0 {
			pick, found = ss[0].SessionID, true
		}
		if found {
			if attached, err = b.attach(ctx, c, []string{pick}); err != nil {
				return nil, err
			}
			if len(attached) == 0 {
				return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+pick, 404)
			}
			out.SelectedSession = &backend.SelectedSession{Session: attached[0].Session, View: attached[0].View}
		}
	}
	if err := b.Srv.AttachAll(c, p.EventScope); err != nil {
		return nil, err
	}
	out.DataTickets = backend.BootstrapTickets(ctx, b.Srv, c, attached, p.DataTickets)
	return out, nil
}

func hList(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	ss, err := b.sessions(ctx)
	return map[string]any{"sessions": ss}, err
}

func (b *Backend) ServerStatus(context.Context, *rexsvr.Client) (*backend.ServerStatusResult, error) {
	return b.status(), nil
}

func (b *Backend) SessionView(ctx context.Context, _ *rexsvr.Client, p *backend.SessionViewParams) (*backend.SessionViewResult, error) {
	return b.view(ctx, p.SessionID)
}

// ClientGone drops the client's unfinished selections and lets Common
// release the rest.
func (b *Backend) ClientGone(c *rexsvr.Client) {
	b.mu.Lock()
	maps.DeleteFunc(b.drags, func(k dragKey, _ *drag) bool { return k.client == c.ID })
	b.mu.Unlock()
	b.Common.ClientGone(c)
}
