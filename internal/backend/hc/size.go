package hc

import (
	"context"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// sizeOf is the size Common last applied to a block.
func (b *Backend) sizeOf(block string) (backend.Size, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.sizes[block]
	return s, ok
}

// BlockSize reports a block's size: the live terminal's when a hub is open,
// else the one Common last applied, else the terminal's own or 80x24.
func (b *Backend) BlockSize(ctx context.Context, t backend.BlockTarget) (backend.Size, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return backend.Size{}, err
	}
	if h := b.hub(addr); h != nil {
		return h.currentSize(), nil
	}
	if s, ok := b.sizeOf(t.BlockID); ok {
		return s, nil
	}
	s := backend.Size{Cols: defaultCols, Rows: defaultRows, CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
	if blk := w.ByAddr[addr]; blk != nil && blk.Terminal.Cols > 0 && blk.Terminal.Rows > 0 {
		s.Cols, s.Rows = blk.Terminal.Cols, blk.Terminal.Rows
	}
	return s, nil
}

// ApplyBlockSize records the size and, when a hub is open on the terminal,
// resizes its PTY. It reports whether the block's effective size changed.
func (b *Backend) ApplyBlockSize(ctx context.Context, t backend.BlockTarget, s backend.Size) (bool, error) {
	if s.Cols < 1 || s.Rows < 1 {
		return false, rex.NewError(rex.CodeBadRequest, "a size needs columns and rows", 400)
	}
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return false, err
	}
	h := b.hub(addr)
	var cur backend.Size
	b.mu.Lock()
	if h != nil {
		cur = h.currentSize()
	} else if prev, ok := b.sizes[t.BlockID]; ok {
		cur = prev
	} else {
		cur = backend.Size{Cols: defaultCols, Rows: defaultRows, CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
		if blk := w.ByAddr[addr]; blk != nil && blk.Terminal.Cols > 0 && blk.Terminal.Rows > 0 {
			cur.Cols, cur.Rows = blk.Terminal.Cols, blk.Terminal.Rows
		}
	}
	b.sizes[t.BlockID] = s
	b.mu.Unlock()
	if cur == s {
		return false, nil
	}
	if h != nil {
		h.applySize(s)
	}
	return true, nil
}

// OwnersChanged gives the session a new revision when a block's owner
// changes, since views report blocks[].owner.
func (b *Backend) OwnersChanged(sessionID string) {
	if sk, err := b.hcID(sessionID, "session"); err == nil {
		b.bump(sk)
	}
}

func (b *Backend) sizeChanged(sid, block string, s backend.Size, by string) {
	var owner any
	if by != "" {
		owner = map[string]any{}
	}
	emitBlockEvent(b.Srv.SessionEvent, sid, block, "size_changed", map[string]any{
		"columns":        s.Cols,
		"rows":           s.Rows,
		"cell_width_px":  s.CellWidthPx,
		"cell_height_px": s.CellHeightPx,
		"owner":          owner,
	})
}

func emitBlockEvent(send func(string, string, any), sid, block, name string, payload any) {
	send(sid, "block_event", map[string]any{
		"block_id":     block,
		"creator_name": rex.TerminalCreator,
		"name":         name,
		"payload":      payload,
	})
}
