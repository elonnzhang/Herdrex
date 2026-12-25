package hc

import (
	"context"
	"encoding/json"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A viewer block is an hc terminal running herdrex view. Its labels mark it
// and name the Unix socket where it answers viewer.open.
const (
	labelFlavor  = "rex.flavor"
	labelControl = "rex.viewer_control"
)

var (
	_ server.BlockCreators = (*Backend)(nil)
	_ server.DataUploads   = (*Backend)(nil)
	_ backend.ViewerHost   = (*Backend)(nil)
)

// kindOf is what the block of hc terminal t is.
func kindOf(t hcctl.Terminal) backend.Kind { return backend.KindOf(t.Labels[labelFlavor]) }

func isViewer(t hcctl.Terminal) bool { return t.Labels[labelFlavor] == rex.ViewerFlavor }

// ViewersHere reports whether hc's terminals run where Herdrex does: not
// under --remote.
func (b *Backend) ViewersHere() bool { return b.Files == nil }

// layoutOf reads a create request's layout, with viewer blocks too when
// this backend makes them.
func (b *Backend) layoutOf(raw json.RawMessage, required bool) (backend.P, error) {
	return b.ViewerLayout(raw, required)
}

// viewerSpawnSpec starts herdrex view for the viewer layout block blk, with
// a control socket of its own.
func (b *Backend) viewerSpawnSpec(ctx context.Context, blk backend.P, cwd string) spawnSpec {
	sock := b.NewViewerSocket()
	return spawnSpec{
		cwd:    cwd,
		argv:   b.ViewerArgv(ctx, blk, sock),
		labels: map[string]string{labelFlavor: rex.ViewerFlavor, labelControl: sock},
		viewer: true,
	}
}

// checkViewerMachine refuses a viewer on another machine than Herdrex's,
// where neither its program nor its socket is.
func (b *Backend) checkViewerMachine(spec spawnSpec, machine string) error {
	if !spec.viewer {
		return nil
	}
	if machine != "" {
		return rex.NewError(rex.CodeRefused, "a viewer runs only on the machine Herdrex runs on, not on "+machine, 403)
	}
	return b.PrepareViewer()
}

// BlockCreator names the creator of block t: the viewer's for a viewer, the
// terminal's otherwise.
func (b *Backend) BlockCreator(ctx context.Context, _ *server.Client, t backend.BlockTarget) (string, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return "", err
	}
	return w.ByAddr[addr].Kind.Creator, nil
}

// BlockCreatorList lists the terminal and, where this backend makes them,
// the viewer, in Rex's order.
func (b *Backend) BlockCreatorList(ctx context.Context, c *server.Client) (*backend.BlockCreatorListResult, error) {
	res, err := b.Common.BlockCreatorList(ctx, c)
	if err != nil {
		return nil, err
	}
	return b.WithViewerCreator(res, b.IDs.HostID), nil
}

// ViewerSocket is the control socket of viewer block t.
func (b *Backend) ViewerSocket(ctx context.Context, t backend.BlockTarget) (string, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return "", err
	}
	sock := w.ByAddr[addr].Terminal.Labels[labelControl]
	if sock == "" {
		return "", rex.NewError(rex.CodeNotSupported, "the block is not a viewer", 400)
	}
	return sock, nil
}

// ViewerOpener is the block session.open_items opens a viewer beside.
func (b *Backend) ViewerOpener(ctx context.Context, sessionID string, opener *string) (string, error) {
	blk, _, err := b.blockOrFocused(ctx, sessionID, opener, nil)
	if err != nil {
		return "", err
	}
	return b.IDs.Rex("block", blk.Addr), nil
}

// SessionOpenItems opens files or folders in a new viewer beside the
// opener.
func (b *Backend) SessionOpenItems(ctx context.Context, c *server.Client, p *backend.SessionOpenItemsParams) (*backend.SessionOpenItemsResult, error) {
	return b.OpenItems(ctx, c, p, b.IDs.HostID)
}
