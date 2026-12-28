package viewer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"
)

// A Term is the terminal the program draws on.
type Term interface {
	io.ReadWriter
	// Size is the terminal's columns and rows.
	Size() (w, h int, err error)
	// Resized delivers a value each time the terminal changes size.
	Resized() <-chan os.Signal
}

// Run shows items from index on term until a key closes the viewer, ctx
// ends, or term's input ends. With control set, it answers viewer.open
// there, and removes DropDir(control) when it returns.
func Run(ctx context.Context, term Term, items []Item, index int, control string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v := New(items, index)
	// Requests from the control socket reach v only in the loop below.
	opens := make(chan openRequest)
	calls := make(chan callRequest)
	closeCh := make(chan struct{}, 1)
	if control != "" {
		stop, err := ListenControl(control, func(items []Item, index int) (bool, error) {
			req := openRequest{items, index, make(chan openResult, 1)}
			select {
			case opens <- req:
			case <-ctx.Done():
				return false, &ErrRefused{Reason: "the viewer closed"}
			}
			r := <-req.done
			return r.declined, r.err
		}, func(method string, args json.RawMessage) (any, func(), error) {
			req := callRequest{method: method, args: args, done: make(chan callResult, 1)}
			select {
			case calls <- req:
			case <-ctx.Done():
				return nil, nil, &ErrConflict{Reason: "conflict: the block's user interface is not running"}
			}
			r := <-req.done
			var after func()
			if r.closeViewer {
				after = func() {
					select {
					case closeCh <- struct{}{}:
					default:
					}
				}
			}
			return r.result, after, r.err
		})
		if err != nil {
			return fmt.Errorf("listening on %s: %w", control, err)
		}
		defer stop()
		defer os.RemoveAll(DropDir(control))
	}

	io.WriteString(term, "\x1b[?1049h\x1b[?25l\x1b[?7l")
	defer io.WriteString(term, "\x1b[?7h\x1b[?25h\x1b[?1049l")

	input := make(chan []byte)
	go func() {
		defer close(input)
		buf := make([]byte, 4096)
		for {
			n, err := term.Read(buf)
			if n > 0 {
				input <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()

	title := ""
	draw := func() {
		w, h, err := term.Size()
		if err != nil || w <= 0 || h <= 0 {
			w, h = 80, 24
		}
		var b strings.Builder
		if t := v.Title(); t != title {
			title = t
			fmt.Fprintf(&b, "\x1b]2;%s\x07", sanitize(t))
		}
		for i, line := range v.Screen(w, h) {
			fmt.Fprintf(&b, "\x1b[%d;1H%s", i+1, line)
		}
		io.WriteString(term, b.String())
	}
	draw()

	var pending []byte
	escWait := time.NewTimer(time.Hour)
	escWait.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-term.Resized():
			draw()
		case req := <-opens:
			declined, err := Check(req.items, req.index)
			if err == nil && !declined {
				v.Open(req.items, req.index)
				draw()
			}
			req.done <- openResult{declined, err}
		case <-closeCh:
			return nil
		case req := <-calls:
			res, closeViewer, err := v.Do(req.method, req.args)
			if err == nil && !closeViewer {
				draw()
			}
			req.done <- callResult{result: res, closeViewer: closeViewer, err: err}
		case <-escWait.C:
			if len(pending) > 0 {
				// A lone escape is the escape key; a cut-off escape sequence
				// or rune is dropped so it cannot swallow the next key.
				lone := string(pending) == "\x1b"
				pending = nil
				if lone && v.Key("escape") {
					return nil
				}
				draw()
			}
		case data, ok := <-input:
			if !ok {
				return nil
			}
			keys, rest := decodeKeys(append(pending, data...))
			pending = rest
			for _, k := range keys {
				if v.Key(k) {
					return nil
				}
			}
			if len(pending) > 0 {
				escWait.Reset(30 * time.Millisecond)
			} else {
				stopTimer(escWait)
			}
			draw()
		}
	}
}

// stopTimer stops t and drains its channel if it has already fired.
func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

type openRequest struct {
	items []Item
	index int
	done  chan openResult
}

type openResult struct {
	declined bool
	err      error
}

type callRequest struct {
	method string
	args   json.RawMessage
	done   chan callResult
}

type callResult struct {
	result      any
	closeViewer bool
	err         error
}

// signalResized is a channel that delivers sig.
func signalResized(sig ...os.Signal) <-chan os.Signal {
	c := make(chan os.Signal, 1)
	if len(sig) > 0 {
		signal.Notify(c, sig...)
	}
	return c
}
