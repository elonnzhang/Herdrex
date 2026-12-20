package tmux

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/programstatus"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

type procState struct {
	gen   int
	pid   int
	name  string
	argv0 string
}

// statusState is the last OSC 7501 report of a pane's program, when it
// came, and the foreground process then, as native Rex records them.
type statusState struct {
	report programstatus.Report
	at     time.Time
	owner  *statusOwner
}

type statusOwner struct {
	pid  int
	name string
}

func sessionKeys(w *World) []string {
	if w == nil {
		return nil
	}
	out := make([]string, len(w.Sessions))
	for i, s := range w.Sessions {
		out[i] = s.Key
	}
	return out
}

func (b *Backend) seedInitialBlockStateLocked(w *World) {
	for _, s := range w.Sessions {
		if ak := b.active[s.Key]; ak != "" {
			b.emittedActive[s.Key] = ak
		} else if len(s.Windows) > 0 {
			b.emittedActive[s.Key] = s.Windows[0].Key
		}
	}
	for addr, blk := range w.ByAddr {
		block := b.IDs.Rex("block", addr)
		b.procs[block] = procState{gen: 1, pid: blk.Pane.PID, name: blk.Pane.CurrentCommand}
	}
}

func (b *Backend) emitDiffs(ctx context.Context, prev, cur *World, created, changed, destroyed []string) {
	if prev == nil {
		return
	}
	for _, s := range cur.Sessions {
		if !slices.Contains(created, s.Key) {
			continue
		}
		b.mu.Lock()
		if ak := b.active[s.Key]; ak != "" {
			b.emittedActive[s.Key] = ak
		} else if len(s.Windows) > 0 {
			b.emittedActive[s.Key] = s.Windows[0].Key
		}
		b.mu.Unlock()
		sid := b.IDs.Rex("session", s.Key)
		if b.Srv != nil {
			backend.EmitSessionCreated(b.Srv, sid, s.Label)
		}
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				for _, e := range b.createdEvents(cur, blk.Addr) {
					b.sessionEvent(sid, e)
				}
			}
		}
		b.viewChanged(s.Key)
	}

	for _, sk := range destroyed {
		sid := b.IDs.Rex("session", sk)
		if ps := prev.BySess[sk]; ps != nil {
			for _, win := range ps.Windows {
				for _, blk := range win.Blocks {
					block := b.IDs.Rex("block", blk.Addr)
					if cur.ByAddr[blk.Addr] == nil {
						b.blockEvent(sid, block, backend.ChildExited{ExitCode: 0})
					}
					b.sessionEvent(sid, backend.BlockClosed{BlockID: block})
				}
			}
		}
		if b.Srv != nil {
			backend.EmitSessionDestroyed(b.Srv, sid)
		}
	}

	b.emitSessionMoves(cur)
	b.emitBlockDiffs(prev, cur)

	for _, sk := range changed {
		b.emitSessionDiff(ctx, prev, cur, sk)
	}
}

func (b *Backend) emitSessionDiff(_ context.Context, prev, cur *World, sk string) {
	ps, cs := prev.BySess[sk], cur.BySess[sk]
	if ps == nil || cs == nil {
		return
	}
	sid := b.IDs.Rex("session", sk)
	var pre, post []backend.SessionEventPayload

	oldBlocks := map[string]string{} // addr -> winKey
	for _, w := range ps.Windows {
		for _, blk := range w.Blocks {
			oldBlocks[blk.Addr] = w.Key
		}
	}
	curBlocks := map[string]string{}
	for _, w := range cs.Windows {
		for _, blk := range w.Blocks {
			curBlocks[blk.Addr] = w.Key
			if _, ok := oldBlocks[blk.Addr]; !ok {
				pre = append(pre, b.createdEvents(cur, blk.Addr)...)
			}
		}
	}

	oldWins := map[string]*ResolvedWindow{}
	for _, w := range ps.Windows {
		oldWins[w.Key] = w
	}
	curWins := map[string]*ResolvedWindow{}
	for _, w := range cs.Windows {
		curWins[w.Key] = w
		wid := b.IDs.Rex("window", w.Key)
		if ow, ok := oldWins[w.Key]; !ok {
			pre = append(pre, backend.WindowCreated{WindowID: wid, Label: w.Label})
		} else if ow.Label != w.Label {
			pre = append(pre, backend.WindowLabelChanged{WindowID: wid, Label: w.Label})
		}
	}
	if ps.Label != cs.Label {
		pre = append(pre, backend.SessionLabelChanged{Label: cs.Label})
	}

	for addr, wk := range oldBlocks {
		if _, ok := curBlocks[addr]; ok {
			continue
		}
		blkID := b.IDs.Rex("block", addr)
		if cur.ByAddr[addr] == nil {
			pre = append(pre, backend.BlockEventOf(blkID, backend.ChildExited{ExitCode: 0}))
		}
		ev := backend.BlockClosed{BlockID: blkID}
		if _, open := curWins[wk]; open {
			pre = append(pre, ev)
		} else {
			post = append(post, ev)
		}
	}

	for wk := range oldWins {
		if _, ok := curWins[wk]; !ok {
			pre = append(pre, backend.WindowClosed{WindowID: b.IDs.Rex("window", wk)})
		}
	}

	b.mu.Lock()
	curActive := b.active[sk]
	if curActive == "" && len(cs.Windows) > 0 {
		curActive = cs.Windows[0].Key
	}
	activeChanged := curActive != "" && curWins[curActive] != nil && b.emittedActive[sk] != curActive
	if activeChanged {
		b.emittedActive[sk] = curActive
	}
	b.mu.Unlock()
	if activeChanged {
		pre = append(pre, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", curActive)})
	}

	for _, e := range pre {
		b.sessionEvent(sid, e)
	}
	b.viewChanged(sk)
	for _, e := range post {
		b.sessionEvent(sid, e)
	}
}

func (b *Backend) createdEvents(cur *World, addr string) []backend.SessionEventPayload {
	block := b.IDs.Rex("block", addr)
	out := []backend.SessionEventPayload{backend.BlockCreated{BlockID: block}}

	var fg *backend.Child
	var proc tmuxctl.Foreground
	var title, dir string
	b.mu.Lock()
	if cur != nil {
		if blk := cur.ByAddr[addr]; blk != nil {
			proc = b.foregroundOf(addr, blk.Pane)
			title, dir = blk.Pane.Title, blk.Pane.CurrentPath
			fg = b.foreground(proc, dir)
		}
	}
	gen := b.procs[block].gen
	if gen == 0 {
		gen = 1
		b.procs[block] = procState{gen: gen, pid: proc.PID, name: proc.Name, argv0: proc.Argv0}
	}
	st, hasStatus := b.statuses[addr]
	b.mu.Unlock()
	// A block that comes from another session has its generation already;
	// the session it comes to hears of its process all the same.
	out = append(out, backend.BlockEventOf(block, backend.ProcessChanged{Generation: int64(gen), Foreground: fg}))
	if title != "" {
		out = append(out, backend.BlockEventOf(block, backend.TitleChanged{Title: title}))
	}
	if dir != "" {
		out = append(out, backend.BlockEventOf(block, backend.PwdChanged{Pwd: b.pwdURL(dir)}))
	}
	if hasStatus {
		out = append(out, backend.BlockEventOf(block, statusChanged(st)))
	}
	return out
}

// statusChanged is the program_status_changed event for a report.
func statusChanged(s statusState) backend.ProgramStatusChanged {
	return backend.ProgramStatusChanged{ID: "", Record: statusRecordOf(s), Reason: "report"}
}

func (b *Backend) emitSessionMoves(cur *World) {
	keys := sessionKeys(cur)
	b.mu.Lock()
	old := b.emitted
	b.emitted = keys
	b.mu.Unlock()
	if len(old) == 0 {
		return
	}
	pos := make(map[string]int, len(old))
	for i, sk := range old {
		pos[sk] = i
	}
	var seq []string
	for _, sk := range keys {
		if _, ok := pos[sk]; ok {
			seq = append(seq, sk)
		}
	}
	keep := longestRising(seq, pos)
	for i, sk := range slices.Backward(seq) {
		if keep[sk] {
			continue
		}
		var before string
		if i+1 < len(seq) {
			before = b.IDs.Rex("session", seq[i+1])
		}
		if b.Srv != nil {
			backend.EmitSessionMoved(b.Srv, b.IDs.Rex("session", sk), before)
		}
	}
}

func longestRising(seq []string, pos map[string]int) map[string]bool {
	n := len(seq)
	length, prev := make([]int, n), make([]int, n)
	best := -1
	for i := range seq {
		length[i], prev[i] = 1, -1
		for j := range i {
			if pos[seq[j]] < pos[seq[i]] && length[j]+1 > length[i] {
				length[i], prev[i] = length[j]+1, j
			}
		}
		if best < 0 || length[i] > length[best] {
			best = i
		}
	}
	keep := map[string]bool{}
	for i := best; i >= 0; i = prev[i] {
		keep[seq[i]] = true
	}
	return keep
}

func (b *Backend) emitBlockDiffs(prev, cur *World) {
	for addr, cb := range cur.ByAddr {
		ob, ok := prev.ByAddr[addr]
		if !ok {
			continue
		}
		sk := cur.SessOf[addr]
		sid := b.IDs.Rex("session", sk)
		block := b.IDs.Rex("block", addr)
		op, cp := ob.Pane, cb.Pane

		if op.Title != cp.Title {
			b.blockEvent(sid, block, backend.TitleChanged{Title: cp.Title})
		}
		if op.CurrentPath != cp.CurrentPath && cp.CurrentPath != "" {
			b.blockEvent(sid, block, backend.PwdChanged{Pwd: b.pwdURL(cp.CurrentPath)})
		}
		if op.CurrentCommand != cp.CurrentCommand || op.PID != cp.PID {
			b.emitProcessChanged(sid, block, addr, cp)
		}
		if op.Width != cp.Width || op.Height != cp.Height {
			size := b.cellSize(block)
			size.Cols, size.Rows = uint16(cp.Width), uint16(cp.Height)
			b.sizeChanged(sid, block, size, b.Owner(block))
		}
	}
}

// emitProcessChanged sends process_changed when the pane's foreground
// process differs from the one last reported for the block.
func (b *Backend) emitProcessChanged(sid, block, addr string, pane tmuxctl.Pane) {
	b.mu.Lock()
	fg := b.foregroundOf(addr, pane)
	last, seen := b.procs[block]
	if seen && last.pid == fg.PID && last.name == fg.Name && last.argv0 == fg.Argv0 {
		b.mu.Unlock()
		return
	}
	gen := last.gen + 1
	b.procs[block] = procState{gen: gen, pid: fg.PID, name: fg.Name, argv0: fg.Argv0}
	b.mu.Unlock()
	b.blockEvent(sid, block, backend.ProcessChanged{Generation: int64(gen), Foreground: b.foreground(fg, pane.CurrentPath)})
}

// localUID is the user the panes' programs run as, as far as this process
// knows: its own when tmux runs here, 0 when tmux runs on another machine,
// whose users this one does not know.
func (b *Backend) localUID() int {
	if b.Files == nil {
		return os.Getuid()
	}
	return 0
}

func (b *Backend) forgetClosed(prev, cur *World, destroyed []string) {
	if prev == nil {
		return
	}
	var deadBlocks []string
	var deadAddrs []string
	var movedAddrs []string
	b.mu.Lock()
	for addr := range prev.ByAddr {
		if cur.ByAddr[addr] != nil {
			if prev.SessOf[addr] != "" && cur.SessOf[addr] != "" && prev.SessOf[addr] != cur.SessOf[addr] {
				movedAddrs = append(movedAddrs, addr)
			}
			continue
		}
		block := b.IDs.Rex("block", addr)
		deadBlocks = append(deadBlocks, block)
		deadAddrs = append(deadAddrs, addr)
		delete(b.procs, block)
		delete(b.themes, block)
		delete(b.sizes, block)
		delete(b.statuses, addr)
		delete(b.foregrounds, addr)
	}
	for _, sk := range destroyed {
		delete(b.revs, sk)
		delete(b.emittedActive, sk)
	}
	b.mu.Unlock()
	for _, addr := range movedAddrs {
		b.evictMonitor(addr)
	}
	for _, addr := range deadAddrs {
		b.notifyPane(addr, notice{kind: noticeClosed})
	}
	for _, block := range deadBlocks {
		b.ForgetBlock(block)
	}
}

func statusAttention(s string) string {
	switch s {
	case "blocked":
		return "needs attention"
	case "done":
		return "finished"
	}
	return ""
}

// statusRecordOf is the program_status root record of a report, with the
// fields native Rex sets: effective_app is app, as a root record has no
// parent to take one from.
func statusRecordOf(s statusState) backend.TerminalProgramStatusResultRecord {
	r := s.report
	rec := backend.TerminalProgramStatusResultRecord{
		State:     string(r.State),
		UpdatedAt: s.at.UTC().Format(time.RFC3339Nano),
		App:       backend.Optional(r.App),
		Title:     backend.Optional(r.Title),
		Msg:       backend.Optional(r.Message),
	}
	if r.Kind != programstatus.KindNone {
		rec.Kind = new(string(r.Kind))
	}
	rec.EffectiveApp = rec.App
	if s.owner != nil {
		rec.Owner = &backend.TerminalProgramStatusResultRecordOwner{PID: int64(s.owner.pid), Name: s.owner.name}
	}
	return rec
}

// paneStatus takes what a program in a pane wrote with OSC 7501: a report,
// which replaces the pane's record and is sent on even when it changes
// nothing, as Rex does; state=clear, which removes the record; or a query,
// which the monitor answers.
func (b *Backend) paneStatus(addr, payload string) {
	r, ok := programstatus.Parse(payload)
	if !ok {
		return
	}
	b.mu.Lock()
	w := b.world
	_, had := b.statuses[addr]
	if r.State == programstatus.StateClear {
		delete(b.statuses, addr)
	} else {
		var owner *statusOwner
		if fg, ok := b.foregrounds[addr]; ok {
			owner = &statusOwner{pid: fg.PID, name: fg.Name}
		} else if w != nil && w.ByAddr[addr] != nil && w.ByAddr[addr].Pane.PID > 0 {
			owner = &statusOwner{pid: w.ByAddr[addr].Pane.PID, name: w.ByAddr[addr].Pane.CurrentCommand}
		}
		b.statuses[addr] = statusState{report: r, at: time.Now(), owner: owner}
	}
	cur := b.statuses[addr]
	notify := b.Notify
	b.mu.Unlock()
	if w == nil || w.ByAddr[addr] == nil {
		return
	}
	sid := b.IDs.Rex("session", w.SessOf[addr])
	block := b.IDs.Rex("block", addr)
	if r.State == programstatus.StateClear {
		if had {
			b.blockEvent(sid, block, backend.ProgramStatusRemoved{IDs: []string{""}, Reason: "clear"})
		}
		return
	}
	b.blockEvent(sid, block, statusChanged(cur))
	if what := statusAttention(string(r.State)); notify && what != "" {
		blk := w.ByAddr[addr]
		b.blockEvent(sid, block, backend.DesktopNotification{
			Title: cmp.Or(r.App, blk.Pane.CurrentCommand, "agent") + " " + what,
			Body:  sessionContext(w, addr),
		})
	}
}

func pwdOf(blk *ResolvedBlock) string { return blk.Pane.CurrentPath }

var localHostname, _ = os.Hostname()

// pwdURL writes a directory the way OSC 7 reports it: file://<host><path>,
// host being where tmux runs.
func (b *Backend) pwdURL(dir string) string {
	return (&url.URL{Scheme: "file", Host: cmp.Or(b.Hostname, localHostname), Path: dir}).String()
}

func sessionContext(w *World, addr string) string {
	sk := w.SessOf[addr]
	wk := w.WinOf[addr]
	s := w.BySess[sk]
	if s == nil {
		return addr
	}
	win := w.ByWin[wk]
	if len(s.Windows) > 1 && win != nil && win.Label != "" {
		return s.Label + " · " + win.Label
	}
	return s.Label
}

// emitClipboard hands an OSC 52 clipboard copy to Common, which keeps it for
// clipboard_read and announces it with clipboard_written.
func (b *Backend) emitClipboard(addr, blockID, b64 string) {
	if sid := b.sessionIDForAddr(addr); sid != "" {
		b.ClipboardWritten(sid, blockID, b64)
	}
}
