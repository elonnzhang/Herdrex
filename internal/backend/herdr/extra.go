package herdr

import (
	"context"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

func hNewBlock(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if _, err := b.liveSession(ctx, p.Str("session_id")); err != nil {
		return nil, err
	}
	flavor := p.Str("flavor")
	if flavor == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "flavor is required", 400)
	}
	if flavor == rex.ShellFlavor || strings.HasPrefix(flavor, "com.superlogical.") {
		return nil, rex.NewError(rex.CodeNotSupported, "Herdr cannot create detached blocks outside a window", 400)
	}
	return nil, rex.NewError(rex.CodeNotFound, "no creator provides flavor "+flavor, 404)
}

func hDetachBlock(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	sid := p.Str("session_id")
	if _, err := b.liveSession(ctx, sid); err != nil {
		return nil, err
	}
	if p.Str("block_id") == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "block_id is required", 400)
	}
	pane, err := b.herdrID(p.Str("block_id"), "block")
	if err != nil {
		return nil, err
	}
	if _, err := b.checkBlockInSession(ctx, sid, p.Str("block_id"), pane); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdr cannot detach a block from its window", 400)
}

func hServerStop(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if ifIdle, _ := p["if_idle"].(bool); ifIdle {
		b.mu.Lock()
		sessions := len(b.sigs)
		b.mu.Unlock()
		if sessions > 0 || len(b.Srv.Clients()) > 1 {
			return nil, rex.NewError(rex.CodeConflict, "server is in use", 409)
		}
	}
	return nil, rex.NewError(rex.CodeNotSupported, "stop herdrex locally with 'herdrex stop'", 400)
}

// hTransferWindow answers session.transfer_window. Herdr can move a pane to
// another workspace, but not a tab with its layout, so the bridge refuses.
func hTransferWindow(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	if p.Str("session_id") != "" && p.Str("session_id") == p.Str("to_session_id") {
		return nil, rex.NewError(rex.CodeBadRequest, "to_session_id must differ from session_id", 400)
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdr cannot move a tab to another workspace", 400)
}

func intArg(args backend.P, key string) (int, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	f, ok := raw.(float64)
	if !ok || f != float64(int(f)) {
		return 0, true, rex.NewError(rex.CodeBadRequest, key+" must be an integer", 400)
	}
	return int(f), true, nil
}

func (b *Backend) blockWorkspaceLocked(block, pane string) string {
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

func (b *Backend) blockWorkspace(block, pane string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.blockWorkspaceLocked(block, pane)
}

// checkBlockInSession verifies that sid names a session and that pane belongs
// to it, returning the Herdr workspace ID or 404 not_found on mismatch.
func (b *Backend) checkBlockInSession(ctx context.Context, sid, blockID, pane string) (string, error) {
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
func (b *Backend) setOwners(v *rex.View) {
	for i := range v.Windows {
		for j := range v.Windows[i].Layers {
			bl := v.Windows[i].Layers[j].Blocks
			for k := range bl {
				bl[k].Owner = b.Owner(bl[k].BlockID)
			}
		}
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

// claimSettled refreshes after a change that created blocks, makes c their
// owner through Common once they are in the view, and returns the session's
// revision after that.
func (b *Backend) claimSettled(ctx context.Context, c *rexsvr.Client, ws string, blocks []string) int {
	b.settle(ctx, ws)
	b.ClaimCreated(c, b.IDs.Rex("session", ws), blocks...)
	return b.currentRev(ws)
}

// recordFocus adds where focus is in workspace ws to c's focus history, for
// calls outside the focus-moving ones that Register tracks.
func (b *Backend) recordFocus(ctx context.Context, c *rexsvr.Client, ws string) {
	s, err := b.current(ctx)
	if c == nil || err != nil {
		return
	}
	w := workspace(s, ws)
	if w == nil {
		return
	}
	if tab, pane := focusOf(s, w); pane != "" {
		b.Srv.RecordFocus(c, rexsvr.Place{
			SessionID: b.IDs.Rex("session", ws),
			WindowID:  b.IDs.Rex("window", tab),
			BlockID:   b.IDs.Rex("block", pane),
		})
	}
}

// liveSession checks that sid names a workspace Herdr has now and returns
// its ID.
func (b *Backend) liveSession(ctx context.Context, sid string) (string, error) {
	ws, err := b.herdrID(sid, "session")
	if err != nil {
		return "", err
	}
	s, err := b.current(ctx)
	if err != nil {
		return "", err
	}
	if workspace(s, ws) == nil {
		return "", rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return ws, nil
}
