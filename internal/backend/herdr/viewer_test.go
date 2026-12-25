package herdr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
)

// viewerRig is a bridge on a fake Herdr with one pane, w1:p1, whose
// viewers run /usr/local/bin/herdrex view. When layout.apply starts that
// command, the rig answers on its socket, as herdrex view would.
type viewerRig struct {
	f     *fakeHerdr
	b     *Backend
	conn  *client.Conn
	sid   string
	shell string
	dir   string

	calls chan string // the viewer methods its viewers were called with
}

func newViewerRig(t *testing.T, answer bool) *viewerRig {
	t.Helper()
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b, conn := newRexBridge(t, f)
	b.ViewerProgram = []string{"/usr/local/bin/herdrex", "view"}
	// Not t.TempDir: socket paths must stay under 104 bytes on macOS.
	vdir, err := os.MkdirTemp("/tmp", "hxv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(vdir) })
	b.ViewerDir = filepath.Join(vdir, "v")
	r := &viewerRig{f: f, b: b, conn: conn, sid: b.IDs.Rex("session", "w1"), shell: b.IDs.Rex("block", "w1:p1"),
		dir: t.TempDir(), calls: make(chan string, 8)}
	os.WriteFile(filepath.Join(r.dir, "a.txt"), []byte("hello viewer\n"), 0o644)
	os.WriteFile(filepath.Join(r.dir, "t.csv"), []byte("name,qty\napple,3\n"), 0o644)
	f.edit(func(s *fakeState) {
		s.onCommand = func(argv []string) {
			i := slices.Index(argv, "--control")
			if !answer || i < 0 || i+1 >= len(argv) {
				return
			}
			stop, err := viewer.ListenControl(argv[i+1], func([]viewer.Item, int) (bool, error) {
				return false, nil
			}, func(method string, _ json.RawMessage) (any, func(), error) {
				r.calls <- method
				return nil, nil, nil
			})
			if err != nil {
				t.Errorf("listening as the viewer: %v", err)
				return
			}
			t.Cleanup(stop)
		}
	})
	return r
}

func (r *viewerRig) openItems(t *testing.T) (api.SessionOpenItemsResult, error) {
	var res api.SessionOpenItemsResult
	err := r.conn.Call(t.Context(), "session.open_items", map[string]any{"session_id": r.sid, "opener": r.shell, "items": []map[string]any{
		{"kind": "file", "path": filepath.Join(r.dir, "a.txt")},
		{"kind": "file", "path": filepath.Join(r.dir, "t.csv")},
	}}, &res)
	return res, err
}

func TestViewerOpenItemsOnHerdr(t *testing.T) {
	r := newViewerRig(t, true)
	res, err := r.openItems(t)
	if err != nil {
		t.Fatal(err)
	}
	// The split made w1:p2; layout.apply started the viewer as w1:p3 in a
	// tab of its own, which then took w1:p2's place.
	if res.Flavor != rex.ViewerFlavor || res.Mime != "text/plain" || backend.Val(res.BlockID) != r.b.IDs.Rex("block", "w1:p3") {
		t.Fatalf("session.open_items = %+v, want the viewer pane w1:p3", res)
	}
	vb := backend.Val(res.BlockID)

	var applies []map[string]any
	var tokens map[string]string
	var panes, tabs []string
	r.f.edit(func(s *fakeState) {
		applies = s.applies
		for _, p := range s.snap.Panes {
			panes = append(panes, p.ID+"@"+p.TabID)
			if p.ID == "w1:p3" {
				tokens = p.Tokens
			}
		}
		for _, t := range s.snap.Tabs {
			tabs = append(tabs, t.ID)
		}
	})
	if !slices.Equal(panes, []string{"w1:p1@w1:t1", "w1:p3@w1:t1"}) || !slices.Equal(tabs, []string{"w1:t1"}) {
		t.Errorf("panes %v in tabs %v, want w1:p1 and w1:p3 in w1:t1 alone", panes, tabs)
	}
	if len(applies) != 1 {
		t.Fatalf("layout.apply calls = %v, want one", applies)
	}
	var argv []string
	for _, a := range applies[0]["root"].(map[string]any)["command"].([]any) {
		argv = append(argv, a.(string))
	}
	if len(argv) != 7 || argv[0] != "/usr/local/bin/herdrex" || argv[1] != "view" || argv[2] != "--control" || filepath.Dir(argv[3]) != r.b.ViewerDir ||
		!slices.Equal(argv[4:], []string{"--", filepath.Join(r.dir, "a.txt"), filepath.Join(r.dir, "t.csv")}) {
		t.Fatalf("layout.apply command = %q, want the view command with a socket in %s and both files", argv, r.b.ViewerDir)
	}
	token := strings.TrimSuffix(filepath.Base(argv[3]), ".sock")
	if want := map[string]string{"rex_flavor": rex.ViewerFlavor, "rex_viewer": token}; !mapsEqual(tokens, want) {
		t.Errorf("pane w1:p3 tokens = %v, want %v", tokens, want)
	}

	var desc api.SessionDescribeBlockResult
	call(t, r.conn, "session.describe_block", map[string]any{"session_id": r.sid, "block_id": vb}, &desc)
	if backend.Val(desc.Block.CreatorName) != rex.ViewerCreator || backend.Val(desc.Block.Flavor) != rex.ViewerFlavor || desc.Block.Label != "file" {
		t.Errorf("describe_block block = creator %q flavor %q label %q", backend.Val(desc.Block.CreatorName), backend.Val(desc.Block.Flavor), desc.Block.Label)
	}
	if desc.API == nil || len(desc.API.Methods) != 47 || len(desc.API.Keys) != 45 {
		t.Errorf("describe_block api: %d methods, want 47 with 45 keys", len(desc.API.Methods))
	}
	var shellDesc api.SessionDescribeBlockResult
	call(t, r.conn, "session.describe_block", map[string]any{"session_id": r.sid, "block_id": r.shell}, &shellDesc)
	if backend.Val(shellDesc.Block.CreatorName) != rex.TerminalCreator || len(shellDesc.API.Methods) != 22 {
		t.Errorf("shell describe_block = creator %q, %d methods", backend.Val(shellDesc.Block.CreatorName), len(shellDesc.API.Methods))
	}
	var list api.SessionListBlocksResult
	call(t, r.conn, "session.list_blocks", map[string]any{"session_id": r.sid}, &list)
	if len(list.Blocks) != 2 || backend.Val(list.Blocks[1].CreatorName) != rex.ViewerCreator || !slices.Equal(list.Blocks[1].Drop, []string{"file", "directory", "text/plain"}) {
		t.Errorf("list_blocks = %+v", list.Blocks)
	}
	var view api.View
	call(t, r.conn, "session.view", map[string]any{"session_id": r.sid}, &view)
	if blks := view.Windows[0].Layers[0].Blocks; len(blks) != 2 || backend.Val(blks[1].CreatorName) != rex.ViewerCreator {
		t.Errorf("session.view blocks = %+v", blks)
	}

	call(t, r.conn, "block.method", map[string]any{"session_id": r.sid, "block_id": vb, "method": "select_next"}, nil)
	select {
	case got := <-r.calls:
		if got != "select_next" {
			t.Errorf("the viewer got %q, want select_next", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the viewer never got select_next")
	}
	for method, want := range map[string]string{
		"pwd":            `{}`,
		"process":        `{"last_exit":null}`,
		"program_status": `{"records":[]}`,
	} {
		var got json.RawMessage
		if err := r.conn.Call(t.Context(), "block.method", map[string]any{"session_id": r.sid, "block_id": vb, "method": method, "args": map[string]any{}}, &got); err != nil || string(got) != want {
			t.Errorf("%s on a viewer = %s, %v; want %s", method, got, err, want)
		}
	}
	if err := r.conn.Call(t.Context(), "com.superlogical.viewer.select_next", map[string]any{"session_id": r.sid, "block_id": r.shell}, nil); err == nil {
		t.Error("a viewer method on the shell succeeded")
	}

	// A bridge started later knows the viewer from the pane's tokens.
	later := registered(r.f.api)
	later.ViewerDir = r.b.ViewerDir
	if err := later.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	conn2, _ := rexTestClient(t, later)
	var again api.SessionDescribeBlockResult
	call(t, conn2, "session.describe_block", map[string]any{"session_id": r.sid, "block_id": vb}, &again)
	if backend.Val(again.Block.CreatorName) != rex.ViewerCreator {
		t.Errorf("the later bridge sees the viewer as %q", backend.Val(again.Block.CreatorName))
	}
}

// When Herdr cannot start the viewer, session.open_items fails and the pane
// split for it goes.
func TestViewerThatCannotStartOnHerdr(t *testing.T) {
	r := newViewerRig(t, true)
	r.f.edit(func(s *fakeState) {
		s.failMethod = func(method string, _ map[string]any) string {
			if method == "layout.apply" {
				return "layout_apply_failed"
			}
			return ""
		}
	})
	if _, err := r.openItems(t); err == nil {
		t.Fatal("session.open_items succeeded with no viewer")
	}
	var panes []string
	r.f.edit(func(s *fakeState) {
		for _, p := range s.snap.Panes {
			panes = append(panes, p.ID)
		}
	})
	if !slices.Equal(panes, []string{"w1:p1"}) {
		t.Errorf("panes after the failed open: %v, want w1:p1 alone", panes)
	}
}

// Under --remote the panes run on another machine, so there are no viewers.
func TestNoViewersUnderRemoteHerdr(t *testing.T) {
	r := newViewerRig(t, true)
	r.b.Files = backend.LocalFiles{}
	var creators api.BlockCreatorListResult
	call(t, r.conn, "block_creator.list", nil, &creators)
	if len(creators.Creators) != 1 {
		t.Errorf("block_creator.list under --remote has %d creators, want the terminal only", len(creators.Creators))
	}
	if _, err := r.openItems(t); !rex.IsErrorCode(err, rex.CodeNotSupported) {
		t.Errorf("session.open_items under --remote: %v, want not_supported", err)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
