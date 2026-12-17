package hcbridge

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/model"
	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

func shortToken() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
}

// resolveCreateTarget extracts the target hc machine and session name for
// session.create. In unified mode (ScopeMachine == ""), a label shaped
// "@<machine>/<rest>" or "<machine>/<rest>" matching a known machine routes
// terminal creation onto that remote machine.
func (b *Bridge) resolveCreateTarget(w *World, label string) (machine, sessName, customLabel string) {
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

func checkLayout(n P) error {
	if blk := n.obj("block"); blk != nil {
		if f := blk.str("flavor"); f != "" && f != rex.ShellFlavor {
			return rex.NewError("not_found", "no creator provides flavor "+f, 404)
		}
		return nil
	}
	sp := n.obj("split")
	if sp == nil {
		return rex.NewError("bad_request", "layout node needs block or split", 400)
	}
	if d := sp.str("direction"); d != "horizontal" && d != "vertical" {
		return rex.NewError("bad_request", `split direction must be "horizontal" or "vertical"`, 400)
	}
	if r, ok := sp["ratio"].(float64); ok && (r <= 0 || r >= 1) {
		return rex.NewError("bad_request", "ratio must be between 0 and 1", 400)
	}
	if sp.obj("before") == nil || sp.obj("after") == nil {
		return rex.NewError("bad_request", "split needs before and after", 400)
	}
	if err := checkLayout(sp.obj("before")); err != nil {
		return err
	}
	return checkLayout(sp.obj("after"))
}

type spawnSpec struct {
	cwd          string
	argv         []string
	line         string
	env          map[string]string
	theme        map[string]any
	initialInput string
}

func firstBlockNode(n P) P {
	for n != nil && n.obj("split") != nil {
		n = n.obj("split").obj("before")
	}
	if n == nil {
		return nil
	}
	return n.obj("block")
}

func leafSpawnSpec(n P, fallbackCWD, machine string) spawnSpec {
	var spec spawnSpec
	blk := firstBlockNode(n)
	opts := blk.obj("options")
	if opts == nil {
		spec.cwd = fallbackCWD
		return spec
	}
	cwd := opts.str("cwd")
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
			if !ok && machine == "" {
				base = os.Getenv("PATH")
			}
			if base != "" {
				putEnv("PATH", strings.Join(dirs, ":")+":"+base)
			} else {
				putEnv("PATH", strings.Join(dirs, ":"))
			}
		}
	}

	switch cmd := opts["command"].(type) {
	case string:
		if strings.TrimSpace(cmd) != "" {
			spec.line = cmd
		}
	case []any:
		for _, item := range cmd {
			if s, ok := item.(string); ok {
				spec.argv = append(spec.argv, s)
			}
		}
	}
	if len(spec.argv) == 0 && spec.line == "" {
		if sh := strings.TrimSpace(opts.str("shell")); sh != "" && sh != "none" {
			spec.argv = append(spec.argv, sh)
			if rawArgs, _ := opts["args"].([]any); len(rawArgs) > 0 {
				for _, item := range rawArgs {
					if s, ok := item.(string); ok {
						spec.argv = append(spec.argv, s)
					}
				}
			}
		}
	}
	if theme := opts.obj("theme"); len(theme) > 0 {
		spec.theme = theme
	}
	spec.initialInput = opts.str("initial_input")
	return spec
}

func (b *Bridge) defaultCWD(machine string) string {
	if machine != "" {
		// For remote machines (--on), hc natively defaults empty cwd to that
		// remote machine's home directory.
		return ""
	}
	if b.home != "" && b.home != "/" {
		return b.home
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
	return b.home
}

func (b *Bridge) spawnTerminal(ctx context.Context, machine string, spec spawnSpec, labels map[string]string) (string, error) {
	addr, _, err := b.spawnTerminalFull(ctx, machine, spec, labels)
	return addr, err
}

func (b *Bridge) spawnTerminalFull(ctx context.Context, machine string, spec spawnSpec, labels map[string]string) (addr, cwd string, err error) {
	// Always pass NoParent and NoNotify for Rex-initiated terminals so closing
	// one pane never cascades to siblings and hc never injects <hc> text into
	// interactive editors or shells. Never set Name from arbitrary Rex labels.
	// For local terminals, never send an empty cwd because launchd-started
	// herdr-core runs with cwd="/" and would spawn shells in "/".
	runCWD := spec.cwd
	if runCWD == "" && machine == "" {
		runCWD = b.defaultCWD("")
	}
	res, err := b.HC.Run(ctx, hc.RunParams{
		On:       machine,
		CWD:      runCWD,
		Argv:     spec.argv,
		Line:     spec.line,
		Env:      spec.env,
		Labels:   labels,
		NoParent: true,
		NoNotify: true,
		Wait:     false,
	})
	if err != nil {
		return "", "", hcError(err)
	}
	return cmp.Or(res.Address, res.ID), res.CWD, nil
}

// fillLayout populates a Rex layout tree starting from an existing terminal
// addr inside winKey, spawning additional terminals with the same session and
// window labels and recording splits in the window's BSP tree.
func (b *Bridge) fillLayout(ctx context.Context, machine, winKey string, baseLabels map[string]string, addr string, n P, fallbackCWD string) ([]string, [][2]string, error) {
	if blk := n.obj("block"); blk != nil {
		if l := strings.TrimSpace(blk.str("label")); l != "" {
			if err := b.HC.SetLabels(ctx, addr, "rex.label="+l); err != nil {
				return nil, nil, hcError(err)
			}
		}
		blockID := b.IDs.Rex("block", addr)
		spec := leafSpawnSpec(n, fallbackCWD, machine)
		if len(spec.theme) > 0 {
			b.mu.Lock()
			b.themes[blockID] = spec.theme
			b.mu.Unlock()
		}
		if spec.initialInput != "" {
			if err := b.writeTerminalInput(ctx, addr, blockID, []byte(spec.initialInput)); err != nil {
				return nil, nil, err
			}
		}
		return []string{blockID}, nil, nil
	}
	sp := n.obj("split")
	ratio := 0.5
	if r, ok := sp["ratio"].(float64); ok && r > 0 && r < 1 {
		ratio = r
	}
	afterSpec := leafSpawnSpec(sp.obj("after"), fallbackCWD, machine)
	other, err := b.spawnTerminal(ctx, machine, afterSpec, baseLabels)
	if err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(winKey)
	ws.Tree, _ = insertSplit(ws.Tree, addr, other, sp.str("direction"), "after", ratio)
	b.markBornLocked("", winKey, other)
	b.mu.Unlock()

	pairs := [][2]string{{addr, other}}
	first, p1, err := b.fillLayout(ctx, machine, winKey, baseLabels, addr, sp.obj("before"), fallbackCWD)
	if err != nil {
		return nil, nil, err
	}
	second, p2, err := b.fillLayout(ctx, machine, winKey, baseLabels, other, sp.obj("after"), fallbackCWD)
	pairs = append(pairs, p1...)
	pairs = append(pairs, p2...)
	return append(first, second...), pairs, err
}

func (b *Bridge) ensureWindowStateLocked(winKey string) *windowState {
	ws := b.wins[winKey]
	if ws == nil {
		ws = &windowState{}
		b.wins[winKey] = ws
	}
	return ws
}

func (b *Bridge) checkBlockInSession(ctx context.Context, sid, blockID string) (string, *World, error) {
	addr, err := b.hcID(blockID, "block")
	if err != nil {
		return "", nil, err
	}
	sk := ""
	if sid != "" {
		if sk, err = b.hcID(sid, "session"); err != nil {
			return "", nil, err
		}
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", nil, err
	}
	if w == nil || w.ByAddr[addr] == nil || (sk != "" && (w.BySess[sk] == nil || w.SessOf[addr] != sk)) {
		if err := b.Refresh(ctx); err != nil {
			return "", nil, err
		}
		w = b.snapshot()
	}
	if sk != "" && (w == nil || w.BySess[sk] == nil) {
		return "", nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	if w == nil || w.ByAddr[addr] == nil {
		return "", nil, rex.NewError(rex.CodeNotFound, "block not found", 404)
	}
	if sk != "" && w.SessOf[addr] != sk {
		return "", nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	return addr, w, nil
}

func (b *Bridge) focusedAddr(ctx context.Context, sid, wid string) (string, error) {
	w, err := b.current(ctx)
	if err != nil {
		return "", err
	}
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return "", err
	}
	s := w.BySess[sk]
	if s == nil {
		return "", rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	var wk string
	if wid != "" {
		if wk, err = b.hcID(wid, "window"); err != nil {
			return "", err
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
		if wid != "" {
			return "", rex.NewError(rex.CodeNotFound, "window is not in the session", 404)
		}
		return "", rex.NewError("conflict", "session has no active window", 409)
	}
	b.mu.Lock()
	ws := b.wins[wk]
	var focused string
	if ws != nil {
		focused = ws.Focused
	}
	b.mu.Unlock()
	if focused != "" && w.ByAddr[focused] != nil && w.WinOf[focused] == wk {
		return focused, nil
	}
	return win.Primary, nil
}

func (b *Bridge) blockOrFocused(ctx context.Context, p P) (*ResolvedBlock, *World, error) {
	if bid := p.str("block_id"); bid != "" {
		addr, w, err := b.checkBlockInSession(ctx, p.str("session_id"), bid)
		if err != nil {
			return nil, nil, err
		}
		return w.ByAddr[addr], w, nil
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, nil, err
	}
	addr, err := b.focusedAddr(ctx, p.str("session_id"), p.str("window_id"))
	if err != nil {
		return nil, nil, err
	}
	blk := w.ByAddr[addr]
	if blk == nil {
		return nil, nil, rex.NewError("conflict", "session has no focused block", 409)
	}
	return blk, w, nil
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

func hCreate(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	type winSpec struct {
		label  string
		layout P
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
			wm := P(m)
			layout := wm.obj("layout")
			if layout == nil {
				layout = P{"block": map[string]any{"flavor": rex.ShellFlavor}}
			}
			if err := checkLayout(layout); err != nil {
				return nil, err
			}
			specs = append(specs, winSpec{
				label:  cmp.Or(wm.str("window_label"), wm.str("label")),
				layout: layout,
			})
		}
	}
	if len(specs) == 0 {
		specs = []winSpec{{layout: P{"block": map[string]any{"flavor": rex.ShellFlavor}}}}
	}

	w, _ := b.current(ctx)
	rawLabel := strings.TrimSpace(p.str("label"))

	var machine, rexSessionVal, customLabel, sessKey string
	var preSpawnAddr, preSpawnWinToken, preSpawnWinKey, preSpawnCWD string
	var preSpawnLabels map[string]string
	reservedKey := ""
	defer func() {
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
		sp0 := leafSpawnSpec(specs[0].layout, b.defaultCWD(machine), machine)
		if sp0.cwd != "" {
			proj := projectName(sp0.cwd, machine == "", b.home, b.git)
			b.mu.Lock()
			if b.world != nil {
				w = b.world
			}
			sessKey, rexSessionVal = choosePathSession(w, b.creatingSess, machine, proj)
			b.creatingSess[sessKey]++
			reservedKey = sessKey
			b.mu.Unlock()
		} else {
			// For remote machines with no explicit cwd, let hc choose the
			// remote user's home directory and derive the session name from it.
			preSpawnWinToken = "w-" + shortToken()
			preSpawnWinKey = machine + "\x00w:" + preSpawnWinToken
			initLabels := map[string]string{
				"rex.creating": "1",
				"rex.window":   preSpawnWinToken,
			}
			if specs[0].label != "" {
				initLabels["rex.window_label"] = specs[0].label
			}
			addr0, retCWD, err := b.spawnTerminalFull(ctx, machine, sp0, initLabels)
			if err != nil {
				return nil, err
			}
			effCWD := retCWD
			if effCWD == "" && machine == "" {
				effCWD = b.defaultCWD("")
			}
			proj := projectName(effCWD, machine == "", b.home, b.git)
			b.mu.Lock()
			if b.world != nil {
				w = b.world
			}
			sessKey, rexSessionVal = choosePathSession(w, b.creatingSess, machine, proj)
			b.creatingSess[sessKey]++
			reservedKey = sessKey
			b.mu.Unlock()
			if err := b.HC.SetLabels(ctx, addr0, "rex.session="+rexSessionVal, "rex.creating="); err != nil {
				_ = b.HC.Kill(ctx, addr0)
				return nil, hcError(err)
			}
			preSpawnAddr = addr0
			preSpawnCWD = cmp.Or(retCWD, sp0.cwd)
			preSpawnLabels = map[string]string{
				"rex.session": rexSessionVal,
				"rex.window":  preSpawnWinToken,
			}
			if specs[0].label != "" {
				preSpawnLabels["rex.window_label"] = specs[0].label
			}
		}
	}
	sid := b.IDs.Rex("session", sessKey)

	initWins := make([]any, 0, len(specs))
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
			if customLabel != "" {
				labels["rex.session_label"] = customLabel
			}
			if spec.label != "" {
				labels["rex.window_label"] = spec.label
			}
			sp0 := leafSpawnSpec(spec.layout, b.defaultCWD(machine), machine)
			var err error
			addr, err = b.spawnTerminal(ctx, machine, sp0, labels)
			if err != nil {
				return nil, err
			}
			cwd = sp0.cwd
		}
		b.mu.Lock()
		ws := b.ensureWindowStateLocked(winKey)
		ws.Tree = &layoutNode{Addr: addr}
		ws.Focused = addr
		if i == 0 {
			b.active[sessKey] = winKey
		}
		b.markBornLocked(sessKey, winKey, addr)
		b.mu.Unlock()

		blocks, _, err := b.fillLayout(ctx, machine, winKey, labels, addr, spec.layout, cwd)
		if err != nil {
			return nil, err
		}
		b.claim(c, sid, blocks)
		rev := b.settle(ctx, sessKey)
		initWins = append(initWins, map[string]any{
			"window_id": b.IDs.Rex("window", winKey),
			"block_ids": blocks,
			"revision":  rev,
		})
	}
	b.scheduleDocSave()
	return map[string]any{
		"session_id":      sid,
		"initial_windows": initWins,
	}, nil
}

func hDestroy(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+p.str("session_id"), 404)
	}
	for _, win := range s.Windows {
		for _, blk := range win.Blocks {
			_ = b.HC.Kill(ctx, blk.Addr)
		}
	}
	b.settle(ctx, sk)
	return map[string]any{}, nil
}

func hSetLabel(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	lbl := p.str("label")
	for _, win := range s.Windows {
		for _, blk := range win.Blocks {
			if err := b.HC.SetLabels(ctx, blk.Addr, "rex.session_label="+lbl); err != nil {
				return nil, hcError(err)
			}
		}
	}
	b.mu.Lock()
	if lbl == "" {
		delete(b.customLabels, sk)
	} else {
		b.customLabels[sk] = lbl
	}
	b.mu.Unlock()
	b.scheduleDocSave()
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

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

func sessionLabelsForNewTerminal(s *ResolvedSession, winLabels map[string]string, winLabel string) map[string]string {
	labels := map[string]string{}
	// Always stamp the exact session identity so new windows/panes/floats join s
	// even if their CWD differs from the session's initial terminal.
	suffix := sessionKeySuffix(s.Key)
	switch {
	case strings.HasPrefix(suffix, "s:"):
		labels["rex.session"] = encodeNamedSessionValue(strings.TrimPrefix(suffix, "s:"))
	case strings.HasPrefix(suffix, "dir:"):
		labels["rex.session"] = suffix
	case strings.HasPrefix(suffix, "hspace:"):
		labels["herdr.space"] = strings.TrimPrefix(suffix, "hspace:")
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

func hNewWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	layout := p.obj("layout")
	if layout == nil {
		layout = P{"block": map[string]any{"flavor": rex.ShellFlavor}}
	}
	if err := checkLayout(layout); err != nil {
		return nil, err
	}
	focus := true
	if f, ok := p["focus"].(bool); ok {
		focus = f
	}
	fallbackCWD := ""
	if len(s.Windows) > 0 && len(s.Windows[0].Blocks) > 0 {
		fallbackCWD = pwdOf(s.Windows[0].Blocks[0].Terminal)
	}
	if fallbackCWD == "" || fallbackCWD == "/" {
		fallbackCWD = cmp.Or(b.defaultCWD(s.Machine), fallbackCWD)
	}
	sp0 := leafSpawnSpec(layout, fallbackCWD, s.Machine)
	winToken := "w-" + shortToken()
	winKey := s.Machine + "\x00w:" + winToken
	labels := sessionLabelsForNewTerminal(s, map[string]string{"rex.window": winToken}, p.str("window_label"))

	addr, err := b.spawnTerminal(ctx, s.Machine, sp0, labels)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(winKey)
	ws.Tree = &layoutNode{Addr: addr}
	ws.Focused = addr
	if focus {
		b.active[sk] = winKey
	}
	b.markBornLocked(sk, winKey, addr)
	b.mu.Unlock()

	blocks, _, err := b.fillLayout(ctx, s.Machine, winKey, labels, addr, layout, sp0.cwd)
	if err != nil {
		return nil, err
	}
	b.claim(c, p.str("session_id"), blocks)
	b.scheduleDocSave()
	return map[string]any{
		"window_id": b.IDs.Rex("window", winKey),
		"block_ids": blocks,
		"revision":  b.settle(ctx, sk),
	}, nil
}

func (b *Bridge) resolveWindowInSession(w *World, sk, wid string) (*ResolvedWindow, error) {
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
		return nil, rex.NewError("not_found", "window not in session", 404)
	}
	return win, nil
}

func hCloseWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.str("window_id"))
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
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

func hSetWindowLabel(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.str("window_id"))
	if err != nil {
		return nil, err
	}
	lbl := p.str("label")
	for _, blk := range win.Blocks {
		if err := b.HC.SetLabels(ctx, blk.Addr, "rex.window_label="+lbl); err != nil {
			return nil, hcError(err)
		}
	}
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

func hFocusWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	wk, err := b.hcID(p.str("window_id"), "window")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || w.BySess[sk] == nil || w.ByWin[wk] == nil || w.ByWin[wk].SessionKey != sk {
		if err := b.Refresh(ctx); err != nil {
			return nil, err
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
		b.emittedActive[sk] = wk
	}
	rev := b.revs[sk]
	b.mu.Unlock()
	if changed {
		b.srv.SessionEvent(p.str("session_id"), "active_window_changed", map[string]any{"window_id": p.str("window_id")})
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return map[string]any{"revision": rev}, nil
}

func hFocusBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	blk, w, err := b.blockOrFocused(ctx, p)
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
		b.emittedActive[sk] = wk
	}
	rev := b.revs[sk]
	b.mu.Unlock()
	if winChanged {
		b.srv.SessionEvent(b.IDs.Rex("session", sk), "active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", wk)})
	}
	if changed {
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return map[string]any{"revision": rev}, nil
}

func hNewSplit(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("anchor_id") != "" && p.str("window_id") != "" {
		return nil, rex.NewError("bad_request", "send anchor_id or window_id, not both", 400)
	}
	if strings.HasPrefix(p.str("anchor_id"), "split:") {
		return nil, rex.NewError(rex.CodeNotSupported, "split anchor is not supported", 400)
	}
	dir := p.str("direction")
	if dir != "horizontal" && dir != "vertical" {
		return nil, rex.NewError("bad_request", `direction must be "horizontal" or "vertical"`, 400)
	}
	side := p.str("side")
	if side != "before" && side != "after" {
		return nil, rex.NewError("bad_request", `side must be "before" or "after"`, 400)
	}
	layout := p.obj("layout")
	if layout == nil {
		return nil, rex.NewError("bad_request", "layout is required", 400)
	}
	if err := checkLayout(layout); err != nil {
		return nil, err
	}
	ratio := 0.5
	if r, ok := p["ratio"].(float64); ok {
		if r <= 0 || r >= 1 {
			return nil, rex.NewError("bad_request", "ratio must be between 0 and 1", 400)
		}
		ratio = r
	}
	anchor, w, err := b.blockOrFocused(ctx, P{
		"block_id":   p.str("anchor_id"),
		"session_id": p.str("session_id"),
		"window_id":  p.str("window_id"),
	})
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
		return nil, rex.NewError("bad_request", "cannot split a floating block", 400)
	}
	b.mu.Unlock()

	// Preserve existing window identity (rex.window, herdr.tab, or root:<primary>)
	// so splitting never tears the new pane into a separate window.
	winLabels := windowLabelsForExisting(win)

	fallbackCWD := pwdOf(anchor.Terminal)
	if fallbackCWD == "" {
		fallbackCWD = b.defaultCWD(anchor.Machine)
	}
	sp0 := leafSpawnSpec(layout, fallbackCWD, anchor.Machine)
	labels := sessionLabelsForNewTerminal(sess, winLabels, firstLabel(win.Blocks, "rex.window_label"))
	newAddr, err := b.spawnTerminal(ctx, anchor.Machine, sp0, labels)
	if err != nil {
		return nil, err
	}
	focus, _ := p["focus"].(bool)
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	ws.Tree, _ = insertSplit(ws.Tree, anchor.Addr, newAddr, dir, side, ratio)
	if focus {
		ws.focusAddrLocked(newAddr)
	}
	b.markBornLocked(sk, wk, newAddr)
	b.mu.Unlock()

	blocks, nestedPairs, err := b.fillLayout(ctx, anchor.Machine, wk, labels, newAddr, layout, sp0.cwd)
	if err != nil {
		return nil, err
	}
	sid := b.IDs.Rex("session", sk)
	b.claim(c, sid, blocks)
	b.scheduleDocSave()
	rev := b.settle(ctx, sk)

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
	return map[string]any{
		"anchor_id": b.IDs.Rex("block", anchor.Addr),
		"block_ids": blocks,
		"split_ids": splitIDs,
		"revision":  rev,
	}, nil
}

// pinWindowSiblings stamps win's explicit window labels onto any unlabeled
// sibling blocks (such as native hc child terminals) before excludeAddr is
// moved or killed, so children stay anchored to win with its original window_id.
func (b *Bridge) pinWindowSiblings(ctx context.Context, win *ResolvedWindow, excludeAddr string) error {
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
	for _, sib := range win.Blocks {
		if sib.Addr == excludeAddr {
			continue
		}
		if sib.Terminal.Labels["rex.window"] != "" || sib.Terminal.Labels["herdr.tab"] != "" {
			continue
		}
		if err := b.HC.SetLabels(ctx, sib.Addr, kvs...); err != nil && !hc.IsNotFound(err) {
			return hcError(err)
		}
	}
	return nil
}

func hBlockClose(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("block_id") != "" && p.str("window_id") != "" {
		return nil, rex.NewError(rex.CodeBadRequest, "send block_id or window_id, not both", 400)
	}
	blk, w, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	sk := w.SessOf[blk.Addr]
	wk := w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	if keepLast, _ := p["keep_last"].(bool); keepLast {
		if win != nil && len(win.Blocks) <= 1 {
			return nil, rex.NewError(rex.CodeConflict, "cannot close last block in window when keep_last is true", 409)
		}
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
	return map[string]any{
		"block_id": b.IDs.Rex("block", blk.Addr),
		"revision": b.settle(ctx, sk),
	}, nil
}

func hSetBlockLabel(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("block_id") == "" {
		return nil, rex.NewError("bad_request", "block_id is required", 400)
	}
	blk, w, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	sk := w.SessOf[blk.Addr]
	lbl := strings.TrimSpace(p.str("label"))
	if err := b.HC.SetLabels(ctx, blk.Addr, "rex.label="+lbl); err != nil {
		return nil, hcError(err)
	}
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

func hZoomBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("block_id") != "" && p.str("window_id") != "" {
		return nil, rex.NewError(rex.CodeBadRequest, "send block_id or window_id, not both", 400)
	}
	blk, w, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	winChanged := p.str("block_id") != "" && b.active[sk] != wk
	if winChanged {
		b.active[sk] = wk
		b.emittedActive[sk] = wk
	}
	var zoomed, changed bool
	if ws.isFloating(blk.Addr) {
		wasZoomed := ws.FloatZoomAddr == blk.Addr
		focusChanged := ws.focusAddrLocked(blk.Addr)
		wantZoom := !wasZoomed
		if z, ok := p["zoom"].(bool); ok {
			wantZoom = z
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
		if z, ok := p["zoom"].(bool); ok {
			wantZoom = z
		}
		if wantZoom {
			ws.ZoomedAddr = blk.Addr
		} else if ws.ZoomedAddr == blk.Addr {
			ws.ZoomedAddr = ""
		}
		zoomed = ws.ZoomedAddr == blk.Addr
		changed = winChanged || focusChanged || (wantZoom != wasZoomed)
	}
	rev := b.revs[sk]
	b.mu.Unlock()
	if winChanged {
		b.srv.SessionEvent(b.IDs.Rex("session", sk), "active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", wk)})
	}
	if changed {
		b.scheduleDocSave()
		rev = b.bump(sk)
	}
	return map[string]any{
		"block_id": b.IDs.Rex("block", blk.Addr),
		"zoomed":   zoomed,
		"revision": rev,
	}, nil
}

func hSwapBlocks(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	a, _, err := b.checkBlockInSession(ctx, sid, p.str("block_id"))
	if err != nil {
		return nil, err
	}
	o, w, err := b.checkBlockInSession(ctx, sid, p.str("other_block_id"))
	if err != nil {
		return nil, err
	}
	wkA, wkO := w.WinOf[a], w.WinOf[o]
	if wkA == "" || wkA != wkO {
		return nil, rex.NewError("bad_request", "blocks must be in the same window", 400)
	}
	sk := w.SessOf[a]
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wkA)
	if ws.isFloating(a) || ws.isFloating(o) {
		b.mu.Unlock()
		return nil, rex.NewError("bad_request", "cannot swap floating blocks", 400)
	}
	ok := swapLeaves(ws.Tree, a, o)
	b.mu.Unlock()
	if !ok {
		return nil, rex.NewError("bad_request", "cannot swap blocks", 400)
	}
	b.scheduleDocSave()
	return map[string]any{"revision": b.bump(sk)}, nil
}

func hResizePane(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	before, _, err := b.checkBlockInSession(ctx, sid, p.str("before_block_id"))
	if err != nil {
		return nil, err
	}
	after, w, err := b.checkBlockInSession(ctx, sid, p.str("after_block_id"))
	if err != nil {
		return nil, err
	}
	ratio := p.num("ratio")
	dir := p.str("direction")
	if before == after || math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 || ratio >= 1 || (dir != "horizontal" && dir != "vertical") {
		return nil, rex.NewError("bad_request", "need two different blocks, direction, and 0 < ratio < 1", 400)
	}
	wk := w.WinOf[before]
	if wk == "" || wk != w.WinOf[after] {
		return nil, rex.NewError("bad_request", "blocks must be in the same window", 400)
	}
	sk := w.SessOf[before]
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	ok := resizeSplit(ws.Tree, dir, before, after, ratio)
	b.mu.Unlock()
	if !ok {
		return nil, rex.NewError("bad_request", "no split between these blocks", 400)
	}
	b.scheduleDocSave()
	return map[string]any{"revision": b.bump(sk)}, nil
}

func hMoveBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	blkAddr, _, err := b.checkBlockInSession(ctx, sid, p.str("block_id"))
	if err != nil {
		return nil, err
	}
	anchorAddr, w, err := b.checkBlockInSession(ctx, sid, p.str("anchor_block_id"))
	if err != nil {
		return nil, err
	}
	if blkAddr == anchorAddr {
		return nil, rex.NewError("bad_request", "cannot move a block onto itself", 400)
	}
	dir := cmp.Or(p.str("direction"), "horizontal")
	if dir != "horizontal" && dir != "vertical" {
		return nil, rex.NewError("bad_request", `direction must be "horizontal" or "vertical"`, 400)
	}
	side := cmp.Or(p.str("side"), "after")
	if side != "before" && side != "after" {
		return nil, rex.NewError("bad_request", `side must be "before" or "after"`, 400)
	}
	ratio := 0.5
	if raw, ok := p["ratio"]; ok && raw != nil {
		r, ok := raw.(float64)
		if !ok || math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 || r >= 1 {
			return nil, rex.NewError("bad_request", "ratio must be between 0 and 1", 400)
		}
		ratio = r
	}
	srcWK, dstWK := w.WinOf[blkAddr], w.WinOf[anchorAddr]
	sk := w.SessOf[blkAddr]
	if srcWK == "" || dstWK == "" || sk == "" || sk != w.SessOf[anchorAddr] {
		return nil, rex.NewError("bad_request", "blocks must be in the same session", 400)
	}

	if srcWK == dstWK {
		b.mu.Lock()
		ws := b.ensureWindowStateLocked(dstWK)
		if ws.isFloating(anchorAddr) {
			b.mu.Unlock()
			return nil, rex.NewError("bad_request", "cannot move a block onto a floating anchor", 400)
		}
		if ws.Tree == nil || !ws.Tree.has(anchorAddr) {
			b.mu.Unlock()
			return nil, rex.NewError("bad_request", "anchor block is not tiled in window", 400)
		}
		var removedSplitID string
		if !ws.isFloating(blkAddr) {
			srcFloating := make(map[string]bool, len(ws.Floats))
			for _, f := range ws.Floats {
				srcFloating[f.PaneID] = true
			}
			removedSplitID = parentSplitID(b.IDs, ws.Tree, srcWK+"/", srcFloating, blkAddr)
		}
		ws.Floats = slices.DeleteFunc(ws.Floats, func(f model.Float) bool { return f.PaneID == blkAddr })
		if ws.ZoomedAddr == blkAddr {
			ws.ZoomedAddr = ""
		}
		if ws.FloatZoomAddr == blkAddr {
			ws.FloatZoomAddr = ""
		}
		nextTree, ok := insertSplit(ws.Tree, anchorAddr, blkAddr, dir, side, ratio)
		if !ok {
			b.mu.Unlock()
			return nil, rex.NewError("bad_request", "cannot move block onto anchor", 400)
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
		out := map[string]any{"revision": b.bump(sk)}
		if createdSplitID != "" {
			out["created_split_id"] = createdSplitID
		}
		if removedSplitID != "" {
			out["removed_split_id"] = removedSplitID
		}
		return out, nil
	}

	b.mu.Lock()
	dstWS := b.ensureWindowStateLocked(dstWK)
	if dstWS.isFloating(anchorAddr) {
		b.mu.Unlock()
		return nil, rex.NewError("bad_request", "cannot move a block onto a floating anchor", 400)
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
		return nil, rex.NewError("not_found", "destination window not found", 404)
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
	dstWS.Floats = slices.DeleteFunc(dstWS.Floats, func(f model.Float) bool { return f.PaneID == blkAddr })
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
	rev := b.settle(ctx, sk)
	out := map[string]any{"revision": rev}
	if createdSplitID != "" {
		out["created_split_id"] = createdSplitID
	}
	if removedSplitID != "" {
		out["removed_split_id"] = removedSplitID
	}
	return out, nil
}

func (b *Bridge) placement(w *World, blk ResolvedBlock) map[string]any {
	bid := b.IDs.Rex("block", blk.Addr)
	m := map[string]any{
		"placement":    "placed",
		"window_id":    b.IDs.Rex("window", w.WinOf[blk.Addr]),
		"block_id":     bid,
		"label":        blk.Label,
		"creator_name": rex.TerminalCreator,
		"flavor":       rex.ShellFlavor,
		"host_id":      b.IDs.HostID,
	}
	if o := b.owner(bid); o != "" {
		m["owner"] = o
	}
	return m
}

func hListBlocks(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	out := []map[string]any{}
	for _, win := range s.Windows {
		for _, blk := range win.Blocks {
			out = append(out, b.placement(w, blk))
		}
	}
	return map[string]any{"blocks": out}, nil
}

func hDescribeBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	addr, w, err := b.checkBlockInSession(ctx, p.str("session_id"), p.str("block_id"))
	if err != nil {
		return nil, err
	}
	blk := w.ByAddr[addr]
	return map[string]any{
		"block": b.placement(w, *blk),
		"api":   b.IDs.CreatorInfo()["api"],
	}, nil
}

// Floating layers (kept in bridge windowState, persisted best-effort to hc doc).

func validBounds(b [4]float64) ([4]float64, bool) {
	for _, v := range b {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return b, false
		}
	}
	if b[0] < 0 || b[1] < 0 || b[2] <= 0 || b[3] <= 0 {
		return b, false
	}
	if b[0]+b[2] > 1+1e-9 || b[1]+b[3] > 1+1e-9 {
		return b, false
	}
	if b[0]+b[2] > 1 {
		b[2] = 1 - b[0]
	}
	if b[1]+b[3] > 1 {
		b[3] = 1 - b[1]
	}
	return b, true
}

func parseBounds(v any) ([4]float64, bool) {
	var b [4]float64
	switch x := v.(type) {
	case []any:
		if len(x) != 4 {
			return b, false
		}
		for i := range 4 {
			f, ok := x[i].(float64)
			if !ok {
				return b, false
			}
			b[i] = f
		}
		return validBounds(b)
	case map[string]any:
		px := P(x)
		b = [4]float64{px.num("x"), px.num("y"), px.num("w"), px.num("h")}
		if b[2] == 0 {
			b[2] = px.num("width")
		}
		if b[3] == 0 {
			b[3] = px.num("height")
		}
		return validBounds(b)
	}
	return b, false
}

func hFloatBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	blk, w, err := b.blockOrFocused(ctx, p)
	if err != nil {
		return nil, err
	}
	bounds := [4]float64{0.15, 0.15, 0.7, 0.7}
	if raw, ok := p["bounds"]; ok && raw != nil {
		var valid bool
		bounds, valid = parseBounds(raw)
		if !valid {
			return nil, rex.NewError("bad_request", "invalid bounds: must be finite within [0, 1]", 400)
		}
	}
	sk, wk := w.SessOf[blk.Addr], w.WinOf[blk.Addr]
	win := w.ByWin[wk]
	lid := "layer:" + uuid.NewString()
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	if ws.isFloating(blk.Addr) {
		b.mu.Unlock()
		return nil, rex.NewError("bad_request", "block is already floating", 400)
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
	ws.Floats = append(ws.Floats, model.Float{LayerID: lid, PaneID: blk.Addr, Bounds: bounds})
	ws.Focused = blk.Addr
	b.mu.Unlock()
	b.scheduleDocSave()
	return map[string]any{"layer_id": lid, "revision": b.bump(sk)}, nil
}

func hNewLayer(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil || len(s.Windows) == 0 {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	win, err := b.resolveWindowInSession(w, sk, p.str("window_id"))
	if err != nil {
		return nil, err
	}
	wk := win.Key
	bounds := [4]float64{0.15, 0.15, 0.7, 0.7}
	if raw, ok := p["bounds"]; ok && raw != nil {
		var valid bool
		bounds, valid = parseBounds(raw)
		if !valid {
			return nil, rex.NewError("bad_request", "invalid bounds: must be finite within [0, 1]", 400)
		}
	}
	layout := p.obj("layout")
	if layout == nil {
		layout = P{"block": map[string]any{"flavor": rex.ShellFlavor}}
	}
	if layout.obj("split") != nil {
		return nil, rex.NewError("bad_request", "floating layer layout must be a single block, not a split", 400)
	}
	if err := checkLayout(layout); err != nil {
		return nil, err
	}
	fallbackCWD := ""
	if len(win.Blocks) > 0 {
		fallbackCWD = pwdOf(win.Blocks[0].Terminal)
	}
	if fallbackCWD == "" {
		fallbackCWD = b.defaultCWD(s.Machine)
	}
	labels := sessionLabelsForNewTerminal(s, windowLabelsForExisting(win), firstLabel(win.Blocks, "rex.window_label"))
	sp0 := leafSpawnSpec(layout, fallbackCWD, s.Machine)
	addr, err := b.spawnTerminal(ctx, s.Machine, sp0, labels)
	if err != nil {
		return nil, err
	}
	lid := "layer:" + uuid.NewString()
	b.mu.Lock()
	ws := b.ensureWindowStateLocked(wk)
	ws.Floats = append(ws.Floats, model.Float{LayerID: lid, PaneID: addr, Bounds: bounds})
	winChanged := false
	if focus, _ := p["focus"].(bool); focus {
		ws.focusAddrLocked(addr)
		if b.active[sk] != wk {
			b.active[sk] = wk
			b.emittedActive[sk] = wk
			winChanged = true
		}
	}
	b.markBornLocked(sk, wk, addr)
	b.mu.Unlock()
	if winChanged {
		b.srv.SessionEvent(p.str("session_id"), "active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", wk)})
	}
	blocks, _, err := b.fillLayout(ctx, s.Machine, wk, labels, addr, layout, sp0.cwd)
	if err != nil {
		return nil, err
	}
	b.claim(c, p.str("session_id"), blocks)
	b.scheduleDocSave()
	return map[string]any{
		"layer_id":  lid,
		"block_ids": blocks,
		"revision":  b.settle(ctx, sk),
	}, nil
}

func (b *Bridge) findLayerLocked(sk, lid string) (wk string, ws *windowState, idx int) {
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

func hResizeLayer(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	bounds, ok := parseBounds(p["bounds"])
	if !ok {
		return nil, rex.NewError("bad_request", "invalid bounds", 400)
	}
	b.mu.Lock()
	_, ws, idx := b.findLayerLocked(sk, p.str("layer_id"))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError("not_found", "layer not found", 404)
	}
	ws.Floats[idx].Bounds = bounds
	b.mu.Unlock()
	b.scheduleDocSave()
	return map[string]any{"revision": b.bump(sk)}, nil
}

func hRestackLayer(raise bool) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		sk, err := b.hcID(p.str("session_id"), "session")
		if err != nil {
			return nil, err
		}
		id, rel := p.str("layer_id"), p.str("relative_layer_id")
		if rel != "" && rel == id {
			return nil, rex.NewError("bad_request", "relative_layer_id is the layer itself", 400)
		}
		b.mu.Lock()
		wk, ws, idx := b.findLayerLocked(sk, id)
		if idx < 0 {
			b.mu.Unlock()
			return nil, rex.NewError("not_found", "layer not found", 404)
		}
		if rel != "" {
			rwk, _, ridx := b.findLayerLocked(sk, rel)
			if ridx < 0 {
				b.mu.Unlock()
				return nil, rex.NewError("not_found", "relative layer not found", 404)
			}
			if rwk != wk {
				b.mu.Unlock()
				return nil, rex.NewError("bad_request", "relative layer is in another window", 400)
			}
		}
		old := ws.Floats
		moved := old[idx]
		rest := make([]model.Float, 0, len(old)-1)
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
		next := make([]model.Float, 0, len(old))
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
		rev := b.revs[sk]
		b.mu.Unlock()
		if same {
			return map[string]any{"revision": rev}, nil
		}
		b.scheduleDocSave()
		return map[string]any{"revision": b.bump(sk)}, nil
	}
}

func hCloseLayer(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	wk, ws, idx := b.findLayerLocked(sk, p.str("layer_id"))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError("not_found", "layer not found", 404)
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
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

func hSetLayerState(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	state := p.str("state")
	if state != "normal" && state != "minimized" {
		return nil, rex.NewError("bad_request", `state must be "normal" or "minimized"`, 400)
	}
	focus, _ := p["focus"].(bool)
	if state == "minimized" && focus {
		return nil, rex.NewError("bad_request", "cannot focus a minimized layer", 400)
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	wk, ws, idx := b.findLayerLocked(sk, p.str("layer_id"))
	if idx < 0 {
		b.mu.Unlock()
		return nil, rex.NewError("not_found", "layer not found", 404)
	}
	win := w.ByWin[wk]
	winChanged := false
	changed := false
	paneAddr := ws.Floats[idx].PaneID
	if state == "minimized" {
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
				b.emittedActive[sk] = wk
				winChanged = true
				changed = true
			}
		}
	}
	rev := b.revs[sk]
	b.mu.Unlock()
	if winChanged {
		b.srv.SessionEvent(p.str("session_id"), "active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", wk)})
	}
	if changed {
		b.scheduleDocSave()
		rev = b.bump(sk)
	}
	return map[string]any{"revision": rev}, nil
}

// Focus navigation & ordering.

func stepIdx(i, d, n int, wrap bool) int {
	if n == 0 {
		return 0
	}
	j := i + d
	if j < 0 || j >= n {
		if !wrap {
			return i
		}
		j = (j%n + n) % n
	}
	return j
}

func hFocusPaneCycle(delta int) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		sk, err := b.hcID(p.str("session_id"), "session")
		if err != nil {
			return nil, err
		}
		w, err := b.current(ctx)
		if err != nil {
			return nil, err
		}
		s := w.BySess[sk]
		if s == nil || len(s.Windows) == 0 {
			return nil, rex.NewError("conflict", "session has no windows", 409)
		}
		b.mu.Lock()
		wk := cmp.Or(b.active[sk], s.Windows[0].Key)
		ws := b.ensureWindowStateLocked(wk)
		order := ws.visibleOrder(w.ByWin[wk])
		cur := slices.Index(order, ws.Focused)
		if cur < 0 {
			cur = 0
		}
		wrap, _ := p["wrap"].(bool)
		next := stepIdx(cur, delta, len(order), wrap)
		changed := false
		if len(order) > 0 && order[next] != ws.Focused {
			changed = ws.focusAddrLocked(order[next])
		}
		rev := b.revs[sk]
		b.mu.Unlock()
		if changed {
			rev = b.bump(sk)
			b.scheduleDocSave()
		}
		return map[string]any{"revision": rev}, nil
	}
}

func hFocusWindowCycle(delta int) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		sk, err := b.hcID(p.str("session_id"), "session")
		if err != nil {
			return nil, err
		}
		w, err := b.current(ctx)
		if err != nil {
			return nil, err
		}
		s := w.BySess[sk]
		if s == nil || len(s.Windows) == 0 {
			return nil, rex.NewError("conflict", "session has no windows", 409)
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
		wrap, _ := p["wrap"].(bool)
		next := stepIdx(cur, delta, len(s.Windows), wrap)
		nextKey := s.Windows[next].Key
		changed := nextKey != ak
		b.active[sk] = nextKey
		if changed {
			b.emittedActive[sk] = nextKey
		}
		rev := b.revs[sk]
		b.mu.Unlock()
		if changed {
			b.srv.SessionEvent(p.str("session_id"), "active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", nextKey)})
			rev = b.bump(sk)
			b.scheduleDocSave()
		}
		return map[string]any{"revision": rev}, nil
	}
}

func hFocusDirection(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	dir := p.str("direction")
	if dir != "left" && dir != "right" && dir != "up" && dir != "down" {
		return nil, rex.NewError("bad_request", `direction must be "left", "right", "up" or "down"`, 400)
	}
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	if s == nil || len(s.Windows) == 0 {
		return nil, rex.NewError("conflict", "session has no windows", 409)
	}
	wrap, _ := p["wrap"].(bool)
	b.mu.Lock()
	wk := cmp.Or(b.active[sk], s.Windows[0].Key)
	ws := b.ensureWindowStateLocked(wk)
	target := ws.neighborInDirection(ws.Focused, dir, wrap)
	changed := false
	if target != "" && target != ws.Focused {
		changed = ws.focusAddrLocked(target)
	}
	rev := b.revs[sk]
	b.mu.Unlock()
	if changed {
		rev = b.bump(sk)
		b.scheduleDocSave()
	}
	return map[string]any{"revision": rev}, nil
}

func reorderList(order []string, id, before string) ([]string, bool) {
	if !slices.Contains(order, id) {
		return order, false
	}
	if before != "" && !slices.Contains(order, before) {
		return order, false
	}
	if id == before {
		return slices.Clone(order), true
	}
	out := make([]string, 0, len(order))
	for _, x := range order {
		if x != id {
			out = append(out, x)
		}
	}
	if before == "" {
		return append(out, id), true
	}
	idx := slices.Index(out, before)
	if idx < 0 {
		return append(out, id), true
	}
	return slices.Insert(out, idx, id), true
}

func hMoveSession(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	before := ""
	if bid := p.str("before_session_id"); bid != "" {
		if before, err = b.hcID(bid, "session"); err != nil {
			return nil, err
		}
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	next, ok := reorderList(sessionKeys(w), sk, before)
	if ok {
		b.wantSessOrd = next
	}
	b.mu.Unlock()
	if !ok {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session", 404)
	}
	_ = b.Refresh(ctx)
	return map[string]any{}, nil
}

func hMoveWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sk, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	win, err := b.resolveWindowInSession(w, sk, p.str("window_id"))
	if err != nil {
		return nil, err
	}
	s := w.BySess[sk]
	wk := win.Key
	before := ""
	if bid := p.str("before_window_id"); bid != "" {
		if before, err = b.hcID(bid, "window"); err != nil {
			return nil, err
		}
	}
	cur := make([]string, len(s.Windows))
	for i, w0 := range s.Windows {
		cur[i] = w0.Key
	}
	next, ok := reorderList(cur, wk, before)
	if !ok {
		return nil, rex.NewError("not_found", "window not in session", 404)
	}
	if slices.Equal(cur, next) {
		b.mu.Lock()
		rev := b.revs[sk]
		b.mu.Unlock()
		return map[string]any{"revision": rev}, nil
	}
	b.mu.Lock()
	b.winOrd[sk] = next
	b.mu.Unlock()
	return map[string]any{"revision": b.settle(ctx, sk)}, nil
}

func hTransferWindow(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	fromSK, err := b.hcID(p.str("session_id"), "session")
	if err != nil {
		return nil, err
	}
	toSK, err := b.hcID(p.str("to_session_id"), "session")
	if err != nil {
		return nil, err
	}
	if fromSK == toSK {
		return nil, rex.NewError(rex.CodeBadRequest, "to_session_id must differ from session_id", 400)
	}
	wk, err := b.hcID(p.str("window_id"), "window")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	win, toSess := w.ByWin[wk], w.BySess[toSK]
	if win == nil || toSess == nil {
		return nil, rex.NewError("not_found", "window or target session not found", 404)
	}
	if win.SessionKey != fromSK {
		return nil, rex.NewError("not_found", "window not in source session", 404)
	}
	if win.Machine != toSess.Machine {
		return nil, rex.NewError("conflict", "cannot transfer window across hc machines", 409)
	}
	beforeWK := ""
	if bid := p.str("before_window_id"); bid != "" {
		if beforeWK, err = b.hcID(bid, "window"); err != nil {
			return nil, err
		}
		if bw := w.ByWin[beforeWK]; bw == nil || bw.SessionKey != toSK {
			return nil, rex.NewError("not_found", "before_window_id not in target session", 404)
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
	for _, blk := range win.Blocks {
		if err := b.HC.SetLabels(ctx, blk.Addr, kvs...); err != nil {
			return nil, hcError(err)
		}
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
		if next, ok := reorderList(cur, wk, beforeWK); ok {
			b.winOrd[toSK] = next
		}
	} else if ord := b.winOrd[toSK]; len(ord) > 0 && !slices.Contains(ord, wk) {
		b.winOrd[toSK] = append(slices.Clone(ord), wk)
	}
	if focus, _ := p["focus"].(bool); focus {
		b.active[toSK] = wk
	}
	b.mu.Unlock()

	done := b.since()
	b.mu.Lock()
	fromBefore := b.revs[fromSK]
	toBefore := b.revs[toSK]
	b.mu.Unlock()
	_ = b.refreshAfter(ctx, done)
	b.mu.Lock()
	fromRev, fromAlive := b.revs[fromSK], b.sigs[fromSK] != ""
	toRev, toAlive := b.revs[toSK], b.sigs[toSK] != ""
	b.mu.Unlock()
	if fromAlive && fromRev == fromBefore {
		fromRev = b.bump(fromSK)
	}
	if toAlive && toRev == toBefore {
		toRev = b.bump(toSK)
	}
	b.scheduleDocSave()
	return map[string]any{
		"revision":    fromRev,
		"to_revision": toRev,
	}, nil
}
