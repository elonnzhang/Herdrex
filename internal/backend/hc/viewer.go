package hc

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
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

var _ server.BlockCreators = (*Backend)(nil)

// kindOf is what the block of hc terminal t is.
func kindOf(t hcctl.Terminal) backend.Kind { return backend.KindOf(t.Labels[labelFlavor]) }

func isViewer(t hcctl.Terminal) bool { return t.Labels[labelFlavor] == rex.ViewerFlavor }

// defaultViewer is the program viewer blocks run, this one's view command,
// and the folder for their control sockets, short enough for a socket path.
// Viewers need a Unix terminal, so Windows has none.
func defaultViewer() (program []string, dir string) {
	if runtime.GOOS == "windows" {
		return nil, ""
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, ""
	}
	return []string{exe, "view"}, filepath.Join(os.TempDir(), fmt.Sprintf("herdrex-%d", os.Getuid()))
}

// viewers reports whether this backend makes viewer blocks: they run on the
// machine Herdrex runs on, so not under --remote.
func (b *Backend) viewers() bool {
	return b.Files == nil && len(b.ViewerProgram) > 0 && b.ViewerDir != ""
}

// layoutOf reads a create request's layout, as backend.LayoutOf does, with
// viewer blocks too when this backend makes them.
func (b *Backend) layoutOf(raw json.RawMessage, required bool) (backend.P, error) {
	var flavors []string
	if b.viewers() {
		flavors = []string{rex.ViewerFlavor}
	}
	n, err := backend.LayoutWith(raw, required, flavors...)
	if err != nil {
		return nil, err
	}
	if err := b.checkViewerLeaves(n); err != nil {
		return nil, err
	}
	return n, nil
}

func (b *Backend) checkViewerLeaves(n backend.P) error {
	if blk := n.Obj("block"); blk != nil {
		if blk.Str("flavor") == rex.ViewerFlavor {
			_, err := b.viewerPath(blk)
			return err
		}
		return nil
	}
	sp := n.Obj("split")
	if err := b.checkViewerLeaves(sp.Obj("before")); err != nil {
		return err
	}
	return b.checkViewerLeaves(sp.Obj("after"))
}

// viewerPath is the path option of a viewer layout block, with ~ for the
// home directory, refused as Rex 1.1.0-preview.2 refused it.
func (b *Backend) viewerPath(blk backend.P) (string, error) {
	// Options is named as Rex's is, so a decoding error reads the same.
	type Options struct {
		Path string `json:"path"`
	}
	var o Options
	if raw, ok := blk["options"]; ok && raw != nil {
		data, _ := json.Marshal(raw)
		if err := json.Unmarshal(data, &o); err != nil {
			return "", badRequest(fmt.Sprintf("creating %q: decoding flavor options: %v", rex.ViewerFlavor, err))
		}
	}
	switch p := o.Path; {
	case p == "":
		return "", nil
	case p == "~":
		return b.homeDir(), nil
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(b.homeDir(), p[2:]), nil
	case !filepath.IsAbs(p):
		return "", badRequest(fmt.Sprintf("creating %q: path: %q is not an absolute path and does not start with ~", rex.ViewerFlavor, p))
	default:
		return p, nil
	}
}

// openItemsKey carries the items session.open_items shows to the viewer it
// makes.
type openItemsKey struct{}

type openItems struct {
	items []viewer.Item
	index int
}

// viewerSpawnSpec starts herdrex view for the viewer layout block blk, with
// a control socket of its own.
func (b *Backend) viewerSpawnSpec(ctx context.Context, blk backend.P, cwd string) spawnSpec {
	var token [6]byte
	rand.Read(token[:])
	sock := filepath.Join(b.ViewerDir, hex.EncodeToString(token[:])+".sock")
	argv := append(append([]string(nil), b.ViewerProgram...), "--control", sock)
	if oi, ok := ctx.Value(openItemsKey{}).(openItems); ok {
		if oi.index > 0 {
			argv = append(argv, "--index", fmt.Sprint(oi.index))
		}
		argv = append(argv, "--")
		for _, it := range oi.items {
			argv = append(argv, it.Path)
		}
	} else if path, _ := b.viewerPath(blk); path != "" {
		argv = append(argv, "--", path)
	}
	return spawnSpec{
		cwd:    cwd,
		argv:   argv,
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
	if err := privateDir(b.ViewerDir); err != nil {
		return err
	}
	sweepViewerDir(b.ViewerDir)
	return nil
}

// sweepViewerDir removes the sockets and drop folders of viewers that were
// killed before they could: sockets no one answers on that are a minute
// old, so a viewer still starting keeps its own.
func sweepViewerDir(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".sock") || e.Type()&fs.ModeSocket == 0 {
			continue
		}
		path := filepath.Join(dir, e.Name())
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < time.Minute {
			continue
		}
		conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			continue
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			os.RemoveAll(viewer.DropDir(path))
			os.Remove(path)
		}
	}
}

// privateDir makes dir if it is missing and checks that it is this user's
// alone: a folder, not a link, that no one else may enter.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return rex.NewError(rex.CodeInternal, "making the viewer folder: "+err.Error(), 500)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return rex.NewError(rex.CodeInternal, "the viewer folder: "+err.Error(), 500)
	}
	if !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi) {
		return rex.NewError(rex.CodeInternal, fmt.Sprintf("the viewer folder %s must be a folder of this user's that others cannot open, with mode 0700", dir), 500)
	}
	return nil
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
	if err != nil || !b.viewers() {
		return res, err
	}
	res.Creators = append(res.Creators, backend.ViewerCreator(b.IDs.HostID))
	return res, nil
}

// viewerControl is the control socket of viewer block t.
func (b *Backend) viewerControl(ctx context.Context, t backend.BlockTarget) (string, error) {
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

// sendViewer asks the viewer at sock to show items from index. What it
// cannot show is refused, with its reason.
func sendViewer(ctx context.Context, sock string, items []viewer.Item, index int) (declined bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	declined, err = viewer.Send(ctx, sock, items, index)
	if refused, ok := errors.AsType[*viewer.ErrRefused](err); ok {
		return false, rex.NewError(rex.CodeRefused, refused.Reason, 403)
	}
	if err != nil {
		return false, rex.NewError(rex.CodeInternal, err.Error(), 500)
	}
	return declined, nil
}

// ViewerOpen shows other files in a viewer, as Rex's viewer.open does.
func (b *Backend) ViewerOpen(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.ViewerOpenParams) (*backend.ViewerOpenResult, error) {
	sock, err := b.viewerControl(ctx, t)
	if err != nil {
		return nil, err
	}
	items := make([]viewer.Item, len(p.Items))
	for i, it := range p.Items {
		items[i] = viewer.Item{Kind: it.Kind, Name: backend.Val(it.Name), Path: backend.Val(it.Path), Mime: backend.Val(it.Mime)}
	}
	declined, err := sendViewer(ctx, sock, items, int(backend.Val(p.Index)))
	if err != nil {
		return nil, err
	}
	if declined {
		return &backend.ViewerOpenResult{Declined: backend.Ptr(true)}, nil
	}
	return &backend.ViewerOpenResult{}, nil
}

// callViewer forwards a viewer action method over the viewer's Unix control
// socket and maps viewer errors to Rex errors.
func (b *Backend) callViewer(ctx context.Context, t backend.BlockTarget, method string, args any, out any) error {
	sock, err := b.viewerControl(ctx, t)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := viewer.Call(cctx, sock, method, args)
	if err != nil {
		if br, ok := errors.AsType[*viewer.ErrBadRequest](err); ok {
			return badRequest(br.Reason)
		}
		if cf, ok := errors.AsType[*viewer.ErrConflict](err); ok {
			return rex.NewError(rex.CodeConflict, cf.Reason, 409)
		}
		if rf, ok := errors.AsType[*viewer.ErrRefused](err); ok {
			return rex.NewError(rex.CodeRefused, rf.Reason, 403)
		}
		return rex.NewError(rex.CodeConflict, "conflict: the block's user interface is not running", 409)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return rex.NewError(rex.CodeInternal, err.Error(), 500)
		}
	}
	return nil
}

func (b *Backend) ViewerClearFilter(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "clear_filter", nil, nil)
}

func (b *Backend) ViewerClose(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "close", nil, nil)
}

func (b *Backend) ViewerFilter(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.ViewerFilterParams) error {
	if err := viewer.ValidateFilterText(p.Text); err != nil {
		return badRequest(err.Error())
	}
	return b.callViewer(ctx, t, "filter", p, nil)
}

func (b *Backend) ViewerGoParent(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "go_parent", nil, nil)
}

func (b *Backend) ViewerHalfPageDown(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "half_page_down", nil, nil)
}

func (b *Backend) ViewerHalfPageUp(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "half_page_up", nil, nil)
}

func (b *Backend) ViewerNextView(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "next_view", nil, nil)
}

func (b *Backend) ViewerOpenEntry(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "open_entry", nil, nil)
}

func (b *Backend) ViewerPageDown(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "page_down", nil, nil)
}

func (b *Backend) ViewerPageUp(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "page_up", nil, nil)
}

func (b *Backend) ViewerPreviousView(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "previous_view", nil, nil)
}

func (b *Backend) ViewerReload(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "reload", nil, nil)
}

func (b *Backend) ViewerScrollDown(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_down", nil, nil)
}

func (b *Backend) ViewerScrollLeft(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_left", nil, nil)
}

func (b *Backend) ViewerScrollRight(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_right", nil, nil)
}

func (b *Backend) ViewerScrollToBottom(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_to_bottom", nil, nil)
}

func (b *Backend) ViewerScrollToTop(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_to_top", nil, nil)
}

func (b *Backend) ViewerScrollUp(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "scroll_up", nil, nil)
}

func (b *Backend) ViewerSelectFirst(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "select_first", nil, nil)
}

func (b *Backend) ViewerSelectLast(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "select_last", nil, nil)
}

func (b *Backend) ViewerSelectNext(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "select_next", nil, nil)
}

func (b *Backend) ViewerSelectPrevious(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "select_previous", nil, nil)
}

func (b *Backend) ViewerShortcuts(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.ViewerShortcutsResult, error) {
	var res backend.ViewerShortcutsResult
	if err := b.callViewer(ctx, t, "shortcuts", nil, &res); err != nil {
		return nil, err
	}
	if res.Actions == nil {
		res.Actions = []backend.ViewerShortcutsResultAction{}
	}
	return &res, nil
}

func (b *Backend) ViewerShowView(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.ViewerShowViewParams) error {
	if err := viewer.ValidateView(p.View); err != nil {
		return badRequest(err.Error())
	}
	return b.callViewer(ctx, t, "show_view", p, nil)
}

func (b *Backend) ViewerToggleHeader(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_header", nil, nil)
}

func (b *Backend) ViewerToggleHex(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_hex", nil, nil)
}

func (b *Backend) ViewerToggleInspector(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_inspector", nil, nil)
}

func (b *Backend) ViewerToggleLineNumbers(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_line_numbers", nil, nil)
}

func (b *Backend) ViewerToggleNavigator(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_navigator", nil, nil)
}

func (b *Backend) ViewerToggleWrap(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	return b.callViewer(ctx, t, "toggle_wrap", nil, nil)
}

// SessionOpenItems opens files or folders in a new viewer beside the
// opener, as Rex 1.1.0-preview.2 did: it splits the opener's pane, the
// viewer takes the focus, and the caller owns it.
func (b *Backend) SessionOpenItems(ctx context.Context, c *server.Client, p *backend.SessionOpenItemsParams) (*backend.SessionOpenItemsResult, error) {
	dir := backend.Val(p.Direction)
	if dir != "" && dir != "horizontal" && dir != "vertical" {
		return nil, badRequest(fmt.Sprintf("decoding input: unknown split direction %q", dir))
	}
	index := int(backend.Val(p.Index))
	if err := b.checkOpenItems(p.Items, index); err != nil {
		return nil, err
	}
	switch with := backend.Val(p.With); {
	case with == rex.ShellFlavor:
		return nil, notSupported(fmt.Sprintf("blocks of flavor %q do not open items", with))
	case with != "" && (with != rex.ViewerFlavor || !b.viewers()):
		return nil, rex.NewError(rex.CodeNotFound, fmt.Sprintf("block flavor not found: %q", with), 404)
	case !b.viewers():
		return nil, notSupported("no block flavor opens items here")
	}
	it := p.Items[index]
	path, name := backend.Val(it.Path), cmp.Or(backend.Val(it.Name), filepath.Base(backend.Val(it.Path)))
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, rex.NewError(rex.CodeNotFound, "cannot open "+name+": no such file or directory", 404)
	case err != nil:
		return nil, rex.NewError(rex.CodeRefused, "cannot open "+name+": "+err.Error(), 403)
	case it.Kind == "file" && !st.Mode().IsRegular():
		return nil, badRequest("cannot open " + name + ": it is not a regular file")
	case it.Kind == "directory" && !st.IsDir():
		return nil, badRequest("cannot open " + name + ": it is not a directory")
	}
	mime, err := viewer.DetectNamed(path, backend.Val(it.Name))
	if err != nil {
		return nil, rex.NewError(rex.CodeRefused, "cannot open "+name+": "+err.Error(), 403)
	}

	opener, _, err := b.blockOrFocused(ctx, p.SessionID, p.Opener, nil)
	if rex.IsErrorCode(err, rex.CodeNotFound) {
		return nil, rex.NewError(rex.CodeNotFound, fmt.Sprintf("block %s not found in any window", backend.Val(p.Opener)), 404)
	}
	if err != nil {
		return nil, err
	}
	openerID := b.IDs.Rex("block", opener.Addr)
	if dir == "" {
		dir = "horizontal"
		if s, err := b.BlockSize(ctx, backend.BlockTarget{SessionID: p.SessionID, BlockID: openerID}); err == nil &&
			uint32(s.Rows)*max(s.CellHeightPx, 1) > uint32(s.Cols)*max(s.CellWidthPx, 1) {
			dir = "vertical"
		}
	}
	items := make([]viewer.Item, len(p.Items))
	for i, it := range p.Items {
		items[i] = viewer.Item{Kind: it.Kind, Name: backend.Val(it.Name), Path: backend.Val(it.Path), Mime: backend.Val(it.Mime)}
	}
	items[index].Mime = mime
	layout, _ := json.Marshal(backend.P{"block": map[string]any{"flavor": rex.ViewerFlavor}})
	res, err := b.SessionNewSplit(context.WithValue(ctx, openItemsKey{}, openItems{items, index}), c, &backend.SessionNewSplitParams{
		SessionID: p.SessionID, AnchorID: &openerID, Direction: dir, Side: "after",
		Layout: layout, Focus: backend.Ptr(true),
	})
	if err != nil {
		return nil, err
	}
	return &backend.SessionOpenItemsResult{
		BlockID: backend.Ptr(res.BlockIDs[0]), Flavor: rex.ViewerFlavor, Mime: mime, Revision: res.Revision,
	}, nil
}

// checkOpenItems checks session.open_items's items as Rex 1.1.0-preview.2
// validated them.
func (b *Backend) checkOpenItems(items []backend.Item, index int) error {
	invalid := func(format string, a ...any) error {
		return badRequest("input: validating: " + fmt.Sprintf(format, a...))
	}
	if len(items) == 0 {
		return invalid("items must hold at least one item")
	}
	if len(items) > 4096 {
		return invalid("items holds %d, more than 4096", len(items))
	}
	if index < 0 || index >= len(items) {
		return invalid("index %d is outside items, which holds %d, counted from 0", index, len(items))
	}
	for i, it := range items {
		if it.Kind != "file" && it.Kind != "directory" {
			return invalid("item %d: cannot open an item of kind %q, only a file or a directory", i, it.Kind)
		}
		if p := backend.Val(it.Path); p != "" && !filepath.IsAbs(p) {
			return invalid("item %d: the path %q is not absolute", i, p)
		}
		if i == index && backend.Val(it.Path) == "" {
			return invalid("item %d: path is required for the item at index", i)
		}
	}
	for i, it := range items {
		if h := backend.Val(it.HostID); h != "" && h != b.IDs.HostID {
			return notSupported(fmt.Sprintf("item %d is on another machine, and opening items there is not supported yet", i))
		}
	}
	return nil
}
