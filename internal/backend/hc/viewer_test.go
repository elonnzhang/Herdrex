package hc

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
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
	wantMethods := []string{
		"blob_read", "clear", "clear_filter", "clipboard_read", "close", "drop",
		"filter", "format", "go_parent", "half_page_down", "half_page_up", "input",
		"modes", "next_view", "open", "open_entry", "page_down", "page_up",
		"previous_view", "process", "program_status", "pwd", "reload", "reset",
		"resize", "scroll_down", "scroll_left", "scroll_right", "scroll_to_bottom",
		"scroll_to_top", "scroll_up", "select_first", "select_last", "select_next",
		"select_previous", "set_theme", "shortcuts", "show_view", "size", "title",
		"toggle_header", "toggle_hex", "toggle_inspector", "toggle_line_numbers",
		"toggle_navigator", "toggle_wrap", "write",
	}
	if !slices.Equal(methods, wantMethods) {
		t.Errorf("describe_block api methods = %q, want %q", methods, wantMethods)
	}
	if len(d.API.Keys) != 45 {
		t.Errorf("describe_block api keys = %d, want 45", len(d.API.Keys))
	}
	if d.API.Methods["scroll_down"].Action == nil || d.API.Methods["scroll_down"].Action.Title != "Scroll Down" {
		t.Errorf("describe_block scroll_down action = %+v", d.API.Methods["scroll_down"].Action)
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
	if _, ok := viewer.API.Methods["open"]; !ok || len(viewer.API.Methods) != 32 {
		t.Errorf("viewer api methods count = %d, want 32", len(viewer.API.Methods))
	}
	if len(viewer.API.Keys) != 45 {
		t.Errorf("viewer api keys count = %d, want 45", len(viewer.API.Keys))
	}
	if viewer.API.Methods["show_view"].Action == nil || viewer.API.Methods["show_view"].Action.Title != "Show View" {
		t.Errorf("viewer show_view action = %+v", viewer.API.Methods["show_view"].Action)
	}
	for _, c := range res.Creators {
		if c.Name == rex.TerminalCreator {
			if c.API.Methods["clear"].Action == nil || c.API.Methods["clear"].Action.Title != "Clear Terminal" {
				t.Errorf("terminal clear action = %+v", c.API.Methods["clear"].Action)
			}
			if c.API.Methods["reset"].Action == nil || c.API.Methods["reset"].Action.Title != "Reset Terminal" {
				t.Errorf("terminal reset action = %+v", c.API.Methods["reset"].Action)
			}
		}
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

// session.open_items leaves the manifest only beside the control socket of
// the viewer it actually spawned, never beside a second socket made for the
// same block.
func TestOpenItemsLeavesNoOrphanManifest(t *testing.T) {
	r := newViewerRig(t)
	var res api.SessionOpenItemsResult
	if err := r.rc.Call(t.Context(), "session.open_items", map[string]any{
		"session_id": r.sid, "opener": r.shell,
		"items": []any{
			map[string]any{"kind": "file", "path": r.dir + "/a.txt"},
			map[string]any{"kind": "file", "path": r.dir + "/t.csv"},
		},
	}, &res); err != nil {
		t.Fatal(err)
	}
	v := api.Val(res.BlockID)
	term := r.terminalOf(t, v)
	sock := term.Labels[labelControl]
	if sock == "" {
		t.Fatal("viewer has no control socket label")
	}
	want := filepath.Base(backend.OpenItemsFile(sock))
	ents, err := os.ReadDir(r.b.ViewerDir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range ents {
		got = append(got, e.Name())
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("viewer folder holds %v after open_items, want only the manifest %s", got, want)
	}
	if data, err := os.ReadFile(backend.OpenItemsFile(sock)); err != nil || !strings.Contains(string(data), "t.csv") {
		t.Errorf("manifest beside the viewer socket = %q, %v", data, err)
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

// drop calls drop on block and returns what it answered.
func (r *viewerRig) drop(t *testing.T, block string, items ...any) (api.ViewerDropResult, error) {
	t.Helper()
	var res api.ViewerDropResult
	err := r.rc.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": block, "method": "drop",
		"args": map[string]any{"at": map[string]any{"x": 3, "y": 2}, "items": items}}, &res)
	return res, err
}

// viewer.drop shows the first item, as Rex 1.1.0-preview.2's viewer did:
// in place for a path on this machine, from inline data under its name or
// Dropped text or Dropped data, and the type comes from the name or the
// content, never from the mime the drop gave.
func TestViewerDrop(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shown := r.fakeViewer(t, v)
	answered := func(items ...any) {
		t.Helper()
		res, err := r.drop(t, v, items...)
		if err != nil || len(res.Send) != 0 {
			t.Fatalf("drop %v = %+v, %v; want {}", items, res, err)
		}
	}
	answered(map[string]any{"kind": "file", "path": r.dir + "/a.txt"}, map[string]any{"kind": "file", "path": r.dir + "/t.csv"})
	if got := <-shown; len(got) != 1 || got[0].Path != r.dir+"/a.txt" || got[0].Kind != "file" {
		t.Errorf("viewer showed %+v, want only a.txt", got)
	}
	answered(map[string]any{"kind": "directory", "path": r.dir + "/sub"})
	if got := <-shown; got[0].Kind != "directory" || got[0].Path != r.dir+"/sub" {
		t.Errorf("viewer showed %+v, want the folder", got)
	}
	for _, tc := range []struct {
		item          map[string]any
		name, content string
	}{
		{map[string]any{"kind": "data", "name": "n.csv", "data": "YSxiCjEsMgo="}, "n.csv", "a,b\n1,2\n"},
		{map[string]any{"kind": "data", "mime": "text/plain", "data": "aGVsbG8K"}, "Dropped text", "hello\n"},
		{map[string]any{"kind": "data", "mime": "application/yaml", "data": "aGVsbG8K"}, "Dropped text", "hello\n"},
		{map[string]any{"kind": "data", "mime": "application/pdf", "data": "aGVsbG8K"}, "Dropped data", "hello\n"},
		{map[string]any{"kind": "data", "data": "aGVsbG8K"}, "Dropped data", "hello\n"},
		{map[string]any{"kind": "weird", "data": "aGk="}, "Dropped data", "hi"},
		{map[string]any{"kind": "data", "data": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 70000))}, "Dropped data", strings.Repeat("x", 70000)},
	} {
		answered(tc.item)
		got := <-shown
		data, _ := os.ReadFile(got[0].Path)
		if got[0].Name != tc.name || got[0].Mime != "" || string(data) != tc.content || filepath.Ext(got[0].Path) != filepath.Ext(tc.name) {
			t.Errorf("drop %v: viewer showed %+v holding %.20q", tc.item, got, data)
		}
	}
	for _, tc := range []struct {
		items []any
		want  string
	}{
		{[]any{}, "refused: nothing was dropped"},
		{[]any{map[string]any{"kind": "directory", "name": "far"}}, "refused: cannot show far: a folder from another machine cannot be shown"},
		{[]any{map[string]any{"kind": "directory", "path": "rel"}}, "refused: cannot show Dropped folder: a folder from another machine cannot be shown"},
		{[]any{map[string]any{"kind": "directory", "path": r.dir + "/a.txt"}}, "refused: cannot show Dropped folder: a folder from another machine cannot be shown"},
		{[]any{map[string]any{"kind": "data", "data": "!!!"}}, "bad_request: decoding input: json: cannot unmarshal string into Go struct field BlockDropInput.items.0.data of type []uint8: illegal base64 data at input byte 0"},
	} {
		if _, err := r.drop(t, v, tc.items...); err == nil || err.Error() != tc.want {
			t.Errorf("drop %v: %v, want %s", tc.items, err, tc.want)
		}
	}
}

// tarOf is a tar holding entries, name then content, a name ending in /
// being a folder.
func tarOf(entries ...string) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for i := 0; i < len(entries); i += 2 {
		if strings.HasSuffix(entries[i], "/") {
			tw.WriteHeader(&tar.Header{Name: entries[i], Typeflag: tar.TypeDir, Mode: 0o755})
			continue
		}
		tw.WriteHeader(&tar.Header{Name: entries[i], Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(entries[i+1]))})
		tw.Write([]byte(entries[i+1]))
	}
	tw.Close()
	return b.Bytes()
}

// sendDrop opens ref on block with data.connect and sends payload, as a
// client copies a dropped item.
func (r *viewerRig) sendDrop(t *testing.T, block, ref string, payload []byte) error {
	t.Helper()
	var tk struct{ Ticket string }
	if err := r.rc.Call(t.Context(), "data.connect", map[string]any{"session_id": r.sid, "block_id": block, "data_ref_id": ref, "subprotocol": rex.DataBytesProtocol}, &tk); err != nil {
		t.Fatalf("data.connect %s: %v", ref, err)
	}
	return r.rc.SendData(t.Context(), tk.Ticket, bytes.NewReader(payload))
}

// closeCode is the code a stream ended with: 1000 for nil.
func closeCode(err error) int {
	if err == nil {
		return rex.CloseNormal
	}
	if ce, ok := errors.AsType[*rexcli.CloseError](err); ok {
		return ce.Code
	}
	return -1
}

// A drop whose content must travel answers send with a drop: ref, and the
// viewer shows the item once its tar arrives on that ref, as Rex
// 1.1.0-preview.2's viewer did: a file without a usable path, whatever data
// it carries, and data without inline content.
func TestViewerDropStream(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shown := r.fakeViewer(t, v)
	ref := func(items ...any) string {
		t.Helper()
		res, err := r.drop(t, v, items...)
		if err != nil || len(res.Send) != 1 || res.Send[0].Item != 0 || !regexp.MustCompile(`^drop:[A-Z2-7]{26}$`).MatchString(res.Send[0].Ref) {
			t.Fatalf("drop %v = %+v, %v; want send for item 0", items, res, err)
		}
		return res.Send[0].Ref
	}
	for _, tc := range []struct {
		item          map[string]any
		name, content string
	}{
		{map[string]any{"kind": "file", "name": "p.txt", "size": 14}, "p.txt", "probe content\n"},
		{map[string]any{"kind": "file"}, "Dropped file", "a,b\n"},
		{map[string]any{"kind": "file", "path": "/far/away/g.csv"}, "Dropped file", "a,b\n"},
		{map[string]any{"kind": "file", "path": r.dir + "/sub"}, "Dropped file", "x"},
		{map[string]any{"kind": "file", "name": "k.json", "data": "eyJhIjoxfQ=="}, "k.json", "{}"},
		{map[string]any{"kind": "data", "name": "d.csv"}, "d.csv", "a,b\n1,2\n"},
		{map[string]any{"kind": "data", "mime": "application/json"}, "Dropped text", "{}"},
		{map[string]any{"kind": "file", "name": "e.txt", "size": 0}, "e.txt", ""},
	} {
		// The tar's entry is named anything: the copy takes the item's name.
		if err := r.sendDrop(t, v, ref(tc.item), tarOf("whatever.bin", tc.content)); err != nil {
			t.Errorf("drop %v: stream ended %v, want ok", tc.item, err)
			continue
		}
		got := <-shown
		data, _ := os.ReadFile(got[0].Path)
		if got[0].Name != tc.name || got[0].Kind != "file" || string(data) != tc.content || filepath.Ext(got[0].Path) != filepath.Ext(tc.name) {
			t.Errorf("drop %v: viewer showed %+v holding %q", tc.item, got, data)
		}
	}
	// Only the first item is shown, and the second is never asked for.
	if res, err := r.drop(t, v, map[string]any{"kind": "file", "path": r.dir + "/a.txt"}, map[string]any{"kind": "file", "name": "b.txt"}); err != nil || len(res.Send) != 0 {
		t.Errorf("a path first: %+v, %v; want {}", res, err)
	}
	<-shown
}

// A drop stream ends with the codes Rex 1.1.0-preview.2's viewer used, and
// the viewer shows nothing from a stream that failed.
func TestViewerDropStreamEnds(t *testing.T) {
	r := newViewerRig(t)
	v := r.split(t, "")
	shown := r.fakeViewer(t, v)
	ref := func(name string) string {
		t.Helper()
		res, err := r.drop(t, v, map[string]any{"kind": "file", "name": name})
		if err != nil || len(res.Send) != 1 {
			t.Fatalf("drop = %+v, %v", res, err)
		}
		return res.Send[0].Ref
	}
	for name, payload := range map[string][]byte{
		"not a tar":   []byte("not a tar at all"),
		"two entries": tarOf("u.txt", "uu", "v.txt", "vv"),
		"a folder":    tarOf("w/", ""),
		"cut short":   tarOf("three.txt", "333")[:600],
	} {
		if code := closeCode(r.sendDrop(t, v, ref(name+".txt"), payload)); code != rex.ClosePolicy {
			t.Errorf("%s: stream ended %d, want %d", name, code, rex.ClosePolicy)
		}
	}
	// A ref opens once; a ref no drop gave never opens.
	once := ref("one.txt")
	if err := r.sendDrop(t, v, once, tarOf("one.txt", "1")); err != nil {
		t.Fatal(err)
	}
	if got := <-shown; got[0].Name != "one.txt" {
		t.Errorf("viewer showed %+v", got)
	}
	for _, ref := range []string{once, "drop:AAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if code := closeCode(r.sendDrop(t, v, ref, tarOf("x", "x"))); code != rex.CloseProviderUnavailable {
			t.Errorf("%s: stream ended %d, want %d", ref, code, rex.CloseProviderUnavailable)
		}
	}
	// A newer drop replaces an older one whose content has not arrived.
	older, newer := ref("four.txt"), ref("five.txt")
	if code := closeCode(r.sendDrop(t, v, older, tarOf("four.txt", "4"))); code != rex.CloseProviderCanceled {
		t.Errorf("replaced drop: stream ended %d, want %d", code, rex.CloseProviderCanceled)
	}
	if err := r.sendDrop(t, v, newer, tarOf("five.txt", "5")); err != nil {
		t.Fatal(err)
	}
	if got := <-shown; got[0].Name != "five.txt" {
		t.Errorf("viewer showed %+v, want only five.txt", got)
	}
	select {
	case got := <-shown:
		t.Errorf("viewer also showed %+v", got)
	default:
	}
	// Another block's ref is not this one's.
	other := r.split(t, "")
	r.fakeViewer(t, other)
	res, _ := r.drop(t, other, map[string]any{"kind": "file", "name": "o.txt"})
	if code := closeCode(r.sendDrop(t, v, res.Send[0].Ref, tarOf("o.txt", "o"))); code != rex.CloseProviderUnavailable {
		t.Errorf("another block's ref: stream ended %d, want %d", code, rex.CloseProviderUnavailable)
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

// A viewer killed without closing leaves its socket and drop folder; a new
// viewer clears those of viewers that stopped a minute ago or more, and
// keeps live ones and ones still starting.
func TestViewerSweepsDeadSockets(t *testing.T) {
	r := newViewerRig(t)
	dir := r.b.ViewerDir
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Minute)
	dead := func(name string, when time.Time) string {
		path := filepath.Join(dir, name+".sock")
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
		os.Mkdir(viewer.DropDir(path), 0o700)
		os.WriteFile(filepath.Join(viewer.DropDir(path), "drop-1.txt"), []byte("x"), 0o600)
		os.Chtimes(path, when, when)
		return path
	}
	stale, fresh := dead("aaaaaaaaaaaa", old), dead("bbbbbbbbbbbb", time.Now())
	live := filepath.Join(dir, "cccccccccccc.sock")
	stop, err := viewer.Listen(live, func([]viewer.Item, int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	os.Chtimes(live, old, old)

	r.split(t, "")
	for path, want := range map[string]bool{stale: false, viewer.DropDir(stale): false, fresh: true, viewer.DropDir(fresh): true, live: true} {
		if _, err := os.Lstat(path); (err == nil) != want {
			t.Errorf("%s exists = %v, want %v", path, err == nil, want)
		}
	}
}
