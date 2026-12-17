package hcbridge

import (
	"context"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

type desiredSize struct {
	client  string
	size    termSize
	updated time.Time
}

func (b *Bridge) owner(block string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.owners[block]
}

func (b *Bridge) claim(c *rexsvr.Client, sid string, blocks []string) {
	if c == nil || len(blocks) == 0 {
		return
	}
	type lateEvent struct {
		sid, block, prev, sk string
	}
	var late []lateEvent
	b.mu.Lock()
	w := b.world
	for _, id := range blocks {
		prev := b.owners[id]
		b.owners[id] = c.ID
		// If Watch already ran Refresh and emitted createdEvents for this block
		// before claim ran, emit block_owner_changed now so clients learn the owner.
		if w != nil && prev != c.ID {
			if addr, ok := b.IDs.Herdr(id); ok && w.ByAddr[addr] != nil {
				sk := w.SessOf[addr]
				sID := sid
				if sID == "" && sk != "" {
					sID = b.IDs.Rex("session", sk)
				}
				if sID != "" && sk != "" {
					late = append(late, lateEvent{sid: sID, block: id, prev: prev, sk: sk})
				}
			}
		}
	}
	b.mu.Unlock()
	if len(late) > 0 {
		touched := map[string]bool{}
		for _, e := range late {
			ev := map[string]any{
				"block_id": e.block,
				"owner":    c.ID,
				"reason":   "create",
			}
			if e.prev != "" {
				ev["previous"] = e.prev
			}
			b.srv.SessionEvent(e.sid, "block_owner_changed", ev)
			touched[e.sk] = true
		}
		for sk := range touched {
			b.bump(sk)
		}
	}
}

func (b *Bridge) release(c *rexsvr.Client) {
	b.mu.Lock()
	var gone []string
	for id, o := range b.owners {
		if o == c.ID {
			gone = append(gone, id)
			delete(b.owners, id)
		}
	}
	w := b.world
	b.mu.Unlock()
	touched := map[string]bool{}
	for _, id := range gone {
		if w == nil {
			continue
		}
		addr, ok := b.IDs.Herdr(id)
		if !ok {
			continue
		}
		if sk := w.SessOf[addr]; sk != "" {
			sid := b.IDs.Rex("session", sk)
			b.srv.SessionEvent(sid, "block_owner_changed", map[string]any{
				"block_id": id,
				"previous": c.ID,
				"reason":   "disconnect",
			})
			b.applyOwnerSize(sid, id, addr)
			touched[sk] = true
		}
	}
	for sk := range touched {
		b.bump(sk)
	}
}

func (b *Bridge) releaseSession(c *rexsvr.Client, sid string) {
	if c == nil || sid == "" {
		return
	}
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return
	}
	type released struct {
		id, addr string
	}
	b.mu.Lock()
	w := b.world
	var gone []released
	if w != nil {
		for id, o := range b.owners {
			if o != c.ID {
				continue
			}
			addr, ok := b.IDs.Herdr(id)
			if !ok || w.SessOf[addr] != sk {
				continue
			}
			delete(b.owners, id)
			gone = append(gone, released{id: id, addr: addr})
		}
	}
	b.mu.Unlock()
	for _, g := range gone {
		b.srv.SessionEvent(sid, "block_owner_changed", map[string]any{
			"block_id": g.id,
			"previous": c.ID,
			"reason":   "disown",
		})
		b.applyOwnerSize(sid, g.id, g.addr)
	}
	if len(gone) > 0 {
		b.bump(sk)
	}
}

func (b *Bridge) recordDesired(block, client string, s termSize) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := []desiredSize{{client: client, size: s, updated: time.Now()}}
	for _, d := range b.desired[block] {
		if d.client != client {
			list = append(list, d)
		}
	}
	b.desired[block] = list
}

func (b *Bridge) ownerDesired(block string) (termSize, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	owner := b.owners[block]
	for _, d := range b.desired[block] {
		if d.client == owner || owner == "" {
			return d.size, true
		}
	}
	return termSize{}, false
}

func (b *Bridge) clientDesired(block, client string) (termSize, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.desired[block] {
		if d.client == client {
			return d.size, true
		}
	}
	return termSize{}, false
}

func (b *Bridge) forgetClient(client string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.clientSess, client)
	for block, list := range b.desired {
		out := list[:0]
		for _, d := range list {
			if d.client != client {
				out = append(out, d)
			}
		}
		b.desired[block] = out
	}
}

func (b *Bridge) applyOwnerSize(sid, block, addr string) bool {
	h := b.hub(addr)
	s, ok := b.ownerDesired(block)
	if h == nil || !ok || h.currentSize() == s {
		return false
	}
	h.applySize(s)
	b.sizeChanged(sid, block, s, b.owner(block))
	return true
}

func (b *Bridge) sizeChanged(sid, block string, s termSize, by string) {
	var owner any
	if by != "" {
		owner = map[string]any{}
	}
	emitBlockEvent(b.srv.SessionEvent, sid, block, "size_changed", map[string]any{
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

func hOwnBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	mode := p.str("mode")
	if mode == "" {
		mode = "take"
	}
	if mode != "take" && mode != "request" {
		return nil, rex.NewError("bad_request", `unknown mode "`+mode+`": expected "take" or "request"`, 400)
	}
	raw, _ := p["block_ids"].([]any)
	var ids []string
	for _, x := range raw {
		id, _ := x.(string)
		if _, _, err := b.checkBlockInSession(ctx, sid, id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if len(raw) == 0 {
		w, err := b.current(ctx)
		if err != nil {
			return nil, err
		}
		if w == nil || w.BySess[sk] == nil {
			if err := b.Refresh(ctx); err != nil {
				return nil, err
			}
			w = b.snapshot()
		}
		s := w.BySess[sk]
		if s == nil {
			return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
		}
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				ids = append(ids, b.IDs.Rex("block", blk.Addr))
			}
		}
	}
	out, changed := []map[string]any{}, false
	for _, id := range ids {
		b.mu.Lock()
		prev := b.owners[id]
		set := prev != c.ID && (mode == "take" || prev == "")
		if set {
			b.owners[id] = c.ID
		}
		owner := b.owners[id]
		b.mu.Unlock()
		if set {
			ev := map[string]any{"block_id": id, "owner": c.ID, "reason": mode}
			if prev != "" {
				ev["previous"] = prev
			}
			b.srv.SessionEvent(sid, "block_owner_changed", ev)
			changed = true
			if addr, err := b.hcID(id, "block"); err == nil {
				b.applyOwnerSize(sid, id, addr)
			}
		}
		item := map[string]any{"block_id": id}
		if owner != "" {
			item["owner"] = owner
		}
		out = append(out, item)
	}
	if changed {
		b.bump(sk)
	}
	return map[string]any{"blocks": out}, nil
}

func hDisownBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	if !c.Attached(sid) {
		return nil, rex.NewError(rex.CodeBadRequest, "connection is not attached to this session", 400)
	}
	raw, _ := p["block_ids"].([]any)
	var ids []string
	for _, x := range raw {
		id, _ := x.(string)
		if _, err := b.hcID(id, "block"); err != nil {
			return nil, err
		}
		if _, _, err := b.checkBlockInSession(ctx, sid, id); err != nil {
			if re, ok := err.(*rex.Error); ok && re.Code == rex.CodeNotFound {
				return nil, rex.NewError(rex.CodeBadRequest, "block "+id+" is not in session "+sid, 400)
			}
			return nil, err
		}
		ids = append(ids, id)
	}
	if len(raw) == 0 {
		w, err := b.current(ctx)
		if err != nil {
			return nil, err
		}
		if w == nil || w.BySess[sk] == nil {
			if err := b.Refresh(ctx); err != nil {
				return nil, err
			}
			w = b.snapshot()
		}
		s := w.BySess[sk]
		if s == nil {
			return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
		}
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				ids = append(ids, b.IDs.Rex("block", blk.Addr))
			}
		}
	}
	out, changed := []map[string]any{}, false
	for _, id := range ids {
		b.mu.Lock()
		mine := b.owners[id] == c.ID
		if mine {
			delete(b.owners, id)
		}
		owner := b.owners[id]
		b.mu.Unlock()
		if mine {
			changed = true
			b.srv.SessionEvent(sid, "block_owner_changed", map[string]any{
				"block_id": id,
				"previous": c.ID,
				"reason":   "disown",
			})
			if addr, err := b.hcID(id, "block"); err == nil {
				b.applyOwnerSize(sid, id, addr)
			}
		}
		item := map[string]any{"block_id": id}
		if owner != "" {
			item["owner"] = owner
		}
		out = append(out, item)
	}
	if changed {
		b.bump(sk)
	}
	return map[string]any{"blocks": out}, nil
}

func termResize(ctx context.Context, b *Bridge, c *rexsvr.Client, sid, block, addr string, args P) (any, error) {
	cols, okc := args["columns"].(float64)
	rows, okr := args["rows"].(float64)
	if !okc || !okr || cols < 1 || rows < 1 || cols > 65535 || rows > 65535 {
		return nil, rex.NewError("bad_request", "resize needs columns and rows between 1 and 65535", 400)
	}
	s := termSize{Cols: uint16(cols), Rows: uint16(rows), CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
	if prev, ok := b.clientDesired(block, c.ID); ok {
		s.CellWidthPx, s.CellHeightPx = prev.CellWidthPx, prev.CellHeightPx
	}
	if w, ok := args["cell_width_px"].(float64); ok && w > 0 {
		s.CellWidthPx = uint32(w)
	}
	if h, ok := args["cell_height_px"].(float64); ok && h > 0 {
		s.CellHeightPx = uint32(h)
	}
	b.recordDesired(block, c.ID, s)
	if o := b.owner(block); o == "" || o == c.ID {
		b.applyOwnerSize(sid, block, addr)
	}
	return map[string]any{}, nil
}

func termSizeQuery(ctx context.Context, b *Bridge, block, addr string) (any, error) {
	s := termSize{Cols: defaultCols, Rows: defaultRows, CellWidthPx: defaultCellW, CellHeightPx: defaultCellH}
	if h := b.hub(addr); h != nil {
		s = h.currentSize()
	} else if d, ok := b.ownerDesired(block); ok {
		s = d
	}
	var owner any
	if o := b.owner(block); o != "" {
		owner = o
	}
	b.mu.Lock()
	list := []map[string]any{}
	for _, d := range b.desired[block] {
		list = append(list, map[string]any{
			"client_id":  d.client,
			"columns":    d.size.Cols,
			"rows":       d.size.Rows,
			"updated_at": d.updated.UTC().Format(time.RFC3339Nano),
		})
	}
	b.mu.Unlock()
	return map[string]any{
		"columns":        s.Cols,
		"rows":           s.Rows,
		"cell_width_px":  s.CellWidthPx,
		"cell_height_px": s.CellHeightPx,
		"owner":          owner,
		"desired":        list,
	}, nil
}
