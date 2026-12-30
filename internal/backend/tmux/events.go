package tmux

import (
	"cmp"
	"net/url"
	"os"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/programstatus"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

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

// statusChanged is the program_status_changed event for a report.
func statusChanged(s statusState) backend.ProgramStatusChanged {
	return backend.ProgramStatusChanged{ID: "", Record: statusRecordOf(s), Reason: "report"}
}

// emitProcessChanged sends process_changed when the pane's foreground
// process differs from the one last reported for the block.
func (b *Backend) emitProcessChanged(sid, block, addr string, pane tmuxctl.Pane) {
	b.mu.Lock()
	fg, ancestors := b.foreground(b.foregroundOf(addr, pane), pane)
	b.mu.Unlock()
	b.track.ProcessChanged(sid, block, fg, ancestors).Send(b.Srv)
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

func (b *Backend) forgetClosed(prev, cur *World) {
	if prev == nil {
		return
	}
	var deadBlocks []string
	var deadAddrs []string
	var deadSess []string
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
		delete(b.themes, block)
		delete(b.sizes, block)
		delete(b.statuses, addr)
		delete(b.foregrounds, addr)
	}
	for sk := range prev.BySess {
		if cur.BySess[sk] == nil {
			deadSess = append(deadSess, sk)
		}
	}
	b.mu.Unlock()
	for _, addr := range movedAddrs {
		b.evictMonitor(addr)
	}
	for _, addr := range deadAddrs {
		b.notifyPane(addr, notice{kind: noticeClosed})
		b.IDs.Unbind("block", addr)
	}
	for _, sk := range deadSess {
		b.IDs.Unbind("session", sk)
	}
	for _, block := range deadBlocks {
		b.ForgetBlock(block)
	}
}

// statusRecordOf is the program_status root record of a report, with the
// fields native Rex sets: effective_app is app, as a root record has no
// parent to take one from.
func statusRecordOf(s statusState) backend.TerminalProgramStatusResultRecord {
	r := s.report
	rec := backend.TerminalProgramStatusResultRecord{
		State:     string(r.State),
		UpdatedAt: s.at.Local().Format(time.RFC3339Nano),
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
	// A viewer reports no agent: its program is not one, so it has no status
	// or notification for Rex to pass on.
	if b.viewerAddr(addr) {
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
	if what := backend.StatusAttention(string(r.State)); notify && what != "" {
		blk := w.ByAddr[addr]
		b.blockEvent(sid, block, backend.DesktopNotification{
			Title: cmp.Or(r.App, blk.Pane.CurrentCommand, "agent") + " " + what,
			Body:  sessionContext(w, addr),
		})
	}
}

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
