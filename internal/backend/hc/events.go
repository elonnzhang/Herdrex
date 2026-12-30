package hc

import (
	"cmp"
	"context"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
)

// statusState is a terminal's status as hc last reported it and when it
// first did.
type statusState struct {
	status hcctl.Status
	at     time.Time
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

func childExited(t hcctl.Terminal) backend.ChildExited {
	p := backend.ChildExited{ExitCode: -1}
	if t.ExitCode != nil {
		p.ExitCode = int64(*t.ExitCode)
		if p.ExitCode != 0 {
			p.Error = new("exit status " + strconv.FormatInt(p.ExitCode, 10))
		}
	}
	if t.Signal != "" {
		p.Error = new("signal " + string(t.Signal))
	}
	return p
}

// statusChanged is the program_status_changed event for the root record rec.
func statusChanged(rec backend.TerminalProgramStatusResultRecord) backend.ProgramStatusChanged {
	return backend.ProgramStatusChanged{ID: "", Record: rec, Reason: "report"}
}

// foreground is the terminal's foreground process as process_changed and
// process report it, with its ancestors, or nil when it has none. The user
// is this process's on a local core, and user ID 0 with no name, which Rex
// reports for a process whose user it cannot see, elsewhere. A local one
// names the executable's paths and the ancestors up to the terminal's own
// process.
func (b *Backend) foreground(t hcctl.Terminal) (*backend.Child, []backend.Process) {
	if t.Foreground == nil {
		return nil, nil
	}
	var uid int64
	var uname *string
	if b.local(t) {
		uid, uname = int64(os.Getuid()), backend.LocalUser()
	}
	c := &backend.Child{
		PID:    int64(t.Foreground.PID),
		UserID: uid,
		User:   uname,
		Name:   t.Foreground.Name,
		Cwd:    backend.Optional(t.Foreground.CWD),
		Argv0:  backend.Optional(t.Foreground.Argv0()),
	}
	if !b.local(t) {
		return c, nil
	}
	return c, b.Procs.Fill(c, int64(t.PID))
}

// local is whether the terminal runs on this machine.
func (b *Backend) local(t hcctl.Terminal) bool { return b.Files == nil && t.MachineName() == "" }

// exits asks hc how the terminals of prev that cur lacks ended, before
// Apply reports them, keyed by block id.
func (b *Backend) exits(ctx context.Context, prev, cur *World) map[string]backend.ChildExited {
	if prev == nil || b.Srv == nil {
		return nil
	}
	var gone []string
	for addr := range prev.ByAddr {
		if cur.ByAddr[addr] == nil {
			gone = append(gone, addr)
		}
	}
	out := map[string]backend.ChildExited{}
	for addr, t := range b.fetchExited(ctx, gone) {
		out[b.IDs.Rex("block", addr)] = childExited(t)
	}
	return out
}

// sendStatusChanges sends what hc's polled status of each terminal in both
// worlds changed to: its program_status, and a desktop notification when an
// agent comes to need attention. The Tracker leaves status out, since tmux
// hears each report as it comes.
func (b *Backend) sendStatusChanges(prev, cur *World) {
	for _, s := range cur.Sessions {
		for _, win := range s.Windows {
			for _, cb := range win.Blocks {
				if b.isViewer(cb.Terminal) {
					continue // a viewer has no process or status of its own
				}
				ob := prev.ByAddr[cb.Addr]
				if ob != nil && b.isViewer(ob.Terminal) {
					continue
				}
				if ob == nil || ob.Terminal.Status == cb.Terminal.Status {
					continue
				}
				ot, ct := ob.Terminal, cb.Terminal
				sid, block := b.IDs.Rex("session", s.Key), b.IDs.Rex("block", cb.Addr)
				if rec := b.statusRecord(ct); rec != nil {
					backend.SendBlockEvent(b.Srv, sid, block, statusChanged(*rec))
				} else if isKnownStatus(ot.Status.State) {
					backend.SendBlockEvent(b.Srv, sid, block, backend.ProgramStatusRemoved{IDs: []string{""}, Reason: "foreground"})
				}
				if what := backend.StatusAttention(ct.Status.State); b.Notify && what != "" && ot.Status.State != ct.Status.State {
					backend.SendBlockEvent(b.Srv, sid, block, backend.DesktopNotification{
						Title: cmp.Or(ct.Name, foregroundOrCmd(ct), "agent") + " " + what,
						Body:  sessionContext(s, win),
					})
				}
			}
		}
	}
}

// forgetClosed drops what herdrex kept of the terminals and sessions that
// prev has and cur lacks.
func (b *Backend) forgetClosed(prev, cur *World) {
	docChanged := false
	var deadBlocks []string
	var deadAddrs []string
	var deadSess []string
	b.mu.Lock()
	for addr := range prev.ByAddr {
		if cur.ByAddr[addr] != nil {
			continue
		}
		block := b.IDs.Rex("block", addr)
		deadBlocks = append(deadBlocks, block)
		deadAddrs = append(deadAddrs, addr)
		delete(b.themes, block)
		delete(b.sizes, block)
		delete(b.statuses, addr)
	}
	for sk := range prev.BySess {
		if cur.BySess[sk] != nil {
			continue
		}
		deadSess = append(deadSess, sk)
		if _, had := b.winOrd[sk]; had {
			delete(b.winOrd, sk)
			docChanged = true
		}
		if idx := slices.Index(b.wantSessOrd, sk); idx >= 0 {
			b.wantSessOrd = slices.Delete(b.wantSessOrd, idx, idx+1)
			docChanged = true
		}
		if _, had := b.customLabels[sk]; had {
			delete(b.customLabels, sk)
			docChanged = true
		}
	}
	b.mu.Unlock()
	for _, addr := range deadAddrs {
		b.IDs.Unbind("block", addr)
	}
	for _, sk := range deadSess {
		b.IDs.Unbind("session", sk)
	}
	for _, block := range deadBlocks {
		b.ForgetBlock(block)
	}
	if docChanged {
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

// statusRecord is the program_status root record of the terminal's
// status, or nil when hc reports none.
func (b *Backend) statusRecord(t hcctl.Terminal) *backend.TerminalProgramStatusResultRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.statusRecordLocked(t)
}

func (b *Backend) statusRecordLocked(t hcctl.Terminal) *backend.TerminalProgramStatusResultRecord {
	addr := t.CanonicalAddress()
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
	rec := &backend.TerminalProgramStatusResultRecord{
		State:     s.status.State,
		UpdatedAt: s.at.Local().Format(time.RFC3339Nano),
	}
	// The fields of the program's report, as native Rex keeps them: kind
	// only for blocked, effective_app is app for the root record.
	if s.status.Kind != "" && s.status.State == "blocked" {
		rec.Kind = &s.status.Kind
	}
	if s.status.App != "" {
		rec.App, rec.EffectiveApp = &s.status.App, &s.status.App
	}
	rec.Msg = backend.Optional(s.status.Msg)
	if fg := t.Foreground; fg != nil && fg.PID > 0 {
		rec.Owner = &backend.TerminalProgramStatusResultRecordOwner{PID: int64(fg.PID), Name: fg.Name}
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

// sessionContext says where a terminal is, for a notification: the session,
// and the window when the session has more than one.
func sessionContext(s *ResolvedSession, win *ResolvedWindow) string {
	if len(s.Windows) > 1 && win.Label != "" {
		return s.Label + " · " + win.Label
	}
	return s.Label
}
