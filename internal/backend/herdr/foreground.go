package herdr

import (
	"context"
	"time"

	"github.com/elonnzhang/herdrex/pkg/util"
)

const (
	// defaultForegroundEvery is how often WatchForegrounds reads the
	// foreground of the panes of attached sessions. Herdr reports no event
	// when a program starts in a pane and leaves its title and directory as
	// they were.
	defaultForegroundEvery = time.Second
	// defaultForegroundFullEvery is how often WatchForegrounds asks a Herdr on
	// this machine for the processes of every attached pane all the same, for
	// a program that replaced another in the same process group.
	defaultForegroundFullEvery = 30 * time.Second
)

// WatchForegrounds sends process_changed for each pane of a session some
// client is attached to whose foreground process changed, reading
// pane.process_info every ForegroundEvery. For a Herdr on this machine it
// asks Herdr only for the panes whose terminal's foreground process group,
// which it reads itself from the shell's pid, changed since it last asked,
// and for every pane each ForegroundFullEvery. It asks twice in a new
// group, since a shell hands the terminal to the group before the child's
// exec, when Herdr still names the shell.
func (b *Backend) WatchForegrounds(ctx context.Context) {
	every := b.ForegroundEvery
	if every <= 0 {
		every = defaultForegroundEvery
	}
	full := b.ForegroundFullEvery
	if full <= 0 {
		full = defaultForegroundFullEvery
	}
	group := b.ForegroundGroup
	if group == nil {
		group = util.ForegroundGroup
	}
	t := time.NewTicker(every)
	defer t.Stop()
	// A pane's shell pid, its terminal's foreground process group when
	// Herdr was last asked, and the group once Herdr was asked twice in it;
	// 0 is unknown.
	type seen struct{ shell, asked, settled int }
	last := map[string]seen{}
	var lastFull time.Time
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
		all := time.Since(lastFull) >= full
		if all {
			lastFull = time.Now()
		}
		now := map[string]seen{}
		for _, p := range snap.Panes {
			if !attached[p.WorkspaceID] {
				continue
			}
			// A viewer has no process for Rex to follow.
			if b.viewerSocket(p) != "" {
				continue
			}
			s := last[p.ID]
			g := 0
			if b.Files == nil && s.shell > 0 {
				if n, err := group(s.shell); err == nil {
					g = n
				}
			}
			if all || g == 0 || g != s.settled {
				cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				shell := b.processChanged(cctx, b.IDs.Rex("session", p.WorkspaceID), b.IDs.Rex("block", p.ID), p.ID)
				cancel()
				settled := 0
				if g == s.asked {
					settled = g
				}
				s = seen{shell, g, settled}
			}
			now[p.ID] = s
		}
		last = now
	}
}
