package tmux

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	viewerprog "github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// viewerFixture is a backend on a tmux server of its own whose viewers run
// a stand-in for herdrex view: sh sleeping, with herdrex view's arguments.
type viewerFixture struct {
	*fixture
	d     tmuxctl.Driver
	sid   string
	shell string
	dir   string
}

func newViewerFixture(t *testing.T) *viewerFixture {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	srv, err := tmuxctl.StartIsolatedServer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	d := tmuxctl.NewCLIDriver(srv.Target)
	f := newFixture(t, d, srv.Target.Label())
	f.b.ViewerProgram = []string{"/bin/sh", "-c", "exec sleep 600", "view"}
	// Not t.TempDir: socket paths must stay under 104 bytes on macOS.
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	f.b.ViewerDir = filepath.Join(vdir, "v")

	var created backend.SessionCreateResult
	f.must(t, "session.create", map[string]any{"label": "viewers", "initial_windows": []map[string]any{{"layout": map[string]any{"block": map[string]any{
		"flavor": rex.ShellFlavor, "options": map[string]any{"cwd": "/tmp", "command": []string{"sh"}},
	}}}}}, &created)
	f.must(t, "session.attach", map[string]any{"session_id": created.SessionID}, nil)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello viewer\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "t.csv"), []byte("name,qty\napple,3\n"), 0o644)
	return &viewerFixture{fixture: f, d: d, sid: created.SessionID, shell: created.InitialWindows[0].BlockIDs[0], dir: dir}
}

// startCommand is what tmux says block runs.
func (f *viewerFixture) startCommand(t *testing.T, block string) string {
	t.Helper()
	pane, ok := f.b.IDs.Native(block)
	if !ok {
		t.Fatalf("no pane for %s", block)
	}
	snap, err := f.d.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Panes {
		if p.ID == pane {
			return p.StartCommand
		}
	}
	t.Fatalf("pane %s of %s is gone", pane, block)
	return ""
}

func TestViewerOpenItemsOnTmux(t *testing.T) {
	f := newViewerFixture(t)
	a := filepath.Join(f.dir, "a.txt")

	var creators api.BlockCreatorListResult
	f.must(t, "block_creator.list", nil, &creators)
	if len(creators.Creators) != 2 || creators.Creators[1].Name != rex.ViewerCreator {
		t.Fatalf("block_creator.list creators = %d, want the terminal and the viewer", len(creators.Creators))
	}

	var res api.SessionOpenItemsResult
	f.must(t, "session.open_items", map[string]any{"session_id": f.sid, "opener": f.shell, "items": []map[string]any{
		{"kind": "file", "path": a},
		{"kind": "file", "path": filepath.Join(f.dir, "t.csv")},
	}}, &res)
	if res.Flavor != rex.ViewerFlavor || res.Mime != "text/plain" || backend.Val(res.BlockID) == "" {
		t.Fatalf("session.open_items = %+v", res)
	}
	vb := backend.Val(res.BlockID)
	cmd := f.startCommand(t, vb)
	if !strings.Contains(cmd, "view --control ") || !strings.Contains(cmd, a) || !strings.Contains(cmd, "t.csv") {
		t.Errorf("viewer pane runs %q, want the view command with both files", cmd)
	}
	// The items manifest is left only beside the spawned viewer's control
	// socket, not beside a second socket made for the same block.
	sock := ""
	args := splitStartCommand(cmd)
	for i, arg := range args {
		if arg == "--control" && i+1 < len(args) {
			sock = args[i+1]
			break
		}
	}
	if sock == "" {
		t.Fatalf("viewer pane runs %q, want --control", cmd)
	}
	want := filepath.Base(backend.OpenItemsFile(sock))
	ents, err := os.ReadDir(f.b.ViewerDir)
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

	var desc api.SessionDescribeBlockResult
	f.must(t, "session.describe_block", map[string]any{"session_id": f.sid, "block_id": vb}, &desc)
	if backend.Val(desc.Block.CreatorName) != rex.ViewerCreator || backend.Val(desc.Block.Flavor) != rex.ViewerFlavor {
		t.Errorf("describe_block block = creator %q flavor %q", backend.Val(desc.Block.CreatorName), backend.Val(desc.Block.Flavor))
	}
	if strings.Join(desc.Block.Drop, ",") != "file,directory,text/plain" {
		t.Errorf("describe_block drop = %q", desc.Block.Drop)
	}
	if desc.API == nil || len(desc.API.Methods) != 47 || len(desc.API.Keys) != 45 {
		t.Errorf("describe_block api: %d methods, want 47 with 45 keys", len(desc.API.Methods))
	}
	f.ev.wait(t, "block_created", `"creator_name":"`+rex.ViewerCreator+`"`)

	var shellDesc api.SessionDescribeBlockResult
	f.must(t, "session.describe_block", map[string]any{"session_id": f.sid, "block_id": f.shell}, &shellDesc)
	if backend.Val(shellDesc.Block.CreatorName) != rex.TerminalCreator || len(shellDesc.API.Methods) != 22 {
		t.Errorf("shell describe_block = creator %q, %d methods", backend.Val(shellDesc.Block.CreatorName), len(shellDesc.API.Methods))
	}

	// As Rex 1.1.0-preview.2's viewer: no directory, process or program
	// status, and none of the terminal's own methods.
	for method, want := range map[string]string{
		"pwd":            `{}`,
		"process":        `{"last_exit":null}`,
		"program_status": `{"records":[]}`,
	} {
		var got json.RawMessage
		if err := f.call(t, "block.method", map[string]any{"session_id": f.sid, "block_id": vb, "method": method, "args": map[string]any{}}, &got); err != nil || string(got) != want {
			t.Errorf("%s on a viewer = %s, %v; want %s", method, got, err, want)
		}
	}
	for _, method := range []string{"ports", "input_mode", "list_dir"} {
		err := f.call(t, "block.method", map[string]any{"session_id": f.sid, "block_id": vb, "method": method, "args": map[string]any{}}, nil)
		if codeOf(err) != rex.CodeMethodNotFound {
			t.Errorf("%s on a viewer: %v, want method_not_found", method, err)
		}
	}
}

func TestViewerMethodsOnTmux(t *testing.T) {
	f := newViewerFixture(t)
	layout := map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor, "options": map[string]any{"path": filepath.Join(f.dir, "a.txt")}}}
	var ns api.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{"session_id": f.sid, "anchor_id": f.shell, "direction": "horizontal", "side": "after", "layout": layout}, &ns)
	vb := ns.BlockIDs[0]
	cmd := f.startCommand(t, vb)
	i := strings.Index(cmd, "--control ")
	if i < 0 {
		t.Fatalf("viewer pane runs %q", cmd)
	}
	sock := strings.Trim(strings.Fields(cmd[i+len("--control "):])[0], `"'`)
	if filepath.Dir(sock) != f.b.ViewerDir {
		t.Fatalf("control socket %q is not in %s", sock, f.b.ViewerDir)
	}

	// The stand-in does not answer; a viewer that does sees the calls.
	calls := make(chan string, 4)
	stop, err := viewerprog.ListenControl(sock, func([]viewerprog.Item, int) (bool, error) { return false, nil },
		func(method string, _ json.RawMessage) (any, func(), error) {
			calls <- method
			return nil, nil, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	f.must(t, "block.method", map[string]any{"session_id": f.sid, "block_id": vb, "method": "select_next"}, nil)
	f.must(t, "com.superlogical.viewer.toggle_hex", map[string]any{"session_id": f.sid, "block_id": vb}, nil)
	for _, want := range []string{"select_next", "toggle_hex"} {
		select {
		case got := <-calls:
			if got != want {
				t.Errorf("viewer got %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("viewer never got %s", want)
		}
	}
	if err := f.call(t, "com.superlogical.viewer.select_next", map[string]any{"session_id": f.sid, "block_id": f.shell}, nil); err == nil {
		t.Error("a viewer method on the shell succeeded")
	}
}

// Under --remote the panes run on another machine, so there are no viewers.
func TestNoViewersUnderRemoteTmux(t *testing.T) {
	f := newViewerFixture(t)
	f.b.Files = backend.LocalFiles{}
	var creators api.BlockCreatorListResult
	f.must(t, "block_creator.list", nil, &creators)
	if len(creators.Creators) != 1 {
		t.Errorf("block_creator.list under --remote has %d creators, want the terminal only", len(creators.Creators))
	}
	err := f.call(t, "session.open_items", map[string]any{"session_id": f.sid, "items": []map[string]any{{"kind": "file", "path": filepath.Join(f.dir, "a.txt")}}}, nil)
	if codeOf(err) != rex.CodeNotSupported {
		t.Errorf("session.open_items under --remote: %v, want not_supported", err)
	}
}

// The start commands are what tmux 3.8a showed for panes started with these
// arguments.
func TestSplitStartCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want []string
	}{
		{`/bin/sh -c "sleep 30" x --control "/tmp/herdrex-501/ab cd.sock" "it's here"`,
			[]string{"/bin/sh", "-c", "sleep 30", "x", "--control", "/tmp/herdrex-501/ab cd.sock", "it's here"}},
		{"/bin/sh -c \"sleep 30\" x --control \"/tmp/v/a b.sock\" \"say \\\"hi\\\"\" \"cost $5\" back\\\\slash \"it's\" '' tab\tin",
			[]string{"/bin/sh", "-c", "sleep 30", "x", "--control", "/tmp/v/a b.sock", `say "hi"`, "cost $5", `back\slash`, "it's", "", "tab\tin"}},
		{`herdrex view --control /tmp/herdrex-501/0a1b2c3d4e5f.sock -- 'say"hi"'`,
			[]string{"herdrex", "view", "--control", "/tmp/herdrex-501/0a1b2c3d4e5f.sock", "--", `say"hi"`}},
		{"sleep 30", []string{"sleep", "30"}},
		{"", nil},
	} {
		if got := splitStartCommand(tc.cmd); !slices.Equal(got, tc.want) {
			t.Errorf("splitStartCommand(%q) = %q, want %q", tc.cmd, got, tc.want)
		}
	}
}

// A bridge started later on the same tmux server knows the viewer from its
// pane's command alone.
func TestViewerSurvivesBridgeRestartOnTmux(t *testing.T) {
	f := newViewerFixture(t)
	layout := map[string]any{"block": map[string]any{"flavor": rex.ViewerFlavor, "options": map[string]any{"path": filepath.Join(f.dir, "a.txt")}}}
	var ns api.SessionNewSplitResult
	f.must(t, "session.new_split", map[string]any{"session_id": f.sid, "anchor_id": f.shell, "direction": "horizontal", "side": "after", "layout": layout}, &ns)
	pane, _ := f.b.IDs.Native(ns.BlockIDs[0])

	later := New(f.d, "")
	later.ViewerDir = f.b.ViewerDir
	if err := later.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	blk := later.snapshot().ByAddr[pane]
	if blk == nil || blk.Kind.Creator != rex.ViewerCreator || blk.Label != "file" {
		t.Fatalf("the later bridge sees pane %s as %+v", pane, blk)
	}
	if sock := later.viewerSocket(blk.Pane); filepath.Dir(sock) != f.b.ViewerDir {
		t.Errorf("the later bridge finds control socket %q", sock)
	}
	// A pane whose command merely mentions --control elsewhere is a shell.
	other := New(f.d, "")
	other.ViewerDir = "/somewhere/else"
	if err := other.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if k := other.snapshot().ByAddr[pane].Kind; k.Creator != rex.TerminalCreator {
		t.Errorf("with another viewer folder the pane is %q, want a shell", k.Creator)
	}
}
