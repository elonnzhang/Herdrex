// Package hc serves Rex's control and data protocols on top of
// herdr-core (hc), deriving a four-level Rex topology (Machine, Session,
// Window, Block) from hc's terminals, labels, launch directories, and
// parent-child trees.
package hc

import (
	"cmp"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// ResolvedBlock is one live hc terminal positioned inside a ResolvedWindow.
type ResolvedBlock struct {
	Terminal hcctl.Terminal
	Addr     string // canonical hc address (e.g. "t1" or "gpu/t8")
	Machine  string // "" for local core, else remote machine name
	Label    string // Rex block label
	Depth    int    // depth below effective window root (0 = root)
	RootAddr string // effective root terminal address
	Kind     backend.Kind
}

// ResolvedWindow groups a root terminal (or rex.window / herdr.tab group) and
// all of its flattened descendants into one Rex Window.
type ResolvedWindow struct {
	Key        string // stable internal key (basis for window_id)
	SessionKey string
	Machine    string
	Label      string
	Primary    string          // address of the primary/root terminal
	Blocks     []ResolvedBlock // root first, then descendants sorted deterministically
}

// ResolvedSession aggregates Windows belonging to the same project / label /
// machine into one Rex Session.
type ResolvedSession struct {
	Key       string // stable internal key (basis for session_id)
	Machine   string // "" for local, else remote machine name
	BaseName  string // unprefixed project/session name
	Label     string // Rex session display label (includes @machine/ in unified mode)
	Windows   []*ResolvedWindow
	HasCustom bool // true when explicitly named via rex.session_label
}

// World is an immutable resolved topology snapshot built from hcctl.ListResult.
type World struct {
	Scope    string // "" unified, "local" local only, or specific machine name
	Machines []hcctl.Machine
	Sessions []*ResolvedSession
	BySess   map[string]*ResolvedSession
	ByWin    map[string]*ResolvedWindow
	ByAddr   map[string]*ResolvedBlock
	WinOf    map[string]string // addr -> windowKey
	SessOf   map[string]string // addr -> sessionKey
}

// Resolve builds the four-level Rex topology from hc terminals and machines.
// viewerSocket reports the control socket of a terminal this backend makes a
// viewer, or "" for one that is a shell.
//
// Scope controls machine filtering:
//   - "": unified mode — local plus all non-temporary remote machines;
//     remote session labels are prefixed with "@<machine>/".
//   - "local": local core terminals only (MachineName() == "").
//   - "<name>": terminals belonging to remote machine "<name>" only.
func Resolve(terminals []hcctl.Terminal, machines []hcctl.Machine, scope string, home string, gc *backend.GitCache, viewerSocket func(hcctl.Terminal) string) *World {
	tempMachines := map[string]bool{}
	for _, m := range machines {
		if m.Temporary {
			tempMachines[m.Name] = true
		}
	}

	// 1. Filter live, in-scope terminals.
	live := make(map[string]hcctl.Terminal, len(terminals))
	liveOrder := make([]string, 0, len(terminals))
	for _, t := range terminals {
		if (t.State != "" && t.State != "live") || t.Labels["rex.creating"] != "" {
			continue
		}
		addr := t.CanonicalAddress()
		if addr == "" {
			continue
		}
		t.Address = addr
		m := t.MachineName()
		if scope == "" {
			if m != "" && tempMachines[m] {
				continue
			}
		} else if scope == "local" {
			if m != "" {
				continue
			}
		} else {
			if m != scope {
				continue
			}
		}
		if _, dup := live[addr]; !dup {
			liveOrder = append(liveOrder, addr)
		}
		live[addr] = t
	}

	// 2. Resolve effective root and parent chain (promoting orphans whose parent
	//    is no longer live or out of scope, and guarding against cycles).
	type lineage struct {
		root  string
		chain []string // addresses from child-of-root down to self
	}
	lineages := make(map[string]lineage, len(live))
	resolveLineage := func(addr string) lineage {
		if l, ok := lineages[addr]; ok {
			return l
		}
		var path []string
		seen := map[string]bool{}
		cur := addr
		for {
			if seen[cur] {
				break
			}
			seen[cur] = true
			path = append(path, cur)
			t := live[cur]
			if t.Parent == "" {
				break
			}
			// Explicit rex.window or herdr.tab breaks parent-derived window attachment
			// when a terminal was created/moved into its own window.
			if t.Labels["rex.window"] != "" || t.Labels["herdr.tab"] != "" {
				break
			}
			p, ok := live[t.Parent]
			if !ok || p.MachineName() != t.MachineName() {
				// Orphan (e.g. --outlive-parent after parent exited): promote cur to root.
				break
			}
			cur = t.Parent
		}
		slices.Reverse(path)
		l := lineage{root: path[0], chain: path[1:]}
		lineages[addr] = l
		return l
	}
	for _, addr := range liveOrder {
		resolveLineage(addr)
	}

	// 3. Group terminals into Windows.
	winByKey := map[string]*ResolvedWindow{}
	winOrder := []string{}
	for _, addr := range liveOrder {
		t := live[addr]
		m := t.MachineName()
		lin := lineages[addr]
		rootT := live[lin.root]

		var winKey string
		switch {
		case t.Labels["rex.window"] != "":
			winKey = windowKeyFromLabel(m, t.Labels["rex.window"])
		case rootT.Labels["rex.window"] != "":
			winKey = windowKeyFromLabel(m, rootT.Labels["rex.window"])
		case t.Labels["herdr.tab"] != "":
			winKey = m + "\x00htab:" + t.Labels["herdr.tab"]
		case rootT.Labels["herdr.tab"] != "":
			winKey = m + "\x00htab:" + rootT.Labels["herdr.tab"]
		default:
			winKey = m + "\x00root:" + lin.root
		}

		w := winByKey[winKey]
		if w == nil {
			w = &ResolvedWindow{
				Key:     winKey,
				Machine: m,
			}
			winByKey[winKey] = w
			winOrder = append(winOrder, winKey)
		}
		kind := backend.KindOf("")
		if viewerSocket != nil && viewerSocket(t) != "" {
			kind = backend.ViewerKind
		}
		lbl := blockDisplayLabel(t, lin.chain, live, kind)
		w.Blocks = append(w.Blocks, ResolvedBlock{
			Terminal: t,
			Addr:     addr,
			Machine:  m,
			Label:    lbl,
			Depth:    len(lin.chain),
			RootAddr: lin.root,
			Kind:     kind,
		})
	}

	// Sort blocks within each window (depth ascending, then numeric local ID,
	// then address) and pick primary terminal + window label.
	for _, key := range winOrder {
		w := winByKey[key]
		slices.SortFunc(w.Blocks, compareBlocks)
		primary := w.Blocks[0].Terminal
		w.Primary = primary.Address
		w.Label = windowDisplayLabel(w.Blocks, primary)
	}

	// 4. Group Windows into Sessions.
	sessByKey := map[string]*ResolvedSession{}
	sessOrder := []string{}
	for _, key := range winOrder {
		w := winByKey[key]
		primary := live[w.Primary]
		m := w.Machine
		mgc := gc // only a local terminal's directory can be looked up here
		if m != "" {
			mgc = nil
		}

		var sessKey, baseName string
		customLabel := firstLabel(w.Blocks, "rex.session_label")
		if s := firstLabel(w.Blocks, "rex.session"); s != "" {
			sessKey, baseName = sessionKeyFromLabel(m, s)
		} else if hs := firstLabel(w.Blocks, "herdr.space"); hs != "" {
			sessKey = m + "\x00hspace:" + hs
			baseName = cmp.Or(backend.ProjectName(primary.CWD, home, mgc), hs)
		} else {
			proj := backend.ProjectName(primary.CWD, home, mgc)
			sessKey = m + "\x00dir:" + proj
			baseName = proj
		}

		w.SessionKey = sessKey
		sess := sessByKey[sessKey]
		if sess == nil {
			display := baseName
			hasCustom := false
			if customLabel != "" {
				display = customLabel
				hasCustom = true
			} else if scope == "" && m != "" {
				display = "@" + m + "/" + baseName
			}
			sess = &ResolvedSession{
				Key:       sessKey,
				Machine:   m,
				BaseName:  baseName,
				Label:     display,
				HasCustom: hasCustom,
			}
			sessByKey[sessKey] = sess
			sessOrder = append(sessOrder, sessKey)
		} else if !sess.HasCustom && customLabel != "" {
			sess.Label = customLabel
			sess.HasCustom = true
		}
		sess.Windows = append(sess.Windows, w)
	}

	slices.SortFunc(sessOrder, func(a, b string) int { return compareSessions(sessByKey[a], sessByKey[b]) })

	world := &World{
		Scope:    scope,
		Machines: slices.Clone(machines),
		Sessions: make([]*ResolvedSession, 0, len(sessOrder)),
		BySess:   sessByKey,
		ByWin:    winByKey,
		ByAddr:   map[string]*ResolvedBlock{},
		WinOf:    map[string]string{},
		SessOf:   map[string]string{},
	}
	for _, sk := range sessOrder {
		s := sessByKey[sk]
		world.Sessions = append(world.Sessions, s)
		for _, w := range s.Windows {
			for i := range w.Blocks {
				blk := &w.Blocks[i]
				world.ByAddr[blk.Addr] = blk
				world.WinOf[blk.Addr] = w.Key
				world.SessOf[blk.Addr] = s.Key
			}
		}
	}
	return world
}

// compareSessions orders sessions: the local machine's first, then remote
// machines' by name, then by name and key.
func compareSessions(sa, sb *ResolvedSession) int {
	if (sa.Machine == "") != (sb.Machine == "") {
		if sa.Machine == "" {
			return -1
		}
		return 1
	}
	return cmp.Or(
		strings.Compare(sa.Machine, sb.Machine),
		strings.Compare(strings.ToLower(sa.BaseName), strings.ToLower(sb.BaseName)),
		strings.Compare(sa.Key, sb.Key),
	)
}

func sessionKeyFromLabel(machine, label string) (sessKey, baseName string) {
	switch {
	case strings.HasPrefix(label, "s:"):
		name := strings.TrimPrefix(label, "s:")
		return machine + "\x00s:" + name, name
	case strings.HasPrefix(label, "dir:"):
		return machine + "\x00" + label, strings.TrimPrefix(label, "dir:")
	case strings.HasPrefix(label, "hspace:"):
		return machine + "\x00" + label, strings.TrimPrefix(label, "hspace:")
	default:
		return machine + "\x00s:" + label, label
	}
}

func windowKeyFromLabel(machine, label string) string {
	if strings.HasPrefix(label, "root:") {
		return machine + "\x00" + label
	}
	return machine + "\x00w:" + label
}

func firstLabel(blocks []ResolvedBlock, key string) string {
	for _, b := range blocks {
		if v := b.Terminal.Labels[key]; v != "" {
			return v
		}
	}
	return ""
}

func shortTermLabel(t hcctl.Terminal) string {
	if t.Name != "" {
		return t.Name
	}
	if t.Title != "" {
		return t.Title
	}
	if cmd := foregroundOrCmd(t); cmd != "" {
		return cmd
	}
	return t.LocalID()
}

func blockDisplayLabel(t hcctl.Terminal, chain []string, live map[string]hcctl.Terminal, kind backend.Kind) string {
	if custom := t.Labels["rex.label"]; custom != "" {
		return custom
	}
	if l := kind.Label; l != "" {
		return l
	}
	if len(chain) >= 2 {
		parts := make([]string, 0, len(chain))
		for _, a := range chain {
			if node, ok := live[a]; ok {
				parts = append(parts, shortTermLabel(node))
			} else {
				parts = append(parts, a)
			}
		}
		return strings.Join(parts, " > ")
	}
	return shortTermLabel(t)
}

func windowDisplayLabel(blocks []ResolvedBlock, primary hcctl.Terminal) string {
	if custom := firstLabel(blocks, "rex.window_label"); custom != "" {
		return custom
	}
	if primary.Name != "" {
		return primary.Name
	}
	if primary.Title != "" {
		return primary.Title
	}
	if cmd := foregroundOrCmd(primary); cmd != "" {
		return cmd
	}
	return primary.LocalID()
}

func foregroundOrCmd(t hcctl.Terminal) string {
	if t.Foreground != nil && t.Foreground.Name != "" {
		return t.Foreground.Name
	}
	if t.Template != "" {
		return t.Template
	}
	if len(t.Argv) > 0 && t.Argv[0] != "" {
		return filepath.Base(t.Argv[0])
	}
	return ""
}

func compareBlocks(a, b ResolvedBlock) int {
	if c := cmp.Compare(a.Depth, b.Depth); c != 0 {
		return c
	}
	na, oka := parseTermNum(a.Terminal.LocalID())
	nb, okb := parseTermNum(b.Terminal.LocalID())
	if oka && okb && na != nb {
		return cmp.Compare(na, nb)
	}
	return strings.Compare(a.Addr, b.Addr)
}

func parseTermNum(id string) (int, bool) {
	if !strings.HasPrefix(id, "t") || len(id) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(id[1:])
	return n, err == nil
}

// modelLocked converts the world, with what herdrex keeps of each window, to
// the Rex model. b.mu must be held.
func (b *Backend) modelLocked() *backend.Model {
	w := b.world
	if w == nil {
		return backend.NewModel(nil)
	}
	sessions := make([]backend.ModelSession, 0, len(w.Sessions))
	for _, s := range w.Sessions {
		ms := b.sessionViewLocked(s)
		for i, win := range s.Windows {
			mw := &ms.Windows[i]
			mw.Blocks = slices.Grow(mw.Blocks, len(win.Blocks))
			for _, blk := range win.Blocks {
				mw.Blocks = append(mw.Blocks, b.modelBlockLocked(blk))
			}
		}
		sessions = append(sessions, ms)
	}
	return backend.NewModel(sessions)
}

// View and Bump only need one session's windows. Look it up again under
// b.mu in case a refresh replaced the world since the request began.
func (b *Backend) viewModelLocked(sk string) *backend.Model {
	if b.world == nil || b.world.BySess[sk] == nil {
		return backend.NewModel(nil)
	}
	s := b.sessionViewLocked(b.world.BySess[sk])
	return backend.NewModel([]backend.ModelSession{s})
}

// sessionViewLocked builds the windows shared by a view and a full refresh.
// Only the full model needs terminal state such as processes and status.
func (b *Backend) sessionViewLocked(s *ResolvedSession) backend.ModelSession {
	w := b.world
	ms := backend.ModelSession{ID: b.IDs.Rex("session", s.Key), Label: s.Label}
	ms.Windows = slices.Grow(ms.Windows, len(s.Windows))
	for _, win := range s.Windows {
		ws := b.wins[win.Key]
		if ws == nil {
			ws = &windowState{}
			ws.reconcile(win)
			b.wins[win.Key] = ws
		}
		mw := backend.ModelWindow{View: ws.buildWindow(b.IDs, win)}
		focus := ws.Focused
		if w.ByAddr[focus] == nil || w.WinOf[focus] != win.Key {
			focus = win.Primary
		}
		mw.Focus = b.IDs.Rex("block", focus)
		ms.Windows = append(ms.Windows, mw)
	}
	if ak := b.active[s.Key]; ak != "" && w.ByWin[ak] != nil && w.ByWin[ak].SessionKey == s.Key {
		ms.ActiveWindow = b.IDs.Rex("window", ak)
	} else if len(ms.Windows) > 0 {
		ms.ActiveWindow = ms.Windows[0].ID()
	}
	return ms
}

// modelBlockLocked is a terminal's state as Rex reports it. Its directory
// names the machine the terminal runs on. b.mu must be held.
func (b *Backend) modelBlockLocked(blk ResolvedBlock) backend.ModelBlock {
	t := blk.Terminal
	mb := backend.ModelBlock{
		ID:    b.IDs.Rex("block", blk.Addr),
		Label: blk.Label,
		Title: t.Title,
		Kind:  blk.Kind,
	}
	if blk.Kind.Creator == rex.ViewerCreator {
		// A viewer shows its file as the title, and has no directory or
		// process for Rex to follow.
		return mb
	}
	fg, ancestors := b.foreground(t)
	mb.Foreground, mb.Ancestors = fg, ancestors
	mb.Status = b.statusRecordLocked(t)
	if d := pwdOf(t); d != "" {
		mb.Pwd = b.pwdURL(t.MachineName(), d)
	}
	return mb
}
