package tmux

import (
	"context"
	"log"
	"time"

	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// A tmux window has one size, and Rex and native tmux clients can show the
// same window at once. tmux gives the window the size of the client used
// last (window-size latest), but it never counts a control client as used,
// and ignores a control client's size while a native client is attached. So
// herdrex decides between the two sides: the window has the size of a
// native client while that client's terminal has the focus, was used in the
// last nativeIdle, and was used, or got the focus, no earlier than Rex; it
// has the size Rex wants otherwise. Switching to Rex.app takes the focus
// from the native terminal, and switching back gives it the window again,
// without a key pressed on either side. Where a terminal does not report
// focus, its client counts as focused, and the side used last wins.
//
// Rex gets its size with resize-window, which makes the window's
// window-size manual; the native side gets the window's own window-size
// back, and tmux sizes it for that client again.

const (
	// clientsEvery is how often watchClients looks for native clients, their
	// keys and their focus while Rex shows something or holds a window's size.
	clientsEvery = 250 * time.Millisecond
	// nativeIdle is how long a native client keeps a window without a key or
	// the focus coming back, as when its terminal was left open.
	nativeIdle = 5 * time.Minute
)

// nativeUse is how the native clients on a tmux window use it.
type nativeUse struct {
	at      time.Time // the last key in a focused one, or its terminal getting the focus
	focused bool      // one of them is in the terminal that has the focus
}

// sizeHold is a window that Rex holds at its size via resize-window
// (window-size=manual), either while native clients share it, while no hub
// is open yet, or when the window inherits global window-size=manual.
type sizeHold struct {
	own    string // the window's own window-size before; "" when it set none
	size   [2]int // the size Rex gave it
	noHub  bool   // held while !shared because no hub was open yet
	manual bool   // held while !shared because inherited window-size is manual
}

func (b *Backend) hasHubForWindow(win string) bool {
	if snap := b.snapshot(); snap != nil {
		if rw := snap.ByTmuxWin[win]; rw != nil {
			return b.hubFor(rw.SessionKey) != nil
		}
	}
	return false
}

// holdWindow applies want with resize-window and records the window's own
// window-size so it can be restored when a hub or native client takes over.
func (b *Backend) holdWindow(ctx context.Context, win string, want [2]int, noHub, manual bool) error {
	b.arbMu.Lock()
	defer b.arbMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	hold, held := b.holds[win]
	b.mu.Unlock()
	if !held {
		own, err := b.D.WindowOption(ctx, win, "window-size")
		if err != nil {
			return tmuxError(err)
		}
		if own == "manual" { // what an earlier resize-window left
			own = ""
		}
		hold.own = own
	}
	if err := b.D.ResizeWindow(ctx, win, uint16(want[0]), uint16(want[1])); err != nil {
		return tmuxError(err)
	}
	hold.size = want
	hold.noHub = noHub
	hold.manual = manual
	b.mu.Lock()
	b.holds[win] = hold
	b.mu.Unlock()
	return nil
}

// releaseWindowHold restores a held window's own window-size option so the
// control client's refresh-client -C size applies again.
func (b *Backend) releaseWindowHold(ctx context.Context, win string) bool {
	b.arbMu.Lock()
	defer b.arbMu.Unlock()
	b.mu.Lock()
	hold, held := b.holds[win]
	b.mu.Unlock()
	if !held {
		return false
	}
	if err := b.D.SetOption(ctx, "window", win, "window-size", hold.own); err != nil {
		if b.windowGone(win, err) {
			b.dropHold(win)
			return false
		}
		log.Printf("tmux window-size of %s: %v", win, err)
		return false
	}
	b.dropHold(win)
	return true
}

// windowGone says whether err, or the world, says the tmux window is gone.
func (b *Backend) windowGone(win string, err error) bool {
	if tmuxctl.IsNotFound(err) {
		return true
	}
	w := b.snapshot()
	return w != nil && w.ByTmuxWin[win] == nil
}

func (b *Backend) dropHold(win string) {
	b.mu.Lock()
	delete(b.holds, win)
	b.mu.Unlock()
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

// arbitrate gives a tmux window the size of the side that has it, and
// reports whether it changed anything. With no native client on the window,
// a hold ends and the control connection's size applies again.
func (b *Backend) arbitrate(ctx context.Context, win string) bool {
	b.arbMu.Lock()
	defer b.arbMu.Unlock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	native, shared := b.natives[win]
	used := b.rexUsed[win]
	want, wanted := b.rexWant[win]
	hold, held := b.holds[win]
	b.mu.Unlock()

	// client_activity has whole seconds: a tie goes to the native client,
	// whose terminal getting the focus is what a tie usually is.
	nativeHas := native.focused && time.Since(native.at) < nativeIdle && native.at.Unix() >= used.Unix()
	rexWins := shared && wanted && !used.IsZero() && !nativeHas
	if !shared && held && (hold.manual || (hold.noHub && !b.hasHubForWindow(win))) {
		return false
	}
	switch {
	case rexWins && (!held || hold.size != want || hold.noHub || hold.manual):
		if !held {
			own, err := b.D.WindowOption(ctx, win, "window-size")
			if err != nil {
				if !b.windowGone(win, err) {
					log.Printf("tmux window-size of %s: %v", win, err)
				}
				return false
			}
			if own == "manual" { // what an earlier resize-window left
				own = ""
			}
			hold.own = own
		}
		if !held || hold.size != want {
			if err := b.D.ResizeWindow(ctx, win, uint16(want[0]), uint16(want[1])); err != nil {
				log.Printf("tmux resize %s for Rex: %v", win, err)
				return false
			}
		}
		hold.size = want
		hold.noHub = false
		hold.manual = false
		b.mu.Lock()
		b.holds[win] = hold
		b.mu.Unlock()
		return true
	case !rexWins && held:
		if err := b.D.SetOption(ctx, "window", win, "window-size", hold.own); err != nil {
			if b.windowGone(win, err) {
				b.dropHold(win)
				return false
			}
			log.Printf("tmux window-size of %s: %v", win, err)
			return false
		}
		b.dropHold(win)
		if !shared && wanted {
			if w := b.snapshot(); w != nil && w.ByTmuxWin[win] != nil {
				b.resizeHubWindow(ctx, w.ByTmuxWin[win].SessionKey, win, want[0], want[1])
			}
		}
		return true
	}
	return false
}

// watchClients follows the native clients, their keys and their focus, and
// arbitrates every window they or Rex hold, until ctx ends.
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
			clear(b.nativeSess)
			b.mu.Unlock()
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		clients, err := b.D.Clients(cctx)
		if err != nil {
			cancel()
			continue
		}
		natives := nativeUses(clients)
		sessions := nativeSessions(clients)
		b.mu.Lock()
		b.nativeSess = sessions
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

// nativeUses is how the native clients use each tmux window they show. Only
// a client whose terminal has the focus counts as using it: a key pressed in
// a terminal that lost the focus since says nothing about the one that has
// it now.
func nativeUses(clients []tmuxctl.Client) map[string]nativeUse {
	natives := map[string]nativeUse{}
	for _, c := range clients {
		if c.Control || c.Window == "" {
			continue
		}
		n := natives[c.Window]
		if c.Focused {
			n.focused = true
			if at := time.Unix(c.Activity, 0); at.After(n.at) {
				n.at = at
			}
		}
		natives[c.Window] = n
	}
	return natives
}

// nativeSessions is the sessions that native clients are attached to.
func nativeSessions(clients []tmuxctl.Client) map[string]bool {
	out := map[string]bool{}
	for _, c := range clients {
		if !c.Control && c.Session != "" {
			out[c.Session] = true
		}
	}
	return out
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
