package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Version is reported as server.version rex_version.
const Version = "herdrex/0.1"

type handler func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error)

// method serves a handler on the Rex server, with the payload as a P.
func (b *Bridge) method(h handler) rexsvr.Handler {
	return func(ctx context.Context, c *rexsvr.Client, payload json.RawMessage) (any, error) {
		var p P
		if len(payload) > 0 {
			json.Unmarshal(payload, &p)
		}
		return h(ctx, b, c, p)
	}
}

// P is a request payload with typed accessors.
type P map[string]any

func (p P) str(k string) string  { s, _ := p[k].(string); return s }
func (p P) num(k string) float64 { f, _ := p[k].(float64); return f }
func (p P) obj(k string) P       { m, _ := p[k].(map[string]any); return P(m) }

// herdrID resolves a Rex id to a Herdr id.
func (b *Bridge) herdrID(rexID, kind string) (string, error) {
	if h, ok := b.IDs.Herdr(rexID); ok && b.IDs.Rex(kind, h) == rexID {
		return h, nil
	}
	code := "not_found"
	if kind == "session" {
		code = "session_not_found"
	}
	return "", rex.NewError(code, "unknown "+kind+" "+rexID, 404)
}

// fresh reloads the snapshot and registers every id in it.
func (b *Bridge) fresh(ctx context.Context) (*jsonapi.Snapshot, error) {
	s, err := b.H.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	b.registerIDs(s)
	return s, nil
}

func (b *Bridge) configGeneration() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.configGen <= 0 {
		return 1
	}
	return b.configGen
}

func (b *Bridge) status() map[string]any {
	b.mu.Lock()
	n := len(b.sigs)
	gen := b.configGen
	b.mu.Unlock()
	if gen <= 0 {
		gen = 1
	}
	out := map[string]any{
		"pid":              os.Getpid(),
		"instance_id":      b.instance,
		"host_id":          b.IDs.HostID,
		"started_at":       b.epoch.UTC().Format(time.RFC3339),
		"exit_empty":       false,
		"session_count":    n,
		"api_revision":     rex.APIRevision,
		"api_min_revision": rex.APIMinRevision,
		"tailscale":        map[string]any{"state": "disabled", "allow_tailnet_members": false},
		"config":           map[string]any{"generation": gen, "hash": ""},
	}
	if len(b.Listeners) > 0 {
		out["listeners"] = b.Listeners
	}
	return out
}

func (b *Bridge) sessions(ctx context.Context) ([]map[string]any, error) {
	s, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, w := range s.Workspaces {
		out = append(out, map[string]any{"session_id": b.IDs.Rex("session", w.ID), "label": w.Label})
	}
	return out, nil
}

func (b *Bridge) view(ctx context.Context, sessionID string) (*rex.View, error) {
	wid, err := b.herdrID(sessionID, "session")
	if err != nil {
		return nil, err
	}
	s, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	var ws *jsonapi.Workspace
	for i := range s.Workspaces {
		if s.Workspaces[i].ID == wid {
			ws = &s.Workspaces[i]
		}
	}
	if ws == nil {
		return nil, rex.NewError("session_not_found", "unknown session "+sessionID, 404)
	}
	b.mu.Lock()
	rev := b.revs[wid]
	b.mu.Unlock()
	if rev == 0 {
		rev = b.rev0
	}
	v := &rex.View{Revision: rev, SessionID: sessionID, Label: ws.Label, Windows: []rex.Window{}}
	active := false
	for _, t := range s.Tabs {
		if t.WorkspaceID != wid {
			continue
		}
		// The snapshot may be the last refresh's, and Herdr may have closed
		// the tab or changed its panes since; the next refresh reports that.
		l, err := b.H.Layout(ctx, t.ID)
		if he := (*jsonapi.Error)(nil); errors.As(err, &he) && he.Code == "layout_not_found" {
			continue
		}
		if err != nil {
			return nil, err
		}
		panes, l := agree(t.ID, s.Panes, l)
		if l == nil {
			continue
		}
		floats := b.tabFloats(t.ID)
		win := b.IDs.Window(t, panes, l, floats)
		b.applyWindowZoom(&win, t.ID, panes, l, floats)
		v.Windows = append(v.Windows, win)
		active = active || t.ID == ws.ActiveTabID
	}
	b.setOwners(v)
	if active {
		a := b.IDs.Rex("window", ws.ActiveTabID)
		v.ActiveWindowID = &a
	}
	return v, nil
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

func (b *Bridge) attach(ctx context.Context, c *rexsvr.Client, ids []string) ([]map[string]any, error) {
	out := []map[string]any{}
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
		b.srv.Attach(c, sid)
		b.recordClientAttach(ctx, c, sid)
		out = append(out, map[string]any{"session": map[string]any{"session_id": sid, "label": v.Label}, "view": v})
	}
	return out, nil
}

func hAttachAll(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if err := b.srv.AttachAll(c, p.str("event_scope")); err != nil {
		return nil, err
	}
	ss, err := b.sessions(ctx)
	return map[string]any{"sessions": ss}, err
}

func hAttach(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	if _, err := b.herdrID(sid, "session"); err != nil {
		return nil, err
	}
	r, err := b.attach(ctx, c, []string{sid})
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, rex.NewError("session_not_found", "unknown session "+sid, 404)
	}
	return map[string]any{"client_id": c.ID, "view": r[0]["view"]}, nil
}

func hBootstrap(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	requests, err := bootstrapRequests(p["data_tickets"])
	if err != nil {
		return nil, err
	}
	if err := b.srv.AttachAll(c, p.str("event_scope")); err != nil {
		return nil, err
	}
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"client_id":        c.ID,
		"server_status":    b.status(),
		"attach_all":       map[string]any{"sessions": ss},
		"selected_session": nil,
	}
	if raw, ok := p["attach_session_ids"].([]any); ok {
		var ids []string
		for _, x := range raw {
			if s, ok := x.(string); ok {
				ids = append(ids, s)
			}
		}
		a, err := b.attach(ctx, c, ids)
		if err != nil {
			return nil, err
		}
		out["attached_sessions"] = a
		b.bootstrapTickets(ctx, c, out, a, requests)
		return out, nil
	}
	pick, found := p.str("preferred_session_id"), false
	for _, s := range ss {
		if s["session_id"] == pick {
			found = true
		}
	}
	if !found && len(ss) > 0 {
		pick, found = ss[0]["session_id"].(string), true
	}
	if found {
		a, err := b.attach(ctx, c, []string{pick})
		if err != nil {
			return nil, err
		}
		if len(a) == 0 {
			return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+pick, 404)
		}
		out["selected_session"] = a[0]
		b.bootstrapTickets(ctx, c, out, a, requests)
	}
	return out, nil
}

func hList(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	ss, err := b.sessions(ctx)
	return map[string]any{"sessions": ss}, err
}

func hView(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return b.view(ctx, p.str("session_id"))
}

func hStatus(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return b.status(), nil
}

func hVersion(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	v := map[string]any{
		"rex_version":      Version,
		"platform":         runtime.GOOS + "_" + runtime.GOARCH,
		"dirty":            false,
		"api_revision":     rex.APIRevision,
		"api_min_revision": rex.APIMinRevision,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				v["commit"] = s.Value
			case "vcs.time":
				v["built_at"] = s.Value
			case "vcs.modified":
				v["dirty"] = s.Value == "true"
			}
		}
	}
	return v, nil
}

func hCreators(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return map[string]any{"creators": []any{b.IDs.CreatorInfo()}}, nil
}

func hSessionHelp(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	wid, err := b.herdrID(sid, "session")
	if err != nil {
		return nil, err
	}
	s, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if workspace(s, wid) == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return b.srv.Help(), nil
}
