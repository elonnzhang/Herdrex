package herdr

import (
	"cmp"
	"context"
	"log"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// call wraps a Herdr call, turning Herdr errors into Rex errors.
func (b *Backend) call(ctx context.Context, method string, params, out any) error {
	err := b.H.Call(ctx, method, params, out)
	if he, ok := err.(*jsonapi.Error); ok {
		code := "conflict"
		if he.Code == "pane_not_found" || he.Code == "tab_not_found" || he.Code == "workspace_not_found" {
			code = "not_found"
		}
		return rex.NewError(code, he.Message, 400)
	}
	return err
}

// settle refreshes after a change so clients get session_view_changed, and
// returns the workspace's revision for the response. Some changes, such as
// zoom, are not in the snapshot signature, so an unchanged signature still
// bumps the revision.
func (b *Backend) settle(ctx context.Context, ws string) int {
	done := b.since()
	sid := b.IDs.Rex("session", ws)
	before := b.track.Rev(sid)
	if err := b.refreshAfter(ctx, done); err != nil {
		log.Printf("refresh: %v", err)
	}
	if !b.track.Alive(sid) { // workspace is gone
		return int(before)
	}
	if r := b.track.Rev(sid); r != before {
		return int(r)
	}
	return b.bump(ws)
}

// revised runs a Herdr call and answers {revision}.
func (b *Backend) revised(ctx context.Context, ws, method string, params map[string]any) (any, error) {
	if err := b.call(ctx, method, params, nil); err != nil {
		return nil, err
	}
	return map[string]any{"revision": b.settle(ctx, ws)}, nil
}

// paneOf asks Herdr for one pane, which costs it far less than a snapshot.
func (b *Backend) paneOf(ctx context.Context, pane string) (jsonapi.Pane, error) {
	x, err := b.pane(ctx, pane)
	if re, ok := err.(*rex.Error); ok && re.Code == "not_found" {
		return x, rex.NewError("not_found", "block is not in any window", 404)
	}
	return x, err
}

// blockOrFocused resolves block_id, or the focused pane of the session when it is left out.
func (b *Backend) blockOrFocused(ctx context.Context, p backend.P) (jsonapi.Pane, error) {
	if id := p.Str("block_id"); id != "" {
		ws := ""
		if sid := p.Str("session_id"); sid != "" {
			var err error
			ws, err = b.herdrID(sid, "session")
			if err != nil {
				return jsonapi.Pane{}, err
			}
		}
		h, err := b.herdrID(id, "block")
		if err != nil {
			return jsonapi.Pane{}, err
		}
		x, err := b.paneOf(ctx, h)
		if err != nil {
			return jsonapi.Pane{}, err
		}
		if ws != "" && x.WorkspaceID != ws {
			return jsonapi.Pane{}, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
		}
		return x, nil
	}
	ws, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return jsonapi.Pane{}, err
	}
	s, err := b.fresh(ctx)
	if err != nil {
		return jsonapi.Pane{}, err
	}
	tab := ""
	for _, w := range s.Workspaces {
		if w.ID == ws {
			tab = w.ActiveTabID
		}
	}
	if wid := p.Str("window_id"); wid != "" {
		if tab, err = b.herdrID(wid, "window"); err != nil {
			return jsonapi.Pane{}, err
		}
		if !tabIn(s, tab, ws) {
			return jsonapi.Pane{}, rex.NewError(rex.CodeNotFound, "window is not in the session", 404)
		}
	}
	l, err := b.H.Layout(ctx, tab)
	if err != nil {
		return jsonapi.Pane{}, err
	}
	for _, x := range s.Panes {
		if x.ID == l.Focused {
			return x, nil
		}
	}
	return jsonapi.Pane{}, rex.NewError("conflict", "session has no focused block", 409)
}

func hCreate(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	type winSpec struct {
		label  string
		layout backend.P
	}
	var specs []winSpec
	if raw, ok := p["initial_windows"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "initial_windows must be an array", 400)
		}
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, rex.NewError(rex.CodeBadRequest, "initial_windows entries must be objects", 400)
			}
			wm := backend.P(m)
			layout := wm.Obj("layout")
			if layout == nil {
				return nil, rex.NewError(rex.CodeBadRequest, "initial_windows layout is required", 400)
			}
			if err := checkLayout(layout); err != nil {
				return nil, err
			}
			if err := b.checkViewerLayout(layout); err != nil {
				return nil, err
			}
			specs = append(specs, winSpec{label: wm.Str("window_label"), layout: layout})
		}
	}
	params := map[string]any{"focus": false}
	if l := p.Str("label"); l != "" {
		params["label"] = l
	}
	var env map[string]any
	if len(specs) > 0 {
		if cwd := leafCWD(specs[0].layout); cwd != "" {
			params["cwd"] = cwd
		}
		env = b.leafEnv(specs[0].layout)
	}
	var r struct {
		Workspace jsonapi.Workspace `json:"workspace"`
		Tab       jsonapi.Tab       `json:"tab"`
		Root      jsonapi.Pane      `json:"root_pane"`
	}
	var first backend.P
	if len(specs) > 0 {
		first = specs[0].layout
	}
	rootPane, err := b.madeWith(ctx, first, func() (string, error) {
		if b.rexEnvEnabled() && !isViewerLayout(first) {
			preSID := b.IDs.NewRex("session")
			preBID := b.IDs.NewRex("block")
			params["env"] = backend.InjectRexEnvAny(env, backend.RexEnv{
				Server:    b.rexServer(),
				SessionID: preSID,
				BlockID:   preBID,
			})
			b.refreshMu.Lock()
			err := b.call(ctx, "workspace.create", params, &r)
			if err == nil {
				b.IDs.Bind("session", r.Workspace.ID, preSID)
				b.IDs.Bind("block", r.Root.ID, preBID)
				b.noteBinding("session", r.Workspace.ID, preSID)
				b.noteBinding("block", r.Root.ID, preBID)
			}
			b.refreshMu.Unlock()
			if err == nil {
				b.reportSessionID(ctx, r.Workspace.ID, preSID)
				b.reportBlockID(ctx, r.Root.ID, preBID)
			}
			return r.Root.ID, err
		}
		if len(env) > 0 {
			params["env"] = env
		}
		err := b.call(ctx, "workspace.create", params, &r)
		return r.Root.ID, err
	})
	if err != nil {
		if r.Workspace.ID != "" {
			_ = b.call(ctx, "workspace.close", map[string]any{"workspace_id": r.Workspace.ID}, nil)
			b.IDs.Unbind("session", r.Workspace.ID)
			b.IDs.Unbind("block", r.Root.ID)
		}
		return nil, err
	}
	sid := b.IDs.Rex("session", r.Workspace.ID)
	if len(specs) == 0 {
		rev := b.claimSettled(ctx, c, r.Workspace.ID, []string{b.IDs.Rex("block", r.Root.ID)})
		b.recordFocus(ctx, c, r.Workspace.ID)
		return map[string]any{
			"session_id": sid,
			"initial_windows": []any{map[string]any{
				"window_id": b.IDs.Rex("window", r.Tab.ID),
				"block_ids": []string{b.IDs.Rex("block", r.Root.ID)},
				"revision":  rev,
			}}}, nil
	}
	type createdWin struct {
		tabID  string
		blocks []string
	}
	var wins []createdWin
	var createdPanes, createdBlocks, allBlocks []string
	rollback := func() {
		_ = b.call(ctx, "workspace.close", map[string]any{"workspace_id": r.Workspace.ID}, nil)
		b.IDs.Unbind("session", r.Workspace.ID)
		b.IDs.Unbind("block", r.Root.ID)
		for _, p := range createdPanes {
			b.IDs.Unbind("block", p)
		}
		b.rollbackBlocks(createdBlocks)
	}
	if specs[0].label != "" {
		if err := b.call(ctx, "tab.rename", map[string]any{"tab_id": r.Tab.ID, "label": specs[0].label}, nil); err != nil {
			rollback()
			return nil, err
		}
	}
	blocks0, err := b.fillTracked(ctx, c, sid, rootPane, specs[0].layout, &createdPanes, &createdBlocks)
	if err != nil {
		rollback()
		return nil, err
	}
	wins = append(wins, createdWin{tabID: r.Tab.ID, blocks: blocks0})
	allBlocks = append(allBlocks, blocks0...)
	for _, spec := range specs[1:] {
		tp := map[string]any{"workspace_id": r.Workspace.ID, "focus": true}
		if spec.label != "" {
			tp["label"] = spec.label
		}
		if cwd := leafCWD(spec.layout); cwd != "" {
			tp["cwd"] = cwd
		}
		var tr tabCreateResult
		tabRoot, err := b.madeWith(ctx, spec.layout, func() (string, error) {
			tabSID := sid
			if isViewerLayout(spec.layout) {
				tabSID = ""
			}
			var err error
			tr, err = b.createTab(ctx, tabSID, tp, b.leafEnv(spec.layout))
			return tr.Root.ID, err
		})
		if err != nil {
			rollback()
			return nil, err
		}
		createdPanes = append(createdPanes, tabRoot)
		blocks, err := b.fillTracked(ctx, c, sid, tabRoot, spec.layout, &createdPanes, &createdBlocks)
		if err != nil {
			rollback()
			return nil, err
		}
		wins = append(wins, createdWin{tabID: tr.Tab.ID, blocks: blocks})
		allBlocks = append(allBlocks, blocks...)
	}
	rev := b.claimSettled(ctx, c, r.Workspace.ID, allBlocks)
	initWins := make([]any, 0, len(wins))
	for _, win := range wins {
		initWins = append(initWins, map[string]any{
			"window_id": b.IDs.Rex("window", win.tabID),
			"block_ids": win.blocks,
			"revision":  rev,
		})
	}
	b.recordFocus(ctx, c, r.Workspace.ID)
	return map[string]any{
		"session_id":      sid,
		"initial_windows": initWins,
	}, nil
}

func hDestroy(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	w, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	if err := b.call(ctx, "workspace.close", map[string]any{"workspace_id": w}, nil); err != nil {
		return nil, err
	}
	b.settle(ctx, w)
	return map[string]any{}, nil
}

func hSetLabel(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	w, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	return b.revised(ctx, w, "workspace.rename", map[string]any{"workspace_id": w, "label": p.Str("label")})
}

func hNewWindow(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	w, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	layout := p.Obj("layout")
	if layout == nil {
		layout = backend.P{"block": map[string]any{"flavor": rex.ShellFlavor}}
	}
	if err := checkLayout(layout); err != nil {
		return nil, err
	}
	if err := b.checkViewerLayout(layout); err != nil {
		return nil, err
	}
	focus := true
	if f, ok := p["focus"].(bool); ok {
		focus = f
	}
	params := map[string]any{"workspace_id": w, "focus": focus}
	if l := p.Str("window_label"); l != "" {
		params["label"] = l
	}
	if cwd := leafCWD(layout); cwd != "" {
		params["cwd"] = cwd
	}
	sid := b.IDs.Rex("session", w)
	var r tabCreateResult
	root, err := b.madeWith(ctx, layout, func() (string, error) {
		tabSID := sid
		if isViewerLayout(layout) {
			tabSID = ""
		}
		var err error
		r, err = b.createTab(ctx, tabSID, params, b.leafEnv(layout))
		return r.Root.ID, err
	})
	if err != nil {
		if r.Tab.ID != "" {
			_ = b.call(ctx, "tab.close", map[string]any{"tab_id": r.Tab.ID}, nil)
			b.IDs.Unbind("block", r.Root.ID)
		}
		return nil, err
	}
	var createdPanes, createdBlocks []string
	blocks, err := b.fillTracked(ctx, c, sid, root, layout, &createdPanes, &createdBlocks)
	if err != nil {
		_ = b.call(ctx, "tab.close", map[string]any{"tab_id": r.Tab.ID}, nil)
		for _, p := range createdPanes {
			b.IDs.Unbind("block", p)
		}
		b.IDs.Unbind("block", r.Root.ID)
		b.rollbackBlocks(createdBlocks)
		return nil, err
	}
	return map[string]any{
		"window_id": b.IDs.Rex("window", r.Tab.ID),
		"block_ids": blocks, "revision": b.claimSettled(ctx, c, w, blocks),
	}, nil
}

// checkLayout validates a Rex layout tree: block nodes need the terminal
// flavor and supported options, split nodes need a direction and both sides.
func checkLayout(n backend.P) error {
	if blk := n.Obj("block"); blk != nil {
		if blk.Str("flavor") == rex.ViewerFlavor {
			_, err := backend.ViewerPath(blk)
			return err
		}
		if f := blk.Str("flavor"); f != "" && f != rex.ShellFlavor {
			return rex.NewError("not_found", "no creator provides flavor "+f, 404)
		}
		if opts := blk.Obj("options"); opts != nil {
			if opts.Str("command") != "" {
				return rex.NewError(rex.CodeNotSupported, "Herdr panes always start the user's shell; command option is not supported", 400)
			}
			if cmd, _ := opts["command"].([]any); len(cmd) > 0 {
				return rex.NewError(rex.CodeNotSupported, "Herdr panes always start the user's shell; command option is not supported", 400)
			}
			if args, _ := opts["args"].([]any); len(args) > 0 {
				return rex.NewError(rex.CodeNotSupported, "Herdr panes always start the user's shell; args option is not supported", 400)
			}
			if opts.Str("shell") != "" {
				return rex.NewError(rex.CodeNotSupported, "Herdr panes always start the user's shell; shell option is not supported", 400)
			}
		}
		return nil
	}
	sp := n.Obj("split")
	if sp == nil {
		return rex.NewError("bad_request", "layout node needs block or split", 400)
	}
	if d := sp.Str("direction"); d != "horizontal" && d != "vertical" {
		return rex.NewError("bad_request", `split direction must be "horizontal" or "vertical"`, 400)
	}
	if r, ok := sp["ratio"].(float64); ok && (r <= 0 || r >= 1) {
		return rex.NewError("bad_request", "ratio must be between 0 and 1", 400)
	}
	if sp.Obj("before") == nil || sp.Obj("after") == nil {
		return rex.NewError("bad_request", "split needs before and after", 400)
	}
	if err := checkLayout(sp.Obj("before")); err != nil {
		return err
	}
	return checkLayout(sp.Obj("after"))
}

// leafCWD is the cwd option of the layout's first block. A file URL, the
// form pwd reports, is turned back into a path.
func leafCWD(n backend.P) string {
	for n.Obj("split") != nil {
		n = n.Obj("split").Obj("before")
	}
	cwd := n.Obj("block").Obj("options").Str("cwd")
	if u, err := url.Parse(cwd); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return cwd
}

const defaultRemotePATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// leafEnv extracts env and path_prepend options of the layout's first block
// into a Herdr env map, or nil when none were given.
func (b *Backend) leafEnv(n backend.P) map[string]any {
	for n.Obj("split") != nil {
		n = n.Obj("split").Obj("before")
	}
	opts := n.Obj("block").Obj("options")
	if opts == nil {
		return nil
	}
	var env map[string]any
	put := func(k, v string) {
		if k == "" {
			return
		}
		if env == nil {
			env = map[string]any{}
		}
		env[k] = v
	}
	switch raw := opts["env"].(type) {
	case map[string]any:
		for k, v := range raw {
			if s, ok := v.(string); ok {
				put(k, s)
			}
		}
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if k, v, ok := strings.Cut(s, "="); ok {
					put(k, v)
				}
			}
		}
	}
	if prep, _ := opts["path_prepend"].([]any); len(prep) > 0 {
		var dirs []string
		for _, item := range prep {
			if d, ok := item.(string); ok && d != "" {
				dirs = append(dirs, d)
			}
		}
		if len(dirs) > 0 {
			base, ok := env["PATH"].(string)
			if !ok {
				if b.Files != nil {
					base = cmp.Or(b.RemotePATH, defaultRemotePATH)
				} else {
					base = os.Getenv("PATH")
				}
			}
			if base != "" {
				put("PATH", strings.Join(dirs, ":")+":"+base)
			} else {
				put("PATH", strings.Join(dirs, ":"))
			}
		}
	}
	return env
}

func isViewerLayout(n backend.P) bool {
	return n != nil && backend.FirstBlockNode(n).Str("flavor") == rex.ViewerFlavor
}

func (b *Backend) rexEnvEnabled() bool { return len(b.Listeners) > 0 }

func (b *Backend) rexServer() string {
	if b.Files != nil {
		return backend.RemoteRexServer(b.Listeners)
	}
	return backend.LocalRexServer(b.Listeners)
}

type tabCreateResult struct {
	Tab  jsonapi.Tab  `json:"tab"`
	Root jsonapi.Pane `json:"root_pane"`
}

func (b *Backend) createTab(ctx context.Context, sessionID string, params, env map[string]any) (tabCreateResult, error) {
	var r tabCreateResult
	if b.rexEnvEnabled() && sessionID != "" {
		preBID := b.IDs.NewRex("block")
		params["env"] = backend.InjectRexEnvAny(env, backend.RexEnv{
			Server:    b.rexServer(),
			SessionID: sessionID,
			BlockID:   preBID,
		})
		b.refreshMu.Lock()
		err := b.call(ctx, "tab.create", params, &r)
		if err == nil {
			b.IDs.Bind("block", r.Root.ID, preBID)
			b.noteBinding("block", r.Root.ID, preBID)
		}
		b.refreshMu.Unlock()
		if err == nil {
			b.reportBlockID(ctx, r.Root.ID, preBID)
		}
		return r, err
	}
	if len(env) > 0 {
		params["env"] = env
	}
	err := b.call(ctx, "tab.create", params, &r)
	return r, err
}

// rollbackBlocks drops what the backend and Common recorded for blocks
// whose creation failed.
func (b *Backend) rollbackBlocks(blocks []string) {
	b.mu.Lock()
	for _, id := range blocks {
		delete(b.themes, id)
		delete(b.sizes, id)
		delete(b.blockWS, id)
	}
	b.mu.Unlock()
	for _, id := range blocks {
		if native, ok := b.IDs.Native(id); ok {
			b.IDs.Unbind("block", native)
		}
		b.ForgetBlock(id)
	}
}

// fillTracked builds a checked layout in the space of pane, recording every
// newly split Herdr pane in createdPanes and every touched Rex block ID in
// createdBlocks so callers can roll back on mid-flight error.
func (b *Backend) fillTracked(ctx context.Context, c *rexsvr.Client, sessionID, pane string, n backend.P, createdPanes, createdBlocks *[]string) ([]string, error) {
	if blk := n.Obj("block"); blk != nil {
		if l := strings.TrimSpace(blk.Str("label")); l != "" {
			if err := b.call(ctx, "pane.rename", map[string]any{"pane_id": pane, "label": l}, nil); err != nil {
				return nil, err
			}
		}
		blockID := b.IDs.Rex("block", pane)
		*createdBlocks = append(*createdBlocks, blockID)
		if blk.Str("flavor") == rex.ViewerFlavor {
			return []string{blockID}, nil // madeWith started it
		}
		if opts := blk.Obj("options"); opts != nil {
			if theme := opts.Obj("theme"); len(theme) > 0 {
				b.mu.Lock()
				b.themes[blockID] = theme
				b.mu.Unlock()
			}
			if sz := opts.Obj("size"); c != nil && len(sz) > 0 {
				cols, okc := sz["columns"].(float64)
				rows, okr := sz["rows"].(float64)
				if okc && okr && cols >= 1 && rows >= 1 && cols <= 65535 && rows <= 65535 {
					s := backend.Size{Cols: uint16(cols), Rows: uint16(rows)}
					if w, ok := sz["cell_width_px"].(float64); ok && w > 0 {
						s.CellWidthPx = uint32(w)
					}
					if h, ok := sz["cell_height_px"].(float64); ok && h > 0 {
						s.CellHeightPx = uint32(h)
					}
					b.WantSize(c, blockID, s)
				}
			}
			if initIn := opts.Str("initial_input"); initIn != "" {
				if err := b.sendText(ctx, pane, initIn); err != nil {
					return nil, err
				}
			}
		}
		return []string{blockID}, nil
	}
	sp := n.Obj("split")
	ratio := 0.5
	if r, ok := sp["ratio"].(float64); ok {
		ratio = r
	}
	after := sp.Obj("after")
	other, err := b.madeWith(ctx, after, func() (string, error) {
		splitSID := sessionID
		if isViewerLayout(after) {
			splitSID = ""
		}
		return b.splitPane(ctx, splitSID, pane, sp.Str("direction"), ratio, leafCWD(after), b.leafEnv(after), false)
	})
	if err != nil {
		return nil, err
	}
	*createdPanes = append(*createdPanes, other)
	first, err := b.fillTracked(ctx, c, sessionID, pane, sp.Obj("before"), createdPanes, createdBlocks)
	if err != nil {
		return nil, err
	}
	second, err := b.fillTracked(ctx, c, sessionID, other, sp.Obj("after"), createdPanes, createdBlocks)
	return append(first, second...), err
}

// splitPane puts a new pane right of (horizontal) or below (vertical) pane.
// Herdr's ratio, like Rex's, is the share of the first part.
func (b *Backend) splitPane(ctx context.Context, sessionID, pane, direction string, ratio float64, cwd string, env map[string]any, focus bool) (string, error) {
	dir := "down"
	if direction == "horizontal" {
		dir = "right"
	}
	params := map[string]any{"target_pane_id": pane, "direction": dir, "focus": focus, "ratio": ratio}
	if cwd != "" {
		params["cwd"] = cwd
	}
	var r struct {
		Pane jsonapi.Pane `json:"pane"`
	}
	if b.rexEnvEnabled() && sessionID != "" {
		preBID := b.IDs.NewRex("block")
		params["env"] = backend.InjectRexEnvAny(env, backend.RexEnv{
			Server:    b.rexServer(),
			SessionID: sessionID,
			BlockID:   preBID,
		})
		b.refreshMu.Lock()
		err := b.call(ctx, "pane.split", params, &r)
		if err == nil {
			b.IDs.Bind("block", r.Pane.ID, preBID)
			b.noteBinding("block", r.Pane.ID, preBID)
		}
		b.refreshMu.Unlock()
		if err == nil {
			b.reportBlockID(ctx, r.Pane.ID, preBID)
		}
		return r.Pane.ID, err
	}
	if len(env) > 0 {
		params["env"] = env
	}
	err := b.call(ctx, "pane.split", params, &r)
	return r.Pane.ID, err
}

// tabOp runs a tab method on window_id, or on the active window when it is left out.
func tabOp(method string, withLabel bool) handler {
	return func(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
		ws, err := b.herdrID(p.Str("session_id"), "session")
		if err != nil {
			return nil, err
		}
		var t string
		if wid := p.Str("window_id"); wid != "" {
			if t, err = b.herdrID(wid, "window"); err != nil {
				return nil, err
			}
		} else {
			s, err := b.fresh(ctx)
			if err != nil {
				return nil, err
			}
			for _, w := range s.Workspaces {
				if w.ID == ws {
					t = w.ActiveTabID
				}
			}
		}
		params := map[string]any{"tab_id": t}
		if withLabel {
			params["label"] = p.Str("label")
		}
		return b.revised(ctx, ws, method, params)
	}
}

func hFocusBlock(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	x, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	// Only a move into a float needs the previous tiled zoom state.
	var l *jsonapi.LayoutNode
	if _, floating := b.floatOf(x.TabID, x.ID); floating {
		l, err = b.H.Layout(ctx, x.TabID)
		if err != nil {
			return nil, err
		}
	}
	if w := b.currentWorkspace(ctx, x.WorkspaceID); w != nil && w.ActiveTabID != x.TabID {
		if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": x.TabID}, nil); err != nil {
			return nil, err
		}
	}
	if err := b.focusPaneWithZoom(ctx, x.TabID, x.ID, l); err != nil {
		return nil, err
	}
	if fl, isFl := b.floatOf(x.TabID, x.ID); isFl {
		if fl.Minimized {
			b.setMinimized(x.TabID, fl.LayerID, false)
		}
		b.raise(x.TabID, fl.LayerID)
	}
	return map[string]any{"revision": b.settle(ctx, x.WorkspaceID)}, nil
}

// collectSplitIDs returns every split ID in layout n in pre-order.
func (b *Backend) collectSplitIDs(tab string, n *jsonapi.LayoutNode, path []bool, out []string) []string {
	if n == nil || n.First == nil {
		return out
	}
	out = append(out, splitID(b.IDs, tab, path))
	out = b.collectSplitIDs(tab, n.First, append(append([]bool{}, path...), false), out)
	return b.collectSplitIDs(tab, n.Second, append(append([]bool{}, path...), true), out)
}

func nodeAt(n *jsonapi.LayoutNode, pth []bool) *jsonapi.LayoutNode {
	for _, right := range pth {
		if n == nil {
			return nil
		}
		if right {
			n = n.Second
		} else {
			n = n.First
		}
	}
	return n
}

// hNewSplit splits the anchor block and builds layout in the new part.
// Herdr always puts the new pane right of or below the anchor, so side
// "before" swaps the two panes before the layout is built.
func hNewSplit(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if p.Str("anchor_id") != "" && p.Str("window_id") != "" {
		return nil, rex.NewError("bad_request", "send anchor_id or window_id, not both", 400)
	}
	if a := p.Str("anchor_id"); strings.HasPrefix(a, "split:") {
		return nil, rex.NewError(rex.CodeNotSupported, "Herdr can only split a block, not a split", 400)
	}
	if d := p.Str("direction"); d != "horizontal" && d != "vertical" {
		return nil, rex.NewError("bad_request", `direction must be "horizontal" or "vertical"`, 400)
	}
	if s := p.Str("side"); s != "before" && s != "after" {
		return nil, rex.NewError("bad_request", `side must be "before" or "after"`, 400)
	}
	layout := p.Obj("layout")
	if layout == nil {
		return nil, rex.NewError("bad_request", "layout is required", 400)
	}
	if err := checkLayout(layout); err != nil {
		return nil, err
	}
	if err := b.checkViewerLayout(layout); err != nil {
		return nil, err
	}
	ratio := 0.5
	if r, ok := p["ratio"].(float64); ok {
		if r <= 0 || r >= 1 {
			return nil, rex.NewError("bad_request", "ratio must be between 0 and 1", 400)
		}
		ratio = r
	}
	anchor, err := b.blockOrFocused(ctx, backend.P{
		"block_id": p.Str("anchor_id"), "session_id": p.Str("session_id"),
		"window_id": p.Str("window_id"),
	})
	if err != nil {
		return nil, err
	}
	if _, ok := b.floatOf(anchor.TabID, anchor.ID); ok {
		return nil, rex.NewError(rex.CodeNotSupported, "Herdr floats one block per layer: cannot split a floating block", 400)
	}
	beforeLayout, err := b.H.Layout(ctx, anchor.TabID)
	if err != nil {
		return nil, err
	}
	focus, _ := p["focus"].(bool)
	needTabFocus := false
	if focus {
		w := b.currentWorkspace(ctx, anchor.WorkspaceID)
		needTabFocus = w != nil && w.ActiveTabID != anchor.TabID
	}
	sid := b.IDs.Rex("session", anchor.WorkspaceID)
	pane, err := b.madeWith(ctx, layout, func() (string, error) {
		splitSID := sid
		if isViewerLayout(layout) {
			splitSID = ""
		}
		return b.splitPane(ctx, splitSID, anchor.ID, p.Str("direction"), ratio, leafCWD(layout), b.leafEnv(layout), focus)
	})
	if err != nil {
		return nil, err
	}
	createdPanes := []string{pane}
	var createdBlocks []string
	rollback := func() {
		for _, p := range slices.Backward(createdPanes) {
			_ = b.call(ctx, "pane.close", map[string]any{"pane_id": p}, nil)
			b.IDs.Unbind("block", p)
		}
		b.rollbackBlocks(createdBlocks)
	}
	if p.Str("side") == "before" {
		src, dst := anchor.ID, pane
		if focus {
			src, dst = pane, anchor.ID
		}
		if err := b.call(ctx, "pane.swap", map[string]any{"source_pane_id": src, "target_pane_id": dst}, nil); err != nil {
			rollback()
			return nil, err
		}
	}
	blocks, err := b.fillTracked(ctx, c, sid, pane, layout, &createdPanes, &createdBlocks)
	if err != nil {
		rollback()
		return nil, err
	}
	if focus {
		if needTabFocus {
			if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": anchor.TabID}, nil); err != nil {
				rollback()
				return nil, err
			}
		}
		if err := b.focusPaneWithZoom(ctx, anchor.TabID, pane, beforeLayout); err != nil {
			rollback()
			return nil, err
		}
	} else if p.Str("side") == "before" && beforeLayout.Focused != "" && beforeLayout.Focused != anchor.ID {
		if err := b.focusPaneWithZoom(ctx, anchor.TabID, beforeLayout.Focused, beforeLayout); err != nil {
			rollback()
			return nil, err
		}
	}
	l, err := b.H.Layout(ctx, anchor.TabID)
	if err != nil {
		rollback()
		return nil, err
	}
	splitIDs := []string{}
	herdrDir := "down"
	if p.Str("direction") == "horizontal" {
		herdrDir = "right"
	}
	firstPane, _ := b.IDs.Native(blocks[0])
	beforeP, afterP := anchor.ID, firstPane
	if p.Str("side") == "before" {
		beforeP, afterP = firstPane, anchor.ID
	}
	if pth, ok := splitPath(l, herdrDir, beforeP, afterP); ok {
		splitIDs = b.collectSplitIDs(anchor.TabID, nodeAt(l, pth), pth, nil)
	}
	return map[string]any{
		"anchor_id": b.IDs.Rex("block", anchor.ID), "block_ids": blocks,
		"split_ids": splitIDs, "revision": b.claimSettled(ctx, c, anchor.WorkspaceID, blocks),
	}, nil
}

func hBlockClose(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if p.Str("block_id") != "" && p.Str("window_id") != "" {
		return nil, rex.NewError(rex.CodeBadRequest, "send block_id or window_id, not both", 400)
	}
	ws, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	x, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	if x.WorkspaceID != ws {
		return nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	if keepLast, _ := p["keep_last"].(bool); keepLast {
		s, err := b.fresh(ctx)
		if err != nil {
			return nil, err
		}
		count := 0
		for _, pane := range s.Panes {
			if pane.TabID == x.TabID {
				count++
			}
		}
		if count <= 1 {
			return nil, rex.NewError(rex.CodeConflict, "cannot close the only block left in the window", 409)
		}
	}
	_, wasFloat := b.floatOf(x.TabID, x.ID)
	b.mu.Lock()
	prevTZ := b.tiledZoom[x.TabID]
	b.mu.Unlock()
	if err := b.call(ctx, "pane.close", map[string]any{"pane_id": x.ID}, nil); err != nil {
		return nil, err
	}
	b.afterPaneClosed(ctx, x.TabID, x.ID, wasFloat, prevTZ)
	return map[string]any{"block_id": b.IDs.Rex("block", x.ID), "revision": b.settle(ctx, x.WorkspaceID)}, nil
}

func hSetBlockLabel(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if p.Str("block_id") == "" {
		return nil, rex.NewError("bad_request", "block_id is required", 400)
	}
	x, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	params := map[string]any{"pane_id": x.ID}
	if l := strings.TrimSpace(p.Str("label")); l != "" { // no label clears Herdr's manual label
		params["label"] = l
	}
	return b.revised(ctx, x.WorkspaceID, "pane.rename", params)
}

func hZoom(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if p.Str("block_id") != "" && p.Str("window_id") != "" {
		return nil, rex.NewError(rex.CodeBadRequest, "send block_id or window_id, not both", 400)
	}
	ws, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	x, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	if x.WorkspaceID != ws {
		return nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	l, err := b.H.Layout(ctx, x.TabID)
	if err != nil {
		return nil, err
	}
	focusChanged := false
	if p.Str("block_id") != "" {
		if w := b.currentWorkspace(ctx, ws); w != nil && w.ActiveTabID != x.TabID {
			if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": x.TabID}, nil); err != nil {
				return nil, err
			}
			focusChanged = true
		}
		if l.Focused != x.ID {
			if err := b.focusPaneWithZoom(ctx, x.TabID, x.ID, l); err != nil {
				return nil, err
			}
			l.Focused = x.ID
			l.Zoomed = false
			focusChanged = true
		}
		if fl, isFl := b.floatOf(x.TabID, x.ID); isFl {
			if fl.Minimized {
				b.setMinimized(x.TabID, fl.LayerID, false)
				focusChanged = true
			}
			if b.raise(x.TabID, fl.LayerID) {
				focusChanged = true
			}
		}
	}
	blockID := b.IDs.Rex("block", x.ID)
	if _, isFloat := b.floatOf(x.TabID, x.ID); isFloat {
		b.mu.Lock()
		wasZoomed := b.floatZoom[x.TabID] == x.ID
		wantZoom := !wasZoomed
		if z, ok := p["zoom"].(bool); ok {
			wantZoom = z
		}
		if wantZoom {
			b.floatZoom[x.TabID] = x.ID
		} else if wasZoomed {
			delete(b.floatZoom, x.TabID)
		}
		b.mu.Unlock()
		if !focusChanged && wantZoom == wasZoomed {
			return map[string]any{"block_id": blockID, "zoomed": wantZoom, "revision": b.currentRev(ws)}, nil
		}
		return map[string]any{"block_id": blockID, "zoomed": wantZoom, "revision": b.settle(ctx, ws)}, nil
	}
	b.mu.Lock()
	wasTiled := b.tiledZoom[x.TabID] == x.ID
	b.mu.Unlock()
	curZoom := (l.Focused == x.ID && l.Zoomed) || wasTiled
	wantZoom := !curZoom
	if z, ok := p["zoom"].(bool); ok {
		wantZoom = z
	}
	mode := "off"
	if wantZoom {
		mode = "on"
	}
	var r struct {
		Zoom struct {
			Zoomed bool `json:"zoomed"`
		} `json:"zoom"`
	}
	if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": x.ID, "mode": mode}, &r); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if wantZoom {
		b.tiledZoom[x.TabID] = x.ID
	} else {
		delete(b.tiledZoom, x.TabID)
	}
	delete(b.zoomedFromFloat, x.TabID)
	b.mu.Unlock()
	if !focusChanged && wantZoom == curZoom {
		return map[string]any{"block_id": blockID, "zoomed": wantZoom, "revision": b.revision(ctx, ws)}, nil
	}
	return map[string]any{
		"block_id": blockID, "zoomed": wantZoom,
		"revision": b.settle(ctx, ws),
	}, nil
}

func hSwap(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	ws, err := b.herdrID(p.Str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	a, err := b.herdrID(p.Str("block_id"), "block")
	if err != nil {
		return nil, err
	}
	o, err := b.herdrID(p.Str("other_block_id"), "block")
	if err != nil {
		return nil, err
	}
	x, err := b.paneOf(ctx, a)
	if err != nil {
		return nil, err
	}
	y, err := b.paneOf(ctx, o)
	if err != nil {
		return nil, err
	}
	if x.WorkspaceID != ws || y.WorkspaceID != ws {
		return nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	if a == o {
		return map[string]any{"revision": b.currentRev(ws)}, nil
	}
	var activeTab string
	if w := b.currentWorkspace(ctx, ws); w != nil {
		activeTab = w.ActiveTabID
	}
	if x.TabID == y.TabID {
		if err := b.swapSameTab(ctx, x.TabID, a, o, activeTab); err != nil {
			return nil, err
		}
	} else {
		if err := b.swapCrossTab(ctx, x.TabID, a, y.TabID, o, activeTab); err != nil {
			return nil, err
		}
	}
	return map[string]any{"revision": b.settle(ctx, ws)}, nil
}

// swapSameTab swaps two panes within the same Herdr tab while trading their
// floating-layer slots and maintaining Rex's dual-zoom and focus invariants.
func (b *Backend) swapSameTab(ctx context.Context, tab, a, o, activeTab string) error {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()

	layout, err := b.H.Layout(ctx, tab)
	if err != nil {
		return err
	}
	prevFocus := layout.Focused
	b.mu.Lock()
	aIdx := b.floatIndexLocked(tab, a)
	oIdx := b.floatIndexLocked(tab, o)
	aMin := aIdx >= 0 && b.floats[tab][aIdx].Minimized
	oMin := oIdx >= 0 && b.floats[tab][oIdx].Minimized
	prevTZ := b.tiledZoom[tab]
	if prevTZ == "" && layout.Zoomed && prevFocus != "" && b.floatIndexLocked(tab, prevFocus) < 0 {
		prevTZ = prevFocus
	}
	b.mu.Unlock()

	wantFocus := prevFocus
	if wantFocus == a && oMin {
		if !aMin {
			wantFocus = o
		} else {
			wantFocus = ""
		}
	} else if wantFocus == o && aMin {
		if !oMin {
			wantFocus = a
		} else {
			wantFocus = ""
		}
	}

	// Herdr focuses the source pane; pass wantFocus as source when it is one
	// of the swapped panes so no extra pane.focus call is needed.
	src, dst := a, o
	if wantFocus == o {
		src, dst = o, a
	}
	var sw struct {
		Swap struct {
			Changed bool   `json:"changed"`
			Reason  string `json:"reason"`
		} `json:"swap"`
	}
	if err := b.call(ctx, "pane.swap", map[string]any{"source_pane_id": src, "target_pane_id": dst}, &sw); err != nil {
		return err
	}
	if sw.Swap.Reason != "" && !sw.Swap.Changed {
		return rex.NewError(rex.CodeConflict, "pane.swap rejected: "+sw.Swap.Reason, 409)
	}

	b.mu.Lock()
	b.swapFloatsLocked(tab, a, tab, o)
	wantHerdrZoom := b.reconcileTabZoomAfterSwapLocked(tab, "", prevTZ, wantFocus)
	delete(b.layoutCache, tab)
	b.mu.Unlock()

	if wantFocus == "" {
		if after, err := b.H.Layout(ctx, tab); err == nil {
			if vis := b.visiblePanes(after, tab, ""); len(vis) > 0 {
				wantFocus = vis[0]
				b.mu.Lock()
				wantHerdrZoom = b.reconcileTabZoomAfterSwapLocked(tab, "", prevTZ, wantFocus)
				b.mu.Unlock()
			}
		}
	}

	if wantFocus != "" && wantFocus != src {
		if err := b.call(ctx, "pane.focus", map[string]any{"pane_id": wantFocus}, nil); err != nil {
			log.Printf("swap: refocus %s: %v", wantFocus, err)
		}
		if wantHerdrZoom {
			if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": wantFocus, "mode": "on"}, nil); err != nil {
				log.Printf("swap: rezoom %s: %v", wantFocus, err)
			}
		}
	} else if wantHerdrZoom {
		if after, err := b.H.Layout(ctx, tab); err == nil && !after.Zoomed {
			if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": wantFocus, "mode": "on"}, nil); err != nil {
				log.Printf("swap: rezoom %s: %v", wantFocus, err)
			}
		}
	} else if layout.Zoomed && src == prevFocus {
		// Herdr keeps zoom active when source_pane_id was already zoomed, but
		// the block moved into a floating layer where Herdr zoom must be off.
		if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": src, "mode": "off"}, nil); err != nil {
			log.Printf("swap: unzoom %s: %v", src, err)
		}
	}

	if activeTab != "" && tab != activeTab {
		if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": activeTab}, nil); err != nil {
			log.Printf("swap: restore active tab %s: %v", activeTab, err)
		}
	}
	return nil
}

// swapCrossTab swaps pane a (in tabA) with pane o (in tabB) across two tabs of
// the same workspace under refreshMu so concurrent refreshes never observe a
// half-swapped state or prune an in-flight floating layer.
func (b *Backend) swapCrossTab(ctx context.Context, tabA, a, tabB, o, activeTab string) error {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()

	layoutA, err := b.H.Layout(ctx, tabA)
	if err != nil {
		return err
	}
	layoutB, err := b.H.Layout(ctx, tabB)
	if err != nil {
		return err
	}
	prevFocusA, prevFocusB := layoutA.Focused, layoutB.Focused
	b.mu.Lock()
	aIdx := b.floatIndexLocked(tabA, a)
	oIdx := b.floatIndexLocked(tabB, o)
	aMin := aIdx >= 0 && b.floats[tabA][aIdx].Minimized
	oMin := oIdx >= 0 && b.floats[tabB][oIdx].Minimized
	prevTZA := b.tiledZoom[tabA]
	if prevTZA == "" && layoutA.Zoomed && prevFocusA != "" && b.floatIndexLocked(tabA, prevFocusA) < 0 {
		prevTZA = prevFocusA
	}
	prevTZB := b.tiledZoom[tabB]
	if prevTZB == "" && layoutB.Zoomed && prevFocusB != "" && b.floatIndexLocked(tabB, prevFocusB) < 0 {
		prevTZB = prevFocusB
	}
	b.mu.Unlock()

	// Herdr refuses pane.move into or out of a zoomed tab (reason: zoomed_tab).
	unzoomedA, unzoomedB := false, false
	restoreUnzoomed := func() {
		if unzoomedA && prevFocusA != "" {
			_ = b.call(ctx, "pane.zoom", map[string]any{"pane_id": prevFocusA, "mode": "on"}, nil)
		}
		if unzoomedB && prevFocusB != "" {
			_ = b.call(ctx, "pane.zoom", map[string]any{"pane_id": prevFocusB, "mode": "on"}, nil)
		}
		if activeTab != "" {
			_ = b.call(ctx, "tab.focus", map[string]any{"tab_id": activeTab}, nil)
		}
	}
	if layoutA.Zoomed && prevFocusA != "" {
		if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": prevFocusA, "mode": "off"}, nil); err != nil {
			return err
		}
		unzoomedA = true
	}
	if layoutB.Zoomed && prevFocusB != "" {
		if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": prevFocusB, "mode": "off"}, nil); err != nil {
			restoreUnzoomed()
			return err
		}
		unzoomedB = true
	}

	if err := b.swapPanesCrossTab(ctx, tabA, a, layoutA, tabB, o, layoutB); err != nil {
		restoreUnzoomed()
		return err
	}

	wantFocusA := prevFocusA
	if wantFocusA == a {
		if aMin {
			wantFocusA = ""
		} else {
			wantFocusA = o
		}
	}
	wantFocusB := prevFocusB
	if wantFocusB == o {
		if oMin {
			wantFocusB = ""
		} else {
			wantFocusB = a
		}
	}

	b.mu.Lock()
	b.swapFloatsLocked(tabA, a, tabB, o)
	wantZoomA := b.reconcileTabZoomAfterSwapLocked(tabA, a, prevTZA, wantFocusA)
	wantZoomB := b.reconcileTabZoomAfterSwapLocked(tabB, o, prevTZB, wantFocusB)
	delete(b.layoutCache, tabA)
	delete(b.layoutCache, tabB)
	b.mu.Unlock()

	restoreTab := func(tab, departed, prevTZ, wantFocus string, wantZoom bool) {
		if wantFocus == "" {
			if after, err := b.H.Layout(ctx, tab); err == nil {
				if vis := b.visiblePanes(after, tab, ""); len(vis) > 0 {
					wantFocus = vis[0]
					b.mu.Lock()
					wantZoom = b.reconcileTabZoomAfterSwapLocked(tab, departed, prevTZ, wantFocus)
					b.mu.Unlock()
				}
			}
		}
		if wantFocus == "" {
			return
		}
		if err := b.call(ctx, "pane.focus", map[string]any{"pane_id": wantFocus}, nil); err != nil {
			log.Printf("swap: refocus %s: %v", wantFocus, err)
		}
		if wantZoom {
			if err := b.call(ctx, "pane.zoom", map[string]any{"pane_id": wantFocus, "mode": "on"}, nil); err != nil {
				log.Printf("swap: rezoom %s: %v", wantFocus, err)
			}
		}
	}
	restoreTab(tabA, a, prevTZA, wantFocusA, wantZoomA)
	restoreTab(tabB, o, prevTZB, wantFocusB, wantZoomB)
	if activeTab != "" {
		if err := b.call(ctx, "tab.focus", map[string]any{"tab_id": activeTab}, nil); err != nil {
			log.Printf("swap: restore active tab %s: %v", activeTab, err)
		}
	}
	return nil
}

// firstLeaf returns the first pane ID in layout subtree n.
func firstLeaf(n *jsonapi.LayoutNode) string {
	for n != nil {
		if n.Type == "pane" || n.First == nil {
			return n.PaneID
		}
		n = n.First
	}
	return ""
}

// parentSlot locates pane's parent split in root and returns a leaf in its
// sibling subtree, the split direction, ratio, and whether pane was First.
func parentSlot(root *jsonapi.LayoutNode, pane string) (anchor, dir string, ratio float64, before, ok bool) {
	if root == nil || root.Type == "pane" || root.First == nil {
		return "", "", 0, false, false
	}
	if (root.First.Type == "pane" || root.First.First == nil) && root.First.PaneID == pane {
		return firstLeaf(root.Second), root.Direction, root.Ratio, true, true
	}
	if (root.Second.Type == "pane" || root.Second.First == nil) && root.Second.PaneID == pane {
		return firstLeaf(root.First), root.Direction, root.Ratio, false, true
	}
	if a, d, r, bef, found := parentSlot(root.First, pane); found {
		return a, d, r, bef, true
	}
	return parentSlot(root.Second, pane)
}

func (b *Backend) movePaneChecked(ctx context.Context, pane string, dest map[string]any, focus bool) error {
	var r struct {
		Move struct {
			Changed bool   `json:"changed"`
			Reason  string `json:"reason"`
		} `json:"move_result"`
	}
	if err := b.call(ctx, "pane.move", map[string]any{"pane_id": pane, "destination": dest, "focus": focus}, &r); err != nil {
		return err
	}
	if r.Move.Reason != "" && !r.Move.Changed {
		return rex.NewError(rex.CodeConflict, "pane.move rejected: "+r.Move.Reason, 409)
	}
	return nil
}

// swapPanesCrossTab moves a from tabA to tabB and o from tabB to tabA within
// the same workspace, preserving both tabs (including single-pane tabs) and
// each pane's layout slot. Callers hold refreshMu and must unzoom both tabs first.
func (b *Backend) swapPanesCrossTab(ctx context.Context, tabA, a string, layoutA *jsonapi.LayoutNode, tabB, o string, layoutB *jsonapi.LayoutNode) error {
	countA := len(leaves(layoutA, nil))
	countB := len(leaves(layoutB, nil))

	if countB >= 2 || countA >= 2 {
		if countB < 2 {
			tabA, tabB = tabB, tabA
			a, o = o, a
			layoutA, layoutB = layoutB, layoutA
		}
		anchor, dir, ratio, before, ok := parentSlot(layoutB, o)
		if !ok || anchor == "" {
			return rex.NewError(rex.CodeConflict, "cannot locate target pane slot", 409)
		}
		if dir != "right" && dir != "down" {
			dir = "right"
		}
		if ratio <= 0 || ratio >= 1 {
			ratio = 0.5
		}
		if err := b.movePaneChecked(ctx, o, map[string]any{
			"type": "tab", "tab_id": tabA, "split": "right", "target_pane_id": a, "ratio": 0.5,
		}, false); err != nil {
			return err
		}
		if err := b.movePaneChecked(ctx, a, map[string]any{
			"type": "tab", "tab_id": tabB, "split": dir, "target_pane_id": anchor, "ratio": ratio,
		}, false); err != nil {
			_ = b.movePaneChecked(ctx, o, map[string]any{
				"type": "tab", "tab_id": tabB, "split": dir, "target_pane_id": anchor, "ratio": ratio,
			}, false)
			if before {
				_ = b.call(ctx, "pane.swap", map[string]any{"source_pane_id": o, "target_pane_id": anchor}, nil)
			}
			return err
		}
		if before {
			if err := b.call(ctx, "pane.swap", map[string]any{"source_pane_id": a, "target_pane_id": anchor}, nil); err != nil {
				log.Printf("swap: reorder %s and %s in %s: %v", a, anchor, tabB, err)
			}
		}
		return nil
	}

	// Both tabs hold a single pane: split a temporary pane in tabA so neither
	// tab closes while its pane moves out.
	tmp, err := b.splitPane(ctx, "", a, "horizontal", 0.5, "", nil, false)
	if err != nil {
		return err
	}
	if err := b.movePaneChecked(ctx, a, map[string]any{
		"type": "tab", "tab_id": tabB, "split": "right", "target_pane_id": o, "ratio": 0.5,
	}, false); err != nil {
		_ = b.call(ctx, "pane.close", map[string]any{"pane_id": tmp}, nil)
		return err
	}
	if err := b.movePaneChecked(ctx, o, map[string]any{
		"type": "tab", "tab_id": tabA, "split": "right", "target_pane_id": tmp, "ratio": 0.5,
	}, false); err != nil {
		_ = b.movePaneChecked(ctx, a, map[string]any{
			"type": "tab", "tab_id": tabA, "split": "right", "target_pane_id": tmp, "ratio": 0.5,
		}, false)
		_ = b.call(ctx, "pane.close", map[string]any{"pane_id": tmp}, nil)
		return err
	}
	_ = b.call(ctx, "pane.close", map[string]any{"pane_id": tmp}, nil)
	return nil
}

// placement is a list_blocks item. Like Rex, it leaves owner out when the
// block has none.
func (b *Backend) placement(p jsonapi.Pane) backend.SessionDescribeBlockResultBlockInfo {
	blk := paneBlock(b.IDs, p, b.kindOf(p))
	return backend.SessionDescribeBlockResultBlockInfo{
		Placement: "placed", WindowID: backend.Ptr(b.IDs.Rex("window", p.TabID)),
		BlockID: blk.BlockID, Label: backend.Val(blk.Label), CreatorName: blk.CreatorName,
		Flavor: blk.Flavor, HostID: blk.HostID, Drop: blk.Drop, Owner: backend.Optional(b.Owner(*blk.BlockID)),
	}
}

func (b *Backend) SessionListBlocks(ctx context.Context, _ *rexsvr.Client, p *backend.SessionListBlocksParams) (*backend.SessionListBlocksResult, error) {
	wid, err := b.herdrID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	s, err := b.currentIndex(ctx)
	if err != nil {
		return nil, err
	}
	ws := s.byID[wid]
	if ws == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+p.SessionID, 404)
	}
	out := make([]backend.SessionDescribeBlockResultBlockInfo, len(ws.panes))
	for i, idx := range ws.panes {
		out[i] = b.placement(s.Panes[idx])
	}
	return &backend.SessionListBlocksResult{Blocks: out}, nil
}

func (b *Backend) describeBlock(ctx context.Context, id string) (*backend.SessionDescribeBlockResult, error) {
	pane, err := b.herdrID(id, "block")
	if err != nil {
		return nil, err
	}
	x, err := b.pane(ctx, pane)
	if re, ok := err.(*rex.Error); ok && re.Code == "not_found" {
		return nil, rex.NewError("not_found", "block not found", 404)
	}
	if err != nil {
		return nil, err
	}
	return &backend.SessionDescribeBlockResult{Block: b.placement(x)}, nil
}

// hasPane reports whether the subtree holds the pane.
func hasPane(n *jsonapi.LayoutNode, pane string) bool {
	if n == nil {
		return false
	}
	if n.Type == "pane" || n.First == nil {
		return n.PaneID == pane
	}
	return hasPane(n.First, pane) || hasPane(n.Second, pane)
}

// splitPath finds the innermost split in dir with before in its first
// side and after in its second. The path uses false for first, true for second.
func splitPath(n *jsonapi.LayoutNode, dir, before, after string) ([]bool, bool) {
	if n == nil || n.First == nil {
		return nil, false
	}
	if pth, ok := splitPath(n.First, dir, before, after); ok {
		return append([]bool{false}, pth...), true
	}
	if pth, ok := splitPath(n.Second, dir, before, after); ok {
		return append([]bool{true}, pth...), true
	}
	if n.Direction == dir && hasPane(n.First, before) && hasPane(n.Second, after) {
		return []bool{}, true
	}
	return nil, false
}

// hResizePane moves a border between two blocks. Rex names the border by
// the blocks on each side. Herdr names it by a path in the layout tree.
func hResizePane(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	before, err := b.herdrID(p.Str("before_block_id"), "block")
	if err != nil {
		return nil, err
	}
	after, err := b.herdrID(p.Str("after_block_id"), "block")
	if err != nil {
		return nil, err
	}
	ratio := p.Num("ratio")
	if before == after || ratio <= 0 || ratio >= 1 {
		return nil, rex.NewError("bad_request", "need two different blocks and 0 < ratio < 1", 400)
	}
	pn, err := b.paneOf(ctx, before)
	if err != nil {
		return nil, err
	}
	tab, ws := pn.TabID, pn.WorkspaceID
	if b.rebalance(tab, c.ID) { // keep the widths from before the float
		return map[string]any{"revision": b.bump(ws)}, nil
	}
	root, err := b.H.Layout(ctx, tab)
	if err != nil {
		return nil, err
	}
	dir := "down"
	if p.Str("direction") == "horizontal" {
		dir = "right"
	}
	pth, ok := splitPath(root, dir, before, after)
	if !ok {
		return nil, rex.NewError("bad_request", "no split between these blocks", 400)
	}
	if err := b.call(ctx, "layout.set_split_ratio", map[string]any{"tab_id": tab, "path": pth, "ratio": ratio}, nil); err != nil {
		return nil, err
	}
	return map[string]any{"revision": b.bump(ws)}, nil
}
