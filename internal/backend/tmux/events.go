package tmux

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/elonnzhang/herdrex/internal/programstatus"
	"github.com/elonnzhang/herdrex/pkg/rex"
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

type sessionEvent struct {
	typ     string
	payload map[string]any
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
		b.emit("session_created", map[string]any{
			"session": map[string]any{"session_id": sid, "label": s.Label},
		})
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				for _, e := range b.createdEvents(cur, blk.Addr) {
					b.sessionEvent(sid, e.typ, e.payload)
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
						b.blockEvent(sid, block, "child_exited", map[string]any{"exit_code": 0})
					}
					b.sessionEvent(sid, "block_closed", map[string]any{"block_id": block})
				}
			}
		}
		b.emit("session_destroyed", map[string]any{"session_id": sid})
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
	var pre, post []sessionEvent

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
			pre = append(pre, sessionEvent{"window_created", map[string]any{"window_id": wid, "label": w.Label}})
		} else if ow.Label != w.Label {
			pre = append(pre, sessionEvent{"window_label_changed", map[string]any{"window_id": wid, "label": w.Label}})
		}
	}
	if ps.Label != cs.Label {
		pre = append(pre, sessionEvent{"session_label_changed", map[string]any{"label": cs.Label}})
	}

	for addr, wk := range oldBlocks {
		if _, ok := curBlocks[addr]; ok {
			continue
		}
		blkID := b.IDs.Rex("block", addr)
		if cur.ByAddr[addr] == nil {
			pre = append(pre, sessionEvent{"block_event", map[string]any{
				"block_id":     blkID,
				"creator_name": rex.TerminalCreator,
				"name":         "child_exited",
				"payload":      map[string]any{"exit_code": 0},
			}})
		}
		ev := sessionEvent{"block_closed", map[string]any{"block_id": blkID}}
		if _, open := curWins[wk]; open {
			pre = append(pre, ev)
		} else {
			post = append(post, ev)
		}
	}

	for wk := range oldWins {
		if _, ok := curWins[wk]; !ok {
			pre = append(pre, sessionEvent{"window_closed", map[string]any{"window_id": b.IDs.Rex("window", wk)}})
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
		pre = append(pre, sessionEvent{"active_window_changed", map[string]any{"window_id": b.IDs.Rex("window", curActive)}})
	}

	for _, e := range pre {
		b.sessionEvent(sid, e.typ, e.payload)
	}
	b.viewChanged(sk)
	for _, e := range post {
		b.sessionEvent(sid, e.typ, e.payload)
	}
}

func (b *Backend) createdEvents(cur *World, addr string) []sessionEvent {
	block := b.IDs.Rex("block", addr)
	out := []sessionEvent{{"block_created", map[string]any{"block_id": block}}}

	var fg any
	var proc tmuxctl.Foreground
	var title, dir string
	b.mu.Lock()
	if cur != nil {
		if blk := cur.ByAddr[addr]; blk != nil {
			proc = b.foregroundOf(addr, blk.Pane)
			title, dir = blk.Pane.Title, blk.Pane.CurrentPath
			fg = b.foregroundMap(proc, dir)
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
	out = append(out, sessionEvent{"block_event", map[string]any{
		"block_id":     block,
		"creator_name": rex.TerminalCreator,
		"name":         "process_changed",
		"payload":      map[string]any{"generation": gen, "foreground": fg},
	}})
	if title != "" {
		out = append(out, blockEventOf(block, "title_changed", map[string]any{"title": title}))
	}
	if dir != "" {
		out = append(out, blockEventOf(block, "pwd_changed", map[string]any{"pwd": b.pwdURL(dir)}))
	}
	if hasStatus {
		out = append(out, blockEventOf(block, "program_status_changed", map[string]any{
			"id": "", "record": statusRecordOf(st), "reason": "report",
		}))
	}
	return out
}

func blockEventOf(block, name string, payload any) sessionEvent {
	return sessionEvent{"block_event", map[string]any{
		"block_id":     block,
		"creator_name": rex.TerminalCreator,
		"name":         name,
		"payload":      payload,
	}}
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
		p := map[string]any{"session_id": b.IDs.Rex("session", sk)}
		if i+1 < len(seq) {
			p["before_session_id"] = b.IDs.Rex("session", seq[i+1])
		}
		b.emit("session_moved", p)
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
			b.blockEvent(sid, block, "title_changed", map[string]any{"title": cp.Title})
		}
		if op.CurrentPath != cp.CurrentPath && cp.CurrentPath != "" {
			b.blockEvent(sid, block, "pwd_changed", map[string]any{"pwd": b.pwdURL(cp.CurrentPath)})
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
	b.blockEvent(sid, block, "process_changed", map[string]any{"generation": gen, "foreground": b.foregroundMap(fg, pane.CurrentPath)})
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
func statusRecordOf(s statusState) map[string]any {
	r := s.report
	m := map[string]any{
		"state":      string(r.State),
		"updated_at": s.at.UTC().Format(time.RFC3339Nano),
	}
	if r.Kind != programstatus.KindNone {
		m["kind"] = string(r.Kind)
	}
	if r.App != "" {
		m["app"] = r.App
		m["effective_app"] = r.App
	}
	if r.Title != "" {
		m["title"] = r.Title
	}
	if r.Message != "" {
		m["msg"] = r.Message
	}
	if s.owner != nil {
		m["owner"] = map[string]any{"pid": s.owner.pid, "name": s.owner.name}
	}
	return m
}

// statusRecord is the program status an agent in the pane last reported.
func (b *Backend) statusRecord(addr string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.statuses[addr]
	if !ok {
		return nil
	}
	return statusRecordOf(s)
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
			b.blockEvent(sid, block, "program_status_removed", map[string]any{"ids": []string{""}, "reason": "clear"})
		}
		return
	}
	b.blockEvent(sid, block, "program_status_changed", map[string]any{
		"id": "", "record": statusRecordOf(cur), "reason": "report",
	})
	if what := statusAttention(string(r.State)); notify && what != "" {
		blk := w.ByAddr[addr]
		b.blockEvent(sid, block, "desktop_notification", map[string]any{
			"title": cmp.Or(r.App, blk.Pane.CurrentCommand, "agent") + " " + what,
			"body":  sessionContext(w, addr),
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
