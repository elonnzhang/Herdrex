package tmux

import (
	"context"
	"log"
	"time"

	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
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

// readForegrounds reads with ps the foreground process of the panes'
// terminals, and keeps it by pane. When ps fails it forgets theirs, so that
// each pane's own process stands in, as before herdrex read ps, and logs the
// failure once.
func (b *Backend) readForegrounds(ctx context.Context, panes []tmuxctl.Pane) {
	ttys := make([]string, 0, len(panes))
	for _, p := range panes {
		if p.TTY != "" {
			ttys = append(ttys, p.TTY)
		}
	}
	if len(ttys) == 0 {
		return
	}
	fgs, err := b.D.Foregrounds(ctx, ttys)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil && !b.psFailed {
		log.Printf("tmux: reading foreground processes: %v; using each pane's own process", err)
	}
	b.psFailed = err != nil
	for _, p := range panes {
		if fg, ok := fgs[p.TTY]; ok && p.TTY != "" {
			b.foregrounds[p.ID] = fg
		} else {
			delete(b.foregrounds, p.ID)
		}
	}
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

// foregroundMap is a foreground as process_changed and process report it.
func (b *Backend) foregroundMap(fg tmuxctl.Foreground, dir string) map[string]any {
	m := map[string]any{"pid": fg.PID, "name": fg.Name, "user_id": b.localUID()}
	if fg.Argv0 != "" {
		m["argv0"] = fg.Argv0
	}
	if dir != "" {
		m["cwd"] = dir
	}
	return m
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
