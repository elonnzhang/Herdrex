package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// shortTempDir is a temporary folder whose path is short enough for a Unix
// socket on macOS.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// session.open_items hands the viewer its items' names, kinds and the type
// detected from the name, in a file beside the control socket; the paths
// stay on argv only while they are few and short enough.
func TestViewerArgvCarriesOpenItems(t *testing.T) {
	dir := shortTempDir(t)
	v := &Viewers{ViewerProgram: []string{"/usr/local/bin/herdrex", "view"}, ViewerDir: dir}
	sock := filepath.Join(dir, "a1b2c3d4e5f6.sock")
	a, csv := filepath.Join(dir, "a.txt"), filepath.Join(dir, "t.csv")
	items := []viewer.Item{
		{Kind: "file", Name: "x.json", Path: a, Mime: "application/json"},
		{Kind: "file", Path: csv},
	}
	ctx := context.WithValue(t.Context(), openItemsKey{}, openItems{items, 1})
	argv := v.ViewerArgv(ctx, P{}, sock)
	wantArgv := []string{"/usr/local/bin/herdrex", "view", "--control", sock, "--index", "1", "--", a, csv}
	if !slices.Equal(argv, wantArgv) {
		t.Errorf("ViewerArgv = %q, want %q", argv, wantArgv)
	}
	data, err := os.ReadFile(sock + ".items")
	if err != nil {
		t.Fatalf("items file beside the socket: %v", err)
	}
	var got struct {
		Items []viewer.Item `json:"items"`
		Index int           `json:"index"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Index != 1 || !slices.Equal(got.Items, items) {
		t.Errorf("items file = %+v, want index 1 and %+v", got, items)
	}

	// An item with no path or a long list leaves the paths to the file: an
	// empty argument would open the working directory, and thousands of
	// paths can pass ARG_MAX.
	empty := []viewer.Item{{Kind: "file", Path: a}, {Kind: "file", Name: "later.txt"}}
	sock2 := filepath.Join(dir, "b1b2c3d4e5f6.sock")
	argv = v.ViewerArgv(context.WithValue(t.Context(), openItemsKey{}, openItems{empty, 0}), P{}, sock2)
	if want := []string{"/usr/local/bin/herdrex", "view", "--control", sock2}; !slices.Equal(argv, want) {
		t.Errorf("ViewerArgv with an empty path = %q, want %q", argv, want)
	}
	if data, err := os.ReadFile(sock2 + ".items"); err != nil || !strings.Contains(string(data), "later.txt") {
		t.Errorf("items file with an empty path = %s, %v", data, err)
	}

	many := make([]viewer.Item, 4096)
	for i := range many {
		many[i] = viewer.Item{Kind: "file", Path: filepath.Join(dir, strings.Repeat("p", 100)+fmt.Sprint(i))}
	}
	sock3 := filepath.Join(dir, "c1b2c3d4e5f6.sock")
	argv = v.ViewerArgv(context.WithValue(t.Context(), openItemsKey{}, openItems{many, 4095}), P{}, sock3)
	if len(argv) > 6 {
		t.Errorf("ViewerArgv of 4096 items has %d arguments, want the manifest alone", len(argv))
	}
	if slices.ContainsFunc(argv, func(a string) bool { return strings.HasPrefix(a, dir+"/ppp") }) {
		t.Errorf("ViewerArgv of 4096 items still carries paths")
	}
	data, err = os.ReadFile(sock3 + ".items")
	if err != nil {
		t.Fatal(err)
	}
	var all struct {
		Items []viewer.Item `json:"items"`
		Index int           `json:"index"`
	}
	if err := json.Unmarshal(data, &all); err != nil || len(all.Items) != 4096 || all.Index != 4095 {
		t.Errorf("items file of 4096 = %d items, index %d, %v", len(all.Items), all.Index, err)
	}

	// A backend may spawn before it readied its folder, as hc does: the
	// manifest readies the folder as the spawn requires it.
	created := filepath.Join(shortTempDir(t), "created")
	v.ViewerDir = created
	sock4 := filepath.Join(created, "d1b2c3d4e5f6.sock")
	argv = v.ViewerArgv(context.WithValue(t.Context(), openItemsKey{}, openItems{items, 0}), P{}, sock4)
	if want := []string{"/usr/local/bin/herdrex", "view", "--control", sock4, "--", a, csv}; !slices.Equal(argv, want) {
		t.Errorf("ViewerArgv before the folder exists = %q, want %q", argv, want)
	}
	if _, err := os.Stat(sock4 + ".items"); err != nil {
		t.Errorf("items file before the folder exists: %v", err)
	}
	if fi, err := os.Stat(created); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the viewer folder made for the items file = %v, %v; want a 0700 folder", fi, err)
	}
}

// When the manifest cannot be written, paths on the command line still obey
// the same limits: no empty argument and no list past ARG_MAX.
func TestViewerArgvOpenItemsWhenManifestWriteFails(t *testing.T) {
	short := "/tmp/a.txt"
	many := make([]viewer.Item, 4096)
	for i := range many {
		many[i] = viewer.Item{Kind: "file", Path: filepath.Join("/tmp", strings.Repeat("p", 100)+fmt.Sprint(i))}
	}
	cases := []struct {
		name  string
		items []viewer.Item
		index int
		want  []string
	}{
		{"oversized", many, 4095, []string{"--index", "4095"}},
		{"empty path", []viewer.Item{{Kind: "file", Path: short}, {Kind: "file", Name: "later.txt"}}, 0, nil},
		{"paths fit", []viewer.Item{{Kind: "file", Path: short}}, 0, []string{"--", short}},
	}
	causes := []struct {
		name  string
		setup func(t *testing.T) (dir, sock string)
	}{
		{"folder not private", func(t *testing.T) (string, string) {
			dir := filepath.Join(shortTempDir(t), "open")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			os.Chmod(dir, 0o755)
			return dir, filepath.Join(dir, "a1b2c3d4e5f6.sock")
		}},
		{"manifest write fails", func(t *testing.T) (string, string) {
			dir := shortTempDir(t)
			sock := filepath.Join(dir, "a1b2c3d4e5f6.sock")
			if err := os.Mkdir(OpenItemsFile(sock), 0o700); err != nil {
				t.Fatal(err)
			}
			return dir, sock
		}},
	}
	for _, cause := range causes {
		for _, tc := range cases {
			t.Run(cause.name+"/"+tc.name, func(t *testing.T) {
				dir, sock := cause.setup(t)
				v := &Viewers{ViewerProgram: []string{"/usr/local/bin/herdrex", "view"}, ViewerDir: dir}
				ctx := context.WithValue(t.Context(), openItemsKey{}, openItems{tc.items, tc.index})
				argv := v.ViewerArgv(ctx, P{}, sock)
				want := append([]string{"/usr/local/bin/herdrex", "view", "--control", sock}, tc.want...)
				if !slices.Equal(argv, want) {
					t.Errorf("ViewerArgv = %q, want %q", argv, want)
				}
			})
		}
	}
}

// A viewer starts in its pane before it listens on its control socket, so a
// call right after it is made waits briefly for the socket to appear, for a
// missing socket and for one left behind by a viewer that died.
func TestSendViewerWaitsForControlSocket(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "stale"}[stale], func(t *testing.T) {
			dir := shortTempDir(t)
			sock := filepath.Join(dir, "viewer.sock")
			if stale {
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatal(err)
				}
				ln.(*net.UnixListener).SetUnlinkOnClose(false)
				ln.Close()
			}
			shown := make(chan []viewer.Item, 1)
			stopped := make(chan func(), 1)
			failed := make(chan error, 1)
			go func() {
				time.Sleep(120 * time.Millisecond)
				stop, err := viewer.Listen(sock, func(items []viewer.Item, _ int) (bool, error) {
					shown <- items
					return false, nil
				})
				if err != nil {
					failed <- err
					return
				}
				stopped <- stop
			}()
			items := []viewer.Item{{Kind: "file", Path: filepath.Join(dir, "a.txt")}}
			declined, err := sendViewer(t.Context(), sock, items, 0)
			if err != nil {
				t.Fatalf("sendViewer: %v", err)
			}
			if declined {
				t.Fatal("the viewer declined the items")
			}
			select {
			case got := <-shown:
				if !slices.Equal(got, items) {
					t.Errorf("the viewer showed %+v, want %+v", got, items)
				}
			case err := <-failed:
				t.Fatalf("listening as the viewer: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("the viewer never got the items")
			}
			if stop := <-stopped; stop != nil {
				stop()
			}
		})
	}
}

func TestCallViewerWaitsForControlSocket(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "viewer.sock")
	v := &Viewers{}
	v.host = &sockHost{sock: sock}
	called := make(chan string, 1)
	stopped := make(chan func(), 1)
	failed := make(chan error, 1)
	go func() {
		time.Sleep(120 * time.Millisecond)
		stop, err := viewer.ListenControl(sock,
			func([]viewer.Item, int) (bool, error) { return false, nil },
			func(method string, _ json.RawMessage) (any, func(), error) {
				called <- method
				return nil, nil, nil
			})
		if err != nil {
			failed <- err
			return
		}
		stopped <- stop
	}()
	if err := v.ViewerScrollDown(t.Context(), nil, BlockTarget{SessionID: "s1", BlockID: "b1"}); err != nil {
		t.Fatalf("ViewerScrollDown: %v", err)
	}
	select {
	case got := <-called:
		if got != "scroll_down" {
			t.Errorf("the viewer was called with %q, want scroll_down", got)
		}
	case err := <-failed:
		t.Fatalf("listening as the viewer: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the viewer never got the call")
	}
	if stop := <-stopped; stop != nil {
		stop()
	}
}

// A viewer that never answers fails without naming the socket or its folder.
func TestSendViewerErrorHidesSocketPath(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "missing.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, err := sendViewer(ctx, sock, []viewer.Item{{Kind: "file", Path: filepath.Join(dir, "a.txt")}}, 0)
	if !rex.IsErrorCode(err, rex.CodeInternal) {
		t.Fatalf("sendViewer to a missing viewer = %v, want internal", err)
	}
	var re *rex.Error
	if !errors.As(err, &re) {
		t.Fatalf("sendViewer error = %T, want *rex.Error", err)
	}
	if strings.Contains(re.Message, sock) || strings.Contains(re.Message, dir) {
		t.Errorf("the error names the socket path: %q", re.Message)
	}
	if !strings.Contains(re.Message, "not answering") {
		t.Errorf("the error = %q, want it to say the viewer is not answering", re.Message)
	}
}

// Killed viewers can leave drop folders whose socket is gone; a new viewer
// clears those and old item files, keeping live, fresh and socketed ones.
func TestSweepViewerDirCleansOrphans(t *testing.T) {
	dir := shortTempDir(t)
	old := time.Now().Add(-2 * time.Minute)
	mkdir := func(name string, when time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, when, when)
		return path
	}
	mkfile := func(name string, when time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, when, when)
		return path
	}
	dead := func(name string, when time.Time) string {
		path := filepath.Join(dir, name)
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
		os.Chtimes(path, when, when)
		return path
	}
	orphanOld := mkdir("aaaa.sock.d", old)
	orphanFresh := mkdir("bbbb.sock.d", time.Now())
	liveSock := filepath.Join(dir, "cccc.sock")
	stop, err := viewer.Listen(liveSock, func([]viewer.Item, int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	os.Chtimes(liveSock, old, old)
	liveDir := mkdir("cccc.sock.d", old)
	staleSock := dead("dddd.sock", old)
	staleDir := mkdir("dddd.sock.d", time.Now())
	itemsOld := mkfile("eeee.sock.items", old)
	itemsFresh := mkfile("ffff.sock.items", time.Now())
	itemsLive := mkfile("cccc.sock.items", old)

	sweepViewerDir(dir)
	for path, want := range map[string]bool{
		orphanOld: false, orphanFresh: true,
		liveSock: true, liveDir: true, itemsLive: true,
		staleSock: false, staleDir: false,
		itemsOld: false, itemsFresh: true,
	} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", filepath.Base(path), err == nil, want)
		}
	}
}

// Viewers need OpenTTY, which only darwin and linux have.
func TestViewerSupportedOS(t *testing.T) {
	for goos, want := range map[string]bool{
		"darwin": true, "linux": true,
		"windows": false, "freebsd": false, "openbsd": false, "netbsd": false, "": false,
	} {
		if got := viewerSupportedOS(goos); got != want {
			t.Errorf("viewerSupportedOS(%q) = %v, want %v", goos, got, want)
		}
	}
}

// openItemsHost is a ViewerHost whose blocks run here, whose opener is b1,
// and whose SessionNewSplit records how often it was called.
type openItemsHost struct {
	sockHost
	splits int
}

func (h *openItemsHost) SessionNewSplit(context.Context, *server.Client, *SessionNewSplitParams) (*SessionNewSplitResult, error) {
	h.splits++
	return &SessionNewSplitResult{BlockIDs: []string{"b2"}, Revision: 1}, nil
}

func (h *openItemsHost) BlockSize(context.Context, BlockTarget) (Size, error) { return Size{}, nil }

// remoteOpenerHost is a ViewerHost whose blocks may run on another machine
// and that refuses the opener as being there, as hc's unified host does for
// an opener on a remote hc machine.
type remoteOpenerHost struct {
	openItemsHost
	checked int
}

func (h *remoteOpenerHost) CheckViewerOpener(context.Context, string, *string) error {
	h.checked++
	return rex.NewError(rex.CodeRefused, "a viewer runs only on the machine Herdrex runs on, not on gpu", 403)
}

// session.open_items asks a host that serves other machines whether the
// opener is here before it stats the item's local path: a path missing on
// this machine is refused, not not_found, and no split is made.
func TestOpenItemsRefusesRemoteOpenerBeforeStat(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.txt")
	host := &remoteOpenerHost{}
	v := &Viewers{}
	v.InitViewers(host)
	v.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	v.ViewerDir = shortTempDir(t)
	_, err := v.OpenItems(t.Context(), nil, &SessionOpenItemsParams{
		SessionID: "s1",
		Items:     []Item{{Kind: "file", Path: &missing}},
	}, "host1")
	want := "refused: a viewer runs only on the machine Herdrex runs on, not on gpu"
	if err == nil || err.Error() != want {
		t.Errorf("OpenItems = %v, want %s", err, want)
	}
	if host.checked != 1 {
		t.Errorf("CheckViewerOpener called %d times, want 1", host.checked)
	}
	if host.splits != 0 {
		t.Errorf("SessionNewSplit called %d times, want 0", host.splits)
	}
}

// session.open_items fails before spawning when the items cannot go on the
// viewer's command line and the manifest beside its socket cannot be
// written: a viewer would otherwise start with nothing to show.
func TestOpenItemsRefusesWhenItemsCannotBeDelivered(t *testing.T) {
	a := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(a, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	needsManifest := []Item{{Kind: "file", Path: &a}, {Kind: "file", Name: Ptr("later.txt")}}
	long := "/" + strings.Repeat("p", maxOpenItemsArgv+64)
	oversized := []Item{{Kind: "file", Path: &a}, {Kind: "file", Path: &long}}
	for _, tc := range []struct {
		name       string
		mode       os.FileMode
		items      []Item
		wantErr    string
		wantSplits int
	}{
		{"items fit argv, manifest unwritable", 0o500, []Item{{Kind: "file", Path: &a}}, "", 1},
		{"items need manifest, manifest unwritable", 0o500, needsManifest, "viewer's items", 0},
		{"oversized items, manifest unwritable", 0o500, oversized, "viewer's items", 0},
		{"items need manifest, folder not private", 0o755, needsManifest, "viewer folder", 0},
		{"items need manifest, manifest writable", 0o700, needsManifest, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == 0o500 && os.Geteuid() == 0 {
				t.Skip("root can write in a read-only folder")
			}
			vdir := filepath.Join(shortTempDir(t), "v")
			if err := os.MkdirAll(vdir, tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(vdir, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(vdir, 0o700) })
			host := &openItemsHost{}
			v := &Viewers{}
			v.InitViewers(host)
			v.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
			v.ViewerDir = vdir
			res, err := v.OpenItems(t.Context(), nil, &SessionOpenItemsParams{SessionID: "s1", Items: tc.items}, "host1")
			if tc.wantErr != "" {
				if err == nil || !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("OpenItems = %+v, %v; want an internal error naming %q", res, err, tc.wantErr)
				}
			} else if err != nil {
				t.Errorf("OpenItems: %v", err)
			} else if res == nil || res.BlockID == nil || *res.BlockID != "b2" {
				t.Errorf("OpenItems = %+v, want block b2", res)
			}
			if host.splits != tc.wantSplits {
				t.Errorf("SessionNewSplit called %d times, want %d", host.splits, tc.wantSplits)
			}
		})
	}
}
