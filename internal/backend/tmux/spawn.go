package tmux

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

type spawnSpec struct {
	cwd          string
	argv         []string
	line         string
	env          map[string]string
	theme        map[string]any
	size         *backend.Size
	initialInput string
	viewer       bool // a herdrex view process, which gets no Rex env or ids
}

const defaultRemotePATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func cleanOptionVal(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s))
}

func (b *Backend) leafSpawnSpec(ctx context.Context, n backend.P, fallbackCWD string) spawnSpec {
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
				if b.Files != nil {
					base = cmp.Or(b.RemotePATH, defaultRemotePATH)
				} else {
					base = os.Getenv("PATH")
				}
			}
			if base != "" {
				putEnv("PATH", strings.Join(dirs, ":")+":"+base)
			} else {
				putEnv("PATH", strings.Join(dirs, ":"))
			}
		}
	}

	var extraArgs []string
	if rawArgs, _ := opts["args"].([]any); len(rawArgs) > 0 {
		for _, item := range rawArgs {
			if s, ok := item.(string); ok {
				extraArgs = append(extraArgs, s)
			}
		}
	}
	switch cmd := opts["command"].(type) {
	case string:
		if strings.TrimSpace(cmd) != "" {
			if len(extraArgs) > 0 {
				spec.argv = append([]string{cmd}, extraArgs...)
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

// defaultCWD is where a pane starts when nothing says otherwise: never "/".
func (b *Backend) defaultCWD() string {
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

// sanitizeTmuxSessionName makes a name tmux keeps as it is: tmux turns ":" and
// "." into "_".
func sanitizeTmuxSessionName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Map(func(r rune) rune {
		if r == ':' || r == '.' || r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, s)
	if s == "" || strings.HasPrefix(s, "-") { // a name tmux would read as a flag
		return "session" + s
	}
	return s
}

// splitPercent is the share the new pane takes when it goes on side of a
// space that Rex divides at ratio, the fraction of the before part.
func splitPercent(ratio float64, side string) int {
	pct := int(math.Round((1 - ratio) * 100))
	if side == "before" {
		pct = int(math.Round(ratio * 100))
	}
	return min(max(pct, 5), 95)
}

func spawnParams(spec spawnSpec) tmuxctl.SpawnParams {
	p := tmuxctl.SpawnParams{CWD: spec.cwd, Env: spec.env, Argv: spec.argv, Line: spec.line}
	if spec.size != nil {
		p.Width = int(spec.size.Cols)
		p.Height = int(spec.size.Rows)
	}
	return p
}

func (b *Backend) rexEnvEnabled() bool { return len(b.Listeners) > 0 }

func (b *Backend) rexServer() string {
	if b.Files != nil {
		return backend.RemoteRexServer(b.Listeners)
	}
	return backend.LocalRexServer(b.Listeners)
}

func (b *Backend) spawnSession(ctx context.Context, np tmuxctl.SpawnParams, viewer bool) (tmuxctl.SpawnResult, error) {
	if !b.rexEnvEnabled() || viewer {
		return b.D.NewSession(ctx, np)
	}
	preSID := b.IDs.NewRex("session")
	preBID := b.IDs.NewRex("block")
	origEnv := np.Env
	np.Env = backend.InjectRexEnv(np.Env, backend.RexEnv{
		Server:    b.rexServer(),
		SessionID: preSID,
		BlockID:   preBID,
	})
	b.transferMu.Lock()
	res, err := b.D.NewSession(ctx, np)
	if err == nil {
		b.IDs.Bind("session", res.SessionID, preSID)
		b.IDs.Bind("block", res.PaneID, preBID)
		b.noteBinding("session", res.SessionID, preSID)
		b.noteBinding("block", res.PaneID, preBID)
	}
	b.transferMu.Unlock()
	if err != nil {
		return res, err
	}
	b.clearRexSessionEnv(ctx, res.SessionID, origEnv)
	b.setRexOption(ctx, "session", res.SessionID, "@rex_session_id", preSID)
	b.setRexOption(ctx, "pane", res.PaneID, "@rex_block_id", preBID)
	return res, nil
}

// rexEnvKeys are the variables InjectRexEnv adds.
var rexEnvKeys = []string{"REX_SERVER", "REX_SESSION", "REX_BLOCK"}

// clearRexSessionEnv removes the Rex variables InjectRexEnv added for the
// session's first pane from the tmux session environment. new-session stores
// -e values in the session environment, which every later window, split and
// viewer in the session would inherit. Variables the caller set explicitly in
// origEnv stay.
func (b *Backend) clearRexSessionEnv(ctx context.Context, sessionID string, origEnv map[string]string) {
	var keys []string
	for _, k := range rexEnvKeys {
		if _, ok := origEnv[k]; !ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := b.D.UnsetEnvironment(cctx, sessionID, keys...); err != nil {
		log.Printf("tmux: clear Rex env on session %s: %v", sessionID, err)
	}
}

func (b *Backend) spawnWindow(ctx context.Context, sessionID string, np tmuxctl.SpawnParams, viewer bool) (tmuxctl.SpawnResult, error) {
	if !b.rexEnvEnabled() || sessionID == "" || viewer {
		return b.D.NewWindow(ctx, np)
	}
	preBID := b.IDs.NewRex("block")
	np.Env = backend.InjectRexEnv(np.Env, backend.RexEnv{
		Server:    b.rexServer(),
		SessionID: sessionID,
		BlockID:   preBID,
	})
	b.transferMu.Lock()
	res, err := b.D.NewWindow(ctx, np)
	if err == nil {
		b.IDs.Bind("block", res.PaneID, preBID)
		b.noteBinding("block", res.PaneID, preBID)
	}
	b.transferMu.Unlock()
	if err != nil {
		return res, err
	}
	b.setRexOption(ctx, "pane", res.PaneID, "@rex_block_id", preBID)
	return res, nil
}

func (b *Backend) spawnSplit(ctx context.Context, sessionID string, np tmuxctl.SpawnParams, viewer bool) (tmuxctl.SpawnResult, error) {
	if !b.rexEnvEnabled() || sessionID == "" || viewer {
		return b.D.SplitWindow(ctx, np)
	}
	preBID := b.IDs.NewRex("block")
	np.Env = backend.InjectRexEnv(np.Env, backend.RexEnv{
		Server:    b.rexServer(),
		SessionID: sessionID,
		BlockID:   preBID,
	})
	b.transferMu.Lock()
	res, err := b.D.SplitWindow(ctx, np)
	if err == nil {
		b.IDs.Bind("block", res.PaneID, preBID)
		b.noteBinding("block", res.PaneID, preBID)
	}
	b.transferMu.Unlock()
	if err != nil {
		return res, err
	}
	b.setRexOption(ctx, "pane", res.PaneID, "@rex_block_id", preBID)
	return res, nil
}

// setRexOption persists a bound Rex id on the tmux server so a restarted
// bridge takes it up again.
func (b *Backend) setRexOption(ctx context.Context, scope, target, name, value string) {
	if err := b.D.SetOption(ctx, scope, target, name, value); err != nil {
		log.Printf("tmux: set %s on %s %s: %v", name, scope, target, err)
	}
}

// fillLayout populates a Rex layout from the pane addr, which takes the first
// block, splitting off the others. It returns the Rex ids of the blocks in
// layout order, the pairs of panes each split separates, and the spawn specs
// it made for the panes it split off; on an error, those it made so far, so
// that the caller can undo them: the second pane of each pair is one it split
// off. Every spec a failed fill made has its viewer items manifest removed
// before it returns.
func (b *Backend) fillLayout(ctx context.Context, c *server.Client, sessionID, addr string, n backend.P, fallbackCWD string) (blocks []string, pairs [][2]string, specs []spawnSpec, err error) {
	defer func() {
		if err != nil {
			for _, spec := range specs {
				b.removeOpenItems(spec)
			}
		}
	}()
	if blk := n.Obj("block"); blk != nil {
		blockID := b.IDs.Rex("block", addr)
		if l := cleanOptionVal(blk.Str("label")); l != "" {
			if err := b.D.SetOption(ctx, "pane", addr, "@rex_label", l); err != nil {
				return nil, nil, nil, tmuxError(err)
			}
		}
		// A viewer block already got its command from the spawn spec that
		// started the pane; asking for a spec again would pick a new control
		// socket and write an orphan items manifest beside it.
		var spec spawnSpec
		if blk.Str("flavor") != rex.ViewerFlavor {
			spec = b.leafSpawnSpec(ctx, n, fallbackCWD)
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
			if err := b.writeTerminalInput(ctx, addr, []byte(spec.initialInput)); err != nil {
				return []string{blockID}, nil, nil, err
			}
		}
		return []string{blockID}, nil, nil, nil
	}
	sp := n.Obj("split")
	ratio := 0.5
	if r, ok := sp["ratio"].(float64); ok && r > 0 && r < 1 {
		ratio = r
	}
	spec := b.leafSpawnSpec(ctx, sp.Obj("after"), fallbackCWD)
	p := spawnParams(spec)
	p.TargetPane = addr
	p.Horizontal = sp.Str("direction") == "horizontal"
	p.Percent = splitPercent(ratio, "after")
	res, err := b.spawnSplit(ctx, sessionID, p, spec.viewer)
	if err != nil {
		return nil, nil, []spawnSpec{spec}, tmuxError(err)
	}
	pairs = [][2]string{{addr, res.PaneID}}
	specs = []spawnSpec{spec}
	first, p1, s1, ferr := b.fillLayout(ctx, c, sessionID, addr, sp.Obj("before"), fallbackCWD)
	if ferr != nil {
		return first, append(pairs, p1...), append(specs, s1...), ferr
	}
	second, p2, s2, serr := b.fillLayout(ctx, c, sessionID, res.PaneID, sp.Obj("after"), fallbackCWD)
	pairs = append(pairs, p1...)
	pairs = append(pairs, p2...)
	specs = append(specs, s1...)
	specs = append(specs, s2...)
	return append(first, second...), pairs, specs, serr
}
