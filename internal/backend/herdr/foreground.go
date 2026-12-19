package herdr

import (
	"context"
	"time"
)

// defaultForegroundEvery is how often WatchForegrounds reads the foreground
// of the panes of attached sessions. Herdr reports no event when a program
// starts in a pane and leaves its title and directory as they were.
const defaultForegroundEvery = time.Second

// WatchForegrounds sends process_changed for each pane of a session some
// client is attached to whose foreground process changed, reading
// pane.process_info every ForegroundEvery.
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
		snap := b.snapshot()
		if snap == nil || b.Srv == nil {
			continue
		}
		clients := b.Srv.Clients()
		attached := map[string]bool{}
		for _, p := range snap.Panes {
			if _, done := attached[p.WorkspaceID]; done {
				continue
			}
			sid := b.IDs.Rex("session", p.WorkspaceID)
			attached[p.WorkspaceID] = false
			for _, c := range clients {
				if c.Attached(sid) {
					attached[p.WorkspaceID] = true
					break
				}
			}
		}
		for _, p := range snap.Panes {
			if !attached[p.WorkspaceID] {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			b.processChanged(cctx, b.IDs.Rex("session", p.WorkspaceID), b.IDs.Rex("block", p.ID), p.ID)
			cancel()
		}
	}
}
