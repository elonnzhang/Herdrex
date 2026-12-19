package hc

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

type procState struct {
	gen  int
	pid  int
	name string
}

// statusState is a terminal's status as hc last reported it and when it
// first did.
type statusState struct {
	status hcctl.Status
	at     time.Time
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
		t := blk.Terminal
		ps := procState{gen: 1}
		if t.Foreground != nil {
			ps.pid = t.Foreground.PID
			ps.name = t.Foreground.Name
		}
		b.procs[block] = ps
		if isKnownStatus(t.Status.State) {
			at := time.Now()
			if t.StatusMS != nil && *t.StatusMS > 0 {
				at = time.UnixMilli(*t.StatusMS)
			}
			b.statuses[addr] = statusState{status: t.Status, at: at}
		}
	}
}

// fetchExited queries hc for exit metadata of vanished terminals in parallel
// (bounded concurrency 8, independent 500ms timeout per RPC).
func (b *Backend) fetchExited(ctx context.Context, addrs []string) map[string]hcctl.Terminal {
	if len(addrs) == 0 {
		return nil
	}
	out := make(map[string]hcctl.Terminal, len(addrs))
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, addr := range addrs {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			qctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			t, err := b.HC.Get(qctx, addr)
			cancel()
			if err == nil && (t.State == "finished" || t.ExitCode != nil || t.Signal != "") {
				mu.Lock()
				out[addr] = t
				mu.Unlock()
			}
		}(addr)
	}
	wg.Wait()
	return out
}

func childExitedPayload(t hcctl.Terminal) map[string]any {
	code := -1
	if t.ExitCode != nil {
		code = *t.ExitCode
	}
	payload := map[string]any{"exit_code": code}
	if t.Signal != "" {
		payload["error"] = "signal " + string(t.Signal)
	}
	return payload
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
		b.Srv.Emit("session_created", map[string]any{
			"session": map[string]any{"session_id": sid, "label": s.Label},
		})
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				for _, e := range b.createdEvents(cur, blk.Addr) {
					b.Srv.SessionEvent(sid, e.typ, e.payload)
				}
			}
		}
		b.viewChanged(s.Key)
	}

	var vanishedDestroyed []string
	for _, sk := range destroyed {
		if ps := prev.BySess[sk]; ps != nil {
			for _, win := range ps.Windows {
				for _, blk := range win.Blocks {
					if cur.ByAddr[blk.Addr] == nil {
						vanishedDestroyed = append(vanishedDestroyed, blk.Addr)
					}
				}
			}
		}
	}
	exitedDestroyed := b.fetchExited(ctx, vanishedDestroyed)

	for _, sk := range destroyed {
		sid := b.IDs.Rex("session", sk)
		if ps := prev.BySess[sk]; ps != nil {
			for _, win := range ps.Windows {
				for _, blk := range win.Blocks {
					block := b.IDs.Rex("block", blk.Addr)
					if t, ok := exitedDestroyed[blk.Addr]; ok {
						emitBlockEvent(b.Srv.SessionEvent, sid, block, "child_exited", childExitedPayload(t))
					}
					b.Srv.SessionEvent(sid, "block_closed", map[string]any{"block_id": block})
				}
			}
		}
		b.Srv.Emit("session_destroyed", map[string]any{"session_id": sid})
	}

	b.emitSessionMoves(cur)
	b.emitBlockDiffs(prev, cur)

	for _, sk := range changed {
		b.emitSessionDiff(ctx, prev, cur, sk)
	}
}

func (b *Backend) emitSessionDiff(ctx context.Context, prev, cur *World, sk string) {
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

	var vanished []string
	for addr := range oldBlocks {
		if _, ok := curBlocks[addr]; ok {
			continue
		}
		if cur.ByAddr[addr] == nil {
			vanished = append(vanished, addr)
		}
	}
	exited := b.fetchExited(ctx, vanished)

	for addr, wk := range oldBlocks {
		if _, ok := curBlocks[addr]; ok {
			continue
		}
		blkID := b.IDs.Rex("block", addr)
		if t, ok := exited[addr]; ok {
			pre = append(pre, sessionEvent{"block_event", map[string]any{
				"block_id":     blkID,
				"creator_name": rex.TerminalCreator,
				"name":         "child_exited",
				"payload":      childExitedPayload(t),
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
		b.Srv.SessionEvent(sid, e.typ, e.payload)
	}
	b.viewChanged(sk)
	for _, e := range post {
		b.Srv.SessionEvent(sid, e.typ, e.payload)
	}
}

func (b *Backend) createdEvents(cur *World, addr string) []sessionEvent {
	block := b.IDs.Rex("block", addr)
	out := []sessionEvent{{"block_created", map[string]any{"block_id": block}}}

	var t hcctl.Terminal
	var hasTerm bool
	if cur != nil {
		if blk := cur.ByAddr[addr]; blk != nil {
			t = blk.Terminal
			hasTerm = true
		}
	}
	var fg any
	pid, name := 0, ""
	if hasTerm && t.Foreground != nil {
		pid, name = t.Foreground.PID, t.Foreground.Name
		var uid int // Rex reports 0 for a process whose user it cannot see
		if b.Files == nil && t.MachineName() == "" {
			uid = os.Getuid()
		}
		m := map[string]any{"pid": pid, "name": name, "user_id": uid}
		if t.Foreground.CWD != "" {
			m["cwd"] = t.Foreground.CWD
		}
		if argv0 := t.Foreground.Argv0(); argv0 != "" {
			m["argv0"] = argv0
		}
		fg = m
	}

	b.mu.Lock()
	gen := b.procs[block].gen
	if gen == 0 {
		gen = 1
		b.procs[block] = procState{gen: gen, pid: pid, name: name}
	}
	b.mu.Unlock()
	if gen == 1 {
		out = append(out, sessionEvent{"block_event", map[string]any{
			"block_id":     block,
			"creator_name": rex.TerminalCreator,
			"name":         "process_changed",
			"payload":      map[string]any{"generation": 1, "foreground": fg},
		}})
	}
	if hasTerm {
		if t.Title != "" {
			out = append(out, sessionEvent{"block_event", map[string]any{
				"block_id":     block,
				"creator_name": rex.TerminalCreator,
				"name":         "title_changed",
				"payload":      map[string]any{"title": t.Title},
			}})
		}
		if d := pwdOf(t); d != "" {
			out = append(out, sessionEvent{"block_event", map[string]any{
				"block_id":     block,
				"creator_name": rex.TerminalCreator,
				"name":         "pwd_changed",
				"payload":      map[string]any{"pwd": b.pwdURL(t.MachineName(), d)},
			}})
		}
		if rec := b.statusRecord(t); rec != nil {
			out = append(out, sessionEvent{"block_event", map[string]any{
				"block_id":     block,
				"creator_name": rex.TerminalCreator,
				"name":         "program_status_changed",
				"payload": map[string]any{
					"id":     "",
					"record": rec,
					"reason": "report",
				},
			}})
		}
	}
	return out
}

func (b *Backend) emitSessionMoves(cur *World) {
	keys := sessionKeys(cur)
	b.mu.Lock()
	old := b.emittedSessOrd
	b.emittedSessOrd = keys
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
		b.Srv.Emit("session_moved", p)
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
		ot, ct := ob.Terminal, cb.Terminal

		if ot.Title != ct.Title {
			emitBlockEvent(b.Srv.SessionEvent, sid, block, "title_changed", map[string]any{"title": ct.Title})
		}
		if pwdOf(ot) != pwdOf(ct) && pwdOf(ct) != "" {
			emitBlockEvent(b.Srv.SessionEvent, sid, block, "pwd_changed", map[string]any{"pwd": b.pwdURL(ct.MachineName(), pwdOf(ct))})
		}
		if ot.Status != ct.Status {
			if rec := b.statusRecord(ct); rec != nil {
				emitBlockEvent(b.Srv.SessionEvent, sid, block, "program_status_changed", map[string]any{
					"id":     "",
					"record": rec,
					"reason": "report",
				})
			} else if isKnownStatus(ot.Status.State) {
				emitBlockEvent(b.Srv.SessionEvent, sid, block, "program_status_removed", map[string]any{
					"ids":    []string{""},
					"reason": "foreground",
				})
			}
			if what := statusAttention(ct.Status.State); b.Notify && what != "" && ot.Status.State != ct.Status.State {
				body := sessionContext(cur, addr)
				emitBlockEvent(b.Srv.SessionEvent, sid, block, "desktop_notification", map[string]any{
					"title": cmp.Or(ct.Name, foregroundOrCmd(ct), "agent") + " " + what,
					"body":  body,
				})
			}
		}
		if !sameForeground(ot.Foreground, ct.Foreground) {
			b.emitProcessChanged(sid, block, ct)
		}
	}
}

func (b *Backend) emitProcessChanged(sid, block string, t hcctl.Terminal) {
	var fg any
	pid, name := 0, ""
	if t.Foreground != nil {
		pid, name = t.Foreground.PID, t.Foreground.Name
		var uid int // Rex reports 0 for a process whose user it cannot see
		if b.Files == nil && t.MachineName() == "" {
			uid = os.Getuid()
		}
		m := map[string]any{"pid": pid, "name": name, "user_id": uid}
		if t.Foreground.CWD != "" {
			m["cwd"] = t.Foreground.CWD
		}
		if argv0 := t.Foreground.Argv0(); argv0 != "" {
			m["argv0"] = argv0
		}
		fg = m
	}
	b.mu.Lock()
	last, seen := b.procs[block]
	if seen && last.pid == pid && last.name == name {
		b.mu.Unlock()
		return
	}
	gen := last.gen + 1
	b.procs[block] = procState{gen: gen, pid: pid, name: name}
	b.mu.Unlock()
	emitBlockEvent(b.Srv.SessionEvent, sid, block, "process_changed", map[string]any{
		"generation": gen,
		"foreground": fg,
	})
}

func (b *Backend) forgetClosed(prev, cur *World, destroyed []string) {
	if prev == nil {
		return
	}
	labelsChanged := false
	var deadBlocks []string
	b.mu.Lock()
	for addr := range prev.ByAddr {
		if cur.ByAddr[addr] != nil {
			continue
		}
		block := b.IDs.Rex("block", addr)
		deadBlocks = append(deadBlocks, block)
		delete(b.procs, block)
		delete(b.themes, block)
		delete(b.sizes, block)
		delete(b.statuses, addr)
	}
	for _, sk := range destroyed {
		delete(b.revs, sk)
		delete(b.winOrd, sk)
		delete(b.emittedActive, sk)
		if _, had := b.customLabels[sk]; had {
			delete(b.customLabels, sk)
			labelsChanged = true
		}
	}
	b.mu.Unlock()
	for _, block := range deadBlocks {
		b.ForgetBlock(block)
	}
	if labelsChanged {
		b.scheduleDocSave()
	}
}

func isKnownStatus(s string) bool {
	switch s {
	case "idle", "working", "done", "blocked", "error":
		return true
	}
	return false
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

func (b *Backend) statusRecord(t hcctl.Terminal) map[string]any {
	addr := t.CanonicalAddress()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !isKnownStatus(t.Status.State) {
		delete(b.statuses, addr)
		return nil
	}
	at := time.Now()
	if t.StatusMS != nil && *t.StatusMS > 0 {
		at = time.UnixMilli(*t.StatusMS)
	}
	s, ok := b.statuses[addr]
	if !ok || s.status != t.Status {
		s = statusState{status: t.Status, at: at}
		b.statuses[addr] = s
	}
	rec := map[string]any{
		"state":      s.status.State,
		"updated_at": s.at.UTC().Format(time.RFC3339Nano),
	}
	// The fields of the program's report, as native Rex keeps them: kind
	// only for blocked, effective_app is app for the root record.
	if s.status.Kind != "" && s.status.State == "blocked" {
		rec["kind"] = s.status.Kind
	}
	if s.status.App != "" {
		rec["app"] = s.status.App
		rec["effective_app"] = s.status.App
	}
	if s.status.Msg != "" {
		rec["msg"] = s.status.Msg
	}
	if fg := t.Foreground; fg != nil && fg.PID > 0 {
		rec["owner"] = map[string]any{"pid": fg.PID, "name": fg.Name}
	}
	return rec
}

func pwdOf(t hcctl.Terminal) string {
	if t.Foreground != nil && t.Foreground.CWD != "" {
		return t.Foreground.CWD
	}
	return t.CWD
}

var localHostname, _ = os.Hostname()

func (b *Backend) pwdURL(machine, dir string) string {
	host := cmp.Or(b.Hostname, localHostname)
	if machine != "" {
		host = machine
	}
	return (&url.URL{Scheme: "file", Host: host, Path: dir}).String()
}

func sameForeground(a, b *hcctl.Foreground) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.PID == b.PID && a.Name == b.Name && a.CWD == b.CWD && a.Argv0() == b.Argv0()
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
