package tmux

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

func boundsOf(raw json.RawMessage) ([4]float64, error) {
	bounds := [4]float64{0.15, 0.15, 0.7, 0.7}
	if len(raw) > 0 && string(raw) != "null" {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return bounds, badRequest("invalid bounds")
		}
		var ok bool
		if bounds, ok = backend.ParseBounds(v); !ok {
			return bounds, badRequest("invalid bounds: must be finite within [0, 1]")
		}
	}
	return bounds, nil
}

func (b *Backend) rexID(id *string, kind string) (string, error) {
	if id == nil || *id == "" {
		return "", nil
	}
	return b.tmuxID(*id, kind)
}

// blockOrFocused finds the block named by bid, or the focused block of the
// window wid, or of the session's active window.
func (b *Backend) blockOrFocused(ctx context.Context, sid string, bid, wid *string) (*ResolvedBlock, *World, error) {
	if bid != nil && *bid != "" {
		addr, w, err := b.checkBlockInSession(ctx, sid, *bid)
		if err != nil {
			return nil, nil, err
		}
		return w.ByAddr[addr], w, nil
	}
	addr, err := b.focusedAddr(ctx, sid, backend.Val(wid))
	if err != nil {
		return nil, nil, err
	}
	w := b.snapshot()
	var blk *ResolvedBlock
	if w != nil {
		blk = w.ByAddr[addr]
	}
	if blk == nil {
		return nil, nil, rex.NewError(rex.CodeConflict, "session has no focused block", 409)
	}
	return blk, w, nil
}

func (b *Backend) resolveWindowInSession(w *World, sk string, wid *string) (*ResolvedWindow, error) {
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	wk := ""
	if wid != nil && *wid != "" {
		var err error
		if wk, err = b.tmuxID(*wid, "window"); err != nil {
			return nil, err
		}
	} else {
		b.mu.Lock()
		wk = b.active[sk]
		b.mu.Unlock()
		if wk == "" && len(s.Windows) > 0 {
			wk = s.Windows[0].Key
		}
	}
	win := w.ByWin[wk]
	if win == nil || win.SessionKey != sk {
		return nil, rex.NewError(rex.CodeNotFound, "window not in session", 404)
	}
	return win, nil
}

// selectWindow makes win the window tmux shows in its session, unless it is.
func (b *Backend) selectWindow(ctx context.Context, sk string, win *ResolvedWindow) error {
	b.mu.Lock()
	cur := b.active[sk] == win.Key && win.NativeWindowActive
	b.mu.Unlock()
	if cur {
		return nil
	}
	return tmuxError(b.D.SelectWindow(ctx, sk, win.TmuxID))
}

// activate records win as the active window of the session and tells the
// clients, when it was not.
func (b *Backend) activate(sk string, win *ResolvedWindow) {
	b.mu.Lock()
	changed := b.active[sk] != win.Key
	b.active[sk] = win.Key
	if changed {
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", win.Key))
	}
	b.mu.Unlock()
	if changed {
		b.sessionEvent(b.IDs.Rex("session", sk), backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", win.Key)})
	}
}

func (b *Backend) activeWindow(w *World, sk string) *ResolvedWindow {
	s := w.BySess[sk]
	b.mu.Lock()
	ak := b.active[sk]
	b.mu.Unlock()
	if win := w.ByWin[ak]; win != nil && win.SessionKey == sk {
		return win
	}
	if s != nil && len(s.Windows) > 0 {
		return s.Windows[0]
	}
	return nil
}

func revision(r int64) *backend.SessionCloseLayerResult {
	return &backend.SessionCloseLayerResult{Revision: r}
}

// removeOpenItems removes the items manifest ViewerArgv wrote beside the
// control socket of the viewer spec starts, for a viewer that never read it.
func (b *Backend) removeOpenItems(spec spawnSpec) {
	for i := 0; i+1 < len(spec.argv); i++ {
		if spec.argv[i] == "--" {
			return
		}
		if spec.argv[i] == "--control" {
			if sock := spec.argv[i+1]; b.ViewerDir != "" && filepath.Dir(sock) == filepath.Clean(b.ViewerDir) && strings.HasSuffix(sock, ".sock") {
				os.Remove(backend.OpenItemsFile(sock))
			}
			return
		}
	}
}

// Attaching.

func (b *Backend) SessionAttachAll(ctx context.Context, c *server.Client, p *backend.SessionAttachAllParams) (*backend.SessionAttachAllResult, error) {
	if err := b.Srv.AttachAll(c, p.EventScope); err != nil {
		return nil, err
	}
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	return &backend.SessionAttachAllResult{Sessions: ss}, nil
}

func (b *Backend) SessionBootstrap(ctx context.Context, c *server.Client, p *backend.SessionBootstrapParams) (*backend.SessionBootstrapResult, error) {
	if len(p.DataTickets) > 8 {
		return nil, badRequest("data_tickets must be an array of at most 8 entries")
	}
	for _, t := range p.DataTickets {
		if t.CreatorName == "" || t.DataRefID == "" {
			return nil, badRequest("data_tickets entries need creator_name and data_ref_id strings")
		}
	}
	if err := b.Srv.AttachAll(c, p.EventScope); err != nil {
		return nil, err
	}
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	status, err := b.ServerStatus(ctx, c)
	if err != nil {
		return nil, err
	}
	out := &backend.SessionBootstrapResult{
		ClientID:     c.ID,
		ServerStatus: *status,
		AttachAll:    backend.SessionAttachAllResult{Sessions: ss},
	}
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
			a, err := b.attach(ctx, c, []string{pick})
			if err != nil {
				return nil, err
			}
			if len(a) == 0 {
				return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+pick, 404)
			}
			out.SelectedSession = &backend.SelectedSession{Session: a[0].Session, View: a[0].View}
			attached = a
		}
	}
	out.DataTickets = backend.BootstrapTickets(ctx, b.Srv, c, attached, p.DataTickets)
	return out, nil
}

// Sessions.

func (b *Backend) SessionCreate(ctx context.Context, c *server.Client, p *backend.SessionCreateParams) (*backend.SessionCreateResult, error) {
	type winSpec struct {
		label  string
		layout backend.P
	}
	var specs []winSpec
	for _, iw := range p.InitialWindows {
		layout, err := b.layoutOf(iw.Layout, false)
		if err != nil {
			return nil, err
		}
		specs = append(specs, winSpec{label: cleanOptionVal(backend.Val(iw.WindowLabel)), layout: layout})
	}
	if len(specs) == 0 {
		specs = []winSpec{{layout: backend.P{"block": map[string]any{"flavor": rex.ShellFlavor}}}}
	}
	sp0 := b.leafSpawnSpec(ctx, specs[0].layout, b.defaultCWD())

	if _, err := b.current(ctx); err != nil {
		b.removeOpenItems(sp0)
		return nil, tmuxError(err)
	}
	rawLabel := cleanOptionVal(backend.Val(p.Label))
	var displayLabel, tmuxName string
	b.mu.Lock()
	w := b.world
	taken := func(prefix, name string, existing func(s *ResolvedSession) bool) bool {
		if b.creatingSess[prefix+strings.ToLower(name)] > 0 {
			return true
		}
		if w != nil {
			for _, s := range w.Sessions {
				if existing(s) {
					return true
				}
			}
		}
		return false
	}
	nameTaken := func(n string) bool {
		if w != nil && w.TmuxSessionNames[n] {
			return true
		}
		return taken("name:", n, func(s *ResolvedSession) bool { return s.Name == n })
	}
	labelTaken := func(l string) bool {
		return taken("label:", l, func(s *ResolvedSession) bool {
			return strings.EqualFold(s.Label, l) || strings.EqualFold(s.Name, l)
		})
	}
	pick := func(base string, isTaken func(string) bool) string {
		if !isTaken(base) {
			return base
		}
		for n := 2; ; n++ {
			if cand := fmt.Sprintf("%s-%d", base, n); !isTaken(cand) {
				return cand
			}
		}
	}
	if rawLabel != "" {
		displayLabel = rawLabel
		tmuxName = pick(sanitizeTmuxSessionName(rawLabel), nameTaken)
	} else {
		gc := b.git
		if b.Files != nil {
			gc = nil
		}
		displayLabel = pick(backend.ProjectName(sp0.cwd, b.home, gc), labelTaken)
		tmuxName = pick(sanitizeTmuxSessionName(displayLabel), nameTaken)
	}
	nameKey, labelKey := "name:"+strings.ToLower(tmuxName), "label:"+strings.ToLower(displayLabel)
	b.creatingSess[nameKey]++
	b.creatingSess[labelKey]++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		for _, k := range []string{nameKey, labelKey} {
			if b.creatingSess[k] <= 1 {
				delete(b.creatingSess, k)
			} else {
				b.creatingSess[k]--
			}
		}
		b.mu.Unlock()
	}()

	np := spawnParams(sp0)
	if specs[0].layout.Obj("split") != nil {
		// Leave room for nested splits to be created before ClaimCreated applies
		// the target window size computed from each leaf's WantSize.
		np.Width, np.Height = 0, 0
	}
	np.SessionName, np.WindowName = tmuxName, specs[0].label
	res0, err := b.spawnSession(ctx, np, sp0.viewer)
	if err != nil {
		b.removeOpenItems(sp0)
		return nil, tmuxError(err)
	}
	sk := res0.SessionID
	sid := b.IDs.Rex("session", sk)
	var created []string
	var started []spawnSpec
	rollback := func() {
		_ = b.D.KillSession(ctx, sk)
		b.IDs.Unbind("session", sk)
		b.IDs.Unbind("block", res0.PaneID)
		for _, id := range created {
			if native, ok := b.IDs.Native(id); ok {
				b.IDs.Unbind("block", native)
			}
		}
		for _, sp := range started {
			b.removeOpenItems(sp)
		}
		b.mu.Lock()
		for _, id := range created {
			delete(b.themes, id)
		}
		b.mu.Unlock()
	}
	started = append(started, sp0)
	if displayLabel != tmuxName {
		if err := b.D.SetOption(ctx, "session", sk, "@rex_session_label", displayLabel); err != nil {
			rollback()
			return nil, tmuxError(err)
		}
		if err := b.D.SetOption(ctx, "session", sk, "@rex_synced_name", tmuxName); err != nil {
			rollback()
			return nil, tmuxError(err)
		}
	}
	type createdWin struct {
		key    string
		blocks []string
	}
	var wins []createdWin
	var allBlocks []string
	blocks, nested0, fillSpecs, err := b.fillLayout(ctx, c, sid, res0.PaneID, specs[0].layout, sp0.cwd)
	started = append(started, fillSpecs...)
	created = append(created, blocks...)
	if err != nil {
		for _, pair := range nested0 {
			b.IDs.Unbind("block", pair[1])
		}
		rollback()
		return nil, err
	}
	wins = append(wins, createdWin{res0.WindowID, blocks})
	allBlocks = append(allBlocks, blocks...)
	for _, spec := range specs[1:] {
		sp := b.leafSpawnSpec(ctx, spec.layout, b.defaultCWD())
		started = append(started, sp)
		wp := spawnParams(sp)
		wp.SessionID, wp.WindowName, wp.Detached = sk, spec.label, true
		wres, err := b.spawnWindow(ctx, sid, wp, sp.viewer)
		if err != nil {
			rollback()
			return nil, tmuxError(err)
		}
		blocks, nested, fillSpecs, err := b.fillLayout(ctx, c, sid, wres.PaneID, spec.layout, sp.cwd)
		started = append(started, fillSpecs...)
		created = append(created, blocks...)
		if err != nil {
			for _, pair := range nested {
				b.IDs.Unbind("block", pair[1])
			}
			b.IDs.Unbind("block", wres.PaneID)
			rollback()
			return nil, err
		}
		wins = append(wins, createdWin{wres.WindowID, blocks})
		allBlocks = append(allBlocks, blocks...)
	}
	b.mu.Lock()
	b.active[sk] = res0.WindowID
	b.mu.Unlock()
	b.settle(ctx, sk)
	b.ClaimCreated(c, sid, b.liveBlocks(allBlocks)...)
	rev := b.rev(sk)
	out := &backend.SessionCreateResult{SessionID: sid}
	for _, win := range wins {
		out.InitialWindows = append(out.InitialWindows, backend.SessionCreateResultInitialWindow{
			WindowID: b.IDs.Rex("window", win.key), BlockIDs: win.blocks, Revision: rev,
		})
	}
	return out, nil
}

func (b *Backend) SessionDestroy(ctx context.Context, _ *server.Client, p *backend.SessionDestroyParams) error {
	sk, _, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return err
	}
	b.track.Destroying(p.SessionID)
	if err := b.D.KillSession(ctx, sk); err != nil {
		return tmuxError(err)
	}
	b.settle(ctx, sk)
	return nil
}

func (b *Backend) SessionSetLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetLabelParams) (*backend.SessionSetLabelResult, error) {
	sk, w, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	lbl := cleanOptionVal(backend.Val(p.Label))
	name := s.Name
	if lbl != "" {
		name = sanitizeTmuxSessionName(lbl)
	}
	if name != s.Name {
		base := name
		for n := 2; w.TmuxSessionNames[name] || slices.ContainsFunc(w.Sessions, func(o *ResolvedSession) bool { return o.Key != sk && o.Name == name }); n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		if err := b.D.RenameSession(ctx, sk, name); err != nil {
			return nil, tmuxError(err)
		}
	}
	synced := ""
	if lbl != "" {
		synced = name
	}
	if err := b.D.SetOption(ctx, "session", sk, "@rex_session_label", lbl); err != nil {
		return nil, tmuxError(err)
	}
	if err := b.D.SetOption(ctx, "session", sk, "@rex_synced_name", synced); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionMove(ctx context.Context, _ *server.Client, p *backend.SessionMoveParams) error {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return err
	}
	before, err := b.rexID(p.BeforeSessionID, "session")
	if err != nil {
		return err
	}
	next, ok := backend.ReorderList(sessionKeys(w), sk, before)
	if !ok {
		return rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	if err := b.D.SetOption(ctx, "server", "", "@rex_session_order", strings.Join(next, ",")); err != nil {
		return tmuxError(err)
	}
	b.mu.Lock()
	b.wantSessOrd = next
	b.mu.Unlock()
	_ = b.Refresh(ctx)
	return nil
}

func (b *Backend) SessionListClients(ctx context.Context, _ *server.Client, p *backend.SessionListClientsParams) (*backend.SessionListClientsResult, error) {
	if _, _, _, err := b.session(ctx, p.SessionID); err != nil {
		return nil, err
	}
	out := &backend.SessionListClientsResult{Clients: []backend.SessionListClientsResultClientInfo{}}
	for _, cl := range b.Srv.Clients() {
		if !cl.Attached(p.SessionID) {
			continue
		}
		var info backend.SessionListClientsResultClientInfo
		if err := backend.Convert(cl.Describe(p.SessionID), &info); err != nil {
			return nil, err
		}
		out.Clients = append(out.Clients, info)
	}
	return out, nil
}

// Windows.

func (b *Backend) SessionNewWindow(ctx context.Context, c *server.Client, p *backend.SessionNewWindowParams) (*backend.SessionNewWindowResult, error) {
	sk, _, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	layout, err := b.layoutOf(p.Layout, false)
	if err != nil {
		return nil, err
	}
	focus := p.Focus == nil || *p.Focus
	fallbackCWD := ""
	if len(s.Windows) > 0 {
		if win := s.Windows[0]; len(win.Blocks) > 0 {
			fallbackCWD = pwdOf(&win.Blocks[0])
		}
	}
	if fallbackCWD == "" || fallbackCWD == "/" {
		fallbackCWD = b.defaultCWD()
	}
	sp0 := b.leafSpawnSpec(ctx, layout, fallbackCWD)
	np := spawnParams(sp0)
	np.SessionID, np.WindowName, np.Detached = sk, cleanOptionVal(backend.Val(p.WindowLabel)), !focus
	sid := b.IDs.Rex("session", sk)
	res, err := b.spawnWindow(ctx, sid, np, sp0.viewer)
	if err != nil {
		b.removeOpenItems(sp0)
		return nil, tmuxError(err)
	}
	blocks, nested, fillSpecs, err := b.fillLayout(ctx, c, sid, res.PaneID, layout, sp0.cwd)
	if err != nil {
		_ = b.D.KillWindow(ctx, res.WindowID)
		for _, pair := range nested {
			b.IDs.Unbind("block", pair[1])
		}
		b.IDs.Unbind("block", res.PaneID)
		b.forgetThemes(blocks)
		b.removeOpenItems(sp0)
		for _, sp := range fillSpecs {
			b.removeOpenItems(sp)
		}
		return nil, err
	}
	if focus {
		b.mu.Lock()
		b.active[sk] = res.WindowID
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", res.WindowID))
		b.mu.Unlock()
	}
	b.settle(ctx, sk)
	b.ClaimCreated(c, p.SessionID, b.liveBlocks(blocks)...)
	rev := b.rev(sk)
	return &backend.SessionNewWindowResult{WindowID: backend.Ptr(b.IDs.Rex("window", res.WindowID)), BlockIDs: blocks, Revision: rev}, nil
}

func (b *Backend) SessionCloseWindow(ctx context.Context, _ *server.Client, p *backend.SessionCloseWindowParams) (*backend.SessionCloseWindowResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.WindowID)
	if err != nil {
		return nil, err
	}
	for _, blk := range win.Blocks {
		if blk.Float {
			_ = b.D.KillWindow(ctx, blk.TmuxWindow)
		}
	}
	if err := b.D.KillWindow(ctx, win.TmuxID); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionSetWindowLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetWindowLabelParams) (*backend.SessionSetWindowLabelResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.WindowID)
	if err != nil {
		return nil, err
	}
	if err := b.D.RenameWindow(ctx, win.TmuxID, cleanOptionVal(backend.Val(p.Label))); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionFocusWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusWindowParams) (*backend.SessionFocusWindowResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.WindowID)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	changed := b.active[sk] != win.Key
	b.mu.Unlock()
	if err := b.selectWindow(ctx, sk, win); err != nil {
		return nil, err
	}
	b.activate(sk, win)
	rev := b.rev(sk)
	if changed {
		rev = b.settle(ctx, sk)
	}
	return revision(rev), nil
}

func (b *Backend) focusWindowCycle(ctx context.Context, sid string, delta int, wrapP *bool) (*backend.SessionCloseLayerResult, error) {
	sk, w, s, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	cur := b.activeWindow(w, sk)
	idx := slices.IndexFunc(s.Windows, func(x *ResolvedWindow) bool { return x.Key == cur.Key })
	next := s.Windows[backend.StepIdx(max(idx, 0), delta, len(s.Windows), wrapP != nil && *wrapP)]
	if next.Key == cur.Key {
		return revision(b.rev(sk)), nil
	}
	if err := b.selectWindow(ctx, sk, next); err != nil {
		return nil, err
	}
	b.activate(sk, next)
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionFocusNextWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusNextWindowParams) (*backend.SessionFocusNextWindowResult, error) {
	return b.focusWindowCycle(ctx, p.SessionID, 1, p.Wrap)
}

func (b *Backend) SessionFocusPreviousWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusPreviousWindowParams) (*backend.SessionFocusPreviousWindowResult, error) {
	return b.focusWindowCycle(ctx, p.SessionID, -1, p.Wrap)
}

func (b *Backend) SessionMoveWindow(ctx context.Context, _ *server.Client, p *backend.SessionMoveWindowParams) (*backend.SessionMoveWindowResult, error) {
	sk, w, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.WindowID)
	if err != nil {
		return nil, err
	}
	var beforeWin *ResolvedWindow
	if p.BeforeWindowID != nil && *p.BeforeWindowID != "" {
		bk, err := b.tmuxID(*p.BeforeWindowID, "window")
		if err != nil {
			return nil, err
		}
		if beforeWin = w.ByWin[bk]; beforeWin == nil || beforeWin.SessionKey != sk {
			return nil, rex.NewError(rex.CodeNotFound, "window not in session", 404)
		}
	}
	cur := make([]string, len(s.Windows))
	for i, x := range s.Windows {
		cur[i] = x.Key
	}
	beforeKey, beforeID := "", ""
	if beforeWin != nil {
		beforeKey, beforeID = beforeWin.Key, beforeWin.TmuxID
	}
	next, ok := backend.ReorderList(cur, win.Key, beforeKey)
	if !ok {
		return nil, rex.NewError(rex.CodeNotFound, "window not in session", 404)
	}
	if slices.Equal(cur, next) {
		return revision(b.rev(sk)), nil
	}
	if err := b.D.MoveWindow(ctx, sk, win.TmuxID, sk, beforeID, false); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionTransferWindow(ctx context.Context, _ *server.Client, p *backend.SessionTransferWindowParams) (*backend.SessionTransferWindowResult, error) {
	fromSK, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	toSK, err := b.tmuxID(p.ToSessionID, "session")
	if err != nil {
		return nil, err
	}
	if fromSK == toSK {
		return nil, badRequest("to_session_id must differ from session_id")
	}
	wk, err := b.tmuxID(p.WindowID, "window")
	if err != nil {
		return nil, err
	}
	win, toSess := w.ByWin[wk], w.BySess[toSK]
	if win == nil || toSess == nil {
		return nil, rex.NewError(rex.CodeNotFound, "window or target session not found", 404)
	}
	if win.SessionKey != fromSK {
		return nil, rex.NewError(rex.CodeNotFound, "window not in source session", 404)
	}
	beforeID := ""
	if p.BeforeWindowID != nil && *p.BeforeWindowID != "" {
		bk, err := b.tmuxID(*p.BeforeWindowID, "window")
		if err != nil {
			return nil, err
		}
		bw := w.ByWin[bk]
		if bw == nil || bw.SessionKey != toSK {
			return nil, rex.NewError(rex.CodeNotFound, "before_window_id not in target session", 404)
		}
		beforeID = bw.TmuxID
	}
	focus := p.Focus != nil && *p.Focus
	fromSID, toSID := b.IDs.Rex("session", fromSK), b.IDs.Rex("session", toSK)
	fromBefore, toBefore := b.track.Rev(fromSID), b.track.Rev(toSID)
	// No refresh reads the server while the window's floats and its tiles
	// are in two sessions.
	moved := func() error {
		b.transferMu.Lock()
		defer b.transferMu.Unlock()
		for _, blk := range win.Blocks {
			if blk.Float {
				if err := b.D.MoveWindow(ctx, fromSK, blk.TmuxWindow, toSK, "", false); err != nil {
					return err
				}
			}
		}
		return b.D.MoveWindow(ctx, fromSK, win.TmuxID, toSK, beforeID, focus)
	}()
	if moved != nil {
		_ = b.Refresh(ctx)
		return nil, tmuxError(moved)
	}
	if focus {
		b.mu.Lock()
		b.active[toSK] = win.Key
		b.mu.Unlock()
	}
	_ = b.Refresh(ctx)
	fromRev, fromAlive := b.track.Rev(fromSID), b.track.Alive(fromSID)
	toRev, toAlive := b.track.Rev(toSID), b.track.Alive(toSID)
	if fromAlive && fromRev == fromBefore {
		fromRev = b.bump(fromSK)
	}
	if toAlive && toRev == toBefore {
		toRev = b.bump(toSK)
	}
	if !fromAlive {
		fromRev = max(fromBefore, fromRev)
	}
	return &backend.SessionTransferWindowResult{Revision: fromRev, ToRevision: toRev}, nil
}

// liveBlocks is the blocks that are still there after the refresh that
// followed their creation: a program that exited at once took its pane. It
// forgets the themes of the others.
func (b *Backend) liveBlocks(blocks []string) []string {
	w := b.snapshot()
	var live, gone []string
	for _, id := range blocks {
		if addr, ok := b.IDs.Native(id); ok && w != nil && w.ByAddr[addr] != nil {
			live = append(live, id)
		} else {
			gone = append(gone, id)
		}
	}
	b.forgetThemes(gone)
	return live
}

func (b *Backend) forgetThemes(blocks []string) {
	if len(blocks) == 0 {
		return
	}
	b.mu.Lock()
	for _, id := range blocks {
		delete(b.themes, id)
	}
	b.mu.Unlock()
}

// Blocks.

func (b *Backend) SessionNewSplit(ctx context.Context, c *server.Client, p *backend.SessionNewSplitParams) (*backend.SessionNewSplitResult, error) {
	if backend.Val(p.AnchorID) != "" && backend.Val(p.WindowID) != "" {
		return nil, badRequest("send anchor_id or window_id, not both")
	}
	if strings.HasPrefix(backend.Val(p.AnchorID), "split:") {
		return nil, notSupported("split anchor is not supported")
	}
	if p.Direction != "horizontal" && p.Direction != "vertical" {
		return nil, badRequest(`direction must be "horizontal" or "vertical"`)
	}
	if p.Side != "before" && p.Side != "after" {
		return nil, badRequest(`side must be "before" or "after"`)
	}
	layout, err := b.layoutOf(p.Layout, true)
	if err != nil {
		return nil, err
	}
	ratio := 0.5
	if p.Ratio != nil {
		if *p.Ratio <= 0 || *p.Ratio >= 1 {
			return nil, badRequest("ratio must be between 0 and 1")
		}
		ratio = *p.Ratio
	}
	anchor, w, err := b.blockOrFocused(ctx, p.SessionID, p.AnchorID, p.WindowID)
	if err != nil {
		return nil, err
	}
	if anchor.Float {
		return nil, badRequest("cannot split a floating block")
	}
	sk, wk := w.SessOf[anchor.Addr], w.WinOf[anchor.Addr]
	win := w.ByWin[wk]
	sp0 := b.leafSpawnSpec(ctx, layout, cmp.Or(pwdOf(anchor), b.defaultCWD()))
	np := spawnParams(sp0)
	np.TargetPane, np.Horizontal, np.Before, np.Percent = anchor.Addr, p.Direction == "horizontal", p.Side == "before", splitPercent(ratio, p.Side)
	sid := b.IDs.Rex("session", sk)
	res, err := b.spawnSplit(ctx, sid, np, sp0.viewer)
	if err != nil {
		b.removeOpenItems(sp0)
		return nil, tmuxError(err)
	}
	blocks, nested, fillSpecs, err := b.fillLayout(ctx, c, sid, res.PaneID, layout, sp0.cwd)
	if err != nil {
		for _, pair := range slices.Backward(nested) {
			_ = b.D.KillPane(ctx, pair[1])
			b.IDs.Unbind("block", pair[1])
		}
		_ = b.D.KillPane(ctx, res.PaneID)
		b.IDs.Unbind("block", res.PaneID)
		b.forgetThemes(blocks)
		b.removeOpenItems(sp0)
		for _, sp := range fillSpecs {
			b.removeOpenItems(sp)
		}
		return nil, err
	}
	if p.Focus != nil && *p.Focus {
		if err := b.selectWindow(ctx, sk, win); err != nil {
			return nil, err
		}
		_ = b.D.SelectPane(ctx, res.PaneID, false)
		b.mu.Lock()
		b.stateLocked(wk).Focused = res.PaneID
		b.mu.Unlock()
		b.activate(sk, win)
	}
	b.settle(ctx, sk)
	b.ClaimCreated(c, p.SessionID, b.liveBlocks(blocks)...)
	rev := b.rev(sk)
	splitIDs := []string{}
	if cur := b.snapshot(); cur != nil && cur.ByWin[wk] != nil {
		for _, pair := range append([][2]string{{anchor.Addr, res.PaneID}}, nested...) {
			if id := splitIDForPair(b.IDs, cur.ByWin[wk].Layout, wk+"/", pair[0], pair[1]); id != "" && !slices.Contains(splitIDs, id) {
				splitIDs = append(splitIDs, id)
			}
		}
	}
	return &backend.SessionNewSplitResult{
		AnchorID: backend.Ptr(b.IDs.Rex("block", anchor.Addr)), BlockIDs: blocks, SplitIDs: splitIDs, Revision: rev,
	}, nil
}

// SessionNewBlock knows the one flavor tmux has, a shell; a tmux pane always
// lies in a window, so a block that no window holds cannot be made. Known
// creators' flavors answer not_supported, as herdr and hc answer.
func (b *Backend) SessionNewBlock(ctx context.Context, _ *server.Client, p *backend.SessionNewBlockParams) (*backend.SessionNewBlockResult, error) {
	if _, _, _, err := b.session(ctx, p.SessionID); err != nil {
		return nil, err
	}
	if p.Flavor == "" {
		return nil, badRequest("flavor is required")
	}
	if p.Flavor == rex.ShellFlavor || strings.HasPrefix(p.Flavor, "com.superlogical.") {
		return nil, notSupported("tmux cannot make a block that no window holds")
	}
	return nil, rex.NewError(rex.CodeNotFound, "no creator provides flavor "+p.Flavor, 404)
}

var floatKeys = []string{"@rex_float_parent", "@rex_float_layer", "@rex_float_bounds", "@rex_float_min", "@rex_float_z"}

// clearFloat makes the pane an ordinary one: it no longer lies over a window.
func (b *Backend) clearFloat(ctx context.Context, addr string) error {
	for _, k := range floatKeys {
		if err := b.D.SetOption(ctx, "pane", addr, k, ""); err != nil {
			return tmuxError(err)
		}
	}
	return nil
}

func (b *Backend) setFloat(ctx context.Context, addr, parent, layer string, bounds [4]float64, z int) error {
	for k, v := range map[string]string{
		"@rex_float_parent": parent,
		"@rex_float_layer":  layer,
		"@rex_float_bounds": formatBounds(bounds),
		"@rex_float_z":      strconv.Itoa(z),
	} {
		if err := b.D.SetOption(ctx, "pane", addr, k, v); err != nil {
			return tmuxError(err)
		}
	}
	return nil
}

func nextFloatZ(win *ResolvedWindow) int {
	z := 0
	for _, blk := range win.Blocks {
		if blk.Float {
			z = max(z, blk.Pane.FloatZ)
		}
	}
	return z + 1
}

// dock makes the first float of win the window itself, when the last tiled
// block of win is about to go: it takes over the window's identity.
func (b *Backend) dock(ctx context.Context, win *ResolvedWindow) error {
	if len(win.Floats) == 0 {
		return nil
	}
	f := win.Floats[0]
	var fw string
	for _, blk := range win.Blocks {
		if blk.Addr == f.PaneID {
			fw = blk.TmuxWindow
		}
	}
	if fw == "" {
		return nil
	}
	if err := b.D.SetOption(ctx, "window", fw, "@rex_win_key", win.Key); err != nil {
		return tmuxError(err)
	}
	if win.Tmux.Name != "" {
		_ = b.D.RenameWindow(ctx, fw, win.Tmux.Name)
	}
	if win.Tmux.Active {
		_ = b.D.SelectWindow(ctx, win.SessionKey, fw)
	}
	return b.clearFloat(ctx, f.PaneID)
}

func (b *Backend) BlockClose(ctx context.Context, _ *server.Client, p *backend.BlockCloseParams) (*backend.BlockCloseResult, error) {
	if backend.Val(p.BlockID) != "" && backend.Val(p.WindowID) != "" {
		return nil, badRequest("send block_id or window_id, not both")
	}
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, p.WindowID)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if p.KeepLast != nil && *p.KeepLast && win != nil && len(win.Blocks) <= 1 {
		return nil, rex.NewError(rex.CodeConflict, "cannot close last block in window when keep_last is true", 409)
	}
	if !blk.Float && len(win.tiledBlocks()) == 1 {
		if err := b.dock(ctx, win); err != nil {
			return nil, err
		}
	}
	if err := b.D.KillPane(ctx, blk.Addr); err != nil {
		return nil, tmuxError(err)
	}
	return &backend.BlockCloseResult{BlockID: b.IDs.Rex("block", blk.Addr), Revision: b.settle(ctx, sk)}, nil
}

func (b *Backend) SessionSetBlockLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetBlockLabelParams) (*backend.SessionSetBlockLabelResult, error) {
	if backend.Val(p.BlockID) == "" {
		return nil, badRequest("block_id is required")
	}
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	if err := b.D.SetOption(ctx, "pane", blk.Addr, "@rex_label", cleanOptionVal(backend.Val(p.Label))); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, w.SessOf[blk.Addr])), nil
}

func (b *Backend) placement(w *World, blk ResolvedBlock) backend.SessionDescribeBlockResultBlockInfo {
	bid := b.IDs.Rex("block", blk.Addr)
	return backend.SessionDescribeBlockResultBlockInfo{
		BlockID:     &bid,
		Label:       blk.Label,
		CreatorName: backend.Ptr(blk.Kind.Creator),
		Flavor:      backend.Ptr(blk.Kind.Flavor),
		Ui:          blk.Kind.UI,
		Drop:        blk.Kind.Drop,
		HostID:      backend.Ptr(b.IDs.HostID),
		Placement:   "placed",
		WindowID:    backend.Ptr(b.IDs.Rex("window", w.WinOf[blk.Addr])),
		Owner:       backend.Optional(b.Owner(bid)),
	}
}

func (b *Backend) SessionListBlocks(ctx context.Context, _ *server.Client, p *backend.SessionListBlocksParams) (*backend.SessionListBlocksResult, error) {
	_, w, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	out := &backend.SessionListBlocksResult{Blocks: []backend.SessionDescribeBlockResultBlockInfo{}}
	for _, win := range s.Windows {
		for _, blk := range win.Blocks {
			out.Blocks = append(out.Blocks, b.placement(w, blk))
		}
	}
	return out, nil
}

func (b *Backend) SessionDescribeBlock(ctx context.Context, c *server.Client, p *backend.SessionDescribeBlockParams) (*backend.SessionDescribeBlockResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.BlockID))
	if err != nil {
		return nil, err
	}
	api := b.creator.API
	if w.ByAddr[addr].Kind.Creator == rex.ViewerCreator {
		api = backend.ViewerBlockAPI()
	}
	if c != nil {
		api = backend.APIForRevision(api, c.Revision())
	}
	return &backend.SessionDescribeBlockResult{Block: b.placement(w, *w.ByAddr[addr]), API: &api}, nil
}

func (b *Backend) SessionDetachBlock(ctx context.Context, _ *server.Client, p *backend.SessionDetachBlockParams) (*backend.SessionDetachBlockResult, error) {
	if backend.Val(p.BlockID) == "" {
		return nil, badRequest("block_id is required")
	}
	if _, _, err := b.checkBlockInSession(ctx, p.SessionID, *p.BlockID); err != nil {
		return nil, err
	}
	return nil, notSupported("tmux cannot detach a block from its window")
}

func (b *Backend) SessionFocusBlock(ctx context.Context, _ *server.Client, p *backend.SessionFocusBlockParams) (*backend.SessionFocusBlockResult, error) {
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if blk.Float && blk.Pane.FloatMinimized {
		if err := b.D.SetOption(ctx, "pane", blk.Addr, "@rex_float_min", ""); err != nil {
			return nil, tmuxError(err)
		}
	}
	if err := b.selectWindow(ctx, sk, win); err != nil {
		return nil, err
	}
	b.mu.Lock()
	ws := b.stateLocked(wk)
	keepZoom := ws.ZoomedAddr == blk.Addr
	wasZoomed := ws.ZoomedAddr != ""
	changed := ws.focusAddr(win, blk.Addr) || (blk.Float && blk.Pane.FloatMinimized)
	b.mu.Unlock()
	if !blk.Float {
		if wasZoomed && !keepZoom && len(win.tiledBlocks()) > 1 {
			_ = b.D.SetZoom(ctx, win.TmuxID, blk.Addr, false)
		}
		if err := b.D.SelectPane(ctx, blk.Addr, keepZoom); err != nil {
			return nil, tmuxError(err)
		}
	}
	b.activate(sk, win)
	if changed {
		return revision(b.settle(ctx, sk)), nil
	}
	return revision(b.rev(sk)), nil
}

func (b *Backend) SessionZoomBlock(ctx context.Context, _ *server.Client, p *backend.SessionZoomBlockParams) (*backend.SessionZoomBlockResult, error) {
	if backend.Val(p.BlockID) != "" && backend.Val(p.WindowID) != "" {
		return nil, badRequest("send block_id or window_id, not both")
	}
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, p.WindowID)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if backend.Val(p.BlockID) != "" {
		if err := b.selectWindow(ctx, sk, win); err != nil {
			return nil, err
		}
	}
	wantZoom := func(was bool) bool {
		if p.Zoom != nil {
			return *p.Zoom
		}
		return !was
	}
	bid := backend.Ptr(b.IDs.Rex("block", blk.Addr))
	if blk.Float {
		if blk.Pane.FloatMinimized {
			return nil, rex.NewError(rex.CodeConflict, "cannot zoom a minimized layer", 409)
		}
		b.mu.Lock()
		ws := b.stateLocked(wk)
		was := ws.FloatZoomAddr == blk.Addr
		ws.focusAddr(win, blk.Addr)
		if wantZoom(was) {
			ws.FloatZoomAddr = blk.Addr
		} else if was {
			ws.FloatZoomAddr = ""
		}
		zoomed := ws.FloatZoomAddr == blk.Addr
		b.mu.Unlock()
		b.activate(sk, win)
		return &backend.SessionZoomBlockResult{BlockID: bid, Zoomed: zoomed, Revision: b.bump(sk)}, nil
	}
	b.mu.Lock()
	was := b.stateLocked(wk).ZoomedAddr == blk.Addr
	b.mu.Unlock()
	want := wantZoom(was)
	multi := len(win.tiledBlocks()) > 1
	if multi {
		if want && win.Tmux.Zoomed && win.Primary != blk.Addr {
			_ = b.D.SetZoom(ctx, win.TmuxID, win.Primary, false)
		}
		if err := b.D.SetZoom(ctx, win.TmuxID, blk.Addr, want); err != nil {
			return nil, tmuxError(err)
		}
	}
	b.mu.Lock()
	ws := b.stateLocked(wk)
	ws.focusAddr(win, blk.Addr)
	if want {
		ws.ZoomedAddr = blk.Addr
	} else if ws.ZoomedAddr == blk.Addr {
		ws.ZoomedAddr = ""
	}
	zoomed := ws.ZoomedAddr == blk.Addr
	b.mu.Unlock()
	b.activate(sk, win)
	var rev int64
	if multi {
		rev = b.settle(ctx, sk)
	} else {
		rev = b.bump(sk)
	}
	return &backend.SessionZoomBlockResult{BlockID: bid, Zoomed: zoomed, Revision: rev}, nil
}

type floatMeta struct {
	parent    string
	layer     string
	bounds    [4]float64
	minimized bool
	z         int
}

func floatMetaOf(win *ResolvedWindow, blk *ResolvedBlock) floatMeta {
	fl, _ := win.floatOf(blk.Addr)
	return floatMeta{
		parent:    cmp.Or(blk.Pane.FloatParent, win.Key),
		layer:     fl.LayerID,
		bounds:    fl.Bounds,
		minimized: fl.Minimized,
		z:         blk.Pane.FloatZ,
	}
}

func (b *Backend) applyFloatMeta(ctx context.Context, addr string, m floatMeta) error {
	if err := b.setFloat(ctx, addr, m.parent, m.layer, m.bounds, m.z); err != nil {
		return err
	}
	minVal := ""
	if m.minimized {
		minVal = "1"
	}
	if err := b.D.SetOption(ctx, "pane", addr, "@rex_float_min", minVal); err != nil {
		return tmuxError(err)
	}
	return nil
}

func (b *Backend) SessionSwapBlocks(ctx context.Context, _ *server.Client, p *backend.SessionSwapBlocksParams) (*backend.SessionSwapBlocksResult, error) {
	a, _, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.BlockID))
	if err != nil {
		return nil, err
	}
	o, w, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.OtherBlockID))
	if err != nil {
		return nil, err
	}
	if a == o {
		return nil, badRequest("cannot swap blocks")
	}
	wkA, wkO := w.WinOf[a], w.WinOf[o]
	sk := w.SessOf[a]
	if wkA == "" || wkO == "" || sk == "" || sk != w.SessOf[o] {
		return nil, badRequest("blocks must be in the same session")
	}
	blkA, blkO := w.ByAddr[a], w.ByAddr[o]
	winA, winO := w.ByWin[wkA], w.ByWin[wkO]
	var metaA, metaO *floatMeta
	if blkA.Float {
		m := floatMetaOf(winA, blkA)
		metaA = &m
	}
	if blkO.Float {
		m := floatMetaOf(winO, blkO)
		metaO = &m
	}
	if !blkA.Float && winA.Tmux.Zoomed && len(winA.tiledBlocks()) > 1 {
		_ = b.D.SetZoom(ctx, winA.TmuxID, winA.Primary, false)
	}
	if !blkO.Float && winO.Tmux.Zoomed && winO.Key != winA.Key && len(winO.tiledBlocks()) > 1 {
		_ = b.D.SetZoom(ctx, winO.TmuxID, winO.Primary, false)
	}
	// Keep Refresh from reading the server between SwapPane and transferring
	// @rex_float_* user options between the swapped panes.
	swapped := func() error {
		b.transferMu.Lock()
		defer b.transferMu.Unlock()
		if err := b.D.SwapPane(ctx, a, o); err != nil {
			return tmuxError(err)
		}
		if metaO != nil {
			if err := b.applyFloatMeta(ctx, a, *metaO); err != nil {
				return err
			}
		} else if metaA != nil {
			if err := b.clearFloat(ctx, a); err != nil {
				return err
			}
		}
		if metaA != nil {
			if err := b.applyFloatMeta(ctx, o, *metaA); err != nil {
				return err
			}
		} else if metaO != nil {
			if err := b.clearFloat(ctx, o); err != nil {
				return err
			}
		}
		return nil
	}()
	if swapped != nil {
		_ = b.Refresh(ctx)
		return nil, swapped
	}
	var selectTiled string
	b.mu.Lock()
	for _, key := range []string{wkA, wkO} {
		if ws := b.wins[key]; ws != nil {
			if ws.ZoomedAddr == a || ws.ZoomedAddr == o {
				ws.ZoomedAddr = ""
			}
			if ws.FloatZoomAddr == a || ws.FloatZoomAddr == o {
				ws.FloatZoomAddr = ""
			}
		}
	}
	if wkA != wkO {
		if wsA := b.wins[wkA]; wsA != nil && wsA.Focused == a {
			wsA.Focused = o
		}
		if wsO := b.wins[wkO]; wsO != nil && wsO.Focused == o {
			wsO.Focused = a
		}
	} else if ws := b.wins[wkA]; ws != nil {
		switch {
		case ws.Focused == a && metaO != nil && metaO.minimized:
			ws.Focused = o
		case ws.Focused == o && metaA != nil && metaA.minimized:
			ws.Focused = a
		case ws.Focused == a && metaA != nil && metaO == nil:
			selectTiled = a
		case ws.Focused == o && metaO != nil && metaA == nil:
			selectTiled = o
		}
	}
	b.mu.Unlock()
	if selectTiled != "" {
		_ = b.D.SelectPane(ctx, selectTiled, false)
	}
	return revision(b.settle(ctx, sk)), nil
}

// edgeLeaf is a pane of the cell that touches its far edge along dir.
func edgeLeaf(c *tmuxctl.LayoutCell, dir string) string {
	for !c.IsLeaf() {
		if c.Direction == dir {
			c = c.After
		} else {
			c = c.Before
		}
	}
	return c.PaneID
}

func (b *Backend) SessionResizePane(ctx context.Context, _ *server.Client, p *backend.SessionResizePaneParams) (*backend.SessionResizePaneResult, error) {
	before, _, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.BeforeBlockID))
	if err != nil {
		return nil, err
	}
	after, w, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.AfterBlockID))
	if err != nil {
		return nil, err
	}
	ratio, dir := p.Ratio, p.Direction
	if before == after || math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 || ratio >= 1 || (dir != "horizontal" && dir != "vertical") {
		return nil, badRequest("need two different blocks, direction, and 0 < ratio < 1")
	}
	wk := w.WinOf[before]
	if wk == "" || wk != w.WinOf[after] {
		return nil, badRequest("blocks must be in the same window")
	}
	win := w.ByWin[wk]
	sp := findSplit(win.Layout, dir, before, after)
	if sp == nil {
		return nil, badRequest("no split between these blocks")
	}
	span, cur := sp.Width, sp.Before.Width
	flags := [2]string{"R", "L"}
	if dir == "vertical" {
		span, cur = sp.Height, sp.Before.Height
		flags = [2]string{"D", "U"}
	}
	if span < 3 {
		return nil, badRequest("the split is too small to resize")
	}
	want := min(max(int(math.Round(float64(span-1)*ratio)), 1), span-2)
	if delta := want - cur; delta != 0 {
		flag, n := flags[0], delta
		if delta < 0 {
			flag, n = flags[1], -delta
		}
		if err := b.D.ResizePane(ctx, edgeLeaf(sp.Before, dir), flag, n); err != nil {
			return nil, tmuxError(err)
		}
	}
	return revision(b.settle(ctx, w.SessOf[before])), nil
}

func (b *Backend) SessionMoveBlock(ctx context.Context, _ *server.Client, p *backend.SessionMoveBlockParams) (*backend.SessionMoveBlockResult, error) {
	blkAddr, _, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.BlockID))
	if err != nil {
		return nil, err
	}
	anchorAddr, w, err := b.checkBlockInSession(ctx, p.SessionID, backend.Val(p.AnchorBlockID))
	if err != nil {
		return nil, err
	}
	if blkAddr == anchorAddr {
		return nil, badRequest("cannot move a block onto itself")
	}
	dir := cmp.Or(backend.Val(p.Direction), "horizontal")
	if dir != "horizontal" && dir != "vertical" {
		return nil, badRequest(`direction must be "horizontal" or "vertical"`)
	}
	side := cmp.Or(backend.Val(p.Side), "after")
	if side != "before" && side != "after" {
		return nil, badRequest(`side must be "before" or "after"`)
	}
	ratio := 0.5
	if p.Ratio != nil {
		r := *p.Ratio
		if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 || r >= 1 {
			return nil, badRequest("ratio must be between 0 and 1")
		}
		ratio = r
	}
	srcWK, dstWK := w.WinOf[blkAddr], w.WinOf[anchorAddr]
	sk := w.SessOf[blkAddr]
	if srcWK == "" || dstWK == "" || sk == "" || sk != w.SessOf[anchorAddr] {
		return nil, badRequest("blocks must be in the same session")
	}
	src, anchor := w.ByAddr[blkAddr], w.ByAddr[anchorAddr]
	if anchor.Float {
		return nil, badRequest("cannot move a block onto a floating anchor")
	}
	srcWin, dstWin := w.ByWin[srcWK], w.ByWin[dstWK]
	removedSplitID := ""
	if !src.Float {
		removedSplitID = parentSplitID(b.IDs, srcWin.Layout, srcWK+"/", blkAddr)
		if srcWK != dstWK && len(srcWin.tiledBlocks()) == 1 {
			if err := b.dock(ctx, srcWin); err != nil {
				return nil, err
			}
		}
	} else if err := b.clearFloat(ctx, blkAddr); err != nil {
		return nil, err
	}
	if err := b.D.JoinPane(ctx, blkAddr, anchorAddr, dir == "horizontal", side == "before", splitPercent(ratio, side)); err != nil {
		return nil, tmuxError(err)
	}
	if err := b.selectWindow(ctx, sk, dstWin); err != nil {
		return nil, err
	}
	_ = b.D.SelectPane(ctx, blkAddr, false)
	b.mu.Lock()
	for _, key := range []string{srcWK, dstWK} {
		if ws := b.wins[key]; ws != nil {
			if ws.ZoomedAddr == blkAddr {
				ws.ZoomedAddr = ""
			}
			if ws.FloatZoomAddr == blkAddr {
				ws.FloatZoomAddr = ""
			}
		}
	}
	b.stateLocked(dstWK).Focused = blkAddr
	b.mu.Unlock()
	b.activate(sk, dstWin)
	out := &backend.SessionMoveBlockResult{Revision: b.settle(ctx, sk)}
	if cur := b.snapshot(); cur != nil && cur.ByWin[dstWK] != nil {
		if id := splitIDForPair(b.IDs, cur.ByWin[dstWK].Layout, dstWK+"/", anchorAddr, blkAddr); id != "" {
			out.CreatedSplitID = &id
		}
	}
	if removedSplitID != "" {
		out.RemovedSplitID = &removedSplitID
	}
	return out, nil
}

// Floating layers.

func (b *Backend) SessionFloatBlock(ctx context.Context, _ *server.Client, p *backend.SessionFloatBlockParams) (*backend.SessionFloatBlockResult, error) {
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	bounds, err := boundsOf(p.Bounds)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if blk.Float {
		return nil, badRequest("block is already floating")
	}
	if len(win.tiledBlocks()) <= 1 {
		return nil, rex.NewError(rex.CodeConflict, "cannot float the last tiled block in a window", 409)
	}
	if win.Key != win.TmuxID && win.Tmux.RexWinKey == "" {
		if err := b.D.SetOption(ctx, "window", win.TmuxID, "@rex_win_key", win.Key); err != nil {
			return nil, tmuxError(err)
		}
	}
	if _, err := b.D.BreakPane(ctx, blk.Addr); err != nil {
		return nil, tmuxError(err)
	}
	lid := "layer:" + uuid.NewString()
	if err := b.setFloat(ctx, blk.Addr, win.Key, lid, bounds, nextFloatZ(win)); err != nil {
		return nil, err
	}
	b.mu.Lock()
	ws := b.stateLocked(wk)
	if ws.ZoomedAddr == blk.Addr {
		ws.ZoomedAddr = ""
	}
	ws.FloatZoomAddr = ""
	ws.Focused = blk.Addr
	b.mu.Unlock()
	return &backend.SessionFloatBlockResult{LayerID: &lid, Revision: b.settle(ctx, sk)}, nil
}

func (b *Backend) SessionNewLayer(ctx context.Context, c *server.Client, p *backend.SessionNewLayerParams) (*backend.SessionNewLayerResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.WindowID)
	if err != nil {
		return nil, err
	}
	bounds, err := boundsOf(p.Bounds)
	if err != nil {
		return nil, err
	}
	layout, err := b.layoutOf(p.Layout, false)
	if err != nil {
		return nil, err
	}
	if layout.Obj("split") != nil {
		return nil, badRequest("floating layer layout must be a single block, not a split")
	}
	fallbackCWD := ""
	if len(win.Blocks) > 0 {
		fallbackCWD = pwdOf(&win.Blocks[0])
	}
	sp0 := b.leafSpawnSpec(ctx, layout, cmp.Or(fallbackCWD, b.defaultCWD()))
	np := spawnParams(sp0)
	np.SessionID, np.Detached = sk, true
	sid := b.IDs.Rex("session", sk)
	res, err := b.spawnWindow(ctx, sid, np, sp0.viewer)
	if err != nil {
		b.removeOpenItems(sp0)
		return nil, tmuxError(err)
	}
	lid := "layer:" + uuid.NewString()
	if err := b.setFloat(ctx, res.PaneID, win.Key, lid, bounds, nextFloatZ(win)); err != nil {
		_ = b.D.KillWindow(ctx, res.WindowID)
		b.IDs.Unbind("block", res.PaneID)
		b.removeOpenItems(sp0)
		return nil, err
	}
	blocks, nested, fillSpecs, err := b.fillLayout(ctx, c, sid, res.PaneID, layout, sp0.cwd)
	if err != nil {
		_ = b.D.KillWindow(ctx, res.WindowID)
		for _, pair := range nested {
			b.IDs.Unbind("block", pair[1])
		}
		b.IDs.Unbind("block", res.PaneID)
		b.forgetThemes(blocks)
		b.removeOpenItems(sp0)
		for _, sp := range fillSpecs {
			b.removeOpenItems(sp)
		}
		return nil, err
	}
	if p.Focus != nil && *p.Focus {
		if err := b.selectWindow(ctx, sk, win); err != nil {
			return nil, err
		}
		b.mu.Lock()
		ws := b.stateLocked(win.Key)
		ws.Focused = res.PaneID
		ws.FloatZoomAddr = ""
		b.mu.Unlock()
		b.activate(sk, win)
	}
	b.settle(ctx, sk)
	b.ClaimCreated(c, p.SessionID, b.liveBlocks(blocks)...)
	return &backend.SessionNewLayerResult{LayerID: &lid, BlockIDs: blocks, Revision: b.rev(sk)}, nil
}

// findLayer looks for the layer in the session.
func findLayer(w *World, sk, lid string) (*ResolvedWindow, int, backend.Float) {
	if s := w.BySess[sk]; s != nil {
		for _, win := range s.Windows {
			for i, f := range win.Floats {
				if f.LayerID == lid {
					return win, i, f
				}
			}
		}
	}
	return nil, -1, backend.Float{}
}

func (b *Backend) SessionCloseLayer(ctx context.Context, _ *server.Client, p *backend.SessionCloseLayerParams) (*backend.SessionCloseLayerResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	_, idx, fl := findLayer(w, sk, backend.Val(p.LayerID))
	if idx < 0 {
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	if err := b.D.KillPane(ctx, fl.PaneID); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionResizeLayer(ctx context.Context, _ *server.Client, p *backend.SessionResizeLayerParams) (*backend.SessionResizeLayerResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	var raw any
	if err := json.Unmarshal(p.Bounds, &raw); err != nil {
		return nil, badRequest("invalid bounds")
	}
	bounds, ok := backend.ParseBounds(raw)
	if !ok {
		return nil, badRequest("invalid bounds")
	}
	_, idx, fl := findLayer(w, sk, backend.Val(p.LayerID))
	if idx < 0 {
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	if err := b.D.SetOption(ctx, "pane", fl.PaneID, "@rex_float_bounds", formatBounds(bounds)); err != nil {
		return nil, tmuxError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) restackLayer(ctx context.Context, sid string, layerID, relative *string, raise bool) (*backend.SessionCloseLayerResult, error) {
	sk, w, _, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	id, rel := backend.Val(layerID), backend.Val(relative)
	if rel != "" && rel == id {
		return nil, badRequest("relative_layer_id is the layer itself")
	}
	win, idx, _ := findLayer(w, sk, id)
	if idx < 0 {
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	if rel != "" {
		rwin, ridx, _ := findLayer(w, sk, rel)
		if ridx < 0 {
			return nil, rex.NewError(rex.CodeNotFound, "relative layer not found", 404)
		}
		if rwin.Key != win.Key {
			return nil, badRequest("relative layer is in another window")
		}
	}
	old := win.Floats
	moved := old[idx]
	rest := make([]backend.Float, 0, len(old)-1)
	for i, f := range old {
		if i != idx {
			rest = append(rest, f)
		}
	}
	at := len(rest)
	if !raise {
		at = 0
	}
	if rel != "" {
		for i, f := range rest {
			if f.LayerID == rel {
				at = i
				if raise {
					at = i + 1
				}
				break
			}
		}
	}
	next := make([]backend.Float, 0, len(old))
	next = append(next, rest[:at]...)
	next = append(next, moved)
	next = append(next, rest[at:]...)
	if slices.EqualFunc(next, old, func(x, y backend.Float) bool { return x.LayerID == y.LayerID }) {
		return revision(b.rev(sk)), nil
	}
	for i, f := range next {
		if err := b.D.SetOption(ctx, "pane", f.PaneID, "@rex_float_z", strconv.Itoa(i+1)); err != nil {
			return nil, tmuxError(err)
		}
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionRaiseLayer(ctx context.Context, _ *server.Client, p *backend.SessionRaiseLayerParams) (*backend.SessionRaiseLayerResult, error) {
	return b.restackLayer(ctx, p.SessionID, p.LayerID, p.RelativeLayerID, true)
}

func (b *Backend) SessionLowerLayer(ctx context.Context, _ *server.Client, p *backend.SessionLowerLayerParams) (*backend.SessionLowerLayerResult, error) {
	return b.restackLayer(ctx, p.SessionID, p.LayerID, p.RelativeLayerID, false)
}

func (b *Backend) SessionSetLayerState(ctx context.Context, _ *server.Client, p *backend.SessionSetLayerStateParams) (*backend.SessionSetLayerStateResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	if p.State != "normal" && p.State != "minimized" {
		return nil, badRequest(`state must be "normal" or "minimized"`)
	}
	focus := p.Focus != nil && *p.Focus
	if p.State == "minimized" && focus {
		return nil, badRequest("cannot focus a minimized layer")
	}
	win, idx, fl := findLayer(w, sk, backend.Val(p.LayerID))
	if idx < 0 {
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	changed := false
	if p.State == "minimized" {
		if !fl.Minimized {
			b.mu.Lock()
			visible := b.stateLocked(win.Key).visibleOrder(win)
			b.mu.Unlock()
			if len(visible) <= 1 {
				return nil, rex.NewError(rex.CodeConflict, "cannot minimize the last visible pane", 409)
			}
			if err := b.D.SetOption(ctx, "pane", fl.PaneID, "@rex_float_min", "1"); err != nil {
				return nil, tmuxError(err)
			}
			changed = true
			next := ""
			for _, a := range visible {
				if a != fl.PaneID {
					next = a
					break
				}
			}
			b.mu.Lock()
			ws := b.stateLocked(win.Key)
			if ws.FloatZoomAddr == fl.PaneID {
				ws.FloatZoomAddr = ""
			}
			refocus := ws.Focused == fl.PaneID && next != ""
			selectTiled := false
			if refocus {
				selectTiled = !ws.isFloating(win, next)
				ws.focusAddr(win, next)
			}
			b.mu.Unlock()
			if selectTiled {
				_ = b.D.SelectPane(ctx, next, false)
			}
		}
	} else {
		if fl.Minimized {
			if err := b.D.SetOption(ctx, "pane", fl.PaneID, "@rex_float_min", ""); err != nil {
				return nil, tmuxError(err)
			}
			changed = true
		}
		if focus {
			if err := b.selectWindow(ctx, sk, win); err != nil {
				return nil, err
			}
			b.mu.Lock()
			if b.stateLocked(win.Key).focusAddr(win, fl.PaneID) {
				changed = true
			}
			b.mu.Unlock()
			b.activate(sk, win)
		}
	}
	if changed {
		return revision(b.settle(ctx, sk)), nil
	}
	return revision(b.rev(sk)), nil
}

// Focus navigation.

func (b *Backend) SessionFocusDirection(ctx context.Context, _ *server.Client, p *backend.SessionFocusDirectionParams) (*backend.SessionFocusDirectionResult, error) {
	dir := p.Direction
	if dir != "left" && dir != "right" && dir != "up" && dir != "down" {
		return nil, badRequest(`direction must be "left", "right", "up" or "down"`)
	}
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win := b.activeWindow(w, sk)
	if win == nil {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	wrap := p.Wrap != nil && *p.Wrap
	b.mu.Lock()
	ws := b.stateLocked(win.Key)
	target := ""
	if !ws.isFloating(win, ws.Focused) {
		target = neighborInDirection(win.Layout, ws.Focused, dir, wrap)
	}
	keepZoom := ws.ZoomedAddr == target
	changed := target != "" && target != ws.Focused && ws.focusAddr(win, target)
	b.mu.Unlock()
	if changed {
		if err := b.D.SelectPane(ctx, target, keepZoom); err != nil {
			return nil, tmuxError(err)
		}
		return revision(b.settle(ctx, sk)), nil
	}
	return revision(b.rev(sk)), nil
}

func (b *Backend) focusPaneCycle(ctx context.Context, sid string, delta int, wrapP *bool) (*backend.SessionCloseLayerResult, error) {
	sk, w, _, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	win := b.activeWindow(w, sk)
	if win == nil {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	wrap := wrapP != nil && *wrapP
	b.mu.Lock()
	ws := b.stateLocked(win.Key)
	order := ws.visibleOrder(win)
	cur := max(slices.Index(order, ws.Focused), 0)
	next := ""
	if len(order) > 0 {
		next = order[backend.StepIdx(cur, delta, len(order), wrap)]
	}
	floating := ws.isFloating(win, next)
	keepZoom := ws.ZoomedAddr == next
	changed := next != "" && next != ws.Focused && ws.focusAddr(win, next)
	b.mu.Unlock()
	if changed && !floating {
		if err := b.D.SelectPane(ctx, next, keepZoom); err != nil {
			return nil, tmuxError(err)
		}
	}
	if changed {
		return revision(b.settle(ctx, sk)), nil
	}
	return revision(b.rev(sk)), nil
}

func (b *Backend) SessionFocusNextPane(ctx context.Context, _ *server.Client, p *backend.SessionFocusNextPaneParams) (*backend.SessionFocusNextPaneResult, error) {
	return b.focusPaneCycle(ctx, p.SessionID, 1, p.Wrap)
}

func (b *Backend) SessionFocusPreviousPane(ctx context.Context, _ *server.Client, p *backend.SessionFocusPreviousPaneParams) (*backend.SessionFocusPreviousPaneResult, error) {
	return b.focusPaneCycle(ctx, p.SessionID, -1, p.Wrap)
}

// ServerStop does not stop the tmux server: Herdrex is stopped from its own
// command line.
func (b *Backend) ServerStop(_ context.Context, _ *server.Client, p *backend.ServerStopParams) error {
	if p.IfIdle != nil && *p.IfIdle {
		if b.track.Sessions() > 0 || len(b.Srv.Clients()) > 1 {
			return rex.NewError(rex.CodeConflict, "server is in use", 409)
		}
	}
	return notSupported("stop herdrex locally with 'herdrex stop'")
}
