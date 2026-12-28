package backend

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// dropData is dropped content as the API carries it inline.
func dropData(s string) *string { return api.Optional(base64.StdEncoding.EncodeToString([]byte(s))) }

// sockHost is a ViewerHost whose blocks run here and whose only viewer
// listens on sock.
type sockHost struct{ sock string }

func (h *sockHost) ViewerSocket(context.Context, BlockTarget) (string, error) {
	return h.sock, nil
}

func (h *sockHost) ViewerOpener(context.Context, string, *string) (string, error) {
	return "b1", nil
}

func (h *sockHost) ViewersHere() bool { return true }

func (h *sockHost) SessionNewSplit(context.Context, *server.Client, *SessionNewSplitParams) (*SessionNewSplitResult, error) {
	return &SessionNewSplitResult{}, nil
}

func (h *sockHost) BlockSize(context.Context, BlockTarget) (Size, error) { return Size{}, nil }

// TestViewerDropRemovesTheCopyWhenTheViewerIsGone checks that content copied
// into a viewer's drop folder goes with the viewer that cannot take it,
// leaving no copy behind for the sweep to find.
func TestViewerDropRemovesTheCopyWhenTheViewerIsGone(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "v1.sock") // no viewer listens on it
	v := &Viewers{}
	v.host = &sockHost{sock: sock}
	_, err := v.ViewerDrop(t.Context(), nil, BlockTarget{SessionID: "s1", BlockID: "b1"},
		&ViewerDropParams{Items: []api.TerminalDropParamsItem{{Kind: "data", Name: api.Optional("x.txt"), Data: dropData("hello")}}})
	if err == nil {
		t.Fatal("a drop on a viewer that is not there succeeded")
	}
	if ents, err := os.ReadDir(viewer.DropDir(sock)); err == nil && len(ents) != 0 {
		t.Errorf("the drop folder still holds %d entries, want none", len(ents))
	}
}

// TestTempExt checks the extension a copy of dropped content keeps: only a
// short run of letters and digits, since the name comes from the client.
func TestTempExt(t *testing.T) {
	long := "." + strings.Repeat("x", 20)
	for title, want := range map[string]string{
		"a.txt":          ".txt",
		"x.tar.gz":       ".gz",
		"no-ext":         "",
		"a.":             "",
		"a.t/../evil.sh": ".sh",
		"a.b\\c":         "", // a backslash is no separator to keep
		"a." + long[1:]:  "",
		"a.é":            "",
		"pic.PNG":        ".PNG",
	} {
		if got := tempExt(title); got != want {
			t.Errorf("tempExt(%q) = %q, want %q", title, got, want)
		}
	}
}

// TestConcurrentDropsShareTheDropDir checks that one drop removing its copy
// never removes the folder another drop is about to put its copy in.
func TestConcurrentDropsShareTheDropDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "v.sock.d")
	first, err := keepDrop(dir, "a.txt", strings.NewReader("first"))
	if err != nil {
		t.Fatal(err)
	}

	inCreate := make(chan struct{})
	release := make(chan struct{})
	type result struct {
		path string
		err  error
	}
	second := make(chan result, 1)
	go func() {
		path, err := keepDropWith(dir, "b.txt", strings.NewReader("second"), func(dir, pattern string) (*os.File, error) {
			close(inCreate)
			<-release
			return os.CreateTemp(dir, pattern)
		})
		second <- result{path, err}
	}()
	<-inCreate
	// The second drop has made its folder and waits to make its copy. The
	// first drop gives up its copy in the same folder in the meantime.
	forgetCopy(first)
	close(release)
	got := <-second
	if got.err != nil {
		t.Fatalf("the second drop failed after the first dropped its copy: %v", got.err)
	}
	defer forgetCopy(got.path)
	data, err := os.ReadFile(got.path)
	if err != nil || string(data) != "second" {
		t.Errorf("the second copy holds %q, %v; want %q", data, err, "second")
	}
}

// TestKeepDropCreateFailureKeepsDropDir checks that failing to create a copy
// leaves the shared drop folder, and the copies already in it, for the other
// drops that use it.
func TestKeepDropCreateFailureKeepsDropDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "v.sock.d")
	existing, err := keepDrop(dir, "a.txt", strings.NewReader("first"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = keepDropWith(dir, "b.txt", strings.NewReader("second"), func(string, string) (*os.File, error) {
		return nil, errors.New("no temp file")
	})
	if err == nil {
		t.Fatal("keepDropWith with a failing CreateTemp succeeded")
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "first" {
		t.Errorf("the existing copy is gone: %q, %v", data, err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Errorf("the shared drop folder with a copy in it is gone: %v", err)
	}
	// A folder another drop made but has not filled yet is shared too: a
	// failed CreateTemp must leave it for that drop.
	empty := filepath.Join(t.TempDir(), "other.sock.d")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _ = keepDropWith(empty, "c.txt", strings.NewReader("third"), func(string, string) (*os.File, error) {
		return nil, errors.New("no temp file")
	})
	if st, err := os.Stat(empty); err != nil || !st.IsDir() {
		t.Errorf("the shared empty drop folder is gone: %v", err)
	}
}

// dropSockHost is a sockHost whose blocks each have their own control socket.
type dropSockHost struct {
	sockHost
	socks map[string]string
}

func (h *dropSockHost) ViewerSocket(_ context.Context, t BlockTarget) (string, error) {
	return h.socks[t.BlockID], nil
}

// TestHungViewerDoesNotBlockAnotherViewersDrop checks that a drop on a viewer
// whose control socket stopped answering does not hold up a drop on another
// viewer.
func TestHungViewerDoesNotBlockAnotherViewersDrop(t *testing.T) {
	dir := shortTempDir(t)
	sockA := filepath.Join(dir, "aaaa.sock")
	sockB := filepath.Join(dir, "bbbb.sock")

	ln, err := net.Listen("unix", sockA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	asked := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		var req struct {
			Items []viewer.Item `json:"items"`
		}
		if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
			conn.Close()
			return
		}
		asked <- conn
	}()

	stopB, err := viewer.Listen(sockB, func([]viewer.Item, int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopB)

	v := &Viewers{}
	v.host = &dropSockHost{
		sockHost: sockHost{sock: sockA},
		socks:    map[string]string{"b1": sockA, "b2": sockB},
	}
	drop := func(ctx context.Context, block, content string) error {
		_, err := v.ViewerDrop(ctx, nil, BlockTarget{SessionID: "s1", BlockID: block},
			&ViewerDropParams{Items: []api.TerminalDropParamsItem{{Kind: "data", Name: api.Optional("x.txt"), Data: dropData(content)}}})
		return err
	}

	hung := make(chan error, 1)
	go func() { hung <- drop(t.Context(), "b1", "on the hung viewer") }()

	var conn net.Conn
	select {
	case conn = <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the hung viewer was never asked to show the drop")
	}
	t.Cleanup(func() { conn.Close() })

	answering := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() { answering <- drop(ctx, "b2", "on the answering viewer") }()
	select {
	case err := <-answering:
		if err != nil {
			t.Errorf("drop on the answering viewer: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("a hung viewer held up a drop on another viewer")
		conn.Close()
		<-answering
	}
	conn.Close()
	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Error("the drop on the hung viewer did not end after its socket closed")
	}
}

// TestViewerDropKeepsOnlyTheLatestCopy checks that showing a new drop, inline
// or from a path, removes the copy the viewer showed before, so repeated
// drops cannot pile their copies up in the viewer's folder.
func TestViewerDropKeepsOnlyTheLatestCopy(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "cccc.sock")
	shown := make(chan string, maxViewerDrops+4)
	stop, err := viewer.Listen(sock, func(items []viewer.Item, index int) (bool, error) {
		shown <- items[index].Path
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	v := &Viewers{}
	v.host = &sockHost{sock: sock}

	drop := func(items ...api.TerminalDropParamsItem) string {
		t.Helper()
		if _, err := v.ViewerDrop(t.Context(), nil, BlockTarget{SessionID: "s1", BlockID: "b1"},
			&ViewerDropParams{Items: items}); err != nil {
			t.Fatalf("drop: %v", err)
		}
		return <-shown
	}
	dropDataItem := func(content string) api.TerminalDropParamsItem {
		return api.TerminalDropParamsItem{Kind: "data", Name: api.Optional("drop.txt"), Data: dropData(content)}
	}

	prev := ""
	for i := 0; i <= maxViewerDrops; i++ {
		content := fmt.Sprintf("content %d", i)
		path := drop(dropDataItem(content))
		if prev != "" {
			if _, err := os.Stat(prev); !os.IsNotExist(err) {
				t.Fatalf("drop %d left the previous copy %s behind (stat: %v)", i, prev, err)
			}
		}
		data, err := os.ReadFile(path)
		if err != nil || string(data) != content {
			t.Errorf("drop %d: copy %s holds %q, %v; want %q", i, path, data, err, content)
		}
		ents, err := os.ReadDir(viewer.DropDir(sock))
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != 1 {
			t.Fatalf("drop %d: drop folder holds %d entries, want 1", i, len(ents))
		}
		prev = path
	}

	// Showing a file from this machine also makes the copied drop obsolete.
	local := filepath.Join(dir, "local.txt")
	if err := os.WriteFile(local, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := drop(api.TerminalDropParamsItem{Kind: "file", Path: api.Optional(local)}); got != local {
		t.Errorf("viewer showed %q, want %q", got, local)
	}
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Errorf("the copy %s remains after a file from this machine showed (stat: %v)", prev, err)
	}
	if ents, err := os.ReadDir(viewer.DropDir(sock)); err == nil && len(ents) != 0 {
		t.Errorf("the drop folder holds %d entries after a file from this machine showed, want 0", len(ents))
	}
}

// TestDropTableShowOnce checks that a drop only shows while it is its block's
// newest: an older one whose content came late must not replace a newer one.
func TestDropTableShowOnce(t *testing.T) {
	var tbl dropTable
	old := pendingDrop{session: "s1", block: "b1", sock: "s1.sock"}
	ref, err := tbl.add(old)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := tbl.take(ref, "s1", "b1")
	if !ok {
		t.Fatal("the ref did not open")
	}
	tbl.replace("b1") // a newer drop on the same block
	shown := false
	if ran, _ := tbl.withCurrent(d, func() error { shown = true; return nil }); ran || shown {
		t.Error("a replaced drop showed its content")
	}
}

// TestDropTableUploadCopiesStayBounded checks that repeated drops whose
// content arrives on their streams keep only the copy the viewer shows,
// however many drops go by: taking a ref at data.connect frees its slot, so
// the pending cap alone does not bound the copies in the drop folder.
func TestDropTableUploadCopiesStayBounded(t *testing.T) {
	var tbl dropTable
	dir := filepath.Join(t.TempDir(), "v.sock.d")
	prev := ""
	for i := 0; i <= maxViewerDrops; i++ {
		content := fmt.Sprintf("upload %d", i)
		path, err := keepDrop(dir, fmt.Sprintf("u%d.txt", i), strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		ref, err := tbl.add(pendingDrop{session: "s1", block: "b1", sock: "v.sock"})
		if err != nil {
			t.Fatal(err)
		}
		d, ok := tbl.take(ref, "s1", "b1")
		if !ok {
			t.Fatal("the ref did not open")
		}
		shown, err := tbl.withCurrentCopy(d, path, func() error { return nil })
		if !shown || err != nil {
			t.Fatalf("upload %d: withCurrentCopy = %v, %v; want ran and no error", i, shown, err)
		}
		if prev != "" {
			if _, err := os.Stat(prev); !os.IsNotExist(err) {
				t.Fatalf("upload %d left the previous copy %s behind (stat: %v)", i, prev, err)
			}
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Errorf("upload %d: copy %s holds %q, %v; want %q", i, path, data, err, content)
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != 1 {
			t.Fatalf("upload %d: drop folder holds %d entries, want 1", i, len(ents))
		}
		prev = path
	}
}

// TestDropTableWithCurrentCopy checks that a drop whose content is shown
// makes its copy the viewer's, removing the copy shown before, while a drop
// whose send fails or that was replaced keeps the copy shown before.
func TestDropTableWithCurrentCopy(t *testing.T) {
	var tbl dropTable
	dir := filepath.Join(t.TempDir(), "v.sock.d")
	oldPath, err := keepDrop(dir, "old.txt", strings.NewReader("old"))
	if err != nil {
		t.Fatal(err)
	}
	newPath, err := keepDrop(dir, "new.txt", strings.NewReader("new"))
	if err != nil {
		t.Fatal(err)
	}
	tbl.setCopy("v.sock", oldPath)
	take := func() pendingDrop {
		t.Helper()
		ref, err := tbl.add(pendingDrop{session: "s1", block: "b1", sock: "v.sock"})
		if err != nil {
			t.Fatal(err)
		}
		d, ok := tbl.take(ref, "s1", "b1")
		if !ok {
			t.Fatal("the ref did not open")
		}
		return d
	}

	d := take()
	shown, err := tbl.withCurrentCopy(d, newPath, func() error { return nil })
	if !shown || err != nil {
		t.Fatalf("withCurrentCopy = %v, %v; want ran and no error", shown, err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("the previous copy is still there: %v", err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("the new copy is gone: %v", err)
	}

	// A send that fails leaves the copy shown before in place.
	failedPath, err := keepDrop(dir, "failed.txt", strings.NewReader("failed"))
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("send failed")
	shown, err = tbl.withCurrentCopy(take(), failedPath, func() error { return boom })
	if !shown || !errors.Is(err, boom) {
		t.Fatalf("withCurrentCopy for a failed send = %v, %v; want ran and %v", shown, err, boom)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("the copy shown before a failed send is gone: %v", err)
	}

	// A replaced drop neither runs nor replaces the copy shown before.
	stalePath, err := keepDrop(dir, "stale.txt", strings.NewReader("stale"))
	if err != nil {
		t.Fatal(err)
	}
	replaced := take()
	tbl.replace("b1")
	shown, err = tbl.withCurrentCopy(replaced, stalePath, func() error {
		t.Error("a replaced drop showed its content")
		return nil
	})
	if shown || err != nil {
		t.Errorf("withCurrentCopy for a replaced drop = %v, %v; want not run and no error", shown, err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Errorf("the copy shown before a replaced drop is gone: %v", err)
	}
}
