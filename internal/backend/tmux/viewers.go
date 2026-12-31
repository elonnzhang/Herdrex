package tmux

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// A viewer block is a tmux pane running herdrex view. tmux starts the pane
// with its command, so the pane's start command, which names a control
// socket in ViewerDir, marks it from the moment it exists.

var (
	_ server.BlockCreators = (*Backend)(nil)
	_ backend.ViewerHost   = (*Backend)(nil)
)

// viewerSocket is the control socket of the viewer pane p runs, or "" for a
// pane that is not a viewer of this backend's.
func (b *Backend) viewerSocket(p tmuxctl.Pane) string {
	if !b.ViewersEnabled() {
		return ""
	}
	args := splitStartCommand(p.StartCommand)
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "--control" && i+1 < len(args) {
			sock := args[i+1]
			if filepath.Dir(sock) == b.ViewerDir && strings.HasSuffix(sock, ".sock") {
				return sock
			}
			return ""
		}
	}
	return ""
}

// kindOf is what the block of pane p is.
func (b *Backend) kindOf(p tmuxctl.Pane) backend.Kind {
	if b.viewerSocket(p) != "" {
		return backend.ViewerKind
	}
	return backend.ShellKind
}

func (b *Backend) isViewer(p tmuxctl.Pane) bool { return b.viewerSocket(p) != "" }

// viewerAddr reports whether the pane of addr is one of this backend's
// viewers, as the last refresh resolved it: the panes WatchForegrounds reads
// carry no start command to tell one by.
func (b *Backend) viewerAddr(addr string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	w := b.world
	if w == nil {
		return false
	}
	blk := w.ByAddr[addr]
	return blk != nil && blk.Kind.Creator == rex.ViewerCreator
}

// splitStartCommand splits a pane's start command as tmux shows it: its
// arguments separated by spaces, an empty one as ”, those holding spaces
// or some symbols in double quotes and those holding double quotes in
// single ones, with backslashes before characters that would end or escape
// them.
func splitStartCommand(cmd string) []string {
	var args []string
	var cur strings.Builder
	var quote byte // the quote the argument is in, or 0
	in := false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote == '\'' && c != '\'':
			cur.WriteByte(c)
		case c == '\\' && quote != '\'' && i+1 < len(cmd):
			i++
			cur.WriteByte(cmd[i])
		case c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote, in = c, true
		case quote == 0 && c == ' ':
			if in {
				args = append(args, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		args = append(args, cur.String())
	}
	return args
}

// ViewersHere reports whether tmux's panes run where Herdrex does: not
// under --remote.
func (b *Backend) ViewersHere() bool { return b.Files == nil }

// layoutOf reads a create request's layout, with viewer blocks too when
// this backend makes them, and readies the socket folder for them.
func (b *Backend) layoutOf(raw json.RawMessage, required bool) (backend.P, error) {
	n, err := b.ViewerLayout(raw, required)
	if err != nil {
		return nil, err
	}
	if backend.HasViewerBlock(n) {
		if err := b.PrepareViewer(); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// setKinds gives each block of w its kind, and a viewer the viewer's label
// unless it has its own.
func (b *Backend) setKinds(w *World) {
	for _, blk := range w.ByAddr {
		blk.Kind = b.kindOf(blk.Pane)
		if blk.Kind.Label != "" && blk.Pane.RexLabel == "" {
			blk.Label = blk.Kind.Label
		}
	}
}

// viewerSpawnSpec starts herdrex view for the viewer layout block blk, with
// a control socket of its own.
func (b *Backend) viewerSpawnSpec(ctx context.Context, blk backend.P, cwd string) spawnSpec {
	return spawnSpec{cwd: cwd, argv: viewerEnvArgv(b.ViewerArgv(ctx, blk, b.NewViewerSocket())), viewer: true}
}

// viewerEnvArgv wraps a viewer command to drop the Rex variables a tmux
// session or server environment may carry, so the viewer never inherits the
// ids of the shell beside it and acts on them.
func viewerEnvArgv(argv []string) []string {
	if len(argv) == 0 {
		return argv
	}
	head := []string{"/usr/bin/env", "-u", "REX_SERVER", "-u", "REX_SESSION", "-u", "REX_BLOCK"}
	return append(head, argv...)
}

// BlockCreator names the creator of block t: the viewer's for a viewer, the
// terminal's otherwise.
func (b *Backend) BlockCreator(ctx context.Context, _ *server.Client, t backend.BlockTarget) (string, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return "", err
	}
	return b.kindOf(w.ByAddr[addr].Pane).Creator, nil
}

// BlockCreatorList lists the terminal and, where this backend makes them,
// the viewer, in Rex's order.
func (b *Backend) BlockCreatorList(ctx context.Context, c *server.Client) (*backend.BlockCreatorListResult, error) {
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
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return "", err
	}
	sock := b.viewerSocket(w.ByAddr[addr].Pane)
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
