package backend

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

	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A ViewerHost is the backend Viewers serves viewer blocks for. A viewer
// block is a terminal of the backend's running herdrex view, which answers
// on a Unix control socket of its own.
type ViewerHost interface {
	// ViewerSocket is the control socket of viewer block t. It fails as a
	// call on a missing block does, and with not_supported on a block that
	// is not a viewer.
	ViewerSocket(ctx context.Context, t BlockTarget) (string, error)
	// ViewerOpener is the block session.open_items opens a viewer beside:
	// opener, or the session's focused block when opener is nil.
	ViewerOpener(ctx context.Context, sessionID string, opener *string) (blockID string, err error)
	// ViewersHere reports whether the backend's blocks run on the machine
	// Herdrex runs on, where a viewer's program and socket are.
	ViewersHere() bool
	SessionNewSplit(ctx context.Context, c *server.Client, p *SessionNewSplitParams) (*SessionNewSplitResult, error)
	BlockSize(ctx context.Context, t BlockTarget) (Size, error)
}

// A ViewerOpenerChecker is a ViewerHost whose blocks may run on other
// machines than Herdrex's, as hc's unified host does. session.open_items
// asks it, before it reads the items' paths on this machine, to refuse an
// opener beside which no viewer can be made (one on another machine, whose
// files are not here). An opener it cannot resolve returns nil, for
// ViewerOpener to report as before.
type ViewerOpenerChecker interface {
	CheckViewerOpener(ctx context.Context, sessionID string, opener *string) error
}

// Viewers serves the viewer methods of a backend that embeds it, through
// the control sockets its ViewerHost names. Call InitViewers before use.
type Viewers struct {
	// ViewerProgram is the command viewer blocks run, herdrex view, and
	// ViewerDir the folder of their control sockets. InitViewers sets this
	// binary's; with either empty, the backend makes no viewers.
	ViewerProgram []string
	ViewerDir     string

	host  ViewerHost
	drops dropTable // viewer drops waiting for their content
}

// InitViewers sets the host the viewer methods ask about blocks, and this
// binary's view command.
func (v *Viewers) InitViewers(host ViewerHost) {
	v.host = host
	v.ViewerProgram, v.ViewerDir = defaultViewer()
}

// defaultViewer is the program viewer blocks run, this one's view command,
// and the folder for their control sockets, short enough for a socket path.
// Viewers need OpenTTY, which only darwin and linux have.
func defaultViewer() (program []string, dir string) {
	if !viewerSupportedOS(runtime.GOOS) {
		return nil, ""
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, ""
	}
	return []string{exe, "view"}, filepath.Join(os.TempDir(), fmt.Sprintf("herdrex-%d", os.Getuid()))
}

// viewerSupportedOS reports whether a viewer can run on goos: OpenTTY needs
// a terminal on darwin or linux.
func viewerSupportedOS(goos string) bool {
	return goos == "darwin" || goos == "linux"
}

// ViewersEnabled reports whether the backend makes viewer blocks: they run
// on the machine Herdrex runs on, so not under --remote.
func (v *Viewers) ViewersEnabled() bool {
	return v.host != nil && v.host.ViewersHere() && len(v.ViewerProgram) > 0 && v.ViewerDir != ""
}

// ViewerLayout reads a create request's layout, as LayoutOf does, with
// viewer blocks too when the backend makes them.
func (v *Viewers) ViewerLayout(raw json.RawMessage, required bool) (P, error) {
	var flavors []string
	if v.ViewersEnabled() {
		flavors = []string{rex.ViewerFlavor}
	}
	n, err := LayoutWith(raw, required, flavors...)
	if err != nil {
		return nil, err
	}
	if err := checkViewerLeaves(n); err != nil {
		return nil, err
	}
	return n, nil
}

// HasViewerBlock reports whether layout n makes a viewer block.
func HasViewerBlock(n P) bool {
	if blk := n.Obj("block"); blk != nil {
		return blk.Str("flavor") == rex.ViewerFlavor
	}
	sp := n.Obj("split")
	return sp != nil && (HasViewerBlock(sp.Obj("before")) || HasViewerBlock(sp.Obj("after")))
}

func checkViewerLeaves(n P) error {
	if blk := n.Obj("block"); blk != nil {
		if blk.Str("flavor") == rex.ViewerFlavor {
			_, err := ViewerPath(blk)
			return err
		}
		return nil
	}
	sp := n.Obj("split")
	if err := checkViewerLeaves(sp.Obj("before")); err != nil {
		return err
	}
	return checkViewerLeaves(sp.Obj("after"))
}

// ViewerPath is the path option of a viewer layout block, with ~ for the
// home directory, refused as Rex 1.1.0-preview.2 refused it.
func ViewerPath(blk P) (string, error) {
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
	home, _ := os.UserHomeDir()
	switch p := o.Path; {
	case p == "":
		return "", nil
	case p == "~":
		return home, nil
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:]), nil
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

// ViewerManifest is what session.open_items leaves for the viewer it starts,
// in the file OpenItemsFile names beside the viewer's control socket: the
// items it shows, with their names, kinds and the mime detected from the
// item's name, and which one it shows first.
type ViewerManifest struct {
	Items []viewer.Item `json:"items"`
	Index int           `json:"index"`
}

// OpenItemsFile is the file beside a viewer's control socket in which
// session.open_items leaves its items for herdrex view.
func OpenItemsFile(sock string) string { return sock + ".items" }

// maxOpenItemsArgv is the most a viewer's command line carries of its
// items' paths: an empty path or a longer list stays in the items file
// alone, so the paths never pass ARG_MAX.
const maxOpenItemsArgv = 32 << 10

// writeOpenItems leaves oi beside the viewer's control socket for herdrex
// view to read and remove.
func writeOpenItems(sock string, oi openItems) error {
	data, err := json.Marshal(ViewerManifest{Items: oi.items, Index: oi.index})
	if err != nil {
		return err
	}
	return os.WriteFile(OpenItemsFile(sock), data, 0o600)
}

// openItemsArgv is the paths ViewerArgv passes after "--" for items, and
// whether they fit there: every item needs a path, and their total must stay
// within maxOpenItemsArgv.
func openItemsArgv(items []viewer.Item) ([]string, bool) {
	paths := make([]string, len(items))
	total := 0
	for i, it := range items {
		if it.Path == "" {
			return nil, false
		}
		paths[i] = it.Path
		total += len(it.Path) + 1
		if total > maxOpenItemsArgv {
			return nil, false
		}
	}
	return paths, true
}

// checkOpenItemsManifest reports whether the items manifest can be written
// in ViewerDir, as ViewerArgv writes it beside a new viewer's socket. It is
// asked before spawning only when the items cannot travel on the viewer's
// command line: if the manifest cannot be written then, the viewer would
// start with nothing to show.
func (v *Viewers) checkOpenItemsManifest() error {
	if err := privateDir(v.ViewerDir); err != nil {
		return err
	}
	f, err := os.CreateTemp(v.ViewerDir, ".items")
	if err != nil {
		return rex.NewError(rex.CodeInternal, "cannot write the viewer's items: "+err.Error(), 500)
	}
	name := f.Name()
	err = f.Close()
	if err == nil {
		err = os.Remove(name)
	}
	if err != nil {
		os.Remove(name)
		return rex.NewError(rex.CodeInternal, "cannot write the viewer's items: "+err.Error(), 500)
	}
	return nil
}

// NewViewerSocket is the path of a control socket for a new viewer.
func (v *Viewers) NewViewerSocket() string {
	return filepath.Join(v.ViewerDir, NewViewerToken()+".sock")
}

// NewViewerToken names a new viewer's control socket in ViewerDir.
func NewViewerToken() string {
	var token [6]byte
	rand.Read(token[:])
	return hex.EncodeToString(token[:])
}

// ViewerArgv is the command of a viewer answering on control socket sock,
// showing the items session.open_items gave in ctx, or else blk's path.
// The items are left beside sock, in OpenItemsFile, with the names and
// types command-line paths lack; only a short list of paths is also
// passed on the command line.
func (v *Viewers) ViewerArgv(ctx context.Context, blk P, sock string) []string {
	argv := append(append([]string(nil), v.ViewerProgram...), "--control", sock)
	if oi, ok := ctx.Value(openItemsKey{}).(openItems); ok {
		// Without the file the paths are all the viewer has. A backend such
		// as hc may not have readied the folder yet: privateDir readies it
		// the same way the spawn will check it, and refuses an unsafe one.
		// When the file cannot be written, the command line keeps the limits
		// openItemsArgv enforces: no empty path and no list past ARG_MAX.
		if v.ViewerDir != "" && filepath.Dir(sock) == v.ViewerDir && privateDir(v.ViewerDir) == nil {
			_ = writeOpenItems(sock, oi)
		}
		if oi.index > 0 {
			argv = append(argv, "--index", fmt.Sprint(oi.index))
		}
		if paths, ok := openItemsArgv(oi.items); ok {
			argv = append(argv, "--")
			argv = append(argv, paths...)
		}
	} else if path, _ := ViewerPath(blk); path != "" {
		argv = append(argv, "--", path)
	}
	return argv
}

// PrepareViewer readies ViewerDir for a new viewer: it must be this user's
// alone, and sockets of viewers killed before they could remove them go.
func (v *Viewers) PrepareViewer() error {
	if err := privateDir(v.ViewerDir); err != nil {
		return err
	}
	sweepViewerDir(v.ViewerDir)
	return nil
}

// sweepViewerDir removes the sockets, drop folders and item files of viewers
// that were killed before they could: those that are a minute old, so a
// viewer still starting keeps its own.
func sweepViewerDir(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".sock") || e.Type()&fs.ModeSocket == 0 {
			continue
		}
		path := filepath.Join(dir, e.Name())
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) < time.Minute {
			continue
		}
		conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
		if err == nil {
			conn.Close()
			continue
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			os.RemoveAll(viewer.DropDir(path))
			os.Remove(OpenItemsFile(path))
			os.Remove(path)
		}
	}
	// Drop folders and item files whose socket is gone, left by a viewer
	// killed before it could clean them or one that never started: the socket
	// may have just gone above, or never existed. A minute's grace keeps an
	// active drop or a viewer still starting from losing its folder.
	for _, e := range ents {
		name := e.Name()
		var sock string
		switch {
		case e.IsDir() && strings.HasSuffix(name, ".sock.d"):
			sock = strings.TrimSuffix(name, ".d")
		case e.Type().IsRegular() && strings.HasSuffix(name, ".sock.items"):
			sock = strings.TrimSuffix(name, ".items")
		default:
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, sock)); err == nil {
			continue
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) < time.Minute {
			continue
		}
		if e.IsDir() {
			os.RemoveAll(filepath.Join(dir, name))
		} else {
			os.Remove(filepath.Join(dir, name))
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

// WithViewerCreator is res with the viewer added after the terminal, in
// Rex's order, when the backend makes viewers.
func (v *Viewers) WithViewerCreator(res *BlockCreatorListResult, hostID string, rev int) *BlockCreatorListResult {
	if res != nil && v.ViewersEnabled() {
		res.Creators = append(res.Creators, CreatorForRevision(ViewerCreator(hostID), rev))
	}
	return res
}

// viewerDialWait is how long a request waits for a viewer's control socket
// to answer: a viewer starts in its pane before it listens.
const viewerDialWait = time.Second

// viewerDialError reports whether err is a control socket not listening yet:
// missing, or a socket file left by a viewer that died.
func viewerDialError(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist)
}

// viewerRetry calls call until it succeeds, fails with an error other than a
// missing listener, or viewerDialWait (or ctx) has passed.
func viewerRetry(ctx context.Context, call func() error) error {
	deadline := time.Now().Add(viewerDialWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	delay := 10 * time.Millisecond
	for {
		err := call()
		if err == nil || !viewerDialError(err) {
			return err
		}
		now := time.Now()
		if !now.Before(deadline) {
			return err
		}
		t := time.NewTimer(min(delay, deadline.Sub(now)))
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
		delay = min(delay*2, 200*time.Millisecond)
	}
}

// viewerControlError maps a failed request to the viewer's control socket to
// a Rex error that does not name the socket's path.
func viewerControlError(err error) error {
	if viewerDialError(err) || errors.Is(err, context.DeadlineExceeded) {
		return rex.NewError(rex.CodeInternal, "the viewer is not answering", 500)
	}
	return rex.NewError(rex.CodeInternal, "the viewer did not answer", 500)
}

// sendViewer asks the viewer at sock to show items from index. What it
// cannot show is refused, with its reason.
func sendViewer(ctx context.Context, sock string, items []viewer.Item, index int) (declined bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = viewerRetry(ctx, func() error {
		declined, err = viewer.Send(ctx, sock, items, index)
		return err
	})
	if refused, ok := errors.AsType[*viewer.ErrRefused](err); ok {
		return false, rex.NewError(rex.CodeRefused, refused.Reason, 403)
	}
	if err != nil {
		return false, viewerControlError(err)
	}
	return declined, nil
}

func viewerItems(items []Item) []viewer.Item {
	out := make([]viewer.Item, len(items))
	for i, it := range items {
		// The type comes from the item's name or content, never from the
		// caller's mime; OpenItems sets the one detected for the shown item.
		out[i] = viewer.Item{Kind: it.Kind, Name: Val(it.Name), Path: Val(it.Path)}
	}
	return out
}

// ViewerOpen shows other files in a viewer, as Rex's viewer.open does.
func (v *Viewers) ViewerOpen(ctx context.Context, _ *server.Client, t BlockTarget, p *ViewerOpenParams) (*ViewerOpenResult, error) {
	sock, err := v.host.ViewerSocket(ctx, t)
	if err != nil {
		return nil, err
	}
	items := make([]viewer.Item, len(p.Items))
	for i, it := range p.Items {
		items[i] = viewer.Item{Kind: it.Kind, Name: Val(it.Name), Path: Val(it.Path), Mime: Val(it.Mime)}
	}
	declined, err := sendViewer(ctx, sock, items, int(Val(p.Index)))
	if err != nil {
		return nil, err
	}
	if declined {
		return &ViewerOpenResult{Declined: Ptr(true)}, nil
	}
	return &ViewerOpenResult{}, nil
}

// callViewer forwards a viewer action method over the viewer's Unix control
// socket and maps viewer errors to Rex errors.
func (v *Viewers) callViewer(ctx context.Context, t BlockTarget, method string, args any, out any) error {
	sock, err := v.host.ViewerSocket(ctx, t)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var raw json.RawMessage
	err = viewerRetry(cctx, func() error {
		raw, err = viewer.Call(cctx, sock, method, args)
		return err
	})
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

func (v *Viewers) ViewerClearFilter(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "clear_filter", nil, nil)
}

func (v *Viewers) ViewerClose(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "close", nil, nil)
}

func (v *Viewers) ViewerFilter(ctx context.Context, _ *server.Client, t BlockTarget, p *ViewerFilterParams) error {
	if err := viewer.ValidateFilterText(p.Text); err != nil {
		return badRequest(err.Error())
	}
	return v.callViewer(ctx, t, "filter", p, nil)
}

func (v *Viewers) ViewerGoParent(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "go_parent", nil, nil)
}

func (v *Viewers) ViewerHalfPageDown(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "half_page_down", nil, nil)
}

func (v *Viewers) ViewerHalfPageUp(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "half_page_up", nil, nil)
}

func (v *Viewers) ViewerNextView(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "next_view", nil, nil)
}

func (v *Viewers) ViewerOpenEntry(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "open_entry", nil, nil)
}

func (v *Viewers) ViewerPageDown(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "page_down", nil, nil)
}

func (v *Viewers) ViewerPageUp(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "page_up", nil, nil)
}

func (v *Viewers) ViewerPreviousView(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "previous_view", nil, nil)
}

func (v *Viewers) ViewerReload(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "reload", nil, nil)
}

func (v *Viewers) ViewerScrollDown(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_down", nil, nil)
}

func (v *Viewers) ViewerScrollLeft(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_left", nil, nil)
}

func (v *Viewers) ViewerScrollRight(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_right", nil, nil)
}

func (v *Viewers) ViewerScrollToBottom(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_to_bottom", nil, nil)
}

func (v *Viewers) ViewerScrollToTop(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_to_top", nil, nil)
}

func (v *Viewers) ViewerScrollUp(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "scroll_up", nil, nil)
}

func (v *Viewers) ViewerSelectFirst(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "select_first", nil, nil)
}

func (v *Viewers) ViewerSelectLast(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "select_last", nil, nil)
}

func (v *Viewers) ViewerSelectNext(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "select_next", nil, nil)
}

func (v *Viewers) ViewerSelectPrevious(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "select_previous", nil, nil)
}

func (v *Viewers) ViewerShortcuts(ctx context.Context, _ *server.Client, t BlockTarget) (*ViewerShortcutsResult, error) {
	var res ViewerShortcutsResult
	if err := v.callViewer(ctx, t, "shortcuts", nil, &res); err != nil {
		return nil, err
	}
	if res.Actions == nil {
		res.Actions = []ViewerShortcutsResultAction{}
	}
	return &res, nil
}

func (v *Viewers) ViewerShowView(ctx context.Context, _ *server.Client, t BlockTarget, p *ViewerShowViewParams) error {
	if err := viewer.ValidateView(p.View); err != nil {
		return badRequest(err.Error())
	}
	return v.callViewer(ctx, t, "show_view", p, nil)
}

func (v *Viewers) ViewerToggleHeader(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_header", nil, nil)
}

func (v *Viewers) ViewerToggleHex(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_hex", nil, nil)
}

func (v *Viewers) ViewerToggleInspector(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_inspector", nil, nil)
}

func (v *Viewers) ViewerToggleLineNumbers(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_line_numbers", nil, nil)
}

func (v *Viewers) ViewerToggleNavigator(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_navigator", nil, nil)
}

func (v *Viewers) ViewerToggleWrap(ctx context.Context, _ *server.Client, t BlockTarget) error {
	return v.callViewer(ctx, t, "toggle_wrap", nil, nil)
}

// OpenItems serves session.open_items for a backend on host hostID, as Rex
// 1.1.0-preview.2 did: it opens the items in a new viewer split from the
// opener's pane, which takes the focus, and the caller owns it.
func (v *Viewers) OpenItems(ctx context.Context, c *server.Client, p *SessionOpenItemsParams, hostID string) (*SessionOpenItemsResult, error) {
	dir := Val(p.Direction)
	if dir != "" && dir != "horizontal" && dir != "vertical" {
		return nil, badRequest(fmt.Sprintf("decoding input: unknown split direction %q", dir))
	}
	index := int(Val(p.Index))
	if err := checkOpenItems(p.Items, index, hostID); err != nil {
		return nil, err
	}
	switch with := Val(p.With); {
	case with == rex.ShellFlavor:
		return nil, viewerNotSupported(fmt.Sprintf("blocks of flavor %q do not open items", with))
	case with != "" && (with != rex.ViewerFlavor || !v.ViewersEnabled()):
		return nil, rex.NewError(rex.CodeNotFound, fmt.Sprintf("block flavor not found: %q", with), 404)
	case !v.ViewersEnabled():
		return nil, viewerNotSupported("no block flavor opens items here")
	}
	if chk, ok := v.host.(ViewerOpenerChecker); ok {
		if err := chk.CheckViewerOpener(ctx, p.SessionID, p.Opener); err != nil {
			return nil, err
		}
	}
	it := p.Items[index]
	path, name := Val(it.Path), cmp.Or(Val(it.Name), filepath.Base(Val(it.Path)))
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
	mime, err := viewer.DetectNamed(path, Val(it.Name))
	if err != nil {
		return nil, rex.NewError(rex.CodeRefused, "cannot open "+name+": "+err.Error(), 403)
	}

	openerID, err := v.host.ViewerOpener(ctx, p.SessionID, p.Opener)
	if rex.IsErrorCode(err, rex.CodeNotFound) {
		return nil, rex.NewError(rex.CodeNotFound, fmt.Sprintf("block %s not found in any window", Val(p.Opener)), 404)
	}
	if err != nil {
		return nil, err
	}
	if dir == "" {
		dir = "horizontal"
		if s, err := v.host.BlockSize(ctx, BlockTarget{SessionID: p.SessionID, BlockID: openerID}); err == nil &&
			uint32(s.Rows)*max(s.CellHeightPx, 1) > uint32(s.Cols)*max(s.CellWidthPx, 1) {
			dir = "vertical"
		}
	}
	items := viewerItems(p.Items)
	items[index].Mime = mime
	if _, ok := openItemsArgv(items); !ok {
		if err := v.checkOpenItemsManifest(); err != nil {
			return nil, err
		}
	}
	layout, _ := json.Marshal(P{"block": map[string]any{"flavor": rex.ViewerFlavor}})
	res, err := v.host.SessionNewSplit(context.WithValue(ctx, openItemsKey{}, openItems{items, index}), c, &SessionNewSplitParams{
		SessionID: p.SessionID, AnchorID: &openerID, Direction: dir, Side: "after",
		Layout: layout, Focus: Ptr(true),
	})
	if err != nil {
		return nil, err
	}
	return &SessionOpenItemsResult{
		BlockID: Ptr(res.BlockIDs[0]), Flavor: rex.ViewerFlavor, Mime: mime, Revision: res.Revision,
	}, nil
}

// checkOpenItems checks session.open_items's items as Rex 1.1.0-preview.2
// validated them.
func checkOpenItems(items []Item, index int, hostID string) error {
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
		if p := Val(it.Path); p != "" && !filepath.IsAbs(p) {
			return invalid("item %d: the path %q is not absolute", i, p)
		}
		if i == index && Val(it.Path) == "" {
			return invalid("item %d: path is required for the item at index", i)
		}
	}
	for i, it := range items {
		if h := Val(it.HostID); h != "" && h != hostID {
			return viewerNotSupported(fmt.Sprintf("item %d is on another machine, and opening items there is not supported yet", i))
		}
	}
	return nil
}

// viewerNotSupported is the not_supported error Rex gave for items it does
// not open.
func viewerNotSupported(msg string) error { return rex.NewError(rex.CodeNotSupported, msg, 400) }
