package bridge

import (
	"context"
	"maps"
	"slices"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Herdr has no notion of block owners, so the bridge keeps them. The owner is
// the client whose size a block follows; Rex.app takes its blocks on attach
// and retries until session.own_block succeeds.

func (b *Bridge) owner(block string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.owners[block]
}

func (b *Bridge) ownerChanged(sid string, ev map[string]any) {
	b.srv.SessionEvent(sid, "block_owner_changed", ev)
}

func (b *Bridge) addWaiterLocked(block, clientID string) {
	if slices.Contains(b.waiters[block], clientID) {
		return
	}
	b.waiters[block] = append(b.waiters[block], clientID)
}

func (b *Bridge) removeWaiterLocked(block, clientID string) {
	list := slices.DeleteFunc(b.waiters[block], func(id string) bool { return id == clientID })
	if len(list) == 0 {
		delete(b.waiters, block)
	} else {
		b.waiters[block] = list
	}
}

// nextWaiterLocked pops the oldest waiting client (FIFO) that is still connected
// and attached to sid. attached maps client ID -> true for connected clients
// attached to sid (built before locking b.mu).
func (b *Bridge) nextWaiterLocked(block string, attached map[string]bool) string {
	list := b.waiters[block]
	for len(list) > 0 {
		first := list[0]
		list = list[1:]
		if attached[first] {
			if len(list) == 0 {
				delete(b.waiters, block)
			} else {
				b.waiters[block] = list
			}
			return first
		}
	}
	delete(b.waiters, block)
	return ""
}

func (b *Bridge) attachedClients(sid string) map[string]bool {
	out := map[string]bool{}
	for _, cl := range b.srv.Clients() {
		if cl.Attached(sid) {
			out[cl.ID] = true
		}
	}
	return out
}

func hOwnBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	wid, err := b.herdrID(sid, "session")
	if err != nil {
		return nil, err
	}
	if !c.Attached(sid) {
		return nil, rex.NewError(rex.CodeBadRequest, "connection is not attached to this session", 400)
	}
	mode := p.str("mode")
	if mode == "" {
		mode = "take"
	}
	if mode != "take" && mode != "request" {
		return nil, rex.NewError("bad_request", `unknown mode "`+mode+`": expected "take" or "request"`, 400)
	}
	snap, err := b.fresh(ctx)
	if err != nil {
		return nil, err
	}
	inSession := map[string]bool{}
	for _, x := range snap.Panes {
		if x.WorkspaceID == wid {
			inSession[b.IDs.Rex("block", x.ID)] = true
		}
	}
	raw, _ := p["block_ids"].([]any)
	var ids []string
	for _, x := range raw {
		id, _ := x.(string)
		if _, err := b.herdrID(id, "block"); err != nil {
			return nil, err
		}
		if !inSession[id] {
			return nil, rex.NewError(rex.CodeBadRequest, "block "+id+" is not in session "+sid, 400)
		}
		ids = append(ids, id)
	}
	if len(raw) == 0 { // no IDs means every block in the session
		for _, x := range snap.Panes {
			if x.WorkspaceID == wid {
				ids = append(ids, b.IDs.Rex("block", x.ID))
			}
		}
	}
	out, changed := []map[string]any{}, false
	for _, id := range ids {
		b.mu.Lock()
		b.blockWS[id] = wid
		prev := b.owners[id]
		set := prev != c.ID && (mode == "take" || prev == "")
		if set {
			b.owners[id] = c.ID
			b.removeWaiterLocked(id, c.ID)
		} else if mode == "request" && prev != "" && prev != c.ID {
			b.addWaiterLocked(id, c.ID)
		}
		owner := b.owners[id]
		b.mu.Unlock()
		if set {
			ev := map[string]any{"block_id": id, "owner": c.ID, "reason": mode}
			if prev != "" {
				ev["previous"] = prev
			}
			b.ownerChanged(sid, ev)
			changed = true
			if pane, err := b.herdrID(id, "block"); err == nil {
				b.applyOwnerSize(sid, id, pane, nil)
			}
		}
		item := map[string]any{"block_id": id}
		if owner != "" {
			item["owner"] = owner
		}
		out = append(out, item)
	}
	if changed {
		b.bump(wid)
	}
	return map[string]any{"blocks": out}, nil
}

type handover struct {
	wid, sid, block, pane, next string
}

// release drops a disconnected client's blocks (handing them to any waiting
// attached client) and removes it from wait queues.
func (b *Bridge) release(c *rexsvr.Client) {
	// Snapshot connected clients before locking b.mu.
	clients := b.srv.Clients()
	isAttached := func(sid string) map[string]bool {
		out := map[string]bool{}
		for _, cl := range clients {
			if cl.ID != c.ID && cl.Attached(sid) {
				out[cl.ID] = true
			}
		}
		return out
	}

	b.mu.Lock()
	for id := range b.waiters {
		b.removeWaiterLocked(id, c.ID)
	}
	var owned []string
	for id, o := range b.owners {
		if o == c.ID {
			owned = append(owned, id)
		}
	}
	b.mu.Unlock()

	var changes []handover
	for _, id := range owned {
		pane, _ := b.IDs.Herdr(id)
		wid := b.blockWorkspace(id, pane)
		sid := ""
		if wid != "" {
			sid = b.IDs.Rex("session", wid)
		}
		att := map[string]bool{}
		if sid != "" {
			att = isAttached(sid)
		}
		b.mu.Lock()
		if b.owners[id] != c.ID {
			b.mu.Unlock()
			continue
		}
		next := b.nextWaiterLocked(id, att)
		if next != "" {
			b.owners[id] = next
		} else {
			delete(b.owners, id)
		}
		b.mu.Unlock()
		if wid != "" {
			changes = append(changes, handover{wid: wid, sid: sid, block: id, pane: pane, next: next})
		}
	}
	touched := map[string]bool{}
	for _, h := range changes {
		ev := map[string]any{"block_id": h.block, "previous": c.ID, "reason": "disconnect"}
		if h.next != "" {
			ev["owner"] = h.next
			ev["reason"] = "request"
		}
		b.ownerChanged(h.sid, ev)
		if h.next != "" {
			b.applyOwnerSize(h.sid, h.block, h.pane, nil)
		}
		touched[h.wid] = true
	}
	for wid := range touched {
		b.bump(wid)
	}
}

// releaseSession drops blocks owned by c in session sid when c detaches from
// sid, handing them to the next waiting client if any.
func (b *Bridge) releaseSession(c *rexsvr.Client, sid string) {
	wid, err := b.herdrID(sid, "session")
	if err != nil {
		return
	}
	att := b.attachedClients(sid)
	delete(att, c.ID)
	b.mu.Lock()
	var owned []string
	for id := range b.waiters {
		pane, _ := b.IDs.Herdr(id)
		if b.blockWorkspaceLocked(id, pane) == wid {
			b.removeWaiterLocked(id, c.ID)
		}
	}
	for id, o := range b.owners {
		if o != c.ID {
			continue
		}
		pane, _ := b.IDs.Herdr(id)
		if b.blockWorkspaceLocked(id, pane) == wid {
			owned = append(owned, id)
		}
	}
	var changes []handover
	for _, id := range owned {
		pane, _ := b.IDs.Herdr(id)
		next := b.nextWaiterLocked(id, att)
		if next != "" {
			b.owners[id] = next
		} else {
			delete(b.owners, id)
		}
		changes = append(changes, handover{wid: wid, sid: sid, block: id, pane: pane, next: next})
	}
	b.mu.Unlock()
	for _, h := range changes {
		ev := map[string]any{"block_id": h.block, "previous": c.ID, "reason": "disown"}
		if h.next != "" {
			ev["owner"] = h.next
			ev["reason"] = "request"
		}
		b.ownerChanged(sid, ev)
		if h.next != "" {
			b.applyOwnerSize(sid, h.block, h.pane, nil)
		}
	}
	if len(changes) > 0 {
		b.bump(wid)
	}
}

func (b *Bridge) blockWorkspaceLocked(block, pane string) string {
	if block != "" {
		if ws := b.blockWS[block]; ws != "" {
			return ws
		}
	}
	if b.snap == nil || pane == "" {
		return ""
	}
	for _, x := range b.snap.Panes {
		if x.ID == pane {
			return x.WorkspaceID
		}
	}
	return ""
}

func (b *Bridge) blockWorkspace(block, pane string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.blockWorkspaceLocked(block, pane)
}

func (b *Bridge) paneWorkspaceLocked(pane string) string {
	if pane == "" {
		return ""
	}
	return b.blockWorkspaceLocked(b.IDs.Rex("block", pane), pane)
}

// paneWorkspace finds a pane's workspace in blockWS or the last polled snapshot.
func (b *Bridge) paneWorkspace(pane string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.paneWorkspaceLocked(pane)
}

// checkBlockInSession verifies that sid names a session and that pane belongs
// to it, returning the Herdr workspace ID or 404 not_found on mismatch.
func (b *Bridge) checkBlockInSession(ctx context.Context, sid, blockID, pane string) (string, error) {
	ws, err := b.herdrID(sid, "session")
	if err != nil {
		return "", err
	}
	if curWS := b.blockWorkspace(blockID, pane); curWS == ws {
		return ws, nil
	} else if curWS != "" {
		x, err := b.paneOf(ctx, pane)
		if err != nil {
			return "", err
		}
		if x.WorkspaceID == ws {
			b.mu.Lock()
			b.blockWS[blockID] = ws
			b.mu.Unlock()
			return ws, nil
		}
		return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	x, err := b.paneOf(ctx, pane)
	if err != nil {
		return "", err
	}
	if x.WorkspaceID != "" {
		b.mu.Lock()
		b.blockWS[blockID] = x.WorkspaceID
		b.mu.Unlock()
		if x.WorkspaceID != ws {
			return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
		}
		return ws, nil
	}
	s, err := b.fresh(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range s.Panes {
		if p.ID == pane {
			if p.WorkspaceID == ws {
				return ws, nil
			}
			return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
		}
	}
	return "", rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
}

// setOwners fills blocks[].owner in a view.
func (b *Bridge) setOwners(v *rex.View) {
	for i := range v.Windows {
		for j := range v.Windows[i].Layers {
			bl := v.Windows[i].Layers[j].Blocks
			for k := range bl {
				bl[k].Owner = b.owner(bl[k].BlockID)
			}
		}
	}
}

func hHostsList(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	return map[string]any{"hosts": []any{}, "hash": "", "diagnostics": []any{}}, nil
}

// hKeymap stores any client-declared actions (for client.inspect and
// client.perform) and returns server block actions when requested.
func hKeymap(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	declared := map[string]bool{}
	if raw, ok := p["actions"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "actions must be an array", 400)
		}
		parsed := make([]map[string]any, 0, len(items))
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, rex.NewError(rex.CodeBadRequest, "actions entries must be objects", 400)
			}
			name, _ := m["name"].(string)
			if name == "" {
				return nil, rex.NewError(rex.CodeBadRequest, "action name is required", 400)
			}
			declared[name] = true
			parsed = append(parsed, maps.Clone(m))
		}
		c.SetActions(parsed)
	}
	serverActions := []any{}
	if sa := p.str("server_actions"); sa != "configured" && sa != "none" {
		serverActions = b.serverBlockActions(declared)
	}
	out := map[string]any{
		"bindings":    []any{},
		"diagnostics": []any{},
		"config": map[string]any{
			"path":        "",
			"exists":      false,
			"generation":  b.configGeneration(),
			"instance_id": b.instance,
			"hash":        "",
		},
	}
	if len(serverActions) > 0 {
		out["actions"] = serverActions
	}
	return out, nil
}

func (b *Bridge) serverBlockActions(skip map[string]bool) []any {
	info := b.IDs.CreatorInfo()
	api, _ := info["api"].(map[string]any)
	methods, _ := api["methods"].(map[string]any)
	names := slices.Sorted(maps.Keys(methods))
	out := make([]any, 0, len(names))
	for _, mname := range names {
		full := rex.TerminalCreator + "." + mname
		if skip[full] {
			continue
		}
		m, _ := methods[mname].(map[string]any)
		item := map[string]any{"name": full, "kind": "block"}
		if desc, _ := m["description"].(string); desc != "" {
			item["description"] = desc
		}
		if acts, _ := m["actions"].([]any); len(acts) > 0 {
			if a, ok := acts[0].(map[string]any); ok {
				for _, k := range []string{"title", "description", "category", "keywords"} {
					if v, _ := a[k].(string); v != "" {
						item[k] = v
					}
				}
			}
		} else if in, ok := m["input_schema"]; ok {
			item["args"] = in
		}
		out = append(out, item)
	}
	return out
}

// hDisownBlock gives up the caller's blocks, handing each to the next waiting
// client if one exists. Blocks owned by others are left alone; the result
// lists each block with its owner after the call.
func hDisownBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	wid, err := b.herdrID(sid, "session")
	if err != nil {
		return nil, err
	}
	if !c.Attached(sid) {
		return nil, rex.NewError("bad_request", "connection is not attached to this session", 400)
	}
	snap, err := b.fresh(ctx)
	if err != nil {
		return nil, err
	}
	inSession := map[string]bool{}
	for _, x := range snap.Panes {
		if x.WorkspaceID == wid {
			inSession[b.IDs.Rex("block", x.ID)] = true
		}
	}
	raw, _ := p["block_ids"].([]any)
	var ids []string
	for _, x := range raw {
		id, _ := x.(string)
		if _, err := b.herdrID(id, "block"); err != nil {
			return nil, err
		}
		if !inSession[id] {
			return nil, rex.NewError(rex.CodeBadRequest, "block "+id+" is not in session "+sid, 400)
		}
		ids = append(ids, id)
	}
	if len(raw) == 0 {
		for _, x := range snap.Panes {
			if x.WorkspaceID == wid {
				ids = append(ids, b.IDs.Rex("block", x.ID))
			}
		}
	}
	att := b.attachedClients(sid)
	delete(att, c.ID)
	out, changed := []map[string]any{}, false
	for _, id := range ids {
		b.mu.Lock()
		b.removeWaiterLocked(id, c.ID)
		mine := b.owners[id] == c.ID
		next := ""
		if mine {
			next = b.nextWaiterLocked(id, att)
			if next != "" {
				b.owners[id] = next
			} else {
				delete(b.owners, id)
			}
		}
		owner := b.owners[id]
		b.mu.Unlock()
		if mine {
			ev := map[string]any{"block_id": id, "previous": c.ID, "reason": "disown"}
			if next != "" {
				ev["owner"] = next
				ev["reason"] = "request"
			}
			b.ownerChanged(sid, ev)
			if next != "" {
				if pane, err := b.herdrID(id, "block"); err == nil {
					b.applyOwnerSize(sid, id, pane, nil)
				}
			}
			changed = true
		}
		item := map[string]any{"block_id": id}
		if owner != "" {
			item["owner"] = owner
		}
		out = append(out, item)
	}
	if changed {
		b.bump(wid)
	}
	return map[string]any{"blocks": out}, nil
}

// claim makes c the owner of blocks it just created. The refresh that first
// sees a block reports the ownership with block_created; if that refresh
// already ran, the ownership is reported here.
func (b *Bridge) claim(c *rexsvr.Client, ws string, blocks []string) {
	b.refreshMu.Lock()
	b.mu.Lock()
	var late []string
	for _, id := range blocks {
		b.blockWS[id] = ws
		if b.owners[id] != "" {
			continue
		}
		b.owners[id] = c.ID
		pane, _ := b.IDs.Herdr(id)
		if b.snap != nil && hasSnapPane(b.snap, pane) {
			late = append(late, id)
		}
	}
	b.mu.Unlock()
	b.refreshMu.Unlock()
	sid := b.IDs.Rex("session", ws)
	for _, id := range late {
		b.ownerChanged(sid, map[string]any{"block_id": id, "owner": c.ID, "reason": "create"})
	}
	if len(late) > 0 {
		b.bump(ws)
	}
}

func hasSnapPane(s *jsonapi.Snapshot, pane string) bool {
	for _, p := range s.Panes {
		if p.ID == pane {
			return true
		}
	}
	return false
}
