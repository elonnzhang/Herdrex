package tmux

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// DataSource serves rex.data.terminal.v1 streams for tmux panes.
func (b *Backend) DataSource(ctx context.Context, _ *server.Client, r server.DataRequest) (func(context.Context, *server.DataStream), error) {
	if r.DataRefID != "terminal" {
		return nil, rex.NewError("not_found", "block has no data source "+r.DataRefID, 404)
	}
	addr, _, err := b.checkBlockInSession(ctx, r.SessionID, r.BlockID)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, st *server.DataStream) {
		if st.Send(ctx, termstream.BlankSnapshot) != nil {
			return
		}
		b.streamTerminal(ctx, r.BlockID, addr, st)
	}, nil
}

func (b *Backend) streamTerminal(ctx context.Context, block, addr string, st *server.DataStream) {
	w := b.snapshot()
	var sid string
	if w != nil {
		sid = w.SessOf[addr]
	}
	if sid == "" {
		st.Close(rex.CloseBlockClosed, "block closed")
		return
	}
	h, err := b.acquireHub(ctx, sid)
	if err != nil {
		log.Printf("tmux attach %s: %v", sid, err)
		b.closeStreamForErr(st, err)
		return
	}
	defer b.releaseHub(h)

	v := newViewer()
	mon, err := b.attachMonitor(ctx, h, addr, block, v)
	if err != nil {
		log.Printf("tmux monitor %s: %v", addr, err)
		b.closeStreamForErr(st, err)
		return
	}
	defer b.detachMonitor(mon, v)
	capt, cancel, err := h.conn.SubscribeAndCapture(ctx, addr, v.push, v.resized)
	if err != nil {
		log.Printf("tmux capture %s: %v", addr, err)
		b.closeStreamForErr(st, err)
		return
	}
	defer cancel()

	var curCols, curRows int
	sendSize := func(cols, rows int) error {
		curCols, curRows = cols, rows
		cell := b.cellSize(block)
		return st.Send(ctx, termstream.Resize(st.Nonce, cols, rows, int(cell.CellWidthPx), int(cell.CellHeightPx), b.Owner(block)))
	}
	if err := sendSize(capt.Width, capt.Height); err != nil {
		return
	}
	if t := b.theme(block); t != nil {
		if st.Send(ctx, termstream.Theme(st.Nonce, t)) != nil {
			return
		}
	}
	if st.Send(ctx, renderInitialSnapshot(capt)) != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.conn.Done():
			b.finishStream(st, addr)
			return
		case <-v.over:
			st.Close(rex.CloseReconnectRequired, "data reconnect required")
			return
		case c := <-v.out:
			// A size comes in order with the output, so what the program
			// draws at a new size reaches a terminal of that size.
			switch {
			case !c.resize:
				if st.Send(ctx, c.data) != nil {
					return
				}
			case c.cols != curCols || c.rows != curRows:
				if sendSize(c.cols, c.rows) != nil {
					return
				}
			}
		case n := <-v.notices:
			switch n.kind {
			case noticeTheme:
				if st.Send(ctx, termstream.Theme(st.Nonce, n.theme)) != nil {
					return
				}
			case noticeRaw:
				if st.Send(ctx, n.raw) != nil {
					return
				}
			case noticeClosed:
				b.finishStream(st, addr)
				return
			}
		}
	}
}

// finishStream ends a stream whose pane or session is gone.
func (b *Backend) finishStream(st *server.DataStream, addr string) {
	qctx, cancel := context.WithTimeout(context.Background(), 2e9)
	defer cancel()
	if err := b.Refresh(qctx); err == nil {
		if w := b.snapshot(); w != nil && w.ByAddr[addr] != nil {
			st.Close(rex.CloseReconnectRequired, "data reconnect required")
			return
		}
	}
	_ = st.Send(qctx, termstream.ChildExited(st.Nonce, 0))
	st.Close(rex.CloseBlockClosed, "block closed")
}

func (b *Backend) closeStreamForErr(st *server.DataStream, err error) {
	if tmuxctl.IsNotFound(err) || strings.Contains(strings.ToLower(err.Error()), "not found") {
		st.Close(rex.CloseBlockClosed, "block closed")
		return
	}
	st.Close(rex.CloseProviderFailed, "data provider failed")
}

// cellSize is the cell size Common last applied to the block, or the default.
func (b *Backend) cellSize(block string) backend.Size {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cellSizeLocked(block)
}

// cellSizeLocked is cellSize with b.mu held.
func (b *Backend) cellSizeLocked(block string) backend.Size {
	if d, ok := b.sizes[block]; ok && d.CellWidthPx > 0 && d.CellHeightPx > 0 {
		return d
	}
	return backend.Size{CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
}

// renderInitialSnapshot paints what a pane shows into a client that has
// nothing yet: the history above the screen, the screen, the alternate
// screen when the program uses one, the cursor and the modes.
func renderInitialSnapshot(c tmuxctl.PaneCapture) []byte {
	var out bytes.Buffer
	out.WriteString("\x1b[?2026h\x1b[0m\x1b[r")
	height := max(c.Height, 1)
	if len(c.History) > 0 {
		out.WriteString("\x1b[H\x1b[2J")
		for i, row := range c.History {
			if i > 0 {
				out.WriteString("\x1b[0m\r\n")
			}
			out.Write(row)
		}
		out.WriteString("\x1b[0m")
		out.WriteString(strings.Repeat("\r\n", height))
	}
	out.WriteString("\x1b[H\x1b[2J")
	width := max(c.Width, 1)
	paint := func(rows [][]byte, cy, cx int) {
		// capture-pane without -N trims trailing spaces, so pre-fill up to
		// the cursor column on the cursor row with default-colored spaces
		// before painting any rows (whose SGR attributes carry across lines
		// in tmux's capture-pane -e output).
		if cy >= 0 && cy < len(rows) && cx > 0 {
			fmt.Fprintf(&out, "\x1b[%d;1H%s", cy+1, strings.Repeat(" ", min(cx, width)))
		}
		for i, row := range rows {
			if len(row) == 0 {
				continue
			}
			fmt.Fprintf(&out, "\x1b[%d;1H", i+1)
			out.Write(row)
		}
		out.WriteString("\x1b[0m")
	}
	if c.AlternateOn {
		paint(c.NormalVisible, c.SavedCursorY, c.SavedCursorX)
		fmt.Fprintf(&out, "\x1b[%d;%dH", c.SavedCursorY+1, c.SavedCursorX+1)
		out.WriteString("\x1b[?1049h\x1b[H\x1b[2J")
		paint(c.AltVisible, c.CursorY, c.CursorX)
	} else {
		paint(c.NormalVisible, c.CursorY, c.CursorX)
	}
	fmt.Fprintf(&out, "\x1b[%d;%dH", c.CursorY+1, c.CursorX+1)
	if c.CursorVisible {
		out.WriteString("\x1b[?25h")
	} else {
		out.WriteString("\x1b[?25l")
	}
	if c.BracketPaste {
		out.WriteString("\x1b[?2004h")
	}
	switch {
	case c.MouseAll:
		out.WriteString("\x1b[?1003h\x1b[?1006h")
	case c.MouseButton:
		out.WriteString("\x1b[?1002h\x1b[?1006h")
	case c.MouseAny:
		out.WriteString("\x1b[?1000h\x1b[?1006h")
	}
	out.WriteString("\x1b[?2026l")
	return out.Bytes()
}
