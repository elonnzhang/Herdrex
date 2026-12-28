package tmux

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
	"github.com/elonnzhang/herdrex/pkg/util"
)

const (
	// defaultForegroundEvery is how often WatchForegrounds asks tmux, over
	// the control connection, what each attached pane runs. That starts no
	// process; ps runs only for the panes whose program tmux names anew.
	defaultForegroundEvery = time.Second
	// defaultForegroundFullEvery is how often WatchForegrounds reads every
	// attached pane with ps all the same, for a program whose process name
	// is the one before, such as a bash script started from bash.
	defaultForegroundFullEvery = 5 * time.Second
)

// readForegrounds reads the foreground process of the panes' terminals, and
// keeps it by pane. For a tmux server on this machine it reads each pane's
// in-process, from its pane_pid, and runs ps only for the panes that read
// fails for; for another, ps runs where tmux runs. When ps fails it forgets
// the foreground of the panes it was to read, so that each pane's own
// process stands in, as before herdrex read ps, and logs the failure once.
func (b *Backend) readForegrounds(ctx context.Context, panes []tmuxctl.Pane) {
	read := map[string]tmuxctl.Foreground{} // pane id -> its foreground
	ps := panes
	if b.local() {
		ps = nil
		for _, p := range panes {
			fg, err := localForeground(p.PID)
			switch {
			case err == nil:
				read[p.ID] = fg
			case !errors.Is(err, util.ErrNoForeground):
				ps = append(ps, p)
			}
		}
	}
	ttys := make([]string, 0, len(ps))
	for _, p := range ps {
		if p.TTY != "" {
			ttys = append(ttys, p.TTY)
		}
	}
	if len(ttys) > 0 {
		fgs, err := b.D.Foregrounds(ctx, ttys)
		b.mu.Lock()
		if err != nil && !b.psFailed {
			log.Printf("tmux: reading foreground processes: %v; using each pane's own process", err)
		}
		b.psFailed = err != nil
		b.mu.Unlock()
		for _, p := range ps {
			if fg, ok := fgs[p.TTY]; ok && p.TTY != "" {
				read[p.ID] = fg
			}
		}
	} else if len(ps) == len(panes) {
		return
	}
	for _, p := range panes {
		// Read each new process's paths and ancestors here, before the
		// lock, so that foreground finds them read.
		if fg, ok := read[p.ID]; ok && b.local() {
			b.Procs.Fill(&backend.Child{PID: int64(fg.PID), Name: fg.Name}, int64(p.PID))
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range panes {
		if fg, ok := read[p.ID]; ok {
			b.foregrounds[p.ID] = fg
		} else {
			delete(b.foregrounds, p.ID)
		}
	}
}

// local is whether tmux runs on this machine, where herdrex can read its
// panes' processes itself.
func (b *Backend) local() bool {
	d, ok := b.D.(*tmuxctl.CLIDriver)
	return ok && b.Files == nil && len(d.Target.Via) == 0
}

// localForeground is the process group leader in the foreground of the
// terminal of the process pid, read in-process.
func localForeground(pid int) (tmuxctl.Foreground, error) {
	if pid <= 0 {
		return tmuxctl.Foreground{}, errors.ErrUnsupported
	}
	pgid, err := util.ForegroundGroup(pid)
	if err != nil {
		return tmuxctl.Foreground{}, err
	}
	p, err := util.GroupLeader(pgid)
	return tmuxctl.Foreground{PID: p.PID, Name: p.Name, Argv0: p.Argv0}, err
}

// foregroundOf is the pane's foreground process: what ps last found in the
// foreground of its terminal while tmux still names the same program, or
// else the pane's own process, without an argv0. b.mu must be held.
func (b *Backend) foregroundOf(addr string, pane tmuxctl.Pane) tmuxctl.Foreground {
	if fg, ok := b.foregrounds[addr]; ok && (pane.CurrentCommand == "" || fg.Name == pane.CurrentCommand) {
		return fg
	}
	return tmuxctl.Foreground{PID: pane.PID, Name: pane.CurrentCommand}
}

// foreground is a foreground process of the pane as process_changed and
// process report it, with its ancestors, or nil for a pane whose process
// tmux does not name yet, as native Rex reports a block before its shell
// runs. For a local tmux it names this machine's user, the executable's
// paths and the ancestors up to the pane's own process.
func (b *Backend) foreground(fg tmuxctl.Foreground, pane tmuxctl.Pane) (*backend.Child, []backend.Process) {
	if fg.PID <= 0 {
		return nil, nil
	}
	c := &backend.Child{PID: int64(fg.PID), UserID: int64(b.localUID()), Name: fg.Name, Argv0: backend.Optional(fg.Argv0), Cwd: backend.Optional(pane.CurrentPath)}
	if b.Files == nil {
		c.User = backend.LocalUser()
	}
	if !b.local() {
		return c, nil
	}
	return c, b.Procs.Fill(c, int64(pane.PID))
}

// WatchForegrounds sends process_changed for the panes of attached sessions
// whose foreground process changed. Every ForegroundEvery it asks tmux what
// each pane runs, and reads with ps the panes whose pid or process name
// changed; every ForegroundFullEvery it reads them all. With no client
// attached it does nothing.
func (b *Backend) WatchForegrounds(ctx context.Context) {
	every := cmpDuration(b.ForegroundEvery, defaultForegroundEvery)
	full := cmpDuration(b.ForegroundFullEvery, defaultForegroundFullEvery)
	t := time.NewTicker(every)
	defer t.Stop()
	type seen struct {
		pid  int
		name string
	}
	last := map[string]seen{}
	var lastFull time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		attached := b.attachedSessions()
		if len(attached) == 0 {
			clear(last)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		panes, err := b.D.PaneProcesses(cctx)
		if err != nil {
			cancel()
			continue
		}
		all := time.Since(lastFull) >= full
		var read []tmuxctl.Pane
		now := map[string]seen{}
		for _, p := range panes {
			if !attached[p.SessionID] || p.Dead {
				continue
			}
			// A viewer has no process for Rex to follow.
			if b.viewerAddr(p.ID) {
				continue
			}
			s := seen{p.PID, p.CurrentCommand}
			now[p.ID] = s
			if old, ok := last[p.ID]; all || !ok || old != s {
				read = append(read, p)
			}
		}
		last = now
		if all {
			lastFull = time.Now()
		}
		b.readForegrounds(cctx, read)
		cancel()
		for _, p := range read {
			b.emitProcessChanged(b.IDs.Rex("session", p.SessionID), b.IDs.Rex("block", p.ID), p.ID, p)
		}
	}
}

func cmpDuration(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// attachedSessions is the tmux sessions some client is attached to.
func (b *Backend) attachedSessions() map[string]bool {
	if b.Srv == nil {
		return nil
	}
	b.mu.Lock()
	w := b.world
	b.mu.Unlock()
	if w == nil {
		return nil
	}
	clients := b.Srv.Clients()
	out := map[string]bool{}
	for sk := range w.BySess {
		sid := b.IDs.Rex("session", sk)
		for _, c := range clients {
			if c.Attached(sid) {
				out[sk] = true
				break
			}
		}
	}
	return out
}
