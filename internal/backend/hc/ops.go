package hc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

func revision(rev int64) *backend.SessionCloseLayerResult {
	return &backend.SessionCloseLayerResult{Revision: rev}
}

func shortToken() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
}

// Layout & bounds parsing.

func boundsOf(raw json.RawMessage, required bool) ([4]float64, error) {
	bounds := [4]float64{0.15, 0.15, 0.7, 0.7}
	if len(raw) == 0 || string(raw) == "null" {
		if required {
			return bounds, badRequest("invalid bounds")
		}
		return bounds, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return bounds, badRequest("invalid bounds")
	}
	var ok bool
	if bounds, ok = backend.ParseBounds(v); !ok {
		return bounds, badRequest("invalid bounds: must be finite within [0, 1]")
	}
	return bounds, nil
}

// Spawn helpers.

type spawnSpec struct {
	cwd          string
	argv         []string
	line         string
	env          map[string]string
	theme        map[string]any
	size         *backend.Size
	initialInput string
	labels       map[string]string // more labels for the terminal, such as a viewer's
	viewer       bool              // the terminal runs a viewer block
}

func (b *Backend) leafSpawnSpec(ctx context.Context, n backend.P, fallbackCWD, machine string) spawnSpec {
	var spec spawnSpec
	blk := backend.FirstBlockNode(n)
	if blk.Str("flavor") == rex.ViewerFlavor {
		return b.viewerSpawnSpec(ctx, blk, fallbackCWD)
	}
	opts := blk.Obj("options")
	if opts == nil {
		spec.cwd = fallbackCWD
		return spec
	}
	cwd := opts.Str("cwd")
	if u, err := url.Parse(cwd); err == nil && u.Scheme == "file" {
		cwd = u.Path
	}
	spec.cwd = cmp.Or(cwd, fallbackCWD)

	putEnv := func(k, v string) {
		if k == "" {
			return
		}
		if spec.env == nil {
			spec.env = map[string]string{}
		}
		spec.env[k] = v
	}
	switch raw := opts["env"].(type) {
	case map[string]any:
		for k, v := range raw {
			switch tv := v.(type) {
			case string:
				putEnv(k, tv)
			case float64:
				putEnv(k, fmt.Sprintf("%g", tv))
			}
		}
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if k, v, ok := strings.Cut(s, "="); ok {
					putEnv(k, v)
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
			base, ok := spec.env["PATH"]
			if !ok {
				base = b.machinePath(ctx, machine)
			}
			if base != "" {
				putEnv("PATH", strings.Join(dirs, ":")+":"+base)
			} else {
				putEnv("PATH", strings.Join(dirs, ":"))
			}
		}
	}

	var extraArgs []string
	switch rawArgs := opts["args"].(type) {
	case []any:
		for _, item := range rawArgs {
			if s, ok := item.(string); ok {
				extraArgs = append(extraArgs, s)
			}
		}
	case []string:
		extraArgs = append(extraArgs, rawArgs...)
	}

	switch cmd := opts["command"].(type) {
	case string:
		if trimmed := strings.TrimSpace(cmd); trimmed != "" {
			if len(extraArgs) > 0 {
				spec.argv = append([]string{trimmed}, extraArgs...)
			} else {
				spec.line = cmd
			}
		}
	case []any:
		for _, item := range cmd {
			if s, ok := item.(string); ok {
				spec.argv = append(spec.argv, s)
			}
		}
		if len(spec.argv) > 0 && len(extraArgs) > 0 {
			spec.argv = append(spec.argv, extraArgs...)
		}
	case []string:
		spec.argv = append(spec.argv, cmd...)
		if len(spec.argv) > 0 && len(extraArgs) > 0 {
			spec.argv = append(spec.argv, extraArgs...)
		}
	}
	if len(spec.argv) == 0 && spec.line == "" {
		if sh := strings.TrimSpace(opts.Str("shell")); sh != "" && sh != "none" {
			spec.argv = append(spec.argv, sh)
			spec.argv = append(spec.argv, extraArgs...)
		}
	}
	if theme := opts.Obj("theme"); len(theme) > 0 {
		spec.theme = theme
	}
	if sz := opts.Obj("size"); sz != nil {
		cols, rows := sz.Num("columns"), sz.Num("rows")
		if cols >= 1 && cols <= 65535 && rows >= 1 && rows <= 65535 {
			s := backend.Size{Cols: uint16(cols), Rows: uint16(rows)}
			if cw := sz.Num("cell_width_px"); cw >= 1 {
				s.CellWidthPx = uint32(cw)
			}
			if ch := sz.Num("cell_height_px"); ch >= 1 {
				s.CellHeightPx = uint32(ch)
			}
			spec.size = &s
		}
	}
	spec.initialInput = opts.Str("initial_input")
	return spec
}

func (b *Backend) defaultCWD(machine string) string {
	if machine != "" {
		// For remote machines (--on), hc natively defaults empty cwd to that
		// remote machine's home directory.
		return ""
	}
	home := b.homeDir()
	if home != "" && home != "/" {
		return home
	}
	if b.Files != nil {
		return ""
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" && h != "/" {
		return h
	}
	if h := os.Getenv("HOME"); h != "" && h != "/" {
		return h
	}
	if wd, err := os.Getwd(); err == nil && wd != "" && wd != "/" {
		return wd
	}
	return home
}

func (b *Backend) rexEnvEnabled() bool { return len(b.Listeners) > 0 }

func (b *Backend) rexServer(machine string) string {
	if b.Files != nil || machine != "" {
		return backend.RemoteRexServer(b.Listeners)
	}
	return backend.LocalRexServer(b.Listeners)
}

func (b *Backend) spawnTerminal(ctx context.Context, machine, sessionID string, spec spawnSpec, labels map[string]string) (string, error) {
	addr, _, err := b.spawnTerminalFull(ctx, machine, sessionID, spec, labels)
	return addr, err
}

// removeViewerItems removes the items manifest ViewerArgv wrote beside the
// control socket of the viewer spec starts, for a viewer that never read it.
func removeViewerItems(spec spawnSpec) {
	if spec.labels[labelFlavor] != rex.ViewerFlavor {
		return
	}
	if sock := spec.labels[labelControl]; sock != "" {
		os.Remove(backend.OpenItemsFile(sock))
	}
}

// viewerControlSocket is the control socket of the viewer at hc terminal
// addr, or "" when addr is not a viewer of this backend.
func (b *Backend) viewerControlSocket(ctx context.Context, addr string) string {
	term, err := b.HC.Get(ctx, addr)
	if err != nil || term.MachineName() != "" || term.Labels[labelFlavor] != rex.ViewerFlavor {
		return ""
	}
	sock := term.Labels[labelControl]
	if sock == "" || filepath.Dir(sock) != filepath.Clean(b.ViewerDir) || !strings.HasSuffix(sock, ".sock") {
		return ""
	}
	return sock
}

// killSpawned kills hc terminal addr and removes the items manifest beside
// its socket, for a viewer killed before it read it.
func (b *Backend) killSpawned(ctx context.Context, addr string) {
	sock := b.viewerControlSocket(ctx, addr)
	_ = b.HC.Kill(ctx, addr)
	if sock != "" {
		os.Remove(backend.OpenItemsFile(sock))
	}
}

// Release a terminal even if the request that created it was cancelled.
func (b *Backend) abortSpawn(ctx context.Context, addr string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	b.killSpawned(cctx, addr)
}

func (b *Backend) spawnTerminalFull(ctx context.Context, machine, sessionID string, spec spawnSpec, labels map[string]string) (addr, cwd string, err error) {
	if err := b.checkViewerMachine(spec, machine); err != nil {
		removeViewerItems(spec)
		return "", "", err
	}
	if len(spec.labels) > 0 {
		labels = maps.Clone(labels)
		if labels == nil {
			labels = map[string]string{}
		}
		maps.Copy(labels, spec.labels)
	}
	runCWD := spec.cwd
	if runCWD == "" && machine == "" {
		runCWD = b.defaultCWD("")
	}
	var initSize *hcctl.InitialSize
	if spec.size != nil {
		initSize = &hcctl.InitialSize{Cols: spec.size.Cols, Rows: spec.size.Rows}
	}
	runLabels := maps.Clone(labels)
	runEnv := spec.env
	preBlockID := ""
	if b.rexEnvEnabled() && spec.labels[labelFlavor] != rex.ViewerFlavor {
		preBlockID = b.IDs.NewRex("block")
		runEnv = backend.InjectRexEnv(runEnv, backend.RexEnv{
			Server:    b.rexServer(machine),
			SessionID: sessionID,
			BlockID:   preBlockID,
		})
		if runLabels == nil {
			runLabels = map[string]string{}
		}
		runLabels["rex.block_id"] = preBlockID
	}
	p := hcctl.RunParams{
		On:       machine,
		CWD:      runCWD,
		Argv:     spec.argv,
		Line:     spec.line,
		Env:      runEnv,
		Labels:   runLabels,
		NoParent: true,
		NoNotify: true,
		Wait:     false,
		Size:     initSize,
	}
	res, err := b.HC.Run(ctx, p)
	if re, ok := errors.AsType[*hcctl.RPCError](err); ok && re.Kind == "spawn_failed" && p.CWD != "" {
		// hc refuses a cwd that does not exist on its machine, such as the
		// directory a rex client on another machine sent; Herdr and tmux
		// start in their default one then, and so does this.
		p.CWD = ""
		res, err = b.HC.Run(ctx, p)
	}
	if err != nil {
		removeViewerItems(spec)
		return "", "", hcError(err)
	}
	addr = cmp.Or(res.Address, res.ID)
	if preBlockID != "" && !b.IDs.Bind("block", addr, preBlockID) {
		b.abortSpawn(ctx, addr)
		return "", "", hcError(errors.New("conflicting Rex block id"))
	}
	return addr, res.CWD, nil
}

func (b *Backend) fillLayout(ctx context.Context, c *server.Client, machine, sessionID, winKey string, baseLabels map[string]string, addr string, n backend.P, fallbackCWD string, spawned *[]string) ([]string, [][2]string, error) {
	if blk := n.Obj("block"); blk != nil {
		if l := strings.TrimSpace(blk.Str("label")); l != "" {
			if err := b.HC.SetLabels(ctx, addr, "rex.label="+l); err != nil {
				return nil, nil, hcError(err)
			}
		}
		blockID := b.IDs.Rex("block", addr)
		// A viewer block already got its command from the spawn spec that
		// started the terminal; asking for a spec again would pick a new
		// control socket and write an orphan items manifest beside it.
		var spec spawnSpec
		if blk.Str("flavor") != rex.ViewerFlavor {
			spec = b.leafSpawnSpec(ctx, n, fallbackCWD, machine)
		}
		if len(spec.theme) > 0 {
			b.mu.Lock()
			b.themes[blockID] = spec.theme
			b.mu.Unlock()
		}
		if spec.size != nil {
			b.WantSize(c, blockID, *spec.size)
		}
		if spec.initialInput != "" {
			if err := b.writeTerminalInput(ctx, addr, blockID, []byte(spec.initialInput)); err != nil {
				return nil, nil, err
			}
		}
		return []string{blockID}, nil, nil
	}
	sp := n.Obj("split")
	ratio := 0.5
	if r, ok := sp["ratio"].(float64); ok && r > 0 && r < 1 {
		ratio = r
	}
	afterSpec := b.leafSpawnSpec(ctx, sp.Obj("after"), fallbackCWD, machine)
	other, err := b.spawnTerminal(ctx, machine, sessionID, afterSpec, baseLabels)
	if err != nil {
		return nil, nil, err
	}
	*spawned = append(*spawned, other)
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(winKey)
	ws.Tree, _ = insertSplit(ws.Tree, addr, other, sp.Str("direction"), "after", ratio)
	b.markBornLocked("", winKey, other)
	b.mu.Unlock()

	pairs := [][2]string{{addr, other}}
	first, p1, err := b.fillLayout(ctx, c, machine, sessionID, winKey, baseLabels, addr, sp.Obj("before"), fallbackCWD, spawned)
	if err != nil {
		return nil, nil, err
	}
	second, p2, err := b.fillLayout(ctx, c, machine, sessionID, winKey, baseLabels, other, sp.Obj("after"), fallbackCWD, spawned)
	pairs = append(pairs, p1...)
	pairs = append(pairs, p2...)
	return append(first, second...), pairs, err
}

// splitUndo is the window, focus and born state a create mutated, to put
// back when the create fails.
type splitUndo struct {
	sk, wk            string
	win               *windowState
	winBorn, sessBorn time.Duration
	hadWin            bool
	hadWinBorn        bool
	hadSessBorn       bool
	active            string
	hadActive         bool
}

func (b *Backend) captureSplitUndoLocked(sk, wk string) splitUndo {
	u := splitUndo{sk: sk, wk: wk, hadWin: b.wins[wk] != nil}
	if u.hadWin {
		u.win = b.wins[wk].clone()
	}
	if d, ok := b.winBorn[wk]; ok {
		u.winBorn, u.hadWinBorn = d, true
	}
	if d, ok := b.sessBorn[sk]; ok {
		u.sessBorn, u.hadSessBorn = d, true
	}
	if a, ok := b.active[sk]; ok {
		u.active, u.hadActive = a, true
	}
	return u
}

func (b *Backend) undoSplitLocked(u splitUndo) {
	if u.hadWin {
		b.wins[u.wk] = u.win
	} else {
		delete(b.wins, u.wk)
	}
	if u.hadWinBorn {
		b.winBorn[u.wk] = u.winBorn
	} else {
		delete(b.winBorn, u.wk)
	}
	if u.hadSessBorn {
		b.sessBorn[u.sk] = u.sessBorn
	} else {
		delete(b.sessBorn, u.sk)
	}
	if u.hadActive {
		b.active[u.sk] = u.active
	} else {
		delete(b.active, u.sk)
	}
}

// spawnRollback collects what a create spawned and mutated, to undo when
// the create fails partway: the state snapshots of each window it touched,
// and every terminal it started, with the window each belongs to.
type spawnedAddr struct{ wk, addr string }

type spawnRollback struct {
	undos []splitUndo
	addrs []spawnedAddr
}

// rollbackTimeout bounds the cleanup of a failed create: it runs after the
// request that spawned the terminals may already be cancelled or expired.
const rollbackTimeout = 10 * time.Second

func (b *Backend) rollbackSpawns(ctx context.Context, rb spawnRollback) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	b.mu.Lock()
	for i := len(rb.undos) - 1; i >= 0; i-- {
		b.undoSplitLocked(rb.undos[i])
	}
	for _, a := range rb.addrs {
		block := b.IDs.Rex("block", a.addr)
		delete(b.themes, block)
		delete(b.sizes, block)
		delete(b.addrBorn, a.wk+"\x00"+a.addr)
	}
	b.mu.Unlock()
	for _, a := range rb.addrs {
		block := b.IDs.Rex("block", a.addr)
		b.killSpawned(cctx, a.addr)
		b.IDs.Unbind("block", a.addr)
		b.ForgetBlock(block)
	}
	_ = b.Refresh(cctx)
}

func (b *Backend) ensureWindowStateLocked(winKey string) *windowState {
	ws := b.wins[winKey]
	if ws == nil {
		ws = &windowState{}
		b.wins[winKey] = ws
	}
	return ws
}

func (b *Backend) blockOrFocused(ctx context.Context, sid string, bid, wid *string) (*ResolvedBlock, *World, error) {
	if id := backend.Val(bid); id != "" {
		addr, w, err := b.checkBlockInSession(ctx, sid, id)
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
	if w == nil || w.ByAddr[addr] == nil {
		return nil, nil, rex.NewError(rex.CodeConflict, "session has no focused block", 409)
	}
	return w.ByAddr[addr], w, nil
}

// CheckViewerOpener refuses session.open_items before it reads an item's
// path on this machine when the opener runs on a remote hc machine, where
// no viewer can run and the files are not this machine's. Openers it cannot
// resolve return nil, for ViewerOpener to report as before.
func (b *Backend) CheckViewerOpener(ctx context.Context, sessionID string, opener *string) error {
	blk, _, err := b.blockOrFocused(ctx, sessionID, opener, nil)
	if err != nil {
		return nil
	}
	if blk.Machine != "" {
		return viewerOnMachineErr(blk.Machine)
	}
	return nil
}

func (b *Backend) resolveWindowInSession(w *World, sk, wid string) (*ResolvedWindow, error) {
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	wk := ""
	if wid != "" {
		var err error
		if wk, err = b.hcID(wid, "window"); err != nil {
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

// Session attach_all & bootstrap.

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
	for _, dt := range p.DataTickets {
		if dt.CreatorName == "" || dt.DataRefID == "" {
			return nil, badRequest("data_tickets entries require creator_name and data_ref_id")
		}
	}
	if err := b.Srv.AttachAll(c, p.EventScope); err != nil {
		return nil, err
	}
	status, err := b.ServerStatus(ctx, c)
	if err != nil {
		return nil, err
	}
	ss, err := b.sessions(ctx)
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

// Sessions.

func (b *Backend) resolveCreateTarget(w *World, label string) (machine, sessName, customLabel string) {
	if b.ScopeMachine != "" && b.ScopeMachine != "local" {
		machine = b.ScopeMachine
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return machine, "session-" + shortToken(), ""
	}
	if b.ScopeMachine == "" && w != nil {
		known := map[string]bool{}
		for _, m := range w.Machines {
			if !m.Temporary && m.Name != "" {
				known[m.Name] = true
			}
		}
		trimmed := strings.TrimPrefix(label, "@")
		if cand, rest, ok := strings.Cut(trimmed, "/"); ok && known[cand] {
			machine = cand
			rest = strings.TrimSpace(rest)
			if rest == "" {
				rest = "main"
			}
			return machine, rest, ""
		}
	}
	return machine, label, label
}

func encodeNamedSessionValue(name string) string {
	if strings.HasPrefix(name, "dir:") || strings.HasPrefix(name, "hspace:") || strings.HasPrefix(name, "s:") {
		return "s:" + name
	}
	return name
}

func sessionNameTaken(w *World, creating map[string]int, machine, cand string) bool {
	if creating[machine+"\x00dir:"+cand] > 0 || creating[machine+"\x00s:"+cand] > 0 || creating[machine+"\x00hspace:"+cand] > 0 {
		return true
	}
	if w == nil {
		return false
	}
	if w.BySess[machine+"\x00dir:"+cand] != nil || w.BySess[machine+"\x00s:"+cand] != nil {
		return true
	}
	for _, s := range w.Sessions {
		if s.Machine == machine && (strings.EqualFold(s.BaseName, cand) || strings.EqualFold(s.Label, cand)) {
			return true
		}
		if machine == "" && strings.EqualFold(s.Label, cand) {
			return true
		}
	}
	return false
}

func choosePathSession(w *World, creating map[string]int, machine, proj string) (sessKey, rexSessionVal string) {
	if proj == "" {
		proj = "shell"
	}
	if !sessionNameTaken(w, creating, machine, proj) {
		return machine + "\x00dir:" + proj, "dir:" + proj
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", proj, n)
		if !sessionNameTaken(w, creating, machine, cand) {
			return machine + "\x00s:" + cand, encodeNamedSessionValue(cand)
		}
	}
}

// Track only published terminals (after rex.creating is cleared). A newly
// bound session can be judged missing only after the last initial window.
func (b *Backend) settleCreated(ctx context.Context, c *server.Client, sk, sid string, blocks []string, newSession bool) {
	if b.rexEnvEnabled() {
		b.mu.Lock()
		at := b.since()
		if newSession {
			b.pendingIDs = append(b.pendingIDs, pendingBinding{"session", sk, sid, at})
		}
		for _, id := range blocks {
			if addr, ok := b.IDs.Native(id); ok {
				b.pendingIDs = append(b.pendingIDs, pendingBinding{"block", addr, id, at})
			}
		}
		b.mu.Unlock()
	}
	b.settle(ctx, sk)
	var live []string
	for _, id := range blocks {
		if _, ok := b.IDs.Native(id); ok {
			live = append(live, id)
		}
	}
	b.ClaimCreated(c, sid, live...)
}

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
		specs = append(specs, winSpec{label: backend.Val(iw.WindowLabel), layout: layout})
	}
	if len(specs) == 0 {
		specs = []winSpec{{layout: backend.P{"block": map[string]any{"flavor": rex.ShellFlavor}}}}
	}

	w, _ := b.current(ctx)
	rawLabel := strings.TrimSpace(backend.Val(p.Label))

	var machine, rexSessionVal, customLabel, sessKey, boundSessionID string
	var preSpawnAddr, preSpawnWinToken, preSpawnWinKey, preSpawnCWD string
	var preSpawnLabels map[string]string
	reservedKey := ""
	created := false
	defer func() {
		// Release our own binding before freeing the reservation, so a
		// concurrent create that takes over the session key cannot lose the
		// binding it has just made.
		if !created && boundSessionID != "" {
			b.IDs.UnbindIf("session", sessKey, boundSessionID)
		}
		if reservedKey != "" {
			b.mu.Lock()
			if b.creatingSess[reservedKey] <= 1 {
				delete(b.creatingSess, reservedKey)
			} else {
				b.creatingSess[reservedKey]--
			}
			b.mu.Unlock()
		}
	}()

	if rawLabel != "" {
		var sessName string
		machine, sessName, customLabel = b.resolveCreateTarget(w, rawLabel)
		for _, spec := range specs {
			if err := b.checkViewerTarget(spec.layout, machine); err != nil {
				return nil, err
			}
		}
		origName := sessName
		b.mu.Lock()
		if b.world != nil {
			w = b.world
		}
		sessKey = machine + "\x00s:" + sessName
		for (w != nil && w.BySess[sessKey] != nil) || b.creatingSess[sessKey] > 0 {
			if customLabel == "" {
				if b.ScopeMachine == "" && machine != "" {
					customLabel = "@" + machine + "/" + origName
				} else {
					customLabel = origName
				}
			}
			sessName = origName + "-" + shortToken()[:6]
			sessKey = machine + "\x00s:" + sessName
		}
		b.creatingSess[sessKey]++
		reservedKey = sessKey
		b.mu.Unlock()
		rexSessionVal = encodeNamedSessionValue(sessName)
	} else {
		if b.ScopeMachine != "" && b.ScopeMachine != "local" {
			machine = b.ScopeMachine
		}
		for _, spec := range specs {
			if err := b.checkViewerTarget(spec.layout, machine); err != nil {
				return nil, err
			}
		}
		sp0 := b.leafSpawnSpec(ctx, specs[0].layout, b.defaultCWD(machine), machine)
		preSpawnWinToken = "w-" + shortToken()
		preSpawnWinKey = machine + "\x00w:" + preSpawnWinToken
		initLabels := map[string]string{
			"rex.creating": "1",
			"rex.window":   preSpawnWinToken,
		}
		if specs[0].label != "" {
			initLabels["rex.window_label"] = specs[0].label
		}
		if b.rexEnvEnabled() {
			boundSessionID = b.IDs.NewRex("session")
			initLabels["rex.session_id"] = boundSessionID
		}
		addr0, retCWD, err := b.spawnTerminalFull(ctx, machine, boundSessionID, sp0, initLabels)
		if err != nil {
			return nil, err
		}
		effCWD := cmp.Or(retCWD, sp0.cwd)
		if effCWD == "" && machine == "" {
			effCWD = b.defaultCWD("")
		}
		localGit := b.git
		if b.Files != nil || machine != "" {
			localGit = nil
		}
		proj := backend.ProjectName(effCWD, b.homeDir(), localGit)
		b.mu.Lock()
		if b.world != nil {
			w = b.world
		}
		sessKey, rexSessionVal = choosePathSession(w, b.creatingSess, machine, proj)
		b.creatingSess[sessKey]++
		reservedKey = sessKey
		b.mu.Unlock()
		if boundSessionID != "" && !b.IDs.Bind("session", sessKey, boundSessionID) {
			err = errors.New("conflicting Rex session id")
		} else {
			err = b.HC.SetLabels(ctx, addr0, "rex.session="+rexSessionVal, "rex.creating=")
		}
		if err != nil {
			b.IDs.Unbind("block", addr0)
			b.abortSpawn(ctx, addr0)
			return nil, hcError(err)
		}
		preSpawnAddr = addr0
		preSpawnCWD = effCWD
		preSpawnLabels = map[string]string{
			"rex.session": rexSessionVal,
			"rex.window":  preSpawnWinToken,
		}
		if boundSessionID != "" {
			preSpawnLabels["rex.session_id"] = boundSessionID
		}
		if specs[0].label != "" {
			preSpawnLabels["rex.window_label"] = specs[0].label
		}
	}
	sid := b.IDs.Rex("session", sessKey)

	var rb spawnRollback
	initWins := make([]backend.SessionCreateResultInitialWindow, 0, len(specs))
	for i, spec := range specs {
		var winToken, winKey, addr, cwd string
		var labels map[string]string
		if i == 0 && preSpawnAddr != "" {
			winToken, winKey, addr, cwd, labels = preSpawnWinToken, preSpawnWinKey, preSpawnAddr, preSpawnCWD, preSpawnLabels
		} else {
			winToken = "w-" + shortToken()
			winKey = machine + "\x00w:" + winToken
			labels = map[string]string{
				"rex.session": rexSessionVal,
				"rex.window":  winToken,
			}
			if boundSessionID != "" {
				labels["rex.session_id"] = boundSessionID
			}
			if customLabel != "" {
				labels["rex.session_label"] = customLabel
			}
			if spec.label != "" {
				labels["rex.window_label"] = spec.label
			}
			sp0 := b.leafSpawnSpec(ctx, spec.layout, b.defaultCWD(machine), machine)
			var retCWD string
			var err error
			addr, retCWD, err = b.spawnTerminalFull(ctx, machine, sid, sp0, labels)
			if err != nil {
				b.rollbackSpawns(ctx, rb)
				return nil, err
			}
			cwd = cmp.Or(retCWD, sp0.cwd)
		}
		rb.addrs = append(rb.addrs, spawnedAddr{winKey, addr})
		b.mu.Lock()
		rb.undos = append(rb.undos, b.captureSplitUndoLocked(sessKey, winKey))
		ws := b.ensureWindowStateLocked(winKey)
		ws.Tree = &layoutNode{Addr: addr}
		ws.Focused = addr
		if i == 0 {
			b.active[sessKey] = winKey
		}
		b.markBornLocked(sessKey, winKey, addr)
		b.mu.Unlock()

		var spawned []string
		blocks, _, err := b.fillLayout(ctx, c, machine, sid, winKey, labels, addr, spec.layout, cwd, &spawned)
		for _, a := range spawned {
			rb.addrs = append(rb.addrs, spawnedAddr{winKey, a})
		}
		if err != nil {
			b.rollbackSpawns(ctx, rb)
			return nil, err
		}
		b.settleCreated(ctx, c, sessKey, sid, blocks, boundSessionID != "" && i == len(specs)-1)
		rev := b.rev(sessKey)
		initWins = append(initWins, backend.SessionCreateResultInitialWindow{
			WindowID: b.IDs.Rex("window", winKey),
			BlockIDs: blocks,
			Revision: rev,
		})
	}
	created = true
	b.scheduleDocSave()
	return &backend.SessionCreateResult{
		SessionID:      sid,
		InitialWindows: initWins,
	}, nil
}

func (b *Backend) SessionDestroy(ctx context.Context, _ *server.Client, p *backend.SessionDestroyParams) error {
	sk, _, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return err
	}
	b.track.Destroying(p.SessionID)
	b.mu.Lock()
	delete(b.emptySess, sk)
	b.mu.Unlock()
	for _, win := range s.Windows {
		for _, blk := range win.Blocks {
			_ = b.HC.Kill(ctx, blk.Addr)
		}
	}
	b.settle(ctx, sk)
	return nil
}

func (b *Backend) SessionSetLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetLabelParams) (*backend.SessionSetLabelResult, error) {
	sk, _, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	lbl := backend.Val(p.Label)
	var addrs []string
	for _, win := range s.Windows {
		addrs = append(addrs, blockAddrs(win.Blocks)...)
	}
	if err := b.labelAll(ctx, addrs, "rex.session_label="+lbl); err != nil {
		return nil, hcError(err)
	}
	b.mu.Lock()
	if lbl == "" {
		delete(b.customLabels, sk)
	} else {
		b.customLabels[sk] = lbl
	}
	b.mu.Unlock()
	b.scheduleDocSave()
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionMove(ctx context.Context, _ *server.Client, p *backend.SessionMoveParams) error {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return err
	}
	before := ""
	if bid := backend.Val(p.BeforeSessionID); bid != "" {
		if before, err = b.hcID(bid, "session"); err != nil {
			return err
		}
	}
	b.mu.Lock()
	next, ok := backend.ReorderList(sessionKeys(w), sk, before)
	if ok {
		b.wantSessOrd = next
	}
	b.mu.Unlock()
	if !ok {
		return rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	b.scheduleDocSave()
	_ = b.Refresh(ctx)
	return nil
}

// Windows.

func sessionKeySuffix(sessKey string) string {
	if _, after, ok := strings.Cut(sessKey, "\x00"); ok {
		return after
	}
	return sessKey
}

func windowLabelsForExisting(win *ResolvedWindow) map[string]string {
	if v := firstLabel(win.Blocks, "rex.window"); v != "" {
		return map[string]string{"rex.window": v}
	}
	if v := firstLabel(win.Blocks, "herdr.tab"); v != "" {
		return map[string]string{"herdr.tab": v}
	}
	return map[string]string{"rex.window": "root:" + win.Primary}
}

func (b *Backend) sessionLabelsForNewTerminal(s *ResolvedSession, winLabels map[string]string, winLabel string) map[string]string {
	labels := map[string]string{}
	suffix := sessionKeySuffix(s.Key)
	switch {
	case strings.HasPrefix(suffix, "s:"):
		labels["rex.session"] = encodeNamedSessionValue(strings.TrimPrefix(suffix, "s:"))
	case strings.HasPrefix(suffix, "dir:"):
		labels["rex.session"] = suffix
	case strings.HasPrefix(suffix, "hspace:"):
		labels["herdr.space"] = strings.TrimPrefix(suffix, "hspace:")
	}
	if boundSID, ok := b.IDs.Bound("session", s.Key); ok {
		labels["rex.session_id"] = boundSID
	}
	if s.HasCustom {
		labels["rex.session_label"] = s.Label
	}
	for k, v := range winLabels {
		if k != "" && v != "" {
			labels[k] = v
		}
	}
	if winLabel != "" {
		labels["rex.window_label"] = winLabel
	}
	if len(labels) == 0 {
		return nil
	}
	return labels
}

func (b *Backend) SessionNewWindow(ctx context.Context, c *server.Client, p *backend.SessionNewWindowParams) (*backend.SessionNewWindowResult, error) {
	sk, _, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	layout, err := b.layoutOf(p.Layout, false)
	if err != nil {
		return nil, err
	}
	if err := b.checkViewerTarget(layout, s.Machine); err != nil {
		return nil, err
	}
	focus := true
	if p.Focus != nil {
		focus = *p.Focus
	}
	fallbackCWD := ""
	if len(s.Windows) > 0 && len(s.Windows[0].Blocks) > 0 {
		fallbackCWD = pwdOf(s.Windows[0].Blocks[0].Terminal)
	}
	if fallbackCWD == "" || fallbackCWD == "/" {
		fallbackCWD = cmp.Or(b.defaultCWD(s.Machine), fallbackCWD)
	}
	sp0 := b.leafSpawnSpec(ctx, layout, fallbackCWD, s.Machine)
	winToken := "w-" + shortToken()
	winKey := s.Machine + "\x00w:" + winToken
	labels := b.sessionLabelsForNewTerminal(s, map[string]string{"rex.window": winToken}, backend.Val(p.WindowLabel))
	sid := b.IDs.Rex("session", sk)

	addr, retCWD, err := b.spawnTerminalFull(ctx, s.Machine, sid, sp0, labels)
	if err != nil {
		return nil, err
	}
	rb := spawnRollback{addrs: []spawnedAddr{{winKey, addr}}}
	b.mu.Lock()
	rb.undos = append(rb.undos, b.captureSplitUndoLocked(sk, winKey))
	ws := b.ensureWindowStateLocked(winKey)
	ws.Tree = &layoutNode{Addr: addr}
	ws.Focused = addr
	if focus {
		b.active[sk] = winKey
	}
	b.markBornLocked(sk, winKey, addr)
	b.mu.Unlock()

	var spawned []string
	blocks, _, err := b.fillLayout(ctx, c, s.Machine, sid, winKey, labels, addr, layout, cmp.Or(retCWD, sp0.cwd), &spawned)
	for _, a := range spawned {
		rb.addrs = append(rb.addrs, spawnedAddr{winKey, a})
	}
	if err != nil {
		b.rollbackSpawns(ctx, rb)
		return nil, err
	}
	b.settleCreated(ctx, c, sk, p.SessionID, blocks, false)
	b.scheduleDocSave()
	return &backend.SessionNewWindowResult{
		WindowID: backend.Ptr(b.IDs.Rex("window", winKey)),
		BlockIDs: blocks,
		Revision: b.rev(sk),
	}, nil
}

func (b *Backend) SessionCloseWindow(ctx context.Context, _ *server.Client, p *backend.SessionCloseWindowParams) (*backend.SessionCloseWindowResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, backend.Val(p.WindowID))
	if err != nil {
		return nil, err
	}
	killed := 0
	var lastErr error
	for _, blk := range win.Blocks {
		if err := b.HC.Kill(ctx, blk.Addr); err != nil {
			lastErr = err
		} else {
			killed++
		}
	}
	if len(win.Blocks) > 0 && killed == 0 && lastErr != nil {
		return nil, hcError(lastErr)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionSetWindowLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetWindowLabelParams) (*backend.SessionSetWindowLabelResult, error) {
	sk, w, _, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, backend.Val(p.WindowID))
	if err != nil {
		return nil, err
	}
	if err := b.labelAll(ctx, blockAddrs(win.Blocks), "rex.window_label="+backend.Val(p.Label)); err != nil {
		return nil, hcError(err)
	}
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionFocusWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusWindowParams) (*backend.SessionFocusWindowResult, error) {
	sk, err := b.hcID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	wid := backend.Val(p.WindowID)
	wk, err := b.hcID(wid, "window")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, hcError(err)
	}
	if w == nil || w.BySess[sk] == nil || w.ByWin[wk] == nil || w.ByWin[wk].SessionKey != sk {
		if err := b.Refresh(ctx); err != nil {
			return nil, hcError(err)
		}
		w = b.snapshot()
	}
	if w == nil || w.BySess[sk] == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	if w.ByWin[wk] == nil || w.ByWin[wk].SessionKey != sk {
		return nil, rex.NewError(rex.CodeNotFound, "window not in session", 404)
	}
	b.mu.Lock()
	changed := b.active[sk] != wk
	b.active[sk] = wk
	if changed {
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", wk))
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if changed {
		if b.Srv != nil {
			backend.SendSessionEvent(b.Srv, p.SessionID, backend.ActiveWindowChanged{WindowID: wid})
		}
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return revision(rev), nil
}

func (b *Backend) focusWindowCycle(ctx context.Context, sid string, wrap bool, delta int) (*backend.SessionCloseLayerResult, error) {
	sk, _, s, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	b.mu.Lock()
	ak := cmp.Or(b.active[sk], s.Windows[0].Key)
	cur := 0
	for i, win := range s.Windows {
		if win.Key == ak {
			cur = i
			break
		}
	}
	next := backend.StepIdx(cur, delta, len(s.Windows), wrap)
	nextKey := s.Windows[next].Key
	changed := nextKey != ak
	b.active[sk] = nextKey
	if changed {
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", nextKey))
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if changed {
		if b.Srv != nil {
			backend.SendSessionEvent(b.Srv, sid, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", nextKey)})
		}
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return revision(rev), nil
}

func (b *Backend) SessionFocusNextWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusNextWindowParams) (*backend.SessionFocusNextWindowResult, error) {
	return b.focusWindowCycle(ctx, p.SessionID, backend.Val(p.Wrap), 1)
}

func (b *Backend) SessionFocusPreviousWindow(ctx context.Context, _ *server.Client, p *backend.SessionFocusPreviousWindowParams) (*backend.SessionFocusPreviousWindowResult, error) {
	return b.focusWindowCycle(ctx, p.SessionID, backend.Val(p.Wrap), -1)
}

func (b *Backend) SessionMoveWindow(ctx context.Context, _ *server.Client, p *backend.SessionMoveWindowParams) (*backend.SessionMoveWindowResult, error) {
	sk, w, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, backend.Val(p.WindowID))
	if err != nil {
		return nil, err
	}
	wk := win.Key
	before := ""
	if bid := backend.Val(p.BeforeWindowID); bid != "" {
		if before, err = b.hcID(bid, "window"); err != nil {
			return nil, err
		}
	}
	cur := make([]string, len(s.Windows))
	for i, w0 := range s.Windows {
		cur[i] = w0.Key
	}
	next, ok := backend.ReorderList(cur, wk, before)
	if !ok {
		return nil, rex.NewError(rex.CodeNotFound, "window not in session", 404)
	}
	if slices.Equal(cur, next) {
		return revision(b.rev(sk)), nil
	}
	b.mu.Lock()
	b.winOrd[sk] = next
	b.mu.Unlock()
	b.scheduleDocSave()
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionTransferWindow(ctx context.Context, _ *server.Client, p *backend.SessionTransferWindowParams) (*backend.SessionTransferWindowResult, error) {
	fromSK, err := b.hcID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	toSK, err := b.hcID(p.ToSessionID, "session")
	if err != nil {
		return nil, err
	}
	if fromSK == toSK {
		return nil, badRequest("to_session_id must differ from session_id")
	}
	wk, err := b.hcID(p.WindowID, "window")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, hcError(err)
	}
	win, toSess := w.ByWin[wk], w.BySess[toSK]
	if win == nil || toSess == nil {
		return nil, rex.NewError(rex.CodeNotFound, "window or target session not found", 404)
	}
	if win.SessionKey != fromSK {
		return nil, rex.NewError(rex.CodeNotFound, "window not in source session", 404)
	}
	if win.Machine != toSess.Machine {
		return nil, rex.NewError(rex.CodeConflict, "cannot transfer window across hc machines", 409)
	}
	beforeWK := ""
	if bid := backend.Val(p.BeforeWindowID); bid != "" {
		if beforeWK, err = b.hcID(bid, "window"); err != nil {
			return nil, err
		}
		if bw := w.ByWin[beforeWK]; bw == nil || bw.SessionKey != toSK {
			return nil, rex.NewError(rex.CodeNotFound, "before_window_id not in target session", 404)
		}
	}

	var kvs []string
	suffix := sessionKeySuffix(toSess.Key)
	switch {
	case strings.HasPrefix(suffix, "s:"):
		kvs = append(kvs, "rex.session="+encodeNamedSessionValue(strings.TrimPrefix(suffix, "s:")), "herdr.space=")
	case strings.HasPrefix(suffix, "dir:"):
		kvs = append(kvs, "rex.session="+suffix, "herdr.space=")
	case strings.HasPrefix(suffix, "hspace:"):
		kvs = append(kvs, "rex.session=", "herdr.space="+strings.TrimPrefix(suffix, "hspace:"))
	default:
		kvs = append(kvs, "rex.session="+encodeNamedSessionValue(toSess.BaseName), "herdr.space=")
	}
	if toSess.HasCustom {
		kvs = append(kvs, "rex.session_label="+toSess.Label)
	} else {
		kvs = append(kvs, "rex.session_label=")
	}
	if boundSID, ok := b.IDs.Bound("session", toSK); ok {
		kvs = append(kvs, "rex.session_id="+boundSID)
	} else {
		kvs = append(kvs, "rex.session_id=")
	}
	if err := b.labelAll(ctx, blockAddrs(win.Blocks), kvs...); err != nil {
		b.requestRefresh()
		return nil, hcError(err)
	}

	b.mu.Lock()
	if ord := b.winOrd[fromSK]; len(ord) > 0 {
		b.winOrd[fromSK] = slices.DeleteFunc(slices.Clone(ord), func(x string) bool { return x == wk })
	}
	if beforeWK != "" {
		cur := make([]string, 0, len(toSess.Windows)+1)
		for _, tw := range toSess.Windows {
			cur = append(cur, tw.Key)
		}
		cur = append(cur, wk)
		if next, ok := backend.ReorderList(cur, wk, beforeWK); ok {
			b.winOrd[toSK] = next
		}
	} else if ord := b.winOrd[toSK]; len(ord) > 0 && !slices.Contains(ord, wk) {
		b.winOrd[toSK] = append(slices.Clone(ord), wk)
	}
	if backend.Val(p.Focus) {
		b.active[toSK] = wk
	}
	if from := w.BySess[fromSK]; len(from.Windows) == 1 {
		b.emptySess[fromSK] = *from
	}
	b.mu.Unlock()

	done := b.since()
	fromSID, toSID := b.IDs.Rex("session", fromSK), b.IDs.Rex("session", toSK)
	fromBefore, toBefore := b.track.Rev(fromSID), b.track.Rev(toSID)
	_ = b.refreshAfter(ctx, done)
	fromRev, fromAlive := b.track.Rev(fromSID), b.track.Alive(fromSID)
	toRev, toAlive := b.track.Rev(toSID), b.track.Alive(toSID)
	if fromAlive && fromRev == fromBefore {
		fromRev = b.bump(fromSK)
	}
	if toAlive && toRev == toBefore {
		toRev = b.bump(toSK)
	}
	b.scheduleDocSave()
	return &backend.SessionTransferWindowResult{
		Revision:   fromRev,
		ToRevision: toRev,
	}, nil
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
	sk := w.SessOf[anchor.Addr]
	wk := w.WinOf[anchor.Addr]
	sess := w.BySess[sk]
	win := w.ByWin[wk]

	b.mu.Lock()
	if ws := b.wins[wk]; ws != nil && ws.isFloating(anchor.Addr) {
		b.mu.Unlock()
		return nil, badRequest("cannot split a floating block")
	}
	b.mu.Unlock()
	if err := b.checkViewerTarget(layout, anchor.Machine); err != nil {
		return nil, err
	}

	winLabels := windowLabelsForExisting(win)
	fallbackCWD := pwdOf(anchor.Terminal)
	if fallbackCWD == "" {
		fallbackCWD = b.defaultCWD(anchor.Machine)
	}
	sp0 := b.leafSpawnSpec(ctx, layout, fallbackCWD, anchor.Machine)
	labels := b.sessionLabelsForNewTerminal(sess, winLabels, firstLabel(win.Blocks, "rex.window_label"))
	sid := b.IDs.Rex("session", sk)
	newAddr, retCWD, err := b.spawnTerminalFull(ctx, anchor.Machine, sid, sp0, labels)
	if err != nil {
		return nil, err
	}
	rb := spawnRollback{addrs: []spawnedAddr{{wk, newAddr}}}
	var winChanged bool
	b.mu.Lock()
	rb.undos = append(rb.undos, b.captureSplitUndoLocked(sk, wk))
	ws := b.ensureWindowStateLocked(wk)
	ws.Tree, _ = insertSplit(ws.Tree, anchor.Addr, newAddr, p.Direction, p.Side, ratio)
	if backend.Val(p.Focus) {
		ws.focusAddrLocked(newAddr)
		if b.active[sk] != wk {
			b.active[sk] = wk
			winChanged = true
		}
	}
	b.markBornLocked(sk, wk, newAddr)
	b.mu.Unlock()

	var spawned []string
	blocks, nestedPairs, err := b.fillLayout(ctx, c, anchor.Machine, sid, wk, labels, newAddr, layout, cmp.Or(retCWD, sp0.cwd), &spawned)
	for _, a := range spawned {
		rb.addrs = append(rb.addrs, spawnedAddr{wk, a})
	}
	if err != nil {
		b.rollbackSpawns(ctx, rb)
		return nil, err
	}
	if winChanged {
		b.track.NoteActive(sid, b.IDs.Rex("window", wk))
		if b.Srv != nil {
			backend.SendSessionEvent(b.Srv, sid, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", wk)})
		}
	}
	b.settleCreated(ctx, c, sk, sid, blocks, false)
	b.scheduleDocSave()
	rev := b.rev(sk)

	allPairs := append([][2]string{{anchor.Addr, newAddr}}, nestedPairs...)
	splitIDs := make([]string, 0, len(allPairs))
	b.mu.Lock()
	if ws := b.wins[wk]; ws != nil {
		floating := make(map[string]bool, len(ws.Floats))
		for _, f := range ws.Floats {
			floating[f.PaneID] = true
		}
		for _, pair := range allPairs {
			if spID := splitIDForPair(b.IDs, ws.Tree, wk+"/", floating, pair[0], pair[1]); spID != "" && !slices.Contains(splitIDs, spID) {
				splitIDs = append(splitIDs, spID)
			}
		}
	}
	b.mu.Unlock()
	return &backend.SessionNewSplitResult{
		AnchorID: backend.Ptr(b.IDs.Rex("block", anchor.Addr)),
		BlockIDs: blocks,
		SplitIDs: splitIDs,
		Revision: rev,
	}, nil
}

func (b *Backend) SessionNewBlock(ctx context.Context, _ *server.Client, p *backend.SessionNewBlockParams) (*backend.SessionNewBlockResult, error) {
	if _, _, _, err := b.session(ctx, p.SessionID); err != nil {
		return nil, err
	}
	if p.Flavor == "" {
		return nil, badRequest("flavor is required")
	}
	if p.Flavor == rex.ShellFlavor || strings.HasPrefix(p.Flavor, "com.superlogical.") {
		return nil, notSupported("herdr-core cannot create detached blocks outside a window")
	}
	return nil, rex.NewError(rex.CodeNotFound, "no creator provides flavor "+p.Flavor, 404)
}

func (b *Backend) pinWindowSiblings(ctx context.Context, win *ResolvedWindow, excludeAddr string) error {
	if win == nil || len(win.Blocks) <= 1 {
		return nil
	}
	wl := windowLabelsForExisting(win)
	var kvs []string
	if v := wl["rex.window"]; v != "" {
		kvs = append(kvs, "rex.window="+v)
	} else if v := wl["herdr.tab"]; v != "" {
		kvs = append(kvs, "herdr.tab="+v)
	}
	if len(kvs) == 0 {
		return nil
	}
	if label := firstLabel(win.Blocks, "rex.window_label"); label != "" {
		kvs = append(kvs, "rex.window_label="+label)
	}
	var addrs []string
	for _, sib := range win.Blocks {
		if sib.Addr == excludeAddr {
			continue
		}
		if sib.Terminal.Labels["rex.window"] != "" || sib.Terminal.Labels["herdr.tab"] != "" {
			continue
		}
		addrs = append(addrs, sib.Addr)
	}
	if err := b.labelAll(ctx, addrs, kvs...); err != nil && !hcctl.IsNotFound(err) {
		return hcError(err)
	}
	return nil
}

func blockAddrs(blocks []ResolvedBlock) []string {
	addrs := make([]string, len(blocks))
	for i, blk := range blocks {
		addrs[i] = blk.Addr
	}
	return addrs
}

// labelAll sets the labels on the terminals together: herdr-core takes ~5 ms
// for each terminal.label, and works on several at once. Of the errors it
// returns one that is not a missing terminal, if there is one.
func (b *Backend) labelAll(ctx context.Context, addrs []string, kvs ...string) error {
	errs := make([]error, len(addrs))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, addr := range addrs {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			errs[i] = b.HC.SetLabels(ctx, addr, kvs...)
		})
	}
	wg.Wait()
	var firstNotFound error
	okCount := 0
	for _, err := range errs {
		if err == nil {
			okCount++
			continue
		}
		if !hcctl.IsNotFound(err) {
			return err
		}
		firstNotFound = cmp.Or(firstNotFound, err)
	}
	if okCount > 0 || len(addrs) == 0 {
		return nil
	}
	return firstNotFound
}

func (b *Backend) BlockClose(ctx context.Context, _ *server.Client, p *backend.BlockCloseParams) (*backend.BlockCloseResult, error) {
	if backend.Val(p.BlockID) != "" && backend.Val(p.WindowID) != "" {
		return nil, badRequest("send block_id or window_id, not both")
	}
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, p.WindowID)
	if err != nil {
		return nil, err
	}
	sk := w.SessOf[blk.Addr]
	wk := w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if backend.Val(p.KeepLast) && win != nil && len(win.Blocks) <= 1 {
		return nil, rex.NewError(rex.CodeConflict, "cannot close last block in window when keep_last is true", 409)
	}
	if err := b.pinWindowSiblings(ctx, win, blk.Addr); err != nil {
		return nil, err
	}
	if err := b.HC.Kill(ctx, blk.Addr); err != nil {
		return nil, hcError(err)
	}
	b.mu.Lock()
	if ws := b.wins[wk]; ws != nil {
		ws.afterCloseLocked(win, blk.Addr)
	}
	b.mu.Unlock()
	b.scheduleDocSave()
	return &backend.BlockCloseResult{
		BlockID:  b.IDs.Rex("block", blk.Addr),
		Revision: b.settle(ctx, sk),
	}, nil
}

func (b *Backend) SessionSetBlockLabel(ctx context.Context, _ *server.Client, p *backend.SessionSetBlockLabelParams) (*backend.SessionSetBlockLabelResult, error) {
	if backend.Val(p.BlockID) == "" {
		return nil, badRequest("block_id is required")
	}
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	sk := w.SessOf[blk.Addr]
	lbl := strings.TrimSpace(backend.Val(p.Label))
	if err := b.HC.SetLabels(ctx, blk.Addr, "rex.label="+lbl); err != nil {
		return nil, hcError(err)
	}
	return revision(b.settle(ctx, sk)), nil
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
	return &backend.SessionDescribeBlockResult{
		Block: b.placement(w, *w.ByAddr[addr]),
		API:   &api,
	}, nil
}

func (b *Backend) SessionDetachBlock(ctx context.Context, _ *server.Client, p *backend.SessionDetachBlockParams) (*backend.SessionDetachBlockResult, error) {
	if _, err := b.hcID(p.SessionID, "session"); err != nil {
		return nil, err
	}
	if backend.Val(p.BlockID) == "" {
		return nil, badRequest("block_id is required")
	}
	if _, _, err := b.checkBlockInSession(ctx, p.SessionID, *p.BlockID); err != nil {
		return nil, err
	}
	return nil, notSupported("herdr-core cannot detach a block from its window")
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
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	winChanged := backend.Val(p.BlockID) != "" && b.active[sk] != wk
	if winChanged {
		b.active[sk] = wk
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", wk))
	}
	var zoomed, changed bool
	if ws.isFloating(blk.Addr) {
		wasZoomed := ws.FloatZoomAddr == blk.Addr
		focusChanged := ws.focusAddrLocked(blk.Addr)
		wantZoom := !wasZoomed
		if p.Zoom != nil {
			wantZoom = *p.Zoom
		}
		if wantZoom {
			ws.FloatZoomAddr = blk.Addr
		} else if wasZoomed {
			ws.FloatZoomAddr = ""
		}
		zoomed = ws.FloatZoomAddr == blk.Addr
		changed = winChanged || focusChanged || (wantZoom != wasZoomed)
	} else {
		wasZoomed := ws.ZoomedAddr == blk.Addr
		focusChanged := ws.focusAddrLocked(blk.Addr)
		wantZoom := !wasZoomed
		if p.Zoom != nil {
			wantZoom = *p.Zoom
		}
		if wantZoom {
			ws.ZoomedAddr = blk.Addr
		} else if ws.ZoomedAddr == blk.Addr {
			ws.ZoomedAddr = ""
		}
		zoomed = ws.ZoomedAddr == blk.Addr
		changed = winChanged || focusChanged || (wantZoom != wasZoomed)
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if winChanged && b.Srv != nil {
		backend.SendSessionEvent(b.Srv, b.IDs.Rex("session", sk), backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", wk)})
	}
	if changed {
		b.scheduleDocSave()
		rev = b.bump(sk)
	}
	return &backend.SessionZoomBlockResult{
		BlockID:  backend.Ptr(b.IDs.Rex("block", blk.Addr)),
		Zoomed:   zoomed,
		Revision: rev,
	}, nil
}

func windowTransferKVs(dstWin *ResolvedWindow, sess *ResolvedSession, moving hcctl.Terminal) []string {
	winLabels := windowLabelsForExisting(dstWin)
	var kvs []string
	if v := winLabels["rex.window"]; v != "" {
		kvs = append(kvs, "rex.window="+v, "herdr.tab=")
	} else if v := winLabels["herdr.tab"]; v != "" {
		kvs = append(kvs, "herdr.tab="+v, "rex.window=")
	}
	if wl := firstLabel(dstWin.Blocks, "rex.window_label"); wl != "" {
		kvs = append(kvs, "rex.window_label="+wl)
	} else {
		kvs = append(kvs, "rex.window_label=")
	}
	if sess != nil && moving.Labels["rex.session"] == "" && moving.Labels["herdr.space"] == "" {
		suffix := sessionKeySuffix(sess.Key)
		switch {
		case strings.HasPrefix(suffix, "s:"):
			kvs = append(kvs, "rex.session="+encodeNamedSessionValue(strings.TrimPrefix(suffix, "s:")))
		case strings.HasPrefix(suffix, "dir:"):
			kvs = append(kvs, "rex.session="+suffix)
		case strings.HasPrefix(suffix, "hspace:"):
			kvs = append(kvs, "herdr.space="+strings.TrimPrefix(suffix, "hspace:"))
		}
		if sess.HasCustom {
			kvs = append(kvs, "rex.session_label="+sess.Label)
		}
	}
	return kvs
}

func restoreTerminalLabels(t hcctl.Terminal) []string {
	return []string{
		"rex.window=" + t.Labels["rex.window"],
		"herdr.tab=" + t.Labels["herdr.tab"],
		"rex.window_label=" + t.Labels["rex.window_label"],
		"rex.session=" + t.Labels["rex.session"],
		"herdr.space=" + t.Labels["herdr.space"],
		"rex.session_label=" + t.Labels["rex.session_label"],
	}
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
	if blkA != nil && blkO != nil && blkA.Machine != blkO.Machine {
		return nil, rex.NewError(rex.CodeConflict, "cannot swap blocks across hc machines", 409)
	}

	if wkA == wkO {
		b.mu.Lock()
		ws := b.ensureWindowStateLocked(wkA)
		idxA := slices.IndexFunc(ws.Floats, func(f backend.Float) bool { return f.PaneID == a })
		idxO := slices.IndexFunc(ws.Floats, func(f backend.Float) bool { return f.PaneID == o })
		switch {
		case idxA < 0 && idxO < 0:
			if !swapLeaves(ws.Tree, a, o) {
				b.mu.Unlock()
				return nil, badRequest("cannot swap blocks")
			}
		case idxA >= 0 && idxO >= 0:
			ws.Floats[idxA].PaneID, ws.Floats[idxO].PaneID = o, a
			if ws.Tree.has(a) && ws.Tree.has(o) {
				swapLeaves(ws.Tree, a, o)
			}
		case idxA >= 0:
			ws.Floats[idxA].PaneID = o
			if ws.Tree.has(a) && ws.Tree.has(o) {
				swapLeaves(ws.Tree, a, o)
			} else if !replaceLeaf(ws.Tree, o, a) {
				ws.Tree = insertMasterStack(ws.Tree, a)
			}
		default:
			ws.Floats[idxO].PaneID = a
			if ws.Tree.has(a) && ws.Tree.has(o) {
				swapLeaves(ws.Tree, a, o)
			} else if !replaceLeaf(ws.Tree, a, o) {
				ws.Tree = insertMasterStack(ws.Tree, o)
			}
		}
		if ws.ZoomedAddr != "" && ws.isFloating(ws.ZoomedAddr) {
			ws.ZoomedAddr = ""
		}
		if ws.FloatZoomAddr != "" && (!ws.isFloating(ws.FloatZoomAddr) || ws.isMinimizedFloat(ws.FloatZoomAddr) || ws.FloatZoomAddr != ws.Focused) {
			ws.FloatZoomAddr = ""
		}
		if ws.isMinimizedFloat(ws.Focused) {
			other := o
			if ws.Focused == o {
				other = a
			}
			if !ws.isMinimizedFloat(other) {
				ws.focusAddrLocked(other)
			} else if vis := ws.visibleOrder(w.ByWin[wkA]); len(vis) > 0 {
				ws.focusAddrLocked(vis[0])
			}
		}
		b.mu.Unlock()
		b.scheduleDocSave()
		return revision(b.bump(sk)), nil
	}

	winA, winO := w.ByWin[wkA], w.ByWin[wkO]
	if winA == nil || winO == nil {
		return nil, rex.NewError(rex.CodeNotFound, "window not found", 404)
	}
	sess := w.BySess[sk]
	kvsForA := windowTransferKVs(winO, sess, blkA.Terminal)
	kvsForO := windowTransferKVs(winA, sess, blkO.Terminal)

	if err := b.pinWindowSiblings(ctx, winA, a); err != nil {
		return nil, err
	}
	if err := b.pinWindowSiblings(ctx, winO, o); err != nil {
		return nil, err
	}
	if err := b.HC.SetLabels(ctx, a, kvsForA...); err != nil {
		return nil, hcError(err)
	}
	if err := b.HC.SetLabels(ctx, o, kvsForO...); err != nil {
		_ = b.HC.SetLabels(ctx, a, restoreTerminalLabels(blkA.Terminal)...)
		b.requestRefresh()
		return nil, hcError(err)
	}

	b.mu.Lock()
	wsA := b.ensureWindowStateLocked(wkA)
	wsO := b.ensureWindowStateLocked(wkO)
	idxA := slices.IndexFunc(wsA.Floats, func(f backend.Float) bool { return f.PaneID == a })
	idxO := slices.IndexFunc(wsO.Floats, func(f backend.Float) bool { return f.PaneID == o })

	wsA.Tree = removeLeaf(wsA.Tree, o)
	if !replaceLeaf(wsA.Tree, a, o) {
		wsA.Tree = insertMasterStack(wsA.Tree, o)
	}
	wsO.Tree = removeLeaf(wsO.Tree, a)
	if !replaceLeaf(wsO.Tree, o, a) {
		wsO.Tree = insertMasterStack(wsO.Tree, a)
	}

	if idxA >= 0 {
		wsA.Floats[idxA].PaneID = o
	}
	if idxO >= 0 {
		wsO.Floats[idxO].PaneID = a
	}

	updateCrossWinState := func(ws *windowState, outAddr, inAddr string, floatIdx int) {
		if ws.Focused == outAddr {
			ws.Focused = inAddr
		}
		if ws.ZoomedAddr == outAddr {
			if floatIdx < 0 {
				ws.ZoomedAddr = inAddr
			} else {
				ws.ZoomedAddr = ""
			}
		}
		if ws.FloatZoomAddr == outAddr {
			if floatIdx >= 0 && !ws.Floats[floatIdx].Minimized && ws.Focused == inAddr {
				ws.FloatZoomAddr = inAddr
			} else {
				ws.FloatZoomAddr = ""
			}
		}
		if ws.ZoomedAddr != "" && ws.isFloating(ws.ZoomedAddr) {
			ws.ZoomedAddr = ""
		}
		if ws.FloatZoomAddr != "" && (!ws.isFloating(ws.FloatZoomAddr) || ws.isMinimizedFloat(ws.FloatZoomAddr) || ws.FloatZoomAddr != ws.Focused) {
			ws.FloatZoomAddr = ""
		}
	}
	updateCrossWinState(wsA, a, o, idxA)
	updateCrossWinState(wsO, o, a, idxO)
	b.markBornLocked(sk, wkA, o)
	b.markBornLocked(sk, wkO, a)
	b.mu.Unlock()

	b.scheduleDocSave()
	return revision(b.settle(ctx, sk)), nil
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
	if before == after || math.IsNaN(p.Ratio) || math.IsInf(p.Ratio, 0) || p.Ratio <= 0 || p.Ratio >= 1 || (p.Direction != "horizontal" && p.Direction != "vertical") {
		return nil, badRequest("need two different blocks, direction, and 0 < ratio < 1")
	}
	wk := w.WinOf[before]
	if wk == "" || wk != w.WinOf[after] {
		return nil, badRequest("blocks must be in the same window")
	}
	sk := w.SessOf[before]
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	ok := resizeSplit(ws.Tree, p.Direction, before, after, p.Ratio)
	b.mu.Unlock()
	if !ok {
		return nil, badRequest("no split between these blocks")
	}
	b.scheduleDocSave()
	return revision(b.bump(sk)), nil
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

	if srcWK == dstWK {
		b.mu.Lock()
		ws := b.ensureWindowStateLocked(dstWK)
		if ws.isFloating(anchorAddr) {
			b.mu.Unlock()
			return nil, badRequest("cannot move a block onto a floating anchor")
		}
		if ws.Tree == nil || !ws.Tree.has(anchorAddr) {
			b.mu.Unlock()
			return nil, badRequest("anchor block is not tiled in window")
		}
		var removedSplitID string
		if !ws.isFloating(blkAddr) {
			srcFloating := make(map[string]bool, len(ws.Floats))
			for _, f := range ws.Floats {
				srcFloating[f.PaneID] = true
			}
			removedSplitID = parentSplitID(b.IDs, ws.Tree, srcWK+"/", srcFloating, blkAddr)
		}
		ws.Floats = slices.DeleteFunc(ws.Floats, func(f backend.Float) bool { return f.PaneID == blkAddr })
		if ws.ZoomedAddr == blkAddr {
			ws.ZoomedAddr = ""
		}
		if ws.FloatZoomAddr == blkAddr {
			ws.FloatZoomAddr = ""
		}
		nextTree, ok := insertSplit(ws.Tree, anchorAddr, blkAddr, dir, side, ratio)
		if !ok {
			b.mu.Unlock()
			return nil, badRequest("cannot move block onto anchor")
		}
		ws.Tree = nextTree
		ws.focusAddrLocked(blkAddr)
		dstFloating := make(map[string]bool, len(ws.Floats))
		for _, f := range ws.Floats {
			dstFloating[f.PaneID] = true
		}
		createdSplitID := splitIDForPair(b.IDs, ws.Tree, dstWK+"/", dstFloating, anchorAddr, blkAddr)
		b.mu.Unlock()

		b.scheduleDocSave()
		return &backend.SessionMoveBlockResult{
			CreatedSplitID: backend.Optional(createdSplitID),
			RemovedSplitID: backend.Optional(removedSplitID),
			Revision:       b.bump(sk),
		}, nil
	}

	b.mu.Lock()
	dstWS := b.ensureWindowStateLocked(dstWK)
	if dstWS.isFloating(anchorAddr) {
		b.mu.Unlock()
		return nil, badRequest("cannot move a block onto a floating anchor")
	}
	srcWS := b.ensureWindowStateLocked(srcWK)
	var removedSplitID string
	if !srcWS.isFloating(blkAddr) {
		srcFloating := make(map[string]bool, len(srcWS.Floats))
		for _, f := range srcWS.Floats {
			srcFloating[f.PaneID] = true
		}
		removedSplitID = parentSplitID(b.IDs, srcWS.Tree, srcWK+"/", srcFloating, blkAddr)
	}
	b.mu.Unlock()

	if err := b.pinWindowSiblings(ctx, w.ByWin[srcWK], blkAddr); err != nil {
		return nil, err
	}
	dstWin := w.ByWin[dstWK]
	if dstWin == nil {
		return nil, rex.NewError(rex.CodeNotFound, "destination window not found", 404)
	}
	winLabels := windowLabelsForExisting(dstWin)
	var kvs []string
	if v := winLabels["rex.window"]; v != "" {
		kvs = append(kvs, "rex.window="+v, "herdr.tab=")
	} else if v := winLabels["herdr.tab"]; v != "" {
		kvs = append(kvs, "herdr.tab="+v, "rex.window=")
	}
	if wl := firstLabel(dstWin.Blocks, "rex.window_label"); wl != "" {
		kvs = append(kvs, "rex.window_label="+wl)
	} else {
		kvs = append(kvs, "rex.window_label=")
	}
	if err := b.HC.SetLabels(ctx, blkAddr, kvs...); err != nil {
		return nil, hcError(err)
	}

	b.mu.Lock()
	srcWS = b.ensureWindowStateLocked(srcWK)
	dstWS = b.ensureWindowStateLocked(dstWK)
	srcWS.afterCloseLocked(w.ByWin[srcWK], blkAddr)
	dstWS.Floats = slices.DeleteFunc(dstWS.Floats, func(f backend.Float) bool { return f.PaneID == blkAddr })
	if !dstWS.isFloating(anchorAddr) {
		if nextTree, ok := insertSplit(dstWS.Tree, anchorAddr, blkAddr, dir, side, ratio); ok {
			dstWS.Tree = nextTree
		}
	}
	dstWS.focusAddrLocked(blkAddr)
	b.active[sk] = dstWK
	b.markBornLocked(sk, dstWK, blkAddr)
	dstFloating := make(map[string]bool, len(dstWS.Floats))
	for _, f := range dstWS.Floats {
		dstFloating[f.PaneID] = true
	}
	createdSplitID := splitIDForPair(b.IDs, dstWS.Tree, dstWK+"/", dstFloating, anchorAddr, blkAddr)
	b.mu.Unlock()

	b.scheduleDocSave()
	return &backend.SessionMoveBlockResult{
		CreatedSplitID: backend.Optional(createdSplitID),
		RemovedSplitID: backend.Optional(removedSplitID),
		Revision:       b.settle(ctx, sk),
	}, nil
}

// Floating layers.

func (b *Backend) SessionFloatBlock(ctx context.Context, _ *server.Client, p *backend.SessionFloatBlockParams) (*backend.SessionFloatBlockResult, error) {
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	bounds, err := boundsOf(p.Bounds, false)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	lid := "layer:" + uuid.NewString()
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	if ws.isFloating(blk.Addr) {
		b.mu.Unlock()
		return nil, badRequest("block is already floating")
	}
	tiledCount := 0
	if win != nil {
		for _, wb := range win.Blocks {
			if !ws.isFloating(wb.Addr) {
				tiledCount++
			}
		}
	}
	if tiledCount <= 1 {
		b.mu.Unlock()
		return nil, rex.NewError(rex.CodeConflict, "cannot float the last tiled block in a window", 409)
	}
	if ws.ZoomedAddr == blk.Addr {
		ws.ZoomedAddr = ""
	}
	ws.FloatZoomAddr = ""
	ws.Floats = append(ws.Floats, backend.Float{LayerID: lid, PaneID: blk.Addr, Bounds: bounds})
	ws.Focused = blk.Addr
	b.mu.Unlock()
	b.scheduleDocSave()
	return &backend.SessionFloatBlockResult{
		LayerID:  &lid,
		Revision: b.bump(sk),
	}, nil
}

func (b *Backend) SessionNewLayer(ctx context.Context, c *server.Client, p *backend.SessionNewLayerParams) (*backend.SessionNewLayerResult, error) {
	sk, w, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	win, err := b.resolveWindowInSession(w, sk, backend.Val(p.WindowID))
	if err != nil {
		return nil, err
	}
	wk := win.Key
	bounds, err := boundsOf(p.Bounds, false)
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
	if err := b.checkViewerTarget(layout, s.Machine); err != nil {
		return nil, err
	}
	fallbackCWD := ""
	if len(win.Blocks) > 0 {
		fallbackCWD = pwdOf(win.Blocks[0].Terminal)
	}
	if fallbackCWD == "" {
		fallbackCWD = b.defaultCWD(s.Machine)
	}
	labels := b.sessionLabelsForNewTerminal(s, windowLabelsForExisting(win), firstLabel(win.Blocks, "rex.window_label"))
	sp0 := b.leafSpawnSpec(ctx, layout, fallbackCWD, s.Machine)
	sid := b.IDs.Rex("session", sk)
	addr, err := b.spawnTerminal(ctx, s.Machine, sid, sp0, labels)
	if err != nil {
		return nil, err
	}
	lid := "layer:" + uuid.NewString()
	rb := spawnRollback{addrs: []spawnedAddr{{wk, addr}}}
	b.mu.Lock()
	rb.undos = append(rb.undos, b.captureSplitUndoLocked(sk, wk))
	ws := b.ensureWindowStateLocked(wk)
	ws.Floats = append(ws.Floats, backend.Float{LayerID: lid, PaneID: addr, Bounds: bounds})
	winChanged := false
	if backend.Val(p.Focus) {
		ws.focusAddrLocked(addr)
		if b.active[sk] != wk {
			b.active[sk] = wk
			winChanged = true
		}
	}
	b.markBornLocked(sk, wk, addr)
	b.mu.Unlock()
	var spawned []string
	blocks, _, err := b.fillLayout(ctx, c, s.Machine, sid, wk, labels, addr, layout, sp0.cwd, &spawned)
	for _, a := range spawned {
		rb.addrs = append(rb.addrs, spawnedAddr{wk, a})
	}
	if err != nil {
		b.rollbackSpawns(ctx, rb)
		return nil, err
	}
	if winChanged {
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", wk))
		if b.Srv != nil {
			backend.SendSessionEvent(b.Srv, p.SessionID, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", wk)})
		}
	}
	b.settleCreated(ctx, c, sk, p.SessionID, blocks, false)
	b.scheduleDocSave()
	return &backend.SessionNewLayerResult{
		LayerID:  &lid,
		BlockIDs: blocks,
		Revision: b.rev(sk),
	}, nil
}

func (b *Backend) findLayerLocked(sk, lid string) (wk string, ws *windowState, idx int) {
	if b.world == nil {
		return "", nil, -1
	}
	s := b.world.BySess[sk]
	if s == nil {
		return "", nil, -1
	}
	for _, win := range s.Windows {
		st := b.wins[win.Key]
		if st == nil {
			continue
		}
		for i, f := range st.Floats {
			if f.LayerID == lid {
				return win.Key, st, i
			}
		}
	}
	return "", nil, -1
}

func (b *Backend) SessionResizeLayer(ctx context.Context, _ *server.Client, p *backend.SessionResizeLayerParams) (*backend.SessionResizeLayerResult, error) {
	sk, err := b.hcID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	bounds, err := boundsOf(p.Bounds, true)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	_, ws, idx := b.findLayerLocked(sk, backend.Val(p.LayerID))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	ws.Floats[idx].Bounds = bounds
	b.mu.Unlock()
	b.scheduleDocSave()
	return revision(b.bump(sk)), nil
}

func (b *Backend) restackLayer(sid, id, rel string, raise bool) (*backend.SessionCloseLayerResult, error) {
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	if rel != "" && rel == id {
		return nil, badRequest("relative_layer_id is the layer itself")
	}
	b.mu.Lock()
	wk, ws, idx := b.findLayerLocked(sk, id)
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	if rel != "" {
		rwk, _, ridx := b.findLayerLocked(sk, rel)
		if ridx < 0 {
			b.mu.Unlock()
			return nil, rex.NewError(rex.CodeNotFound, "relative layer not found", 404)
		}
		if rwk != wk {
			b.mu.Unlock()
			return nil, badRequest("relative layer is in another window")
		}
	}
	old := ws.Floats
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
	same := len(next) == len(old)
	for i := range next {
		if next[i].LayerID != old[i].LayerID {
			same = false
			break
		}
	}
	ws.Floats = next
	rev := b.rev(sk)
	b.mu.Unlock()
	if same {
		return revision(rev), nil
	}
	b.scheduleDocSave()
	return revision(b.bump(sk)), nil
}

func (b *Backend) SessionRaiseLayer(_ context.Context, _ *server.Client, p *backend.SessionRaiseLayerParams) (*backend.SessionRaiseLayerResult, error) {
	return b.restackLayer(p.SessionID, backend.Val(p.LayerID), backend.Val(p.RelativeLayerID), true)
}

func (b *Backend) SessionLowerLayer(_ context.Context, _ *server.Client, p *backend.SessionLowerLayerParams) (*backend.SessionLowerLayerResult, error) {
	return b.restackLayer(p.SessionID, backend.Val(p.LayerID), backend.Val(p.RelativeLayerID), false)
}

func (b *Backend) SessionCloseLayer(ctx context.Context, _ *server.Client, p *backend.SessionCloseLayerParams) (*backend.SessionCloseLayerResult, error) {
	sk, err := b.hcID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, hcError(err)
	}
	b.mu.Lock()
	wk, ws, idx := b.findLayerLocked(sk, backend.Val(p.LayerID))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	addr := ws.Floats[idx].PaneID
	b.mu.Unlock()
	if err := b.HC.Kill(ctx, addr); err != nil {
		return nil, hcError(err)
	}
	b.mu.Lock()
	if curWS := b.wins[wk]; curWS != nil {
		curWS.afterCloseLocked(w.ByWin[wk], addr)
	}
	b.mu.Unlock()
	b.scheduleDocSave()
	return revision(b.settle(ctx, sk)), nil
}

func (b *Backend) SessionSetLayerState(ctx context.Context, _ *server.Client, p *backend.SessionSetLayerStateParams) (*backend.SessionSetLayerStateResult, error) {
	sk, err := b.hcID(p.SessionID, "session")
	if err != nil {
		return nil, err
	}
	if p.State != "normal" && p.State != "minimized" {
		return nil, badRequest(`state must be "normal" or "minimized"`)
	}
	focus := backend.Val(p.Focus)
	if p.State == "minimized" && focus {
		return nil, badRequest("cannot focus a minimized layer")
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, hcError(err)
	}
	b.mu.Lock()
	wk, ws, idx := b.findLayerLocked(sk, backend.Val(p.LayerID))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError(rex.CodeNotFound, "layer not found", 404)
	}
	win := w.ByWin[wk]
	winChanged := false
	changed := false
	paneAddr := ws.Floats[idx].PaneID
	if p.State == "minimized" {
		if !ws.Floats[idx].Minimized {
			vis := ws.visibleOrder(win)
			if len(vis) <= 1 {
				b.mu.Unlock()
				return nil, rex.NewError(rex.CodeConflict, "cannot minimize the last visible pane", 409)
			}
			ws.Floats[idx].Minimized = true
			changed = true
			if ws.FloatZoomAddr == paneAddr {
				ws.FloatZoomAddr = ""
			}
			if ws.Focused == paneAddr {
				nextVis := ws.visibleOrder(win)
				if len(nextVis) > 0 {
					ws.focusAddrLocked(nextVis[0])
				}
			}
		}
	} else {
		if ws.Floats[idx].Minimized {
			ws.Floats[idx].Minimized = false
			changed = true
		}
		if focus {
			if ws.focusAddrLocked(paneAddr) {
				changed = true
			}
			if b.active[sk] != wk {
				b.active[sk] = wk
				b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", wk))
				winChanged = true
				changed = true
			}
		}
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if winChanged && b.Srv != nil {
		backend.SendSessionEvent(b.Srv, p.SessionID, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", wk)})
	}
	if changed {
		b.scheduleDocSave()
		rev = b.bump(sk)
	}
	return revision(rev), nil
}

// Focus navigation & ordering.

func (b *Backend) SessionFocusBlock(ctx context.Context, _ *server.Client, p *backend.SessionFocusBlockParams) (*backend.SessionFocusBlockResult, error) {
	blk, w, err := b.blockOrFocused(ctx, p.SessionID, p.BlockID, nil)
	if err != nil {
		return nil, err
	}
	sk := w.SessOf[blk.Addr]
	wk := w.WinOf[blk.Addr]
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	winChanged := b.active[sk] != wk
	changed := ws.focusAddrLocked(blk.Addr) || winChanged
	b.active[sk] = wk
	if winChanged {
		b.track.NoteActive(b.IDs.Rex("session", sk), b.IDs.Rex("window", wk))
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if winChanged && b.Srv != nil {
		backend.SendSessionEvent(b.Srv, b.IDs.Rex("session", sk), backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", wk)})
	}
	if changed {
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return revision(rev), nil
}

func (b *Backend) focusPaneCycle(ctx context.Context, sid string, wrap bool, delta int) (*backend.SessionCloseLayerResult, error) {
	sk, w, s, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	b.mu.Lock()
	wk := cmp.Or(b.active[sk], s.Windows[0].Key)
	ws := b.ensureWindowStateLocked(wk)
	order := ws.visibleOrder(w.ByWin[wk])
	cur := max(slices.Index(order, ws.Focused), 0)
	next := backend.StepIdx(cur, delta, len(order), wrap)
	changed := false
	if len(order) > 0 && order[next] != ws.Focused {
		changed = ws.focusAddrLocked(order[next])
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if changed {
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return revision(rev), nil
}

func (b *Backend) SessionFocusNextPane(ctx context.Context, _ *server.Client, p *backend.SessionFocusNextPaneParams) (*backend.SessionFocusNextPaneResult, error) {
	return b.focusPaneCycle(ctx, p.SessionID, backend.Val(p.Wrap), 1)
}

func (b *Backend) SessionFocusPreviousPane(ctx context.Context, _ *server.Client, p *backend.SessionFocusPreviousPaneParams) (*backend.SessionFocusPreviousPaneResult, error) {
	return b.focusPaneCycle(ctx, p.SessionID, backend.Val(p.Wrap), -1)
}

func (b *Backend) SessionFocusDirection(ctx context.Context, _ *server.Client, p *backend.SessionFocusDirectionParams) (*backend.SessionFocusDirectionResult, error) {
	if p.Direction != "left" && p.Direction != "right" && p.Direction != "up" && p.Direction != "down" {
		return nil, badRequest(`direction must be "left", "right", "up" or "down"`)
	}
	sk, _, s, err := b.session(ctx, p.SessionID)
	if err != nil {
		return nil, err
	}
	if len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeConflict, "session has no windows", 409)
	}
	b.mu.Lock()
	wk := cmp.Or(b.active[sk], s.Windows[0].Key)
	ws := b.ensureWindowStateLocked(wk)
	target := ws.neighborInDirection(ws.Focused, p.Direction, backend.Val(p.Wrap))
	changed := false
	if target != "" && target != ws.Focused {
		changed = ws.focusAddrLocked(target)
	}
	rev := b.rev(sk)
	b.mu.Unlock()
	if changed {
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return revision(rev), nil
}

// Server stop.

func (b *Backend) ServerStop(_ context.Context, _ *server.Client, p *backend.ServerStopParams) error {
	if backend.Val(p.IfIdle) {
		sessions := b.track.Sessions()
		if sessions > 0 || (b.Srv != nil && len(b.Srv.Clients()) > 1) {
			return rex.NewError(rex.CodeConflict, "server is in use", 409)
		}
	}
	return notSupported("stop herdrex locally with 'herdrex stop'")
}
