package hcbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/user"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

type handler func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error)

// P is a request payload with typed accessors.
type P map[string]any

func (p P) str(k string) string  { s, _ := p[k].(string); return s }
func (p P) num(k string) float64 { f, _ := p[k].(float64); return f }
func (p P) obj(k string) P       { m, _ := p[k].(map[string]any); return P(m) }

func (b *Bridge) method(h handler) rexsvr.Handler {
	return func(ctx context.Context, c *rexsvr.Client, payload json.RawMessage) (any, error) {
		var p P
		if len(payload) > 0 {
			_ = json.Unmarshal(payload, &p)
		}
		return h(ctx, b, c, p)
	}
}

func (b *Bridge) hcID(rexID, kind string) (string, error) {
	if h, ok := b.IDs.Herdr(rexID); ok && b.IDs.Rex(kind, h) == rexID {
		return h, nil
	}
	code := "not_found"
	if kind == "session" {
		code = "session_not_found"
	}
	return "", rex.NewError(code, "unknown "+kind+" "+rexID, 404)
}

var handlers map[string]handler

var since = map[string]int{
	"session.set_layer_state": 9,
	"focus_history.reverse":   19,
	"client.undo_close":       20,
	"session.transfer_window": 22,
	"server.pairing.open":     30,
	"server.pairing.confirm":  30,
	"server.pairing.reject":   30,
	"server.pairing.remove":   30,
	"server.pairing.close":    30,
}

var idempotent = map[string]bool{
	"session.create": true, "session.new_window": true, "session.new_split": true,
	"session.new_layer": true, "session.new_block": true,
}

var terminalMethods = []string{
	"format", "write", "title", "pwd", "size", "resize", "set_theme",
	"process", "program_status", "clear", "reset", "upload_begin", "ports",
	"program_resume_records", "modes", "input_mode",
	"blob_read", "clipboard_read", "list_dir", "download_begin",
}

var focusMoving = map[string]bool{
	"session.focus_block": true, "session.focus_window": true, "session.focus_direction": true,
	"session.focus_next_pane": true, "session.focus_previous_pane": true,
	"session.focus_next_window": true, "session.focus_previous_window": true,
	"session.new_split": true, "session.new_window": true, "session.new_layer": true,
	"session.set_layer_state": true, "session.swap_blocks": true, "session.move_block": true,
	"session.zoom_block": true, "block.close": true, "session.close_window": true, "session.close_layer": true,
}

func (b *Bridge) setClientSess(clientID, sk string) {
	if clientID == "" || sk == "" {
		return
	}
	b.mu.Lock()
	b.clientSess[clientID] = sk
	b.mu.Unlock()
}

func (b *Bridge) clientSession(clientID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clientSess[clientID]
}

func (b *Bridge) clearClientSess(clientID, sk string) {
	if clientID == "" || sk == "" {
		return
	}
	b.mu.Lock()
	if b.clientSess[clientID] == sk {
		delete(b.clientSess, clientID)
	}
	b.mu.Unlock()
}

// verifyBlockInSession resolves blockID to its hc terminal address and, when
// sid != "", validates that sid names a live session and that the block belongs
// to it (returning 404 session_not_found or 404 not_found on mismatch).
func (b *Bridge) verifyBlockInSession(ctx context.Context, sid, blockID string) (string, error) {
	var sk string
	if sid != "" {
		var err error
		if sk, err = b.hcID(sid, "session"); err != nil {
			return "", err
		}
	}
	addr, err := b.hcID(blockID, "block")
	if err != nil {
		return "", err
	}
	if sid == "" {
		return addr, nil
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", err
	}
	if w == nil || w.BySess[sk] == nil || w.ByAddr[addr] == nil {
		if rerr := b.Refresh(ctx); rerr == nil {
			w = b.snapshot()
		}
	}
	if w == nil || w.BySess[sk] == nil {
		return "", rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	if w.ByAddr[addr] == nil || w.SessOf[addr] != sk {
		return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	return addr, nil
}

func trackFocus(h handler) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		sk, err := b.hcID(p.str("session_id"), "session")
		if err != nil {
			return h(ctx, b, c, p)
		}
		if at, ok := b.focusPlace(ctx, sk); ok {
			b.srv.RecordFocus(c, at)
		}
		res, err := h(ctx, b, c, p)
		if err == nil {
			if at, ok := b.focusPlace(ctx, sk); ok {
				b.srv.RecordFocus(c, at)
				if c != nil {
					b.mu.Lock()
					b.clientSess[c.ID] = sk
					b.mu.Unlock()
				}
			}
		}
		return res, err
	}
}

func (b *Bridge) focusPlace(ctx context.Context, sk string) (rexsvr.Place, bool) {
	w, err := b.current(ctx)
	if err != nil {
		return rexsvr.Place{}, false
	}
	return b.placeIn(w, sk)
}

func (b *Bridge) placeIn(w *World, sk string) (rexsvr.Place, bool) {
	if w == nil {
		return rexsvr.Place{}, false
	}
	s := w.BySess[sk]
	if s == nil || len(s.Windows) == 0 {
		return rexsvr.Place{}, false
	}
	b.mu.Lock()
	wk := b.active[sk]
	if wk == "" || w.ByWin[wk] == nil || w.ByWin[wk].SessionKey != sk {
		wk = s.Windows[0].Key
	}
	var addr string
	if ws := b.wins[wk]; ws != nil && ws.Focused != "" && w.ByAddr[ws.Focused] != nil && w.WinOf[ws.Focused] == wk {
		addr = ws.Focused
	}
	b.mu.Unlock()
	if addr == "" {
		addr = w.ByWin[wk].Primary
	}
	if addr == "" {
		return rexsvr.Place{}, false
	}
	return rexsvr.Place{
		SessionID: b.IDs.Rex("session", sk),
		WindowID:  b.IDs.Rex("window", wk),
		BlockID:   b.IDs.Rex("block", addr),
	}, true
}

func init() {
	handlers = map[string]handler{
		"server.status":                  hStatus,
		"server.version":                 hVersion,
		"session.list":                   hList,
		"session.view":                   hView,
		"session.attach":                 hAttach,
		"session.attach_all":             hAttachAll,
		"session.bootstrap":              hBootstrap,
		"session.create":                 hCreate,
		"session.destroy":                hDestroy,
		"session.set_label":              hSetLabel,
		"session.new_window":             hNewWindow,
		"session.close_window":           hCloseWindow,
		"session.set_window_label":       hSetWindowLabel,
		"session.focus_window":           hFocusWindow,
		"session.focus_block":            hFocusBlock,
		"session.new_split":              hNewSplit,
		"session.set_block_label":        hSetBlockLabel,
		"session.zoom_block":             hZoomBlock,
		"session.swap_blocks":            hSwapBlocks,
		"session.resize_pane":            hResizePane,
		"session.list_blocks":            hListBlocks,
		"session.describe_block":         hDescribeBlock,
		"block.close":                    hBlockClose,
		"session.float_block":            hFloatBlock,
		"session.resize_layer":           hResizeLayer,
		"session.raise_layer":            hRestackLayer(true),
		"session.lower_layer":            hRestackLayer(false),
		"session.close_layer":            hCloseLayer,
		"session.set_layer_state":        hSetLayerState,
		"focus_history.reverse":          hFocusHistoryReverse,
		"client.undo_close":              hUndoClose,
		"session.transfer_window":        hTransferWindow,
		"session.new_layer":              hNewLayer,
		"session.move_block":             hMoveBlock,
		"block.method":                   hBlockMethod,
		"block.event":                    hBlockEvent,
		"block_creator.list":             hCreators,
		"target.resolve":                 hResolve,
		"target.complete":                hComplete,
		"client.key":                     hClientKey,
		"session.own_block":              hOwnBlock,
		"session.disown_block":           hDisownBlock,
		"hosts.list":                     hHostsList,
		"client.keymap":                  hKeymap,
		"session.focus_next_pane":        hFocusPaneCycle(1),
		"session.focus_previous_pane":    hFocusPaneCycle(-1),
		"session.focus_next_window":      hFocusWindowCycle(1),
		"session.focus_previous_window":  hFocusWindowCycle(-1),
		"session.focus_direction":        hFocusDirection,
		"session.move":                   hMoveSession,
		"session.move_window":            hMoveWindow,
		"session.list_clients":           hListClients,
		"session.help":                   hSessionHelp,
		"client.inspect":                 hClientInspect,
		"client.perform":                 hClientPerform,
		"client.reply":                   hClientReply,
		"client.action":                  hClientAction,
		"client.set_script":              hClientSetScript,
		"server.config_reload":           hConfigReload,
		"session.new_block":              hNewBlock,
		"session.detach_block":           hDetachBlock,
		"hosts.put":                      hHostsPut,
		"hosts.remove":                   hHostsRemove,
		"server.stop":                    hServerStop,
		"server.apple.privacy_status":    notSupported("Herdrex does not manage macOS TCC permissions"),
		"server.apple.grant_file_access": notSupported("Herdrex does not manage macOS file access"),
		"server.pairing.open":            notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.confirm":         notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.reject":          notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.remove":          notSupported("Herdrex does not support Rex pairing"),
		"server.pairing.close":           notSupported("Herdrex does not support Rex pairing"),
		"server.tailscale.enable":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.disable":       notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.login":         notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.logout":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
		"server.tailscale.rename":        notSupported("Herdrex uses the host tailnet directly (--ts)"),
	}
	for name, h := range handlers {
		if focusMoving[name] {
			handlers[name] = trackFocus(h)
		}
	}
	for _, m := range terminalMethods {
		handlers[rex.TerminalCreator+"."+m] = terminalMethod(m)
	}
}

func (b *Bridge) status() map[string]any {
	b.mu.Lock()
	n := len(b.sigs)
	b.mu.Unlock()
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
		"config":           map[string]any{"generation": b.configGeneration(), "hash": ""},
	}
	if len(b.Listeners) > 0 {
		out["listeners"] = b.Listeners
	}
	return out
}

func (b *Bridge) sessions(ctx context.Context) ([]map[string]any, error) {
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(w.Sessions))
	for _, s := range w.Sessions {
		out = append(out, map[string]any{
			"session_id": b.IDs.Rex("session", s.Key),
			"label":      s.Label,
		})
	}
	return out, nil
}

func (b *Bridge) view(ctx context.Context, sid string) (*rex.View, error) {
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buildViewLocked(w, s), nil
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
		if re, ok := err.(*rex.Error); ok && re.Code == rex.CodeSessionNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		b.srv.Attach(c, sid)
		if c != nil {
			if sk, err := b.hcID(sid, "session"); err == nil {
				b.setClientSess(c.ID, sk)
			}
		}
		out = append(out, map[string]any{
			"session": map[string]any{"session_id": sid, "label": v.Label},
			"view":    v,
		})
	}
	return out, nil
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

func hList(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	ss, err := b.sessions(ctx)
	return map[string]any{"sessions": ss}, err
}

func hView(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return b.view(ctx, p.str("session_id"))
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
	if _, err := b.hcID(sid, "session"); err != nil {
		return nil, err
	}
	r, err := b.attach(ctx, c, []string{sid})
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return map[string]any{"client_id": c.ID, "view": r[0]["view"]}, nil
}

type bootstrapRequest struct {
	creator, dataRef, subprotocol string
}

type bootstrapTicket struct {
	rexsvr.DataTicket
	SessionID   string `json:"session_id"`
	BlockID     string `json:"block_id"`
	DataRefID   string `json:"data_ref_id"`
	Subprotocol string `json:"subprotocol,omitempty"`
}

func parseBootstrapRequests(raw any) ([]bootstrapRequest, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok || len(items) > 8 {
		return nil, rex.NewError(rex.CodeBadRequest, "data_tickets must be an array of at most 8 entries", 400)
	}
	out := make([]bootstrapRequest, 0, len(items))
	for _, it := range items {
		obj, ok := it.(map[string]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "data_tickets entries must be objects", 400)
		}
		creator, _ := obj["creator_name"].(string)
		dataRef, _ := obj["data_ref_id"].(string)
		sp, hasSP := obj["subprotocol"]
		proto, spOK := sp.(string)
		if creator == "" || dataRef == "" || (hasSP && !spOK) {
			return nil, rex.NewError(rex.CodeBadRequest, "data_tickets entries need creator_name and data_ref_id strings", 400)
		}
		out = append(out, bootstrapRequest{creator, dataRef, proto})
	}
	return out, nil
}

func (b *Bridge) issueBootstrapTickets(ctx context.Context, c *rexsvr.Client, out map[string]any, attached []map[string]any, reqs []bootstrapRequest) {
	if len(reqs) == 0 {
		return
	}
	var tickets []bootstrapTicket
	seen := map[rexsvr.DataRequest]bool{}
	for _, sess := range attached {
		view := sess["view"].(*rex.View)
		for _, win := range view.Windows {
			if view.ActiveWindowID == nil || win.WindowID != *view.ActiveWindowID {
				continue
			}
			for _, layer := range win.Layers {
				for _, blk := range layer.Blocks {
					if win.ZoomedBlockID != nil && blk.BlockID != *win.ZoomedBlockID {
						continue
					}
					for _, req := range reqs {
						if blk.CreatorName != req.creator {
							continue
						}
						dr := rexsvr.DataRequest{
							SessionID:   view.SessionID,
							BlockID:     blk.BlockID,
							DataRefID:   req.dataRef,
							Subprotocol: req.subprotocol,
						}
						if seen[dr] {
							continue
						}
						seen[dr] = true
						if tk, err := b.srv.IssueDataTicket(ctx, c, dr); err == nil {
							tickets = append(tickets, bootstrapTicket{tk, dr.SessionID, dr.BlockID, dr.DataRefID, dr.Subprotocol})
						}
					}
				}
			}
		}
	}
	if len(tickets) > 0 {
		out["data_tickets"] = tickets
	}
}

func hBootstrap(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	reqs, err := parseBootstrapRequests(p["data_tickets"])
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
		b.issueBootstrapTickets(ctx, c, out, a, reqs)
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
		b.issueBootstrapTickets(ctx, c, out, a, reqs)
	}
	return out, nil
}

func hCreators(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return map[string]any{"creators": []any{b.IDs.CreatorInfo()}}, nil
}

func hHostsList(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return map[string]any{"hosts": []any{}, "hash": "", "diagnostics": []any{}}, nil
}

func hKeymap(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	declared := map[string]bool{}
	if raw, ok := p["actions"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "actions must be an array", 400)
		}
		parsed := make([]map[string]any, 0, len(items))
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, rex.NewError(rex.CodeBadRequest, "actions entries must be objects", 400)
			}
			name, _ := m["name"].(string)
			if name == "" {
				return nil, rex.NewError(rex.CodeBadRequest, "action name is required", 400)
			}
			declared[name] = true
			parsed = append(parsed, maps.Clone(m))
		}
		c.SetActions(parsed)
	}
	serverActions := []any{}
	if sa := p.str("server_actions"); sa != "configured" && sa != "none" {
		serverActions = b.serverBlockActions(declared)
	}
	out := map[string]any{
		"bindings":    []any{},
		"diagnostics": []any{},
		"config": map[string]any{
			"path":        "",
			"exists":      false,
			"generation":  b.configGeneration(),
			"instance_id": b.instance,
			"hash":        "",
		},
	}
	if len(serverActions) > 0 {
		out["actions"] = serverActions
	}
	return out, nil
}

func (b *Bridge) serverBlockActions(skip map[string]bool) []any {
	info := b.IDs.CreatorInfo()
	api, _ := info["api"].(map[string]any)
	methods, _ := api["methods"].(map[string]any)
	names := slices.Sorted(maps.Keys(methods))
	out := make([]any, 0, len(names))
	for _, mname := range names {
		full := rex.TerminalCreator + "." + mname
		if skip[full] {
			continue
		}
		m, _ := methods[mname].(map[string]any)
		item := map[string]any{"name": full, "kind": "block"}
		if desc, _ := m["description"].(string); desc != "" {
			item["description"] = desc
		}
		if acts, _ := m["actions"].([]any); len(acts) > 0 {
			if a, ok := acts[0].(map[string]any); ok {
				for _, k := range []string{"title", "description", "category", "keywords"} {
					if v, _ := a[k].(string); v != "" {
						item[k] = v
					}
				}
			}
		} else if in, ok := m["input_schema"]; ok {
			item["args"] = in
		}
		out = append(out, item)
	}
	return out
}

func hListClients(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if w.BySess[sk] == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	out := []map[string]any{}
	for _, cl := range b.srv.Clients() {
		if cl.Attached(sid) {
			out = append(out, cl.Describe(sid))
		}
	}
	return map[string]any{"clients": out}, nil
}

type reversedResult struct {
	Reversed  bool   `json:"reversed"`
	Cursor    int    `json:"cursor,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
}

func hFocusHistoryReverse(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	f := rexsvr.PlaceFilter{
		SessionID:    p.str("session_id"),
		NotSessionID: p.str("not_session_id"),
		WindowID:     p.str("window_id"),
		NotWindowID:  p.str("not_window_id"),
	}
	var reqSK string
	if f.SessionID != "" {
		var err error
		if reqSK, err = b.hcID(f.SessionID, "session"); err != nil {
			return nil, err
		}
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if f.SessionID != "" && w.BySess[reqSK] == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+f.SessionID, 404)
	}
	if f.SessionID != "" && c != nil && !c.Attached(f.SessionID) {
		return nil, rex.NewError(rex.CodeConflict, "connection is not attached to this session", 409)
	}
	var current rexsvr.Place
	var haveCurrent bool
	if reqSK != "" {
		current, haveCurrent = b.placeIn(w, reqSK)
	}
	if !haveCurrent && c != nil {
		if lastSK := b.clientSession(c.ID); lastSK != "" && w.BySess[lastSK] != nil {
			current, haveCurrent = b.placeIn(w, lastSK)
		}
	}
	if !haveCurrent && c != nil {
		for _, s := range w.Sessions {
			if c.Attached(b.IDs.Rex("session", s.Key)) {
				current, haveCurrent = b.placeIn(w, s.Key)
				if haveCurrent {
					break
				}
			}
		}
	}
	if !haveCurrent && len(w.Sessions) > 0 {
		current, _ = b.placeIn(w, w.Sessions[0].Key)
	}
	exists := func(at rexsvr.Place) bool {
		addr, ok1 := b.IDs.Herdr(at.BlockID)
		wk, ok2 := b.IDs.Herdr(at.WindowID)
		sk, ok3 := b.IDs.Herdr(at.SessionID)
		if !ok1 || !ok2 || !ok3 {
			return false
		}
		return w.ByAddr[addr] != nil && w.WinOf[addr] == wk && w.SessOf[addr] == sk
	}
	at, cursor, ok := b.srv.ReverseFocus(c, current, f, int(p.num("cursor")), exists)
	if !ok {
		return reversedResult{Reversed: false}, nil
	}
	addr, _ := b.IDs.Herdr(at.BlockID)
	wk, _ := b.IDs.Herdr(at.WindowID)
	sk, _ := b.IDs.Herdr(at.SessionID)

	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	winChanged := b.active[sk] != wk
	changed := winChanged || ws.focusAddrLocked(addr)
	b.active[sk] = wk
	if winChanged {
		b.emittedActive[sk] = wk
	}
	if c != nil {
		b.clientSess[c.ID] = sk
	}
	b.mu.Unlock()
	if winChanged {
		b.srv.SessionEvent(at.SessionID, "active_window_changed", map[string]any{"window_id": at.WindowID})
	}
	if changed {
		b.bump(sk)
		b.scheduleDocSave()
	}
	b.srv.RecordReverseFocus(c, at)
	return reversedResult{
		Reversed:  true,
		Cursor:    cursor,
		SessionID: at.SessionID,
		WindowID:  at.WindowID,
		BlockID:   at.BlockID,
	}, nil
}

func hUndoClose(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if _, ok := p["client_id"]; ok {
		return nil, rex.NewError(rex.CodeBadRequest, "client.undo_close acts on the calling client; leave out client_id", 400)
	}
	return nil, rex.NewError("not_found", "nothing to undo", 404)
}

func (b *Bridge) writeTerminalInput(ctx context.Context, addr, block string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	h, _, err := b.ensureHub(ctx, addr, block, false)
	if err != nil {
		return hcError(err)
	}
	if err := h.writeInput(data); err != nil {
		return hcError(err)
	}
	return nil
}

func (b *Bridge) writeTerminalPaste(ctx context.Context, addr, block, text string) error {
	h, _, err := b.ensureHub(ctx, addr, block, false)
	if err != nil {
		return hcError(err)
	}
	h.waitPrimed(ctx)
	data := encodePasteFor(text, h.reportsBracketedPaste())
	if len(data) == 0 {
		return nil
	}
	if err := h.writeInput(data); err != nil {
		return hcError(err)
	}
	return nil
}

func hBlockMethod(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	block := p.str("block_id")
	addr, err := b.verifyBlockInSession(ctx, p.str("session_id"), block)
	if err != nil {
		return nil, err
	}
	args := p.obj("args")
	switch strings.TrimPrefix(p.str("method"), rex.TerminalCreator+".") {
	case "program_resume_records":
		return map[string]any{"records": []any{}}, nil
	case "modes":
		return nil, rex.NewError(rex.CodeNotSupported, "herdr-core does not expose terminal DEC/ANSI mode flags", 400)
	case "input_mode":
		return nil, rex.NewError(rex.CodeNotSupported, "herdr-core does not expose terminal input mode details", 400)
	case "format":
		return b.termFormat(ctx, block, addr, args)
	case "blob_read":
		return b.termBlobRead(block, false, args)
	case "clipboard_read":
		return b.termBlobRead(block, true, args)
	case "list_dir":
		return b.listDir(ctx, addr, args)
	case "download_begin":
		return b.downloadBegin(ctx, c, p.str("session_id"), addr, args)
	case "write":
		data := args.str("data")
		if err := b.writeTerminalInput(ctx, addr, block, []byte(data)); err != nil {
			return nil, err
		}
		return map[string]any{"bytes_written": len(data)}, nil
	case "title":
		t, err := b.HC.Get(ctx, addr)
		if err != nil {
			return nil, hcError(err)
		}
		return map[string]any{"title": t.Title}, nil
	case "pwd":
		t, err := b.HC.Get(ctx, addr)
		if err != nil {
			return nil, hcError(err)
		}
		if d := pwdOf(t); d != "" {
			return map[string]any{"pwd": pwdURL(t.MachineName(), d)}, nil
		}
		return map[string]any{}, nil
	case "size":
		return termSizeQuery(ctx, b, block, addr)
	case "resize":
		return termResize(ctx, b, c, p.str("session_id"), block, addr, args)
	case "clear", "reset":
		if _, err := b.HC.Get(ctx, addr); err != nil {
			return nil, hcError(err)
		}
		// Never inject terminal output escape sequences into PTY stdin; clear
		// or reset attached Rex viewer streams directly while keeping hc PTY
		// mode tracking intact.
		seq := []byte("\x1b[2J\x1b[3J\x1b[H")
		if strings.HasSuffix(p.str("method"), "reset") {
			seq = []byte("\x1bc")
		}
		if h := b.hub(addr); h != nil {
			h.sendViewerBytes(seq)
		}
		return nil, nil
	case "set_theme":
		b.mu.Lock()
		b.themes[block] = args
		b.mu.Unlock()
		if h := b.hub(addr); h != nil {
			h.sendTheme(args)
		}
		return map[string]any{}, nil
	case "process":
		return b.termProcess(ctx, addr)
	case "upload_begin":
		return b.uploadBegin(ctx, c, p, addr, block)
	case "program_status":
		t, err := b.HC.Get(ctx, addr)
		if err != nil {
			return nil, hcError(err)
		}
		records := []any{}
		if rec := b.statusRecord(t); rec != nil {
			records = append(records, rec)
		}
		return map[string]any{"records": records}, nil
	case "ports":
		return map[string]any{"status": "unsupported", "ports": []any{}, "processes": []any{}}, nil
	}
	return nil, rex.NewError("method_not_found", "block method not supported: "+p.str("method"), 404)
}

func terminalMethod(m string) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		var args map[string]any
		if raw, wrapped := p["args"]; wrapped {
			if raw != nil {
				var ok bool
				args, ok = raw.(map[string]any)
				if !ok {
					return nil, rex.NewError(rex.CodeBadRequest, "args must be an object", 400)
				}
			}
		} else {
			args = make(map[string]any, len(p))
			for k, v := range p {
				if k != "session_id" && k != "block_id" {
					args[k] = v
				}
			}
		}
		return hBlockMethod(ctx, b, c, P{
			"session_id": p.str("session_id"),
			"block_id":   p.str("block_id"),
			"method":     m,
			"args":       args,
		})
	}
}

func (b *Bridge) termProcess(ctx context.Context, addr string) (any, error) {
	t, err := b.HC.Get(ctx, addr)
	if err != nil {
		return nil, hcError(err)
	}
	uid := os.Getuid()
	uname := ""
	if u, err := user.Current(); err == nil {
		uname = u.Username
	}
	var fg, child any
	if t.PID > 0 {
		cm := map[string]any{"pid": t.PID, "user_id": uid}
		if uname != "" {
			cm["user"] = uname
		}
		if len(t.Argv) > 0 {
			cm["argv0"] = t.Argv[0]
			cm["name"] = foregroundOrCmd(t)
		}
		if t.CWD != "" {
			cm["cwd"] = t.CWD
		}
		child = cm
	}
	if t.Foreground != nil {
		fm := map[string]any{"pid": t.Foreground.PID, "user_id": uid, "name": t.Foreground.Name}
		if uname != "" {
			fm["user"] = uname
		}
		if t.Foreground.CWD != "" {
			fm["cwd"] = t.Foreground.CWD
		}
		fg = fm
	}
	var lastExit any
	if t.ExitCode != nil {
		lastExit = map[string]any{"code": *t.ExitCode}
	}
	return map[string]any{
		"last_exit":  lastExit,
		"child":      child,
		"foreground": fg,
		"ancestors":  nil,
		"home":       b.home,
	}, nil
}

func hBlockEvent(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	block := p.str("block_id")
	addr, err := b.verifyBlockInSession(ctx, p.str("session_id"), block)
	if err != nil {
		return nil, err
	}
	ev := p.obj("event")
	switch ev.str("type") {
	case "paste":
		return nil, b.writeTerminalPaste(ctx, addr, block, ev.obj("payload").str("text"))
	case "key":
		k := ev.obj("payload")
		if inner := k.obj("key"); inner != nil {
			k = inner
		}
		data := encodeRexKey(k)
		if len(data) == 0 {
			return nil, nil
		}
		return nil, b.writeTerminalInput(ctx, addr, block, data)
	case "mouse":
		h := b.hub(addr)
		if h != nil {
			h.waitPrimed(ctx)
			if h.reportsMouse() {
				if seq := encodeMouseEvent(ev.obj("payload")); len(seq) > 0 {
					return nil, h.writeInput(seq)
				}
			}
		}
		return nil, nil
	case "wheel":
		seq, err := encodeWheelEvent(ev.obj("payload"))
		if err != nil {
			return nil, err
		}
		h := b.hub(addr)
		if h != nil && len(seq) > 0 {
			h.waitPrimed(ctx)
			if h.reportsMouse() {
				return nil, h.writeInput(seq)
			}
		}
		return nil, nil
	case "focus":
		if h := b.hub(addr); h != nil {
			focused, _ := ev.obj("payload")["focused"].(bool)
			_ = h.stream.Focus(focused)
		}
		return nil, nil
	}
	return nil, rex.NewError(rex.CodeBadRequest, "unsupported block event type "+ev.str("type"), 400)
}

func hClientKey(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	block := p.str("block_id")
	var addr string
	var err error
	if block != "" {
		addr, err = b.verifyBlockInSession(ctx, sid, block)
		if err != nil {
			return nil, err
		}
	} else {
		addr, err = b.focusedAddr(ctx, sid, "")
		if err != nil {
			return nil, err
		}
		if addr == "" {
			return map[string]any{"handled": false}, nil
		}
		block = b.IDs.Rex("block", addr)
	}
	if prefix, ok := p["prefix"].([]any); ok {
		for _, raw := range prefix {
			var data []byte
			switch pk := raw.(type) {
			case string:
				data = encodeKeyChord(pk)
			case map[string]any:
				data = encodeRexKey(P(pk))
			}
			if len(data) > 0 {
				if err := b.writeTerminalInput(ctx, addr, block, data); err != nil {
					return map[string]any{"handled": false}, err
				}
			}
		}
	}
	if data := encodeRexKey(p.obj("key")); len(data) > 0 {
		if err := b.writeTerminalInput(ctx, addr, block, data); err != nil {
			return map[string]any{"handled": false}, err
		}
	}
	return map[string]any{"handled": false}, nil
}

// target.resolve & target.complete over World.

type found = map[string]any

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isHexStr(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func shortID6(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 6 {
		return h
	}
	return strings.ToLower(h[len(h)-6:])
}

func validateTargetScope(p P, kinds []string) (P, error) {
	rawScope, present := p["scope"]
	hasScope := present && rawScope != nil
	var sc P
	if hasScope {
		m, ok := rawScope.(map[string]any)
		if !ok {
			return nil, rex.NewError("bad_request", "scope must be an object", 400)
		}
		sc = P(m)
	}
	if hasScope && slices.Contains(kinds, "session") {
		return nil, rex.NewError("bad_request", "session target requests do not accept a scope", 400)
	}
	if sc.str("window") != "" && (len(kinds) != 1 || kinds[0] != "block") {
		k := kinds[0]
		if k == "block" && len(kinds) > 1 {
			k = kinds[1]
		}
		return nil, rex.NewError("bad_request", k+" target requests do not accept a window scope", 400)
	}
	for _, key := range []string{"session", "window"} {
		if hasControlRune(sc.str(key)) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("scope.%s: target %q contains a control character", key, sc.str(key)), 400)
		}
	}
	return sc, nil
}

func hResolve(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	kinds, err := parseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	raw, _ := p["queries"].([]any)
	if len(raw) == 0 {
		return nil, rex.NewError("bad_request", "target resolution requires at least one query", 400)
	}
	queries := make([]string, len(raw))
	for i, qv := range raw {
		q, _ := qv.(string)
		if hasControlRune(q) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("queries[%d]: target %q contains a control character", i, q), 400)
		}
		queries[i] = q
	}
	scope, err := validateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	ctxObj := p.obj("context")
	effScope, scopeStatus, scopeReason, scopeCands := b.resolveTargetScope(w, kinds, scope, ctxObj)
	results := make([]found, len(queries))
	if scopeStatus != "" {
		for i, q := range queries {
			r := found{"query": q, "status": scopeStatus, "reason": scopeReason}
			if scopeCands != nil {
				r["candidates"] = scopeCands
			}
			results[i] = r
		}
		return map[string]any{"results": results}, nil
	}
	for i, q := range queries {
		results[i] = b.resolveOne(w, kinds, effScope, ctxObj, q)
	}
	return map[string]any{"results": results}, nil
}

func hComplete(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	kinds, err := parseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	rawPrefix := p.str("prefix")
	if hasControlRune(rawPrefix) {
		return nil, rex.NewError("bad_request", fmt.Sprintf("target %q contains a control character", rawPrefix), 400)
	}
	scope, err := validateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	prefix := strings.ToLower(strings.TrimSpace(rawPrefix))
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	effScope, scopeStatus, _, _ := b.resolveTargetScope(w, kinds, scope, p.obj("context"))
	out := []found{}
	if scopeStatus != "" {
		return map[string]any{"completions": out}, nil
	}
	wantIDs := prefix == "" || isHexStr(prefix)
	for _, k := range kinds {
		var labels, ords, shorts []found
		items := b.listTargets(w, k, effScope)
		for _, it := range items {
			if lbl, _ := it["label"].(string); lbl != "" && strings.HasPrefix(strings.ToLower(lbl), prefix) {
				labels = append(labels, found{"value": lbl, "form": "label", "target": it})
			}
			if n, ok := it["ordinal"].(int); ok && strings.HasPrefix(strconv.Itoa(n), prefix) {
				ords = append(ords, found{"value": strconv.Itoa(n), "form": "ordinal", "target": it})
			}
			if id, _ := it[k+"_id"].(string); wantIDs && id != "" {
				if sh := shortID6(id); strings.HasPrefix(sh, prefix) {
					shorts = append(shorts, found{"value": sh, "form": "id", "target": it})
				}
			}
		}
		sort.SliceStable(labels, func(i, j int) bool {
			return strings.ToLower(labels[i]["value"].(string)) < strings.ToLower(labels[j]["value"].(string))
		})
		sort.SliceStable(ords, func(i, j int) bool {
			return ords[i]["target"].(found)["ordinal"].(int) < ords[j]["target"].(found)["ordinal"].(int)
		})
		sort.SliceStable(shorts, func(i, j int) bool {
			return shorts[i]["value"].(string) < shorts[j]["value"].(string)
		})
		out = append(out, labels...)
		out = append(out, ords...)
		out = append(out, shorts...)
	}
	return map[string]any{"completions": out}, nil
}

func parseTargetKinds(v any) ([]string, error) {
	raw, _ := v.([]any)
	if len(raw) == 0 {
		return nil, rex.NewError("bad_request", "target requests require at least one kind", 400)
	}
	out := make([]string, 0, len(raw))
	for i, k := range raw {
		s, _ := k.(string)
		switch s {
		case "session", "window", "block", "client":
		default:
			return nil, rex.NewError("bad_request", "target requests support sessions, windows, blocks, and clients only", 400)
		}
		if slices.Contains(out, s) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("kinds[%d] duplicates %q", i, s), 400)
		}
		out = append(out, s)
	}
	if slices.Contains(out, "client") && len(out) > 1 {
		return nil, rex.NewError("bad_request", "client targets cannot be resolved together with sessions, windows, or blocks", 400)
	}
	return out, nil
}

func canonicalFullID(q string) (kind, canonical string) {
	prefix, rest, ok := strings.Cut(q, ":")
	if !ok {
		return "", ""
	}
	switch strings.ToLower(prefix) {
	case "session", "window", "block", "client":
		u, err := uuid.Parse(rest)
		if err != nil {
			return "", ""
		}
		k := strings.ToLower(prefix)
		return k, k + ":" + u.String()
	}
	return "", ""
}

func (b *Bridge) resolveTargetScope(w *World, kinds []string, scope, ctxObj P) (P, string, string, []found) {
	eff := P{}
	sessQ := strings.TrimSpace(scope.str("session"))
	if sessQ != "" {
		// Allow block_id (case-insensitive UUID) in scope.session just like rex server.
		if fk, fid := canonicalFullID(sessQ); fk == "block" {
			if addr, ok := b.IDs.Herdr(fid); ok && w.ByAddr[addr] != nil {
				sessQ = b.IDs.Rex("session", w.SessOf[addr])
			} else {
				return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
			}
		} else if strings.HasPrefix(strings.ToLower(sessQ), "block:") {
			return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
		}
		matches := b.matchTargets(b.listTargets(w, "session", nil), sessQ)
		switch len(matches) {
		case 0:
			return nil, "not_found", fmt.Sprintf("session scope: session %q not found", sessQ), nil
		case 1:
			eff["session"] = matches[0]["session_id"].(string)
		default:
			return nil, "ambiguous", fmt.Sprintf("session scope: session %q is ambiguous", sessQ), matches
		}
	} else if !slices.Contains(kinds, "session") {
		if ctxSID := b.contextSessionID(w, ctxObj); ctxSID != "" {
			eff["session"] = ctxSID
		}
	}
	if winQ := strings.TrimSpace(scope.str("window")); winQ != "" {
		matches := b.matchTargets(b.listTargets(w, "window", eff), winQ)
		switch len(matches) {
		case 0:
			return nil, "not_found", fmt.Sprintf("window scope: window %q not found", winQ), nil
		case 1:
			eff["window"] = matches[0]["window_id"].(string)
		default:
			return nil, "ambiguous", fmt.Sprintf("window scope: window %q is ambiguous", winQ), matches
		}
	}
	return eff, "", "", nil
}

func (b *Bridge) contextSessionID(w *World, ctxObj P) string {
	if ctxObj == nil {
		return ""
	}
	if bid := ctxObj.str("block_id"); bid != "" {
		if _, fid := canonicalFullID(bid); fid != "" {
			bid = fid
		}
		if addr, ok := b.IDs.Herdr(bid); ok && w.ByAddr[addr] != nil {
			return b.IDs.Rex("session", w.SessOf[addr])
		}
	}
	if sid := ctxObj.str("session_id"); sid != "" {
		if _, fid := canonicalFullID(sid); fid != "" {
			sid = fid
		}
		if sk, ok := b.IDs.Herdr(sid); ok && w.BySess[sk] != nil {
			return sid
		}
	}
	return ""
}

func (b *Bridge) searchedSessions(w *World, scope P) []*ResolvedSession {
	if sid := scope.str("session"); sid != "" {
		if sk, ok := b.IDs.Herdr(sid); ok {
			if s := w.BySess[sk]; s != nil {
				return []*ResolvedSession{s}
			}
		}
		return nil
	}
	return w.Sessions
}

func (b *Bridge) listTargets(w *World, kind string, scope P) []found {
	var out []found
	scopedSess := scope.str("session")
	scopedWin := scope.str("window")
	matchSess := func(s *ResolvedSession) bool {
		if scopedSess == "" {
			return true
		}
		sid := b.IDs.Rex("session", s.Key)
		return sid == scopedSess || strings.EqualFold(s.Label, scopedSess)
	}
	switch kind {
	case "session":
		for _, s := range w.Sessions {
			out = append(out, found{"kind": "session", "session_id": b.IDs.Rex("session", s.Key), "label": s.Label})
		}
	case "window":
		for _, s := range w.Sessions {
			if !matchSess(s) {
				continue
			}
			sid := b.IDs.Rex("session", s.Key)
			for idx, win := range s.Windows {
				out = append(out, found{
					"kind": "window", "session_id": sid,
					"window_id": b.IDs.Rex("window", win.Key),
					"label":     win.Label, "ordinal": idx + 1,
				})
			}
		}
	case "block":
		for _, s := range w.Sessions {
			if !matchSess(s) {
				continue
			}
			sid := b.IDs.Rex("session", s.Key)
			for idx, win := range s.Windows {
				wid := b.IDs.Rex("window", win.Key)
				if scopedWin != "" && wid != scopedWin && !strings.EqualFold(win.Label, scopedWin) && strconv.Itoa(idx+1) != scopedWin {
					continue
				}
				for _, blk := range win.Blocks {
					out = append(out, found{
						"kind": "block", "session_id": sid, "window_id": wid,
						"block_id": b.IDs.Rex("block", blk.Addr), "label": blk.Label,
						"where": fmt.Sprintf("window %d", idx+1),
					})
				}
			}
		}
	case "client":
		for _, cl := range b.srv.Clients() {
			if scopedSess != "" && !cl.Attached(scopedSess) {
				continue
			}
			info := cl.Info()
			lbl, _ := info["label"].(string)
			out = append(out, found{"kind": "client", "client_id": cl.ID, "label": lbl})
		}
	}
	return out
}

func (b *Bridge) matchTargets(all []found, q string) []found {
	// 1. Exact ID match (case-insensitive for canonical <kind>:<uuid> IDs).
	qCanon := q
	if _, fid := canonicalFullID(q); fid != "" {
		qCanon = fid
	}
	var matches []found
	for _, it := range all {
		k := it["kind"].(string)
		id, _ := it[k+"_id"].(string)
		if id == q || id == qCanon {
			matches = append(matches, it)
		}
	}
	// 2. Case-insensitive label match.
	if len(matches) == 0 {
		for _, it := range all {
			if lbl, _ := it["label"].(string); strings.EqualFold(lbl, q) {
				matches = append(matches, it)
			}
		}
	}
	// 3. 1-based window ordinal.
	if len(matches) == 0 {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			for _, it := range all {
				if it["kind"] == "window" && it["ordinal"] == n {
					matches = append(matches, it)
				}
			}
		}
	}
	// 4. UUID suffix match (4..32 hex digits, dashes ignored).
	if len(matches) == 0 {
		end := strings.ToLower(strings.ReplaceAll(q, "-", ""))
		if len(end) >= 4 && len(end) <= 32 && isHexStr(end) {
			for _, it := range all {
				k := it["kind"].(string)
				id, _ := it[k+"_id"].(string)
				if _, after, ok := strings.Cut(id, ":"); ok {
					if u, err := uuid.Parse(after); err == nil {
						if strings.HasSuffix(strings.ReplaceAll(u.String(), "-", ""), end) {
							matches = append(matches, it)
						}
					}
				}
			}
		}
	}
	return matches
}

func (b *Bridge) sessionItems(ss []*ResolvedSession) []found {
	out := make([]found, len(ss))
	for i, s := range ss {
		out[i] = found{"kind": "session", "session_id": b.IDs.Rex("session", s.Key), "label": s.Label}
	}
	return out
}

func (b *Bridge) emptyWindow(w *World, searched []*ResolvedSession, ctxObj P) (wk string, cands []found, reason string) {
	if bid := ctxObj.str("block_id"); bid != "" && len(searched) == 1 {
		if _, fid := canonicalFullID(bid); fid != "" {
			bid = fid
		}
		if addr, ok := b.IDs.Herdr(bid); ok && w.ByAddr[addr] != nil && w.SessOf[addr] == searched[0].Key {
			return w.WinOf[addr], nil, ""
		}
	}
	switch len(searched) {
	case 0:
		return "", nil, "no sessions are available"
	case 1:
		s := searched[0]
		if len(s.Windows) == 0 {
			return "", nil, "session has no windows"
		}
		b.mu.Lock()
		ak := b.active[s.Key]
		b.mu.Unlock()
		if ak == "" || w.ByWin[ak] == nil || w.ByWin[ak].SessionKey != s.Key {
			ak = s.Windows[0].Key
		}
		return ak, nil, ""
	default:
		return "", b.sessionItems(searched), "multiple sessions are available. Pass -s to select one"
	}
}

func (b *Bridge) focusedBlockTarget(w *World, wk string, scope P) (found, bool) {
	win := w.ByWin[wk]
	if win == nil {
		return nil, false
	}
	b.mu.Lock()
	addr := ""
	if ws := b.wins[wk]; ws != nil {
		addr = ws.Focused
	}
	b.mu.Unlock()
	if addr == "" || w.ByAddr[addr] == nil || w.WinOf[addr] != wk {
		addr = win.Primary
	}
	targetID := b.IDs.Rex("block", addr)
	for _, it := range b.listTargets(w, "block", scope) {
		if it["block_id"] == targetID {
			return it, true
		}
	}
	return nil, false
}

func (b *Bridge) resolveEmpty(w *World, kinds []string, scope, ctxObj P) found {
	res := found{"query": ""}
	if slices.Contains(kinds, "client") {
		scopedSess := scope.str("session")
		ctxCID := ctxObj.str("client_id")
		if _, fid := canonicalFullID(ctxCID); fid != "" {
			ctxCID = fid
		}
		var apps []found
		for _, cl := range b.srv.Clients() {
			if scopedSess != "" && !cl.Attached(scopedSess) {
				continue
			}
			info := cl.Info()
			lbl, _ := info["label"].(string)
			it := found{"kind": "client", "client_id": cl.ID, "label": lbl}
			if ctxCID != "" && cl.ID == ctxCID {
				res["status"], res["target"] = "resolved", it
				return res
			}
			if kind, _ := info["kind"].(string); kind == "app" {
				apps = append(apps, it)
			}
		}
		switch len(apps) {
		case 0:
			res["status"], res["reason"] = "not_found", "no app client is connected"
		case 1:
			res["status"], res["target"] = "resolved", apps[0]
		default:
			res["status"], res["candidates"], res["reason"] = "ambiguous", apps, "multiple app clients are connected"
		}
		return res
	}
	searched := b.searchedSessions(w, scope)
	if slices.Contains(kinds, "block") {
		if wid := scope.str("window"); wid != "" {
			if wk, ok := b.IDs.Herdr(wid); ok && w.ByWin[wk] != nil {
				if it, ok := b.focusedBlockTarget(w, wk, scope); ok {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
			res["status"], res["reason"] = "not_found", "window has no blocks"
			return res
		}
		if bid := ctxObj.str("block_id"); bid != "" {
			if _, fid := canonicalFullID(bid); fid != "" {
				bid = fid
			}
			for _, it := range b.listTargets(w, "block", scope) {
				if it["block_id"] == bid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		wk, cands, why := b.emptyWindow(w, searched, ctxObj)
		if wk == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		if it, ok := b.focusedBlockTarget(w, wk, scope); ok {
			res["status"], res["target"] = "resolved", it
			return res
		}
		res["status"], res["reason"] = "not_found", "window has no blocks"
		return res
	}
	if slices.Contains(kinds, "window") {
		wk, cands, why := b.emptyWindow(w, searched, ctxObj)
		if wk == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		wid := b.IDs.Rex("window", wk)
		for _, it := range b.listTargets(w, "window", scope) {
			if it["window_id"] == wid {
				res["status"], res["target"] = "resolved", it
				return res
			}
		}
		res["status"], res["reason"] = "not_found", "window not found"
		return res
	}
	if slices.Contains(kinds, "session") {
		if sid := b.contextSessionID(w, ctxObj); sid != "" {
			for _, it := range b.listTargets(w, "session", nil) {
				if it["session_id"] == sid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		switch len(w.Sessions) {
		case 0:
			res["status"], res["reason"] = "not_found", "no sessions are available"
		case 1:
			res["status"], res["target"] = "resolved", b.sessionItems(w.Sessions)[0]
		default:
			res["status"], res["candidates"], res["reason"] = "ambiguous", b.sessionItems(w.Sessions), "multiple sessions are available"
		}
		return res
	}
	res["status"] = "not_found"
	return res
}

func (b *Bridge) resolveOne(w *World, kinds []string, scope, ctxObj P, rawQ string) found {
	q := strings.TrimSpace(rawQ)
	if q == "" {
		return b.resolveEmpty(w, kinds, scope, ctxObj)
	}
	res := found{"query": rawQ}
	if fk, fid := canonicalFullID(q); fk != "" {
		if fk == "block" && slices.Contains(kinds, "session") && !slices.Contains(kinds, "block") {
			if addr, ok := b.IDs.Herdr(fid); ok && w.ByAddr[addr] != nil {
				sid := b.IDs.Rex("session", w.SessOf[addr])
				for _, it := range b.listTargets(w, "session", nil) {
					if it["session_id"] == sid {
						res["status"], res["target"] = "resolved", it
						return res
					}
				}
			}
			res["status"] = "not_found"
			return res
		}
		if !slices.Contains(kinds, fk) {
			res["status"] = "not_found"
			return res
		}
		for _, it := range b.listTargets(w, fk, scope) {
			if id, _ := it[fk+"_id"].(string); id == fid {
				res["status"], res["target"] = "resolved", it
				return res
			}
		}
		res["status"] = "not_found"
		return res
	}
	var all []found
	for _, k := range kinds {
		all = append(all, b.listTargets(w, k, scope)...)
	}
	matches := b.matchTargets(all, q)
	switch len(matches) {
	case 0:
		res["status"] = "not_found"
	case 1:
		res["status"], res["target"] = "resolved", matches[0]
	default:
		res["status"], res["candidates"] = "ambiguous", matches
	}
	return res
}
