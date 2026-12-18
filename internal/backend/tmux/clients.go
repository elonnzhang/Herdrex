package tmux

import (
	"context"
	"log"
	"time"
)

// A tmux window has one size, and Rex and native tmux clients can show the
// same window at once. tmux gives the window the size of the client used
// last (window-size latest), but it never counts a control client as used,
// and ignores a control client's size while a native client is attached. So
// herdrex decides between the two sides, the one used last winning, as tmux
// does between its own clients: Rex input, or a new size from Rex, gives the
// window the size Rex wants with resize-window, which makes its window-size
// manual; a key pressed in a native client after that gives the window its
// own window-size back, and tmux sizes it for that client again.

// clientsEvery is how often watchClients looks for native clients and their
// keys while Rex shows something or holds a window's size.
const clientsEvery = time.Second

// sizeHold is a window that Rex holds at its size while native clients
// share it.
type sizeHold struct {
	own  string // the window's own window-size before; "" when it set none
	size [2]int // the size Rex gave it
}

// tmuxWindowOf is the tmux window of a pane, or "".
func (b *Backend) tmuxWindowOf(addr string) string {
	if w := b.snapshot(); w != nil {
		if blk := w.ByAddr[addr]; blk != nil {
			return blk.TmuxWindow
		}
	}
	return ""
}

// usedByRex records that Rex used a tmux window, by input or a new size, and
// gives Rex its size when a native client shares it.
func (b *Backend) usedByRex(ctx context.Context, win string) {
	if win == "" {
		return
	}
	b.mu.Lock()
	b.rexUsed[win] = time.Now()
	_, shared := b.natives[win]
	b.mu.Unlock()
	if shared {
		b.arbitrate(ctx, win)
	}
}

// arbitrate gives a tmux window the size of the side that used it last, and
// reports whether it changed anything. With no native client on the window,
// a hold ends and the control connection's size applies again.
func (b *Backend) arbitrate(ctx context.Context, win string) bool {
	b.arbMu.Lock()
	defer b.arbMu.Unlock()
	b.mu.Lock()
	native, shared := b.natives[win]
	used := b.rexUsed[win]
	want, wanted := b.rexWant[win]
	hold, held := b.holds[win]
	b.mu.Unlock()

	// client_activity has whole seconds: a tie goes to Rex.
	rexWins := shared && wanted && !used.IsZero() && used.Unix() >= native.Unix()
	switch {
	case rexWins && (!held || hold.size != want):
		if !held {
			own, err := b.D.WindowOption(ctx, win, "window-size")
			if err != nil {
				log.Printf("tmux window-size of %s: %v", win, err)
				return false
			}
			if own == "manual" { // what an earlier resize-window left
				own = ""
			}
			hold.own = own
		}
		if err := b.D.ResizeWindow(ctx, win, uint16(want[0]), uint16(want[1])); err != nil {
			log.Printf("tmux resize %s for Rex: %v", win, err)
			return false
		}
		hold.size = want
		b.mu.Lock()
		b.holds[win] = hold
		b.mu.Unlock()
		return true
	case !rexWins && held:
		if err := b.D.SetOption(ctx, "window", win, "window-size", hold.own); err != nil {
			log.Printf("tmux window-size of %s: %v", win, err)
			return false
		}
		b.mu.Lock()
		delete(b.holds, win)
		b.mu.Unlock()
		if !shared && wanted {
			if w := b.snapshot(); w != nil && w.ByTmuxWin[win] != nil {
				b.resizeHubWindow(ctx, w.ByTmuxWin[win].SessionKey, win, want[0], want[1])
			}
		}
		return true
	}
	return false
}

// watchClients follows the native clients and their keys, and arbitrates
// every window they or Rex hold, until ctx ends.
func (b *Backend) watchClients(ctx context.Context) {
	t := time.NewTicker(clientsEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		b.hubMu.Lock()
		viewing := len(b.hubs) > 0
		b.hubMu.Unlock()
		b.mu.Lock()
		holding := len(b.holds) > 0
		b.mu.Unlock()
		if !viewing && !holding {
			b.mu.Lock()
			clear(b.natives)
			b.mu.Unlock()
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		clients, err := b.D.Clients(cctx)
		if err != nil {
			cancel()
			continue
		}
		natives := map[string]time.Time{}
		for _, c := range clients {
			if c.Control || c.Window == "" {
				continue
			}
			if at := time.Unix(c.Activity, 0); at.After(natives[c.Window]) {
				natives[c.Window] = at
			}
		}
		b.mu.Lock()
		// The windows that the last native client left, and the size Rex wants
		// for each: the control connection's size applies to them again.
		left := map[string][2]int{}
		for w := range b.natives {
			if _, still := natives[w]; !still {
				if want, ok := b.rexWant[w]; ok {
					left[w] = want
				}
			}
		}
		b.natives = natives
		wins := make([]string, 0, len(natives)+len(b.holds))
		for w := range natives {
			wins = append(wins, w)
		}
		for w := range b.holds {
			if _, ok := natives[w]; !ok {
				wins = append(wins, w)
			}
		}
		b.mu.Unlock()
		changed := false
		for _, w := range wins {
			changed = b.arbitrate(cctx, w) || changed
		}
		if len(left) > 0 {
			if snap := b.snapshot(); snap != nil {
				for win, want := range left {
					if rw := snap.ByTmuxWin[win]; rw != nil {
						changed = b.resizeHubWindow(cctx, rw.SessionKey, win, want[0], want[1]) || changed
					}
				}
			}
		}
		cancel()
		if changed {
			b.requestRefresh()
		}
	}
}

// releaseHolds gives every window Rex holds its own window-size back.
func (b *Backend) releaseHolds(ctx context.Context) {
	b.mu.Lock()
	holds := make(map[string]sizeHold, len(b.holds))
	for w, h := range b.holds {
		holds[w] = h
	}
	clear(b.holds)
	b.mu.Unlock()
	for w, h := range holds {
		if err := b.D.SetOption(ctx, "window", w, "window-size", h.own); err != nil {
			log.Printf("tmux window-size of %s: %v", w, err)
		}
	}
}
