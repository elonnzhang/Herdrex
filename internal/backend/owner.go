package backend

import (
	"context"
	"slices"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A block's owner is the client whose size it follows, as on the real
// server: every client reports the size it wants with resize, and the block
// takes its owner's, or the newest one while it has no owner. Rex.app takes
// its blocks on attach and retries until session.own_block succeeds.

// Default cell size in pixels, for clients that report none.
const defaultCellW, defaultCellH = 8, 16

type desiredSize struct {
	client  string
	size    Size
	updated time.Time
}

// OwnerWatcher is implemented by a backend whose views must change when a
// block's owner does, since they report blocks[].owner.
type OwnerWatcher interface {
	OwnersChanged(sessionID string)
}

func (c *Common) SessionOwnBlock(ctx context.Context, cl *server.Client, p *SessionOwnBlockParams) (*SessionOwnBlockResult, error) {
	mode := "take"
	if p.Mode != nil && *p.Mode != "" {
		mode = *p.Mode
	}
	if mode != "take" && mode != "request" {
		return nil, badRequest(`unknown mode "` + mode + `": expected "take" or "request"`)
	}
	ids, err := c.sessionBlocks(ctx, cl, p.SessionID, p.BlockIDs)
	if err != nil {
		return nil, err
	}
	res := &SessionOwnBlockResult{Blocks: []SessionDisownBlockResultBlockInfo{}}
	changed := false
	for _, id := range ids {
		c.mu.Lock()
		c.blockSession[id] = p.SessionID
		prev := c.owners[id]
		set := prev != cl.ID && (mode == "take" || prev == "")
		if set {
			c.owners[id] = cl.ID
			c.removeWaiterLocked(id, cl.ID)
		} else if mode == "request" && prev != "" && prev != cl.ID {
			if !slices.Contains(c.waiters[id], cl.ID) {
				c.waiters[id] = append(c.waiters[id], cl.ID)
			}
		}
		owner := c.owners[id]
		c.mu.Unlock()
		if set {
			ev := map[string]any{"block_id": id, "owner": cl.ID, "reason": mode}
			if prev != "" {
				ev["previous"] = prev
			}
			c.Srv.SessionEvent(p.SessionID, "block_owner_changed", ev)
			c.applyOwnerSize(ctx, BlockTarget{p.SessionID, id}, nil)
			changed = true
		}
		res.Blocks = append(res.Blocks, ownerItem(id, owner))
	}
	if changed {
		c.ownersChanged(p.SessionID)
	}
	return res, nil
}

// ClaimCreated makes c the owner of blocks it just created in session sid,
// as the real server does, unless another client already took them. Call
// it once the blocks are in the implementation's view.
func (c *Common) ClaimCreated(cl *server.Client, sid string, blockIDs ...string) {
	if cl == nil || c.Srv == nil {
		return
	}
	var claimed []string
	c.mu.Lock()
	for _, id := range blockIDs {
		c.blockSession[id] = sid
		if c.owners[id] == "" {
			c.owners[id] = cl.ID
			claimed = append(claimed, id)
		}
	}
	c.mu.Unlock()
	for _, id := range claimed {
		c.Srv.SessionEvent(sid, "block_owner_changed", map[string]any{"block_id": id, "owner": cl.ID, "reason": "create"})
		c.applyOwnerSize(context.Background(), BlockTarget{sid, id}, nil)
	}
	if len(claimed) > 0 {
		c.ownersChanged(sid)
	}
}

// SessionDisownBlock gives up the caller's blocks, handing each to the next
// waiting client if there is one. Blocks owned by others are left alone; the
// result lists each block with its owner after the call.
func (c *Common) SessionDisownBlock(ctx context.Context, cl *server.Client, p *SessionDisownBlockParams) (*SessionDisownBlockResult, error) {
	ids, err := c.sessionBlocks(ctx, cl, p.SessionID, p.BlockIDs)
	if err != nil {
		return nil, err
	}
	attached := c.attachedClients(p.SessionID, cl.ID)
	res := &SessionDisownBlockResult{Blocks: []SessionDisownBlockResultBlockInfo{}}
	changed := false
	for _, id := range ids {
		c.mu.Lock()
		c.removeWaiterLocked(id, cl.ID)
		mine := c.owners[id] == cl.ID
		next := ""
		if mine {
			next = c.handOnLocked(id, attached)
		}
		owner := c.owners[id]
		c.mu.Unlock()
		if mine {
			c.handedOn(ctx, p.SessionID, id, cl.ID, next, "disown")
			changed = true
		}
		res.Blocks = append(res.Blocks, ownerItem(id, owner))
	}
	if changed {
		c.ownersChanged(p.SessionID)
	}
	return res, nil
}

// sessionBlocks checks that the caller is attached to the session and that
// each of ids is one of its blocks. No ids means every block in it.
func (c *Common) sessionBlocks(ctx context.Context, cl *server.Client, sid string, ids []string) ([]string, error) {
	if sid == "" {
		return nil, badRequest("session_id is required")
	}
	v, err := c.Self.SessionView(ctx, cl, &SessionViewParams{SessionID: sid})
	if err != nil {
		return nil, err
	}
	if !cl.Attached(sid) {
		return nil, badRequest("connection is not attached to this session")
	}
	all := blocksOf(v)
	if len(ids) == 0 {
		return all, nil
	}
	for _, id := range ids {
		if !slices.Contains(all, id) {
			return nil, badRequest("block " + id + " is not in session " + sid)
		}
	}
	return ids, nil
}

// release drops what a client owns and waits for, in one session or, when
// sid is empty, in all, handing each block to its next waiting client.
func (c *Common) release(cl *server.Client, sid, reason string) {
	if c.Srv == nil {
		return
	}
	attached := map[string]map[string]bool{}
	c.mu.Lock()
	var owned []string
	for id := range c.waiters {
		if sid == "" || c.blockSession[id] == sid {
			c.removeWaiterLocked(id, cl.ID)
		}
	}
	// Every block the client owns, not only those recorded in sid: one may
	// have moved into sid without Common seeing it. The loop below keeps
	// those still in a session the client is attached to.
	for id, o := range c.owners {
		if o == cl.ID {
			owned = append(owned, id)
		}
	}
	c.mu.Unlock()
	if len(owned) == 0 {
		return
	}
	touched := map[string]bool{}
	views := map[string]*View{}
	for _, id := range owned {
		c.mu.Lock()
		bs := c.blockSession[id]
		c.mu.Unlock()
		recorded := bs
		bs = c.currentSession(cl, id, bs, views)
		// Detaching from sid releases a block recorded in sid or found
		// there now, unless it is in another session the client is in.
		if sid != "" && bs != sid && (recorded != sid || cl.Attached(bs)) {
			continue
		}
		if attached[bs] == nil {
			attached[bs] = c.attachedClients(bs, cl.ID)
		}
		c.mu.Lock()
		if c.owners[id] != cl.ID {
			c.mu.Unlock()
			continue
		}
		next := c.handOnLocked(id, attached[bs])
		c.mu.Unlock()
		if bs != "" {
			c.handedOn(context.Background(), bs, id, cl.ID, next, reason)
			touched[bs] = true
		}
	}
	for s := range touched {
		c.ownersChanged(s)
	}
}

// currentSession is the session a block is in now: bs, the one Common
// recorded, unless bs no longer holds it, such as after a move the
// implementation made itself. Then it looks for the block in every session
// and records where it is. views caches the views it read.
func (c *Common) currentSession(cl *server.Client, block, bs string, views map[string]*View) string {
	ctx := context.Background()
	if bs != "" {
		v, ok := views[bs]
		if !ok {
			v, _ = c.Self.SessionView(ctx, cl, &SessionViewParams{SessionID: bs})
			views[bs] = v
		}
		if v != nil && hasBlock(v, "", block) {
			return bs
		}
	}
	sid := c.findBlockSession(ctx, cl, block)
	if sid == "" {
		return bs // closed: its old session still hears that it lost its owner
	}
	c.mu.Lock()
	if _, ok := c.blockSession[block]; ok {
		c.blockSession[block] = sid
	}
	c.mu.Unlock()
	return sid
}

// adoptBlocks records that the blocks of session sid are in it, after
// session.transfer_window moved a window there. A block whose owner is not
// attached to sid goes to its oldest waiting client that is, or to nobody;
// waiters not attached to sid stop waiting.
func (c *Common) adoptBlocks(ctx context.Context, cl *server.Client, sid string) {
	if c.Srv == nil || sid == "" {
		return
	}
	v, err := c.Self.SessionView(ctx, cl, &SessionViewParams{SessionID: sid})
	if err != nil {
		return
	}
	attached := c.attachedClients(sid, "")
	changed := false
	for _, id := range blocksOf(v) {
		c.mu.Lock()
		_, tracked := c.blockSession[id]
		owner := c.owners[id]
		if !tracked && owner == "" && len(c.waiters[id]) == 0 {
			c.mu.Unlock()
			continue
		}
		c.blockSession[id] = sid
		next, moved := "", owner != "" && !attached[owner]
		if moved {
			next = c.handOnLocked(id, attached)
		} else {
			list := slices.DeleteFunc(c.waiters[id], func(w string) bool { return !attached[w] })
			if len(list) == 0 {
				delete(c.waiters, id)
			} else {
				c.waiters[id] = list
			}
		}
		c.mu.Unlock()
		if moved {
			c.handedOn(ctx, sid, id, owner, next, "disown")
			changed = true
		}
	}
	if changed {
		c.ownersChanged(sid)
	}
}

// handOnLocked gives a block to its oldest waiting client that is still
// attached, or leaves it without an owner, and returns the new owner.
func (c *Common) handOnLocked(block string, attached map[string]bool) string {
	list := c.waiters[block]
	next := ""
	for len(list) > 0 && next == "" {
		if attached[list[0]] {
			next = list[0]
		}
		list = list[1:]
	}
	if len(list) == 0 {
		delete(c.waiters, block)
	} else {
		c.waiters[block] = list
	}
	if next != "" {
		c.owners[block] = next
	} else {
		delete(c.owners, block)
	}
	return next
}

func (c *Common) handedOn(ctx context.Context, sid, block, prev, next, reason string) {
	ev := map[string]any{"block_id": block, "previous": prev, "reason": reason}
	if next != "" {
		ev["owner"] = next
		ev["reason"] = "request"
	}
	c.Srv.SessionEvent(sid, "block_owner_changed", ev)
	if next != "" {
		c.applyOwnerSize(ctx, BlockTarget{sid, block}, nil)
	}
}

func (c *Common) removeWaiterLocked(block, clientID string) {
	list := slices.DeleteFunc(c.waiters[block], func(id string) bool { return id == clientID })
	if len(list) == 0 {
		delete(c.waiters, block)
	} else {
		c.waiters[block] = list
	}
}

// attachedClients lists the clients attached to a session, other than skip.
func (c *Common) attachedClients(sid, skip string) map[string]bool {
	out := map[string]bool{}
	for _, cl := range c.Srv.Clients() {
		if cl.ID != skip && cl.Attached(sid) {
			out[cl.ID] = true
		}
	}
	return out
}

func (c *Common) ownersChanged(sid string) {
	if w, ok := c.Self.(OwnerWatcher); ok {
		w.OwnersChanged(sid)
	}
}

func ownerItem(block, owner string) SessionDisownBlockResultBlockInfo {
	it := SessionDisownBlockResultBlockInfo{BlockID: &block}
	if owner != "" {
		it.Owner = &owner
	}
	return it
}

// TerminalResize records the size the caller wants and, if the caller owns
// the block or nobody does, applies it through the implementation's Sizer.
func (c *Common) TerminalResize(ctx context.Context, cl *server.Client, t BlockTarget, p *TerminalResizeParams) error {
	if p.Columns < 1 || p.Rows < 1 || p.Columns > 65535 || p.Rows > 65535 {
		return badRequest("resize needs columns and rows between 1 and 65535")
	}
	if _, ok := c.Self.(Sizer); !ok {
		return notSupported(rex.TerminalCreator + ".resize")
	}
	// Resolve the session before recording the size, so that a made-up
	// block_id leaves nothing behind and size_changed goes to its session.
	sid, err := c.resolveBlockSession(ctx, cl, t)
	if err != nil {
		return err
	}
	t.SessionID = sid
	s := Size{Cols: uint16(p.Columns), Rows: uint16(p.Rows)}
	if p.CellWidthPx != nil && *p.CellWidthPx > 0 {
		s.CellWidthPx = uint32(*p.CellWidthPx)
	}
	if p.CellHeightPx != nil && *p.CellHeightPx > 0 {
		s.CellHeightPx = uint32(*p.CellHeightPx)
	}
	c.mu.Lock()
	c.wantLocked(cl.ID, t.BlockID, s)
	owner := c.owners[t.BlockID]
	c.mu.Unlock()
	if owner == "" || owner == cl.ID {
		return c.applyOwnerSize(ctx, t, cl)
	}
	return nil
}

// WantSize records the size cl wants for a block, as terminal.resize does,
// without applying it, such as the size a session.create layout asks for:
// ClaimCreated applies it once the block exists. A zero cell size keeps the
// client's previous one.
func (c *Common) WantSize(cl *server.Client, blockID string, s Size) {
	if cl == nil || s.Cols < 1 || s.Rows < 1 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wantLocked(cl.ID, blockID, s)
}

func (c *Common) wantLocked(clientID, blockID string, s Size) {
	cw, ch := uint32(defaultCellW), uint32(defaultCellH)
	list := []desiredSize{}
	for _, d := range c.desired[blockID] {
		if d.client == clientID {
			cw, ch = d.size.CellWidthPx, d.size.CellHeightPx
		} else {
			list = append(list, d)
		}
	}
	if s.CellWidthPx == 0 {
		s.CellWidthPx = cw
	}
	if s.CellHeightPx == 0 {
		s.CellHeightPx = ch
	}
	c.desired[blockID] = append([]desiredSize{{clientID, s, time.Now()}}, list...)
}

// applyOwnerSize resizes a block to what its owner, or with no owner the
// newest client, asked for, and announces a change.
func (c *Common) applyOwnerSize(ctx context.Context, t BlockTarget, caller *server.Client) error {
	sz, ok := c.Self.(Sizer)
	if !ok {
		return nil
	}
	c.mu.Lock()
	owner := c.owners[t.BlockID]
	var want *desiredSize
	for _, d := range c.desired[t.BlockID] {
		if owner == "" || d.client == owner {
			want = &d
			break
		}
	}
	c.mu.Unlock()
	if want == nil {
		return nil
	}
	changed, err := sz.ApplyBlockSize(ctx, t, want.size)
	if err != nil || !changed {
		return err
	}
	// As in Rex, a size a client asked for carries an owner object, even
	// for a block nobody owns.
	var by any
	if want.client != "" {
		by = map[string]any{}
	}
	payload := map[string]any{
		"columns":        want.size.Cols,
		"rows":           want.size.Rows,
		"cell_width_px":  want.size.CellWidthPx,
		"cell_height_px": want.size.CellHeightPx,
		"owner":          by,
	}
	if caller != nil {
		if p := caller.Principal(); p != nil {
			payload["principal"] = p
		}
	}
	if t.SessionID != "" {
		c.Srv.SessionEvent(t.SessionID, "block_event", map[string]any{
			"block_id": t.BlockID, "creator_name": rex.TerminalCreator, "name": "size_changed", "payload": payload,
		})
	}
	return nil
}

func (c *Common) TerminalSize(ctx context.Context, cl *server.Client, t BlockTarget) (*TerminalSizeResult, error) {
	if _, ok := c.Self.(Sizer); !ok {
		return nil, notSupported(rex.TerminalCreator + ".size")
	}
	sid, err := c.resolveBlockSession(ctx, cl, t)
	if err != nil {
		return nil, err
	}
	t.SessionID = sid
	sz := c.Self.(Sizer)
	s, err := sz.BlockSize(ctx, t)
	if err != nil {
		return nil, err
	}
	res := &TerminalSizeResult{
		Columns: int64(s.Cols), Rows: int64(s.Rows),
		CellWidthPx: int64(s.CellWidthPx), CellHeightPx: int64(s.CellHeightPx),
		Desired: []Desired{},
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if o := c.owners[t.BlockID]; o != "" {
		res.Owner = &o
	}
	for _, d := range c.desired[t.BlockID] {
		res.Desired = append(res.Desired, Desired{
			ClientID: &d.client, Columns: int64(d.size.Cols), Rows: int64(d.size.Rows),
			UpdatedAt: d.updated.UTC().Format(time.RFC3339Nano),
		})
	}
	return res, nil
}
