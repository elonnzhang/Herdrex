package tmux

import (
	"context"
	"log"
	"time"

	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// defaultForegroundEvery is how often WatchForegrounds reads the panes'
// foreground processes while a client is attached. tmux does not tell when
// a program starts in a pane whose process name stays the same, such as a
// bash script started from bash.
const defaultForegroundEvery = time.Second

// readForegrounds reads the foreground process of every pane's terminal and
// keeps it by pane. When ps fails it keeps nothing, so that each pane's own
// process stands in, as before herdrex read ps. It logs a failure once.
func (b *Backend) readForegrounds(ctx context.Context) {
	fgs, err := b.D.Foregrounds(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.foregrounds)
	if err != nil {
		if !b.psFailed {
			b.psFailed = true
			log.Printf("tmux: reading foreground processes: %v; using each pane's own process", err)
		}
		return
	}
	b.psFailed = false
	if b.world == nil {
		return
	}
	for addr, blk := range b.world.ByAddr {
		if fg, ok := fgs[blk.Pane.TTY]; ok && blk.Pane.TTY != "" {
			b.foregrounds[addr] = fg
		}
	}
}

// foregroundOf is the pane's foreground process: what ps last found in the
// foreground of its terminal, or else the pane's own process, without an
// argv0. b.mu must be held.
func (b *Backend) foregroundOf(addr string, pane tmuxctl.Pane) tmuxctl.Foreground {
	if fg, ok := b.foregrounds[addr]; ok {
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

// WatchForegrounds reads the foreground processes every ForegroundEvery
// while a client is attached to a session, and sends process_changed for
// each pane of an attached session whose foreground changed.
func (b *Backend) WatchForegrounds(ctx context.Context) {
	every := b.ForegroundEvery
	if every <= 0 {
		every = defaultForegroundEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		attached := b.attachedSessions()
		if len(attached) == 0 {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		b.readForegrounds(cctx)
		cancel()
		b.mu.Lock()
		w := b.world
		b.mu.Unlock()
		if w == nil {
			continue
		}
		for addr, blk := range w.ByAddr {
			sk := w.SessOf[addr]
			if !attached[sk] {
				continue
			}
			b.emitProcessChanged(b.IDs.Rex("session", sk), b.IDs.Rex("block", addr), addr, blk.Pane)
		}
	}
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
