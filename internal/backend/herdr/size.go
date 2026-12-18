package herdr

import (
	"context"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Terminal sizes follow Rex's rule, which Common arbitrates: every client
// reports the size it wants with resize, and the terminal uses its owner's.
// A pane's PTY takes it only through a controlling hub; an observing hub
// keeps the layout size because another Herdr client sizes the PTY.

const defaultCellW, defaultCellH = 8, 16

// layoutSize is the pane's size in Herdr's own layout.
func (b *Backend) layoutSize(ctx context.Context, pane string) term.Size {
	cols, rows := b.paneSize(ctx, pane)
	return term.Size{Cols: uint16(cols), Rows: uint16(rows), CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
}

// blockPane resolves a block to its Herdr pane, checking that it is in the
// session when sid is set.
func (b *Backend) blockPane(ctx context.Context, sid, blockID string) (string, error) {
	if sid != "" {
		if _, err := b.herdrID(sid, "session"); err != nil {
			return "", err
		}
	}
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return "", err
	}
	if sid != "" {
		if _, err := b.checkBlockInSession(ctx, sid, blockID, pane); err != nil {
			return "", err
		}
	} else if b.H != nil && b.hub(pane) == nil {
		// Without a session there is nothing to check the block against
		// but Herdr itself; a hub means the pane was live a moment ago.
		if _, err := b.pane(ctx, pane); err != nil {
			if re, ok := err.(*rex.Error); ok && re.Code == rex.CodeNotFound {
				return "", rex.NewError(rex.CodeNotFound, "block not found", 404)
			}
			return "", err
		}
	}
	return pane, nil
}

// BlockSize reports the pane's PTY size while a hub holds it, else its size
// in Herdr's layout.
func (b *Backend) BlockSize(ctx context.Context, t backend.BlockTarget) (backend.Size, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return backend.Size{}, err
	}
	s := b.layoutSize(ctx, pane)
	if h := b.hub(pane); h != nil {
		s = h.current()
	}
	return backend.Size{Cols: s.Cols, Rows: s.Rows, CellWidthPx: s.CellWidthPx, CellHeightPx: s.CellHeightPx}, nil
}

// ApplyBlockSize resizes the pane's PTY through its controlling hub. Without
// one the size waits for the next hub, which starts at it.
func (b *Backend) ApplyBlockSize(ctx context.Context, t backend.BlockTarget, s backend.Size) (bool, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return false, err
	}
	ts := term.Size{Cols: s.Cols, Rows: s.Rows, CellWidthPx: s.CellWidthPx, CellHeightPx: s.CellHeightPx}
	b.mu.Lock()
	b.sizes[t.BlockID] = ts
	b.mu.Unlock()
	h := b.hub(pane)
	if h == nil || !h.control || h.current() == ts {
		return false, nil
	}
	h.apply(ts)
	return true, nil
}

// appliedSize is the size Common last applied to a block.
func (b *Backend) appliedSize(block string) (term.Size, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.sizes[block]
	return s, ok
}

// TerminalResize lets Common record and apply the size. A client reports its
// size after its own grid changed, which may have cut cells off its screen,
// and Herdr repaints by itself only when the PTY size changes, so a resize
// that leaves the PTY as it was asks for a full frame.
func (b *Backend) TerminalResize(ctx context.Context, c *rexsvr.Client, t backend.BlockTarget, p *backend.TerminalResizeParams) error {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	h := b.hub(pane)
	var before term.Size
	if h != nil {
		before = h.current()
	}
	if err := b.Common.TerminalResize(ctx, c, t, p); err != nil {
		return err
	}
	if h != nil && h.current() == before {
		h.repaint()
	}
	return nil
}

// OwnersChanged gives the session a new revision, since views report
// blocks[].owner.
func (b *Backend) OwnersChanged(sessionID string) {
	if ws, err := b.herdrID(sessionID, "session"); err == nil {
		b.bump(ws)
	}
}

func emitBlockEvent(send func(string, string, any), sid, block, name string, payload any) {
	send(sid, "block_event", map[string]any{
		"block_id": block, "creator_name": rex.TerminalCreator, "name": name, "payload": payload,
	})
}
