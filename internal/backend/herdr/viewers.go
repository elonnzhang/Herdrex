package herdr

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A viewer block is a Herdr pane running herdrex view. Herdr starts the
// panes it splits with the user's shell; only layout.apply starts one with
// a command, in a new tab. So the bridge makes the pane a layout asks for
// as usual, starts the viewer in a tab of its own, moves it beside that
// pane and closes the pane, which leaves the viewer in its place. The
// viewer's metadata tokens mark it and name its socket; Herdr shows them in
// pane.get and session.snapshot. When the viewer quits, Herdr closes its
// pane, and a restarted Herdr gives every pane a shell and no tokens.
const (
	// tokenSource is the pane.report_metadata source of the tokens.
	tokenSource = "herdrex"
	// tokenFlavor holds the block's flavor and tokenViewer the name of its
	// control socket in ViewerDir: Herdr keeps 80 characters a value, too
	// few for a whole path.
	tokenFlavor = "rex_flavor"
	tokenViewer = "rex_viewer"
)

var (
	_ rexsvr.BlockCreators = (*Backend)(nil)
	_ backend.ViewerHost   = (*Backend)(nil)
)

// viewerSocket is the control socket of the viewer pane p shows, or "" for
// a shell.
func (b *Backend) viewerSocket(p jsonapi.Pane) string {
	if !b.ViewersEnabled() || p.Tokens[tokenFlavor] != rex.ViewerFlavor {
		return ""
	}
	name := p.Tokens[tokenViewer]
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return ""
	}
	return filepath.Join(b.ViewerDir, name+".sock")
}

// kindOf is what the block of pane p is.
func (b *Backend) kindOf(p jsonapi.Pane) backend.Kind {
	if b.viewerSocket(p) != "" {
		return backend.ViewerKind
	}
	return backend.ShellKind
}

// ViewersHere reports whether Herdr's panes run where Herdrex does: not
// under --remote.
func (b *Backend) ViewersHere() bool { return b.Files == nil }

// madeWith runs create, which makes a pane for layout n's first block, and
// returns the pane that block is. When the block is a viewer, that is a
// viewer started in the slot create made, before any refresh sees either.
func (b *Backend) madeWith(ctx context.Context, n backend.P, create func() (string, error)) (string, error) {
	if n == nil {
		return create()
	}
	blk := backend.FirstBlockNode(n)
	if blk.Str("flavor") != rex.ViewerFlavor {
		return create()
	}
	if err := b.PrepareViewer(); err != nil {
		return "", err
	}
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	slot, err := create()
	if err != nil {
		return slot, err
	}
	pane, err := b.viewerInto(ctx, slot, blk)
	if err != nil {
		_ = b.call(ctx, "pane.close", map[string]any{"pane_id": slot}, nil)
		return "", err
	}
	return pane, nil
}

// viewerInto starts the viewer for layout block blk and puts it in the
// place of pane slot, which it closes.
func (b *Backend) viewerInto(ctx context.Context, slot string, blk backend.P) (string, error) {
	at, err := b.pane(ctx, slot)
	if err != nil {
		return "", err
	}
	token := backend.NewViewerToken()
	sock := filepath.Join(b.ViewerDir, token+".sock")
	argv := b.ViewerArgv(ctx, blk, sock)
	started := false
	defer func() {
		if !started {
			// The viewer never got to read its items; do not leave the
			// manifest for the sweep.
			os.Remove(backend.OpenItemsFile(sock))
		}
	}()
	var r struct {
		Layout struct {
			TabID   string `json:"tab_id"`
			Focused string `json:"focused_pane_id"`
		} `json:"layout"`
	}
	if err := b.call(ctx, "layout.apply", map[string]any{
		"workspace_id": at.WorkspaceID, "focus": false,
		"root": map[string]any{"type": "pane", "command": argv},
	}, &r); err != nil {
		return "", err
	}
	pane := r.Layout.Focused
	if pane == "" {
		_ = b.call(ctx, "tab.close", map[string]any{"tab_id": r.Layout.TabID}, nil)
		return "", rex.NewError(rex.CodeInternal, "Herdr made no pane for the viewer", 500)
	}
	fail := func(err error) (string, error) {
		_ = b.call(ctx, "pane.close", map[string]any{"pane_id": pane}, nil)
		return "", err
	}
	if err := b.call(ctx, "pane.report_metadata", map[string]any{
		"pane_id": pane, "source": tokenSource,
		"tokens": map[string]any{tokenFlavor: rex.ViewerFlavor, tokenViewer: token},
	}, nil); err != nil {
		return fail(err)
	}
	// Beside slot, then slot goes: the viewer takes its place and share.
	if err := b.movePaneChecked(ctx, pane, map[string]any{
		"type": "tab", "tab_id": at.TabID, "target_pane_id": slot, "split": "right", "ratio": 0.5,
	}, false); err != nil {
		return fail(err)
	}
	if err := b.call(ctx, "pane.close", map[string]any{"pane_id": slot}, nil); err != nil {
		return fail(err)
	}
	started = true
	return pane, nil
}

// checkViewerLayout reports whether layout n makes a viewer this backend
// cannot: a viewer here, but not where the panes run.
func (b *Backend) checkViewerLayout(n backend.P) error {
	if backend.HasViewerBlock(n) && !b.ViewersEnabled() {
		return rex.NewError("not_found", "no creator provides flavor "+rex.ViewerFlavor, 404)
	}
	return nil
}

// BlockCreator names the creator of block t: the viewer's for a viewer, the
// terminal's otherwise.
func (b *Backend) BlockCreator(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (string, error) {
	p, err := b.viewerPane(ctx, t)
	if err != nil {
		return "", err
	}
	return b.kindOf(p).Creator, nil
}

// viewerPane is the pane of block t, checked to be in t's session.
func (b *Backend) viewerPane(ctx context.Context, t backend.BlockTarget) (jsonapi.Pane, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return jsonapi.Pane{}, err
	}
	if s := b.snapshot(); s != nil {
		for _, p := range s.Panes {
			if p.ID == pane {
				return p, nil
			}
		}
	}
	return b.pane(ctx, pane)
}

// BlockCreatorList lists the terminal and, where this backend makes them,
// the viewer, in Rex's order.
func (b *Backend) BlockCreatorList(ctx context.Context, c *rexsvr.Client) (*backend.BlockCreatorListResult, error) {
	res, err := b.Common.BlockCreatorList(ctx, c)
	if err != nil {
		return nil, err
	}
	rev := rex.APIRevision
	if c != nil {
		rev = c.Revision()
	}
	return b.WithViewerCreator(res, b.IDs.HostID, rev), nil
}

// ViewerSocket is the control socket of viewer block t.
func (b *Backend) ViewerSocket(ctx context.Context, t backend.BlockTarget) (string, error) {
	p, err := b.viewerPane(ctx, t)
	if err != nil {
		return "", err
	}
	sock := b.viewerSocket(p)
	if sock == "" {
		return "", rex.NewError(rex.CodeNotSupported, "the block is not a viewer", 400)
	}
	return sock, nil
}

// ViewerOpener is the block session.open_items opens a viewer beside.
func (b *Backend) ViewerOpener(ctx context.Context, sessionID string, opener *string) (string, error) {
	p, err := b.blockOrFocused(ctx, backend.P{"block_id": backend.Val(opener), "session_id": sessionID})
	if err != nil {
		return "", err
	}
	return b.IDs.Rex("block", p.ID), nil
}

// SessionOpenItems opens files or folders in a new viewer beside the
// opener.
func (b *Backend) SessionOpenItems(ctx context.Context, c *rexsvr.Client, p *backend.SessionOpenItemsParams) (*backend.SessionOpenItemsResult, error) {
	return b.OpenItems(ctx, c, p, b.IDs.HostID)
}

// isViewerBlock reports whether block t is a viewer, for the terminal
// methods a viewer answers as Rex's does.
func (b *Backend) isViewerBlock(ctx context.Context, t backend.BlockTarget) bool {
	p, err := b.viewerPane(ctx, t)
	return err == nil && b.viewerSocket(p) != ""
}
