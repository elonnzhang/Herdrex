package hc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/viewer"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
)

// viewerRig is an hc backend with one session holding a shell, attached by
// a client that reads its events.
type viewerRig struct {
	fs    *hcctl.FakeServer
	b     *Backend
	rc    *rexcli.Conn
	sid   string
	shell string
	dir   string
}

func newViewerRig(t *testing.T) *viewerRig {
	t.Helper()
	fs, b, ts := startTestBackend(t, "")
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	// Not t.TempDir: socket paths must stay under 104 bytes on macOS.
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	b.ViewerDir = filepath.Join(vdir, "v")
	t1 := fs.AddTerminal(hcctl.Terminal{Name: "main", CWD: "/tmp/projA", Argv: []string{"zsh"}})
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	rc, err := rexcli.Dial(t.Context(), ts.URL, &rexcli.Options{Kind: "cli", Name: "viewer-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rc.Close() })
	var list api.SessionListResult
	if err := rc.Call(t.Context(), "session.list", nil, &list); err != nil || len(list.Sessions) != 1 {
		t.Fatalf("session.list = %+v, %v", list, err)
	}
	sid := list.Sessions[0].SessionID
	if err := rc.Call(t.Context(), "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello viewer\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "t.csv"), []byte("name,qty\napple,3\n"), 0o644)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	return &viewerRig{fs: fs, b: b, rc: rc, sid: sid, shell: b.IDs.Rex("block", t1), dir: dir}
}

// split makes a viewer of path beside the shell with session.new_split.
func (r *viewerRig) split(t *testing.T, path string) string {
	t.Helper()
	var res api.SessionNewSplitResult
	opts := map[string]any{}
	if path != "" {
		opts["path"] = path
	}
	if err := r.rc.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": r.sid, "anchor_id": r.shell, "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor, "options": opts}},
	}, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.BlockIDs) != 1 {
		t.Fatalf("block_ids = %v", res.BlockIDs)
	}
	return res.BlockIDs[0]
}

// terminalOf is the hc terminal behind block.
func (r *viewerRig) terminalOf(t *testing.T, block string) hcctl.Terminal {
	t.Helper()
	addr, ok := r.b.IDs.Native(block)
	if !ok {
		t.Fatalf("%s names no hc terminal", block)
	}
	term, ok := r.fs.TerminalSnapshot(addr)
	if !ok {
		t.Fatalf("no hc terminal %s", addr)
	}
	return term
}

// nextEvent waits for the next session event of type typ, skipping others.
func nextEvent(t *testing.T, rc *rexcli.Conn, typ string) json.RawMessage {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-rc.Events():
			if ev.Type != "session_event" {
				continue
			}
			var se rex.SessionEvent
			if json.Unmarshal(ev.Payload, &se) == nil && se.Event.Type == typ {
				return se.Event.Payload
			}
		case <-timeout:
			t.Fatalf("no %s event", typ)
		}
	}
}

// A layout block of the viewer flavor runs herdrex view in a new hc
// terminal, marked as a viewer, with a control socket of its own. Rex sees
// a viewer block labeled file, with the viewer's ui and drop, in
// block_created, list_blocks, describe_block and session.view, as Rex
// 1.1.0-preview.2 described its own.
func TestViewerFromLayout(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, r.dir+"/a.txt")

	term := r.terminalOf(t, v)
	if term.Labels[labelFlavor] != rex.ViewerFlavor {
		t.Errorf("labels = %v, want %s=%s", term.Labels, labelFlavor, rex.ViewerFlavor)
	}
	sock := term.Labels[labelControl]
	if sock == "" || filepath.Dir(sock) != r.b.ViewerDir {
		t.Errorf("control socket %q is not in %s", sock, r.b.ViewerDir)
	}
	want := []string{"/usr/local/bin/herdrex", "view", "--control", sock, "--", r.dir + "/a.txt"}
	if !slices.Equal(term.Argv, want) {
		t.Errorf("argv = %q, want %q", term.Argv, want)
	}

	var created api.BlockCreated
	json.Unmarshal(nextEvent(t, r.rc, "block_created"), &created)
	if created.BlockID != v || created.CreatorName != rex.ViewerCreator || created.Flavor != rex.ViewerFlavor ||
		created.Label != "file" || !slices.Equal(created.Ui, []string{"terminal"}) ||
		!slices.Equal(created.Drop, []string{"file", "directory", "text/plain"}) {
		t.Errorf("block_created = %+v", created)
	}

	var d api.SessionDescribeBlockResult
	if err := r.rc.Call(t.Context(), "session.describe_block", map[string]any{"session_id": r.sid, "block_id": v}, &d); err != nil {
		t.Fatal(err)
	}
	if api.Val(d.Block.CreatorName) != rex.ViewerCreator || api.Val(d.Block.Flavor) != rex.ViewerFlavor ||
		d.Block.Label != "file" || !slices.Equal(d.Block.Drop, []string{"file", "directory", "text/plain"}) ||
		!slices.Equal(d.Block.Ui, []string{"terminal"}) {
		t.Errorf("describe_block = %+v", d.Block)
	}
	methods := slices.Sorted(func(yield func(string) bool) {
		for k := range d.API.Methods {
			if !yield(k) {
				return
			}
		}
	})
	wantMethods := []string{"blob_read", "clear", "clipboard_read", "drop", "format", "input", "modes", "open",
		"process", "program_status", "pwd", "reset", "resize", "set_theme", "size", "title", "write"}
	if !slices.Equal(methods, wantMethods) {
		t.Errorf("describe_block api methods = %q, want %q", methods, wantMethods)
	}

	var list api.SessionListBlocksResult
	r.rc.Call(t.Context(), "session.list_blocks", map[string]any{"session_id": r.sid}, &list)
	kinds := map[string]string{}
	for _, b := range list.Blocks {
		kinds[api.Val(b.BlockID)] = api.Val(b.Flavor)
	}
	if kinds[v] != rex.ViewerFlavor || kinds[r.shell] != rex.ShellFlavor {
		t.Errorf("list_blocks flavors = %v", kinds)
	}

	var view rex.View
	r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &view)
	found := false
	for _, w := range view.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if b.BlockID == v {
					found = true
					if b.CreatorName != rex.ViewerCreator || b.Flavor != rex.ViewerFlavor || b.Label != "file" {
						t.Errorf("view block = %+v", b)
					}
				}
			}
		}
	}
	if !found {
		t.Error("session.view does not show the viewer")
	}
}

// A viewer with no path starts empty, waiting for open.
func TestViewerWithoutPath(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	term := r.terminalOf(t, v)
	want := []string{"/usr/local/bin/herdrex", "view", "--control", term.Labels[labelControl]}
	if !slices.Equal(term.Argv, want) {
		t.Errorf("argv = %q, want %q", term.Argv, want)
	}
}

// A viewer path that is not absolute is refused before any terminal starts,
// and ~ is the home directory.
func TestViewerPathOption(t *testing.T) {
	r := newViewerRig(t)
	err := r.rc.Call(t.Context(), "session.new_split", map[string]any{
		"session_id": r.sid, "anchor_id": r.shell, "direction": "horizontal", "side": "after",
		"layout": map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor, "options": map[string]any{"path": "rel.txt"}}},
	}, nil)
	want := `bad_request: creating "com.superlogical.viewer.file": path: "rel.txt" is not an absolute path and does not start with ~`
	if err == nil || err.Error() != want {
		t.Errorf("relative path: %v, want %s", err, want)
	}
	home, _ := os.UserHomeDir()
	v := r.split(t, "~/notes.md")
	if argv := r.terminalOf(t, v).Argv; argv[len(argv)-1] != filepath.Join(home, "notes.md") {
		t.Errorf("argv = %q, want ~ expanded", argv)
	}
}

// A viewer answers the terminal methods it shares and refuses the
// terminal's own with method_not_found, as Rex 1.1.0-preview.2's did.
func TestViewerMethods(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, r.dir+"/a.txt")
	call := func(method string) error {
		return r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": v, "method": method, "args": map[string]any{}}, nil)
	}
	for _, m := range []string{"title", "size", "pwd", "process"} {
		if err := call(m); err != nil {
			t.Errorf("%s on a viewer: %v", m, err)
		}
	}
	for _, m := range []string{"ports", "input_mode", "list_dir", "upload_begin", "download_begin", "program_resume_records"} {
		if err := call(m); !rex.IsErrorCode(err, rex.CodeMethodNotFound) {
			t.Errorf("%s on a viewer: %v, want method_not_found", m, err)
		}
	}
	// Rex 1.1.0-preview.2 answered these on a viewer.
	for method, want := range map[string]string{
		"pwd":            `{}`,
		"process":        `{"last_exit":null}`,
		"program_status": `{"records":[]}`,
	} {
		var got json.RawMessage
		if err := r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": v, "method": method, "args": map[string]any{}}, &got); err != nil || string(got) != want {
			t.Errorf("%s on a viewer = %s, %v; want %s", method, got, err, want)
		}
	}
}

// block_creator.list names the viewer beside the terminal, as Rex
// 1.1.0-preview.2 did, with its open claim.
func TestViewerCreator(t *testing.T) {
	r := newViewerRig(t)
	var res api.BlockCreatorListResult
	if err := r.rc.Call(t.Context(), "block_creator.list", nil, &res); err != nil {
		t.Fatal(err)
	}
	var names []string
	var viewer *api.Creator
	for i, c := range res.Creators {
		names = append(names, c.Name)
		if c.Name == rex.ViewerCreator {
			viewer = &res.Creators[i]
		}
	}
	if viewer == nil {
		t.Fatalf("creators = %q, want the viewer", names)
	}
	f := viewer.Flavors[0]
	if f.Flavor != rex.ViewerFlavor || f.Name != "file" || len(f.Open) != 1 ||
		!slices.Equal(f.Open[0].Types, []string{"*/*"}) || api.Val(f.Open[0].Rank) != "fallback" || !api.Val(f.Open[0].Many) {
		t.Errorf("viewer flavor = %+v", f)
	}
	if _, ok := viewer.API.Methods["open"]; !ok || len(viewer.API.Methods) != 2 {
		t.Errorf("viewer api methods = %v, want open and drop", viewer.API.Methods)
	}
	if !strings.Contains(viewer.Description, "Shows a file") {
		t.Errorf("description = %q", viewer.Description)
	}
}

// fakeViewer answers on block's control socket as herdrex view would,
// recording what it was asked to show.
func (r *viewerRig) fakeViewer(t *testing.T, block string) <-chan []viewer.Item {
	t.Helper()
	got := make(chan []viewer.Item, 8)
	sock := r.terminalOf(t, block).Labels[labelControl]
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	stop, err := viewer.Listen(sock, func(items []viewer.Item, index int) (bool, error) {
		declined, err := viewer.Check(items, index)
		if err == nil && !declined {
			got <- items
		}
		return declined, err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return got
}

// session.open_items opens the items in a new viewer beside the opener, as
// Rex 1.1.0-preview.2 did: the viewer gets every item and shows the one at
// index first, the caller owns it, it has the focus, and the type comes from
// the item's name or content, never from the caller's mime.
func TestOpenItems(t *testing.T) {
	r := newViewerRig(t)
	csv := r.dir + "/t.csv"
	var res api.SessionOpenItemsResult
	if err := r.rc.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": r.sid, "opener": r.shell, "direction": "vertical", "index": 1,
		"items": []any{map[string]any{"kind": "file", "path": r.dir + "/a.txt"}, map[string]any{"kind": "file", "path": csv, "mime": "application/pdf"}},
	}, &res); err != nil {
		t.Fatal(err)
	}
	v := api.Val(res.BlockID)
	if res.Flavor != rex.ViewerFlavor || res.Mime != "text/csv" || v == "" || res.Revision == 0 {
		t.Errorf("open_items = %+v", res)
	}
	want := []string{"/usr/local/bin/herdrex", "view", "--control", r.terminalOf(t, v).Labels[labelControl], "--index", "1", "--", r.dir + "/a.txt", csv}
	if argv := r.terminalOf(t, v).Argv; !slices.Equal(argv, want) {
		t.Errorf("argv = %q, want %q", argv, want)
	}

	var view rex.View
	r.rc.Call(t.Context(), "session.view", map[string]any{"session_id": r.sid}, &view)
	w := view.Windows[0]
	if api.Val(w.FocusedBlockID) != v {
		t.Errorf("focused = %v, want the viewer %s", api.Val(w.FocusedBlockID), v)
	}
	sp := w.Layers[0].Layout.Split
	if sp == nil || sp.Direction != "vertical" || sp.Before.BlockID != r.shell || sp.After.BlockID != v {
		t.Errorf("layout = %+v, want the shell above the viewer", w.Layers[0].Layout)
	}
	var d api.SessionDescribeBlockResult
	r.rc.Call(t.Context(), "session.describe_block", map[string]any{"session_id": r.sid, "block_id": v}, &d)
	if api.Val(d.Block.Owner) == "" || api.Val(d.Block.Owner) != r.rc.Welcome.Client.ID {
		t.Errorf("owner = %v, want the caller %s", api.Val(d.Block.Owner), r.rc.Welcome.Client.ID)
	}

	// The name's extension decides; a folder is inode/directory.
	for name, tc := range map[string]struct {
		item map[string]any
		mime string
	}{
		"name": {map[string]any{"kind": "file", "path": r.dir + "/a.txt", "name": "x.json"}, "application/json"},
		"dir":  {map[string]any{"kind": "directory", "path": r.dir + "/sub"}, "inode/directory"},
	} {
		var res api.SessionOpenItemsResult
		if err := r.rc.Call(t.Context(), "session.open_items", map[string]any{"session_id": r.sid, "items": []any{tc.item}}, &res); err != nil || res.Mime != tc.mime {
			t.Errorf("%s: open_items = %+v, %v; want mime %s", name, res, err, tc.mime)
		}
	}
}

// session.open_items refuses what Rex 1.1.0-preview.2 refused, with its
// codes and messages.
func TestOpenItemsRefusals(t *testing.T) {
	r := newViewerRig(t)
	file := func(kind, path string) map[string]any { return map[string]any{"kind": kind, "path": path} }
	for _, tc := range []struct {
		name string
		p    map[string]any
		want string
	}{
		{"empty", map[string]any{"items": []any{}}, "bad_request: input: validating: items must hold at least one item"},
		{"index", map[string]any{"items": []any{file("file", r.dir+"/a.txt")}, "index": 3}, "bad_request: input: validating: index 3 is outside items, which holds 1, counted from 0"},
		{"relative", map[string]any{"items": []any{file("file", "a.txt")}}, `bad_request: input: validating: item 0: the path "a.txt" is not absolute`},
		{"no path", map[string]any{"items": []any{map[string]any{"kind": "file", "name": "a.txt"}}}, "bad_request: input: validating: item 0: path is required for the item at index"},
		{"data", map[string]any{"items": []any{file("data", r.dir+"/a.txt")}}, `bad_request: input: validating: item 0: cannot open an item of kind "data", only a file or a directory`},
		{"dir as file", map[string]any{"items": []any{file("file", r.dir+"/sub")}}, "bad_request: cannot open sub: it is not a regular file"},
		{"file as dir", map[string]any{"items": []any{file("directory", r.dir+"/a.txt")}}, "bad_request: cannot open a.txt: it is not a directory"},
		{"missing", map[string]any{"items": []any{file("file", r.dir+"/missing.txt")}}, "not_found: cannot open missing.txt: no such file or directory"},
		{"direction", map[string]any{"items": []any{file("file", r.dir+"/a.txt")}, "direction": "up"}, `bad_request: decoding input: unknown split direction "up"`},
		{"with shell", map[string]any{"items": []any{file("file", r.dir+"/a.txt")}, "with": rex.ShellFlavor}, `not_supported: blocks of flavor "com.superlogical.terminal.shell" do not open items`},
		{"with unknown", map[string]any{"items": []any{file("file", r.dir+"/a.txt")}, "with": "com.nope.x"}, `not_found: block flavor not found: "com.nope.x"`},
		{"opener", map[string]any{"items": []any{file("file", r.dir+"/a.txt")}, "opener": "block:00000000-0000-7000-8000-000000000000"}, "not_found: block block:00000000-0000-7000-8000-000000000000 not found in any window"},
		{"host", map[string]any{"items": []any{map[string]any{"kind": "file", "path": r.dir + "/a.txt", "host_id": "elsewhere"}}}, "not_supported: item 0 is on another machine, and opening items there is not supported yet"},
	} {
		tc.p["session_id"] = r.sid
		err := r.rc.Call(t.Context(), "session.open_items", tc.p, nil)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
	}
	var list api.SessionListBlocksResult
	r.rc.Call(t.Context(), "session.list_blocks", map[string]any{"session_id": r.sid}, &list)
	if len(list.Blocks) != 1 {
		t.Errorf("refused calls left %d blocks, want only the shell", len(list.Blocks))
	}
	var res api.SessionOpenItemsResult
	if err := r.rc.Call(t.Context(), "session.open_items", map[string]any{"session_id": r.sid, "with": rex.ViewerFlavor,
		"items": []any{map[string]any{"kind": "file", "path": r.dir + "/a.txt", "host_id": r.b.IDs.HostID}}}, &res); err != nil {
		t.Errorf("with the viewer, on this host: %v", err)
	}
}

// viewer.open hands the items to the viewer's program and answers with
// what it said, as Rex 1.1.0-preview.2's viewer answered.
func TestViewerOpen(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shown := r.fakeViewer(t, v)
	open := func(args map[string]any) (json.RawMessage, error) {
		var out json.RawMessage
		err := r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": v, "method": "open", "args": args}, &out)
		return out, err
	}
	out, err := open(map[string]any{"items": []any{map[string]any{"kind": "file", "path": r.dir + "/t.csv"}}})
	if err != nil || string(out) != `{}` {
		t.Fatalf("open = %s, %v", out, err)
	}
	if got := <-shown; len(got) != 1 || got[0].Path != r.dir+"/t.csv" {
		t.Errorf("viewer showed %+v", got)
	}
	if out, err := open(map[string]any{"items": []any{map[string]any{"kind": "data"}}}); err != nil || string(out) != `{"declined":true}` {
		t.Errorf("open data = %s, %v; want declined", out, err)
	}
	_, err = open(map[string]any{"items": []any{map[string]any{"kind": "file", "path": "relative.txt"}}})
	if want := "refused: cannot open relative.txt: its path is not absolute"; err == nil || err.Error() != want {
		t.Errorf("open relative = %v, want %s", err, want)
	}
	// The top-level name reaches the same method.
	if err := r.rc.Call(t.Context(), "com.superlogical.viewer.open", map[string]any{"session_id": r.sid, "block_id": v,
		"items": []any{map[string]any{"kind": "directory", "path": r.dir + "/sub"}}}, nil); err != nil {
		t.Errorf("com.superlogical.viewer.open: %v", err)
	}
	if got := <-shown; got[0].Kind != "directory" {
		t.Errorf("viewer showed %+v", got)
	}
	if err := r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": r.shell, "method": "open", "args": map[string]any{}}, nil); !rex.IsErrorCode(err, rex.CodeMethodNotFound) {
		t.Errorf("open on a shell: %v, want method_not_found", err)
	}
}

// viewer.drop shows the first item: in place for a path on this machine,
// and from a file Herdrex keeps for inline data.
func TestViewerDrop(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shown := r.fakeViewer(t, v)
	drop := func(items ...any) error {
		return r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": v, "method": "drop",
			"args": map[string]any{"at": map[string]any{"x": 3, "y": 2}, "items": items}}, nil)
	}
	if err := drop(map[string]any{"kind": "file", "path": r.dir + "/a.txt"}, map[string]any{"kind": "file", "path": r.dir + "/t.csv"}); err != nil {
		t.Fatal(err)
	}
	if got := <-shown; len(got) != 1 || got[0].Path != r.dir+"/a.txt" || got[0].Kind != "file" {
		t.Errorf("viewer showed %+v, want only a.txt", got)
	}
	if err := drop(map[string]any{"kind": "data", "name": "n.csv", "data": "YSxiCjEsMgo="}); err != nil {
		t.Fatal(err)
	}
	got := <-shown
	data, _ := os.ReadFile(got[0].Path)
	if got[0].Name != "n.csv" || string(data) != "a,b\n1,2\n" || !strings.HasSuffix(got[0].Path, ".csv") {
		t.Errorf("viewer showed %+v holding %q", got, data)
	}
	if err := drop(map[string]any{"kind": "data", "mime": "text/plain", "data": "aGVsbG8K"}); err != nil {
		t.Fatal(err)
	}
	if got := <-shown; got[0].Name != "text" {
		t.Errorf("unnamed text showed as %+v", got)
	}
	for name, tc := range map[string]struct {
		items []any
		want  string
	}{
		"nothing": {[]any{}, "refused: nothing was dropped"},
		"far dir": {[]any{map[string]any{"kind": "directory", "name": "far"}}, "refused: cannot show far: a folder from another machine cannot be shown"},
	} {
		if err := drop(tc.items...); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	if err := drop(map[string]any{"kind": "file", "name": "far.txt", "size": 3}); !rex.IsErrorCode(err, rex.CodeRefused) {
		t.Errorf("a file without a path: %v, want refused until Herdrex receives drops", err)
	}
}

// The control sockets' folder must be this user's alone: in a shared /tmp
// another user could make it first and hand out their own sockets.
func TestViewerDirMustBePrivate(t *testing.T) {
	r := newViewerRig(t)
	open := filepath.Join(t.TempDir(), "v")
	if err := os.Mkdir(open, 0o777); err != nil {
		t.Fatal(err)
	}
	os.Chmod(open, 0o777)
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(t.TempDir(), link)
	for _, dir := range []string{open, link} {
		r.b.ViewerDir = dir
		err := r.rc.Call(t.Context(), "session.new_split", map[string]any{
			"session_id": r.sid, "anchor_id": r.shell, "direction": "horizontal", "side": "after",
			"layout": map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor}},
		}, nil)
		if !rex.IsErrorCode(err, rex.CodeInternal) || !strings.Contains(err.Error(), dir) {
			t.Errorf("viewer folder %s: %v, want internal naming it", dir, err)
		}
	}
}
