package herdr

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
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

// fresh reloads the snapshot and registers every id in it. A snapshot older
// than the one a refresh already committed is stale: it registers nothing and
// cannot revive bindings that refresh cleaned.
func (b *Backend) fresh(ctx context.Context) (*jsonapi.Snapshot, error) {
	asked := b.since()
	s, err := b.H.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	b.refreshMu.Lock()
	if cur := b.indexed(); cur == nil || cur.asked <= asked {
		b.registerIDs(s)
		b.bindRexIDs(s)
	}
	b.refreshMu.Unlock()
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
	s, err := b.currentIndex(ctx)
	if err != nil {
		return nil, err
	}
	return slices.Clone(s.sessions), nil
}

func (b *Backend) viewWorkspace(ctx context.Context, sessionID string) (*snapshotIndex, *workspaceData, error) {
	wid, err := b.herdrID(sessionID, "session")
	if err != nil {
		return nil, nil, err
	}
	watching := b.watching.Load()
	s, err := b.currentIndex(ctx)
	if err != nil {
		return nil, nil, err
	}
	if watching && s.byID[wid] == nil {
		if err := b.Refresh(ctx); err != nil {
			return nil, nil, err
		}
		s = b.indexed()
	}
	ws := s.byID[wid]
	if ws == nil {
		return nil, nil, rex.NewError("session_not_found", "unknown session "+sessionID, 404)
	}
	return s, ws, nil
}

// SessionHasBlock checks the same intersection as view: the snapshot
// must put the pane in this workspace and the live tab must still show it.
func (b *Backend) SessionHasBlock(ctx context.Context, sessionID, blockID string) (bool, error) {
	s, ws, err := b.viewWorkspace(ctx, sessionID)
	if err != nil {
		return false, err
	}
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return false, nil
	}
	p := s.byPane[pane]
	if p == nil || p.WorkspaceID != ws.ws.ID {
		return false, nil
	}
	for _, tab := range ws.tabs {
		if tab.ID == p.TabID {
			root, err := b.H.Layout(ctx, tab.ID)
			if he := (*jsonapi.Error)(nil); errors.As(err, &he) && he.Code == "layout_not_found" {
				return false, nil
			}
			return hasPane(root, pane), err
		}
	}
	return false, nil
}

func (b *Backend) view(ctx context.Context, sessionID string) (*backend.View, error) {
	s, ws, err := b.viewWorkspace(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	trees, err := b.liveTrees(ctx, ws)
	if err != nil {
		return nil, err
	}
	v := b.workspaceView(s, ws, trees)
	return &v, nil
}

// liveTrees checks for tabs and panes closed since the snapshot. Share
// the export worker limit across all sessions restored by one bootstrap.
func (b *Backend) liveTrees(ctx context.Context, workspaces ...*workspaceData) (map[string]*jsonapi.LayoutNode, error) {
	n := 0
	for _, ws := range workspaces {
		n += len(ws.tabs)
	}
	tabs := make([]string, 0, n)
	for _, ws := range workspaces {
		for _, t := range ws.tabs {
			tabs = append(tabs, t.ID)
		}
	}
	trees := make(map[string]*jsonapi.LayoutNode, len(tabs))
	for i, result := range b.exports(ctx, tabs) {
		l, err := result.root, result.err
		if he := (*jsonapi.Error)(nil); errors.As(err, &he) && he.Code == "layout_not_found" {
			continue
		}
		if err != nil {
			return nil, err
		}
		trees[tabs[i]] = l
	}
	return trees, nil
}

func (b *Backend) workspaceView(s *snapshotIndex, ws *workspaceData, trees map[string]*jsonapi.LayoutNode) backend.View {
	b.mu.Lock()
	session := b.sessionLocked(s, ws, trees)
	b.mu.Unlock()
	v, _ := b.track.View(backend.NewModel([]backend.ModelSession{session}), session.ID)
	if v.Revision == 0 { // before the refresh that tells Rex of the workspace
		v.Revision = b.track.NextRev()
	}
	return v
}

// FocusPlace reads from the snapshot alone what the view gives as the active
// window and its focused block, without the view's layout.export per window.
func (b *Backend) FocusPlace(ctx context.Context, sessionID string) (rexsvr.Place, error) {
	if !b.watching.Load() {
		// Reject unknown IDs before an on-demand refresh contacts Herdr.
		if _, err := b.herdrID(sessionID, "session"); err != nil {
			return rexsvr.Place{}, err
		}
	}
	s, err := b.currentIndex(ctx)
	if err != nil {
		return rexsvr.Place{}, err
	}
	if at, ok := s.places[sessionID]; ok {
		return at, nil
	}
	return rexsvr.Place{}, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sessionID, 404)
}

// agree keeps the tab's panes that both the snapshot and the layout hold,
// in each of them. It returns a nil layout when they share none.
func agree(tab string, panes []jsonapi.Pane, l *jsonapi.LayoutNode) ([]jsonapi.Pane, *jsonapi.LayoutNode) {
	// A key is a snapshot pane. Pruning marks the ones also in the
	// export, so we don't need a second tree walk to collect leaves.
	shown := make(map[string]bool, len(panes))
	for i := range panes {
		if panes[i].TabID == tab {
			shown[panes[i].ID] = false
		}
	}
	root := prune(l, shown)
	if root == nil {
		return nil, nil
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
	for i := range panes {
		if panes[i].TabID == tab && shown[panes[i].ID] {
			out = appendIndexed(out, panes, i)
		}
	}
	return out, root
}

// prune marks surviving leaves in shown, promotes a lone sibling to
// its parent's place and returns nil when no leaf is left.
func prune(n *jsonapi.LayoutNode, shown map[string]bool) *jsonapi.LayoutNode {
	if n.First == nil {
		if _, ok := shown[n.PaneID]; ok {
			shown[n.PaneID] = true
			return n
		}
		return nil
	}
	first, second := prune(n.First, shown), prune(n.Second, shown)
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

// bootstrapIndex supplies both the session list and the requested views.
// As in viewWorkspace, a known session missing from a watched snapshot
// merits a refresh. One refresh covers all such IDs, including closed ones.
func (b *Backend) bootstrapIndex(ctx context.Context, ids []string) (*snapshotIndex, error) {
	s := b.indexed()
	if s == nil || !b.watching.Load() {
		return b.currentIndex(ctx)
	}
	for _, sid := range ids {
		if _, present := s.places[sid]; present {
			continue
		}
		if _, err := b.herdrID(sid, "session"); err == nil {
			if err := b.Refresh(ctx); err != nil {
				return nil, err
			}
			return b.indexed(), nil
		}
	}
	return s, nil
}

func (b *Backend) attach(ctx context.Context, c *rexsvr.Client, s *snapshotIndex, ids []string) ([]backend.AttachedSession, error) {
	// Rex skips unknown and repeated IDs, preserving the requested order.
	var workspaces []*workspaceData
	seen := map[string]bool{}
	for _, sid := range ids {
		if seen[sid] {
			continue
		}
		seen[sid] = true
		wid, err := b.herdrID(sid, "session")
		if err == nil && s.byID[wid] != nil {
			workspaces = append(workspaces, s.byID[wid])
		}
	}
	trees, err := b.liveTrees(ctx, workspaces...)
	if err != nil {
		return nil, err
	}
	out := make([]backend.AttachedSession, 0, len(workspaces))
	for _, ws := range workspaces {
		v := b.workspaceView(s, ws, trees)
		sid := backend.Val(v.SessionID)
		b.Srv.Attach(c, sid)
		out = append(out, backend.AttachedSession{Session: backend.SessionInfo{SessionID: sid, Label: ws.ws.Label}, View: v})
	}
	return out, nil
}

func (b *Backend) SessionAttachAll(ctx context.Context, c *rexsvr.Client, p *backend.SessionAttachAllParams) (*backend.SessionAttachAllResult, error) {
	scope := p.EventScope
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
	return &backend.SessionAttachAllResult{Sessions: ss}, nil
}

func (b *Backend) SessionAttach(ctx context.Context, c *rexsvr.Client, p *backend.SessionAttachParams) (*backend.SessionAttachResult, error) {
	v, err := b.view(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	b.Srv.Attach(c, p.SessionID)
	return &backend.SessionAttachResult{ClientID: c.ID, View: *v}, nil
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
	s, err := b.bootstrapIndex(ctx, p.AttachSessionIDs)
	if err != nil {
		return nil, err
	}
	ids := p.AttachSessionIDs
	if ids == nil && len(s.sessions) > 0 {
		pick := backend.Val(p.PreferredSessionID)
		if _, found := s.places[pick]; !found {
			pick = s.sessions[0].SessionID
		}
		ids = []string{pick}
	}
	out := &backend.SessionBootstrapResult{
		ClientID: c.ID, ServerStatus: *b.status(),
		AttachAll: backend.SessionAttachAllResult{Sessions: slices.Clone(s.sessions)},
	}
	attached, err := b.attach(ctx, c, s, ids)
	if err != nil {
		return nil, err
	}
	if p.AttachSessionIDs != nil {
		out.AttachedSessions = attached
	} else if len(attached) != 0 {
		out.SelectedSession = &backend.SelectedSession{Session: attached[0].Session, View: attached[0].View}
	}
	if err := b.Srv.AttachAll(c, p.EventScope); err != nil {
		return nil, err
	}
	out.DataTickets = backend.BootstrapTickets(ctx, b.Srv, c, attached, p.DataTickets)
	return out, nil
}

func (b *Backend) SessionList(ctx context.Context, _ *rexsvr.Client) (*backend.SessionListResult, error) {
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	return &backend.SessionListResult{Sessions: ss}, nil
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
