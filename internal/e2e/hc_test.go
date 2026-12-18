package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcbackend "github.com/elonnzhang/herdrex/internal/backend/hc"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// hcEnv is an env whose server is an isolated herdr-core (hc) under /tmp,
// with its own socket, config and state, as `herdrex hc --new` starts it.
type hcEnv struct {
	*env
	hcEnv []string
}

func startHC(t *testing.T) *hcEnv {
	t.Helper()
	rexBin := os.Getenv("REX_TEST_BIN")
	if rexBin == "" {
		t.Skip("set REX_TEST_BIN to the rex binary")
	}
	if _, err := exec.LookPath("hc"); err != nil {
		t.Skip("hc (herdr-core) is not installed")
	}
	// Not t.TempDir: Unix socket paths must stay under 104 bytes on macOS.
	dir, err := os.MkdirTemp("/tmp", "hxe2eh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "hc.sock")
	var base []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HC_") || strings.HasPrefix(k, "HERDR") || strings.HasPrefix(k, "REX_") ||
			strings.HasPrefix(k, "XDG_") || k == "SHELL" {
			continue
		}
		base = append(base, kv)
	}
	for _, d := range []string{"config", "state", "run"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e := &hcEnv{hcEnv: append(base,
		"HC_LAUNCHD_DIRECT=1",
		"HC_SESSION=test",
		"HC_SOCKET="+sock,
		"XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
		"XDG_STATE_HOME="+filepath.Join(dir, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(dir, "run"),
		// The panes run sh: the user's shell reads their dotfiles, which
		// may prompt and swallow the input the tests type.
		"SHELL=/bin/sh",
	)}
	if _, err := e.hcRun(t.Context(), "server", "start"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if out, err := e.hcRun(ctx, "server", "stop"); err != nil {
			t.Errorf("stop hc: %v\n%s", err, out)
		}
	})

	client := hcctl.NewSocketClient(sock)
	t.Cleanup(func() { client.Close() })
	hello, err := client.Ping(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b := hcbackend.New(client, cmp.Or(hello.Core.ID, sock), "")
	t.Cleanup(b.Close)
	if err := backend.Register(rexsvr.New(), b); err != nil {
		t.Fatal(err)
	}
	e.env = &env{
		rexBin: rexBin,
		rexEnv: rexEnviron(filepath.Join(dir, "home")),
		ids:    b.IDs,
	}
	e.serve(t, b, b.Srv)
	return e
}

func (e *hcEnv) hcRun(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "hc", args...)
	cmd.Env = e.hcEnv
	cmd.Dir = "/tmp"
	cmd.Stdin = nil
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0 {
		err = nil // hc server start leaves the server holding its output
	}
	return out, err
}

// hc runs hc on the test server and decodes its JSON reply into out, which
// may be nil.
func (e *hcEnv) hc(t *testing.T, out any, args ...string) {
	t.Helper()
	// --json right after the subcommand: after `hc run`'s program it would
	// go to the program.
	argv := append([]string{args[0], "--json"}, args[1:]...)
	b, err := e.hcRun(t.Context(), argv...)
	if err != nil {
		t.Fatalf("hc %s: %v\n%s", strings.Join(args, " "), err, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("hc %s: decode %s: %v", strings.Join(args, " "), b, err)
		}
	}
}

type hcTerm struct {
	Address string            `json:"address"`
	State   string            `json:"state"`
	Labels  map[string]string `json:"labels"`
}

// terms is every live terminal of the hc server, with its labels.
func (e *hcEnv) terms(t *testing.T) []hcTerm {
	t.Helper()
	var ls struct {
		Terminals []hcTerm `json:"terminals"`
	}
	e.hc(t, &ls, "ls")
	out := make([]hcTerm, 0, len(ls.Terminals))
	for _, x := range ls.Terminals {
		var g hcTerm
		e.hc(t, &g, "get", x.Address)
		if g.State == "live" {
			out = append(out, g)
		}
	}
	return out
}

func (e *hcEnv) term(t *testing.T, block string) *hcTerm {
	t.Helper()
	addr, ok := e.ids.Native(block)
	if !ok {
		t.Fatalf("no hc terminal for %s", block)
	}
	for _, x := range e.terms(t) {
		if x.Address == addr {
			return &x
		}
	}
	return nil
}

// native is session name of hc as its labels say: the terminals labeled
// rex.session=name, grouped into windows by rex.window. Each terminal here
// has both labels, so grouping by parent and directory does not come in.
func (e *hcEnv) native(t *testing.T, name string) (nSession, bool) {
	t.Helper()
	n := nSession{Label: name}
	byWin := map[string]int{}
	for _, x := range e.terms(t) {
		if s := x.Labels["rex.session"]; strings.TrimPrefix(s, "s:") != name {
			continue
		}
		if l := x.Labels["rex.session_label"]; l != "" {
			n.Label = l
		}
		key := "\x00w:" + x.Labels["rex.window"]
		if strings.HasPrefix(x.Labels["rex.window"], "root:") {
			key = "\x00" + x.Labels["rex.window"]
		}
		i, ok := byWin[key]
		if !ok {
			i = len(n.Windows)
			byWin[key] = i
			n.Windows = append(n.Windows, nWindow{Key: key})
		}
		w := &n.Windows[i]
		if l := x.Labels["rex.window_label"]; l != "" {
			w.Label = l
		}
		w.Panes = append(w.Panes, nPane{ID: x.Address, Label: x.Labels["rex.label"]})
	}
	return n, len(n.Windows) > 0
}

// agreeHC reports how Rex session sid differs from hc session name. hc
// keeps no layout of its own, so zoom, focus and rects are Rex's alone: the
// window labels Rex shows when hc has none are Rex's too.
func (e *hcEnv) agreeHC(t *testing.T, sid, name string) error {
	t.Helper()
	n, ok := e.native(t, name)
	if !ok {
		return fmt.Errorf("hc has no terminals of session %s", name)
	}
	v := e.view(t, sid)
	for i := range n.Windows {
		w := &n.Windows[i]
		for _, rw := range v.Windows {
			if rw.WindowID == e.ids.Rex("window", w.Key) {
				w.Label = cmp.Or(w.Label, rw.Label)
				w.Zoomed = deref(rw.ZoomedBlockID) != ""
			}
		}
	}
	return e.agreeWith(t, sid, n)
}

// TestHCToRex changes terminals through hc and checks that rex reads the
// same sessions, windows and blocks.
func TestHCToRex(t *testing.T) {
	e := startHC(t)
	sid := e.ids.Rex("session", "\x00s:h2r")
	var t1, t2, t3 string
	run := func(t *testing.T, window string, labels ...string) string {
		t.Helper()
		var r struct {
			Address string `json:"address"`
		}
		args := []string{"run", "--bg", "--no-parent", "--no-notify", "--cwd", "/tmp",
			"--label", "rex.session=h2r", "--label", "rex.window=" + window}
		for _, l := range labels {
			args = append(args, "--label", l)
		}
		e.hc(t, &r, append(args, "sh")...)
		return r.Address
	}
	change := func(t *testing.T, op func(), want func() error) {
		t.Helper()
		e.drain()
		op()
		e.pushed(t, func() error {
			if want != nil {
				if err := want(); err != nil {
					return err
				}
			}
			return e.agreeHC(t, sid, "h2r")
		})
	}
	blocks := func(t *testing.T, window string) []rex.Block {
		t.Helper()
		for _, w := range e.view(t, sid).Windows {
			if w.WindowID == e.ids.Rex("window", "\x00w:"+window) {
				return w.Layers[0].Blocks
			}
		}
		return nil
	}

	runSteps(t, []step{
		{"terminal starts a session", func(t *testing.T) {
			change(t, func() { t1 = run(t, "w1", "rex.window_label=main") }, func() error {
				if got := e.sessions(t)[sid]; got != "h2r" {
					return fmt.Errorf("session label %q, want h2r", got)
				}
				return nil
			})
		}},
		{"session label", func(t *testing.T) {
			change(t, func() { e.hc(t, nil, "label", t1, "rex.session_label=h2r-renamed") }, func() error {
				if got := e.sessions(t)[sid]; got != "h2r-renamed" {
					return fmt.Errorf("session label %q, want h2r-renamed", got)
				}
				return nil
			})
		}},
		{"terminal joins the window", func(t *testing.T) {
			change(t, func() { t2 = run(t, "w1") }, func() error {
				if n := len(blocks(t, "w1")); n != 2 {
					return fmt.Errorf("%d blocks, want 2", n)
				}
				return nil
			})
		}},
		{"block label", func(t *testing.T) {
			change(t, func() { e.hc(t, nil, "label", t2, "rex.label=logs") }, func() error {
				for _, b := range blocks(t, "w1") {
					if b.BlockID == e.ids.Rex("block", t2) && b.Label != "logs" {
						return fmt.Errorf("block label %q, want logs", b.Label)
					}
				}
				return nil
			})
		}},
		{"window label", func(t *testing.T) {
			change(t, func() { e.hc(t, nil, "label", t1, "rex.window_label=editor") }, nil)
		}},
		{"output", func(t *testing.T) {
			e.hc(t, nil, "send", t1, "echo h2r-$((6*7))")
			eventually(t, func() error {
				out := e.rex(t, nil, "capture", "-s", sid, "-b", e.ids.Rex("block", t1), "--trim")
				if !strings.Contains(out, "h2r-42") {
					return fmt.Errorf("rex capture has no h2r-42:\n%s", out)
				}
				return nil
			})
		}},
		{"terminal starts a window", func(t *testing.T) {
			change(t, func() { t3 = run(t, "w2", "rex.window_label=second") }, func() error {
				if n := len(e.view(t, sid).Windows); n != 2 {
					return fmt.Errorf("%d windows, want 2", n)
				}
				return nil
			})
		}},
		{"terminal ends", func(t *testing.T) {
			change(t, func() { e.hc(t, nil, "kill", t2) }, func() error {
				if n := len(blocks(t, "w1")); n != 1 {
					return fmt.Errorf("%d blocks, want 1", n)
				}
				return nil
			})
		}},
		{"last terminal of a window ends", func(t *testing.T) {
			change(t, func() { e.hc(t, nil, "kill", t3) }, func() error {
				if n := len(e.view(t, sid).Windows); n != 1 {
					return fmt.Errorf("%d windows, want 1", n)
				}
				return nil
			})
		}},
		{"session ends", func(t *testing.T) {
			e.drain()
			e.hc(t, nil, "kill", t1)
			e.pushed(t, func() error {
				if _, ok := e.sessions(t)[sid]; ok {
					return fmt.Errorf("rex still lists %s", sid)
				}
				return nil
			})
		}},
	})
}

// TestRexToHC changes a session through rex and checks that hc has the
// change and that the two sides then agree. Layout, focus and zoom live in
// the bridge, not in hc: those steps check Rex's view.
func TestRexToHC(t *testing.T) {
	e := startHC(t)
	var sid, b1, b2, b3, win2, w1 string
	after := func(t *testing.T, want func() error) {
		t.Helper()
		eventually(t, func() error {
			if want != nil {
				if err := want(); err != nil {
					return err
				}
			}
			return e.agreeHC(t, sid, "r2h")
		})
	}
	split := func(t *testing.T, anchor, dir, ratio string) string {
		var r struct {
			BlockIDs []string `json:"block_ids"`
		}
		e.rex(t, &r, "split", "-s", sid, "-b", anchor, "--split", dir, "--ratio", ratio, "--focus=false", "--json")
		return r.BlockIDs[0]
	}
	window := func(t *testing.T, block string) rex.Window {
		t.Helper()
		for _, w := range e.view(t, sid).Windows {
			for _, b := range w.Layers[0].Blocks {
				if b.BlockID == block {
					return w
				}
			}
		}
		t.Fatalf("no Rex window has %s", block)
		return rex.Window{}
	}
	rect := func(t *testing.T, block string) [4]float64 {
		t.Helper()
		r, ok := rectOfBlock(window(t, block), block)
		if !ok {
			t.Fatalf("%s is not in the tiled layout", block)
		}
		return r
	}
	sameWindow := func(t *testing.T, a, b string) error {
		ta, tb := e.term(t, a), e.term(t, b)
		if ta == nil || tb == nil {
			return fmt.Errorf("hc terminals of %s and %s: %v %v", a, b, ta, tb)
		}
		if ta.Labels["rex.window"] != tb.Labels["rex.window"] {
			return fmt.Errorf("hc rex.window %q and %q, want the same", ta.Labels["rex.window"], tb.Labels["rex.window"])
		}
		return nil
	}

	runSteps(t, []step{
		{"new", func(t *testing.T) {
			var r struct {
				SessionID      string `json:"session_id"`
				InitialWindows []struct {
					BlockIDs []string `json:"block_ids"`
				} `json:"initial_windows"`
			}
			e.rex(t, &r, "new", "r2h", "--json")
			sid, b1 = r.SessionID, r.InitialWindows[0].BlockIDs[0]
			after(t, func() error {
				if s := e.term(t, b1).Labels["rex.session"]; s != "r2h" {
					return fmt.Errorf("hc rex.session %q, want r2h", s)
				}
				return nil
			})
		}},
		{"session rename", func(t *testing.T) {
			e.rex(t, nil, "session", "rename", sid, "r2h-renamed")
			after(t, func() error {
				if l := e.term(t, b1).Labels["rex.session_label"]; l != "r2h-renamed" {
					return fmt.Errorf("hc rex.session_label %q, want r2h-renamed", l)
				}
				return nil
			})
		}},
		{"split right", func(t *testing.T) {
			b2 = split(t, b1, "right", "30")
			after(t, func() error {
				if r1, r2 := rect(t, b1), rect(t, b2); r2[0] <= r1[0] || r2[2] < 0.28 || r2[2] > 0.32 {
					return fmt.Errorf("rects %.3f and %.3f, want %s right of %s at 0.3", r1, r2, b2, b1)
				}
				return sameWindow(t, b1, b2)
			})
		}},
		{"split below", func(t *testing.T) {
			b3 = split(t, b2, "below", "40")
			after(t, func() error {
				if r2, r3 := rect(t, b2), rect(t, b3); r3[1] <= r2[1] {
					return fmt.Errorf("rects %.3f and %.3f, want %s below %s", r2, r3, b3, b2)
				}
				return sameWindow(t, b2, b3)
			})
		}},
		{"resize", func(t *testing.T) {
			e.rex(t, nil, "api", "call", "-s", sid, "session.resize_pane", fmt.Sprintf(
				`{"before_block_id":%q,"after_block_id":%q,"direction":"vertical","ratio":0.25}`, b2, b3))
			after(t, func() error {
				if r := rect(t, b2); r[3] < 0.23 || r[3] > 0.27 {
					return fmt.Errorf("rect of %s %.3f, want height 0.25", b2, r)
				}
				return nil
			})
		}},
		{"block rename", func(t *testing.T) {
			e.rex(t, nil, "block", "rename", "-s", sid, b2, "logs")
			after(t, func() error {
				if l := e.term(t, b2).Labels["rex.label"]; l != "logs" {
					return fmt.Errorf("hc rex.label %q, want logs", l)
				}
				return nil
			})
		}},
		{"focus", func(t *testing.T) {
			e.rex(t, nil, "focus", "-s", sid, b3)
			after(t, func() error {
				if f := deref(window(t, b3).FocusedBlockID); f != b3 {
					return fmt.Errorf("focused block %s, want %s", f, b3)
				}
				return nil
			})
		}},
		{"zoom on", func(t *testing.T) {
			e.rex(t, nil, "zoom", "-s", sid, b3, "--on")
			after(t, func() error {
				if z := deref(window(t, b3).ZoomedBlockID); z != b3 {
					return fmt.Errorf("zoomed block %q, want %s", z, b3)
				}
				return nil
			})
		}},
		{"zoom off", func(t *testing.T) {
			e.rex(t, nil, "zoom", "-s", sid, b3, "--off")
			after(t, func() error {
				if z := deref(window(t, b3).ZoomedBlockID); z != "" {
					return fmt.Errorf("zoomed block %q, want none", z)
				}
				return nil
			})
		}},
		{"swap", func(t *testing.T) {
			r1, r3 := rect(t, b1), rect(t, b3)
			e.rex(t, nil, "swap", "-s", sid, b1, b3)
			after(t, func() error {
				if rect(t, b1) != r3 || rect(t, b3) != r1 {
					return fmt.Errorf("rects of %s and %s did not swap", b1, b3)
				}
				return nil
			})
		}},
		{"send", func(t *testing.T) {
			e.rex(t, nil, "send", "-s", sid, "-b", b1, "echo r2h-$((6*7))\r")
			addr, _ := e.ids.Native(b1)
			eventually(t, func() error {
				out, err := e.hcRun(t.Context(), "read", addr)
				if err != nil || !strings.Contains(string(out), "r2h-42") {
					return fmt.Errorf("hc read has no r2h-42 (%v):\n%s", err, out)
				}
				return nil
			})
		}},
		{"window new", func(t *testing.T) {
			var r struct {
				WindowID string   `json:"window_id"`
				BlockIDs []string `json:"block_ids"`
			}
			e.rex(t, &r, "window", "new", "-s", sid, "second", "--focus=false", "--json")
			win2, w1 = r.WindowID, r.BlockIDs[0]
			after(t, func() error {
				x := e.term(t, w1)
				if x == nil || x.Labels["rex.window_label"] != "second" {
					return fmt.Errorf("hc terminal of %s: %+v, want rex.window_label second", w1, x)
				}
				if sameWindow(t, b1, w1) == nil {
					return fmt.Errorf("%s and %s share an hc rex.window", b1, w1)
				}
				return nil
			})
		}},
		{"window rename", func(t *testing.T) {
			e.rex(t, nil, "window", "rename", "-s", sid, win2, "third")
			after(t, func() error {
				if l := e.term(t, w1).Labels["rex.window_label"]; l != "third" {
					return fmt.Errorf("hc rex.window_label %q, want third", l)
				}
				return nil
			})
		}},
		{"window focus", func(t *testing.T) {
			e.rex(t, nil, "window", "focus", "-s", sid, win2)
			after(t, func() error {
				if a := deref(e.view(t, sid).ActiveWindowID); a != win2 {
					return fmt.Errorf("active window %s, want %s", a, win2)
				}
				return nil
			})
		}},
		{"block close", func(t *testing.T) {
			addr, _ := e.ids.Native(b3)
			e.rex(t, nil, "block", "close", "-s", sid, b3)
			after(t, func() error {
				if slices.ContainsFunc(e.terms(t), func(x hcTerm) bool { return x.Address == addr }) {
					return fmt.Errorf("hc terminal %s is still live", addr)
				}
				return nil
			})
		}},
		{"window close", func(t *testing.T) {
			e.rex(t, nil, "window", "close", "-s", sid, win2)
			after(t, func() error {
				if n, _ := e.native(t, "r2h"); len(n.Windows) != 1 {
					return fmt.Errorf("%d hc windows, want 1", len(n.Windows))
				}
				return nil
			})
		}},
		{"kill", func(t *testing.T) {
			e.rex(t, nil, "kill", sid)
			eventually(t, func() error {
				if n, ok := e.native(t, "r2h"); ok {
					return fmt.Errorf("hc still has session r2h: %+v", n)
				}
				return nil
			})
		}},
	})
}
