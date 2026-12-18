package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxbackend "github.com/elonnzhang/herdrex/internal/backend/tmux"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// tmuxEnv is an env whose server is an isolated tmux on its own socket,
// herdrex-test-<random>, with no configuration file.
type tmuxEnv struct {
	*env
	target tmuxctl.Target
}

func startTmux(t *testing.T) *tmuxEnv {
	t.Helper()
	rexBin := os.Getenv("REX_TEST_BIN")
	if rexBin == "" {
		t.Skip("set REX_TEST_BIN to the rex binary")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatal("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	t.Setenv("SHELL", "/bin/sh")
	srv, err := tmuxctl.StartIsolatedServer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	home, err := os.MkdirTemp("/tmp", "hxe2et")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })

	d := tmuxctl.NewCLIDriver(srv.Target)
	t.Cleanup(func() { d.Close() })
	b := tmuxbackend.New(d, srv.Target.Label())
	t.Cleanup(b.Close)
	if err := backend.Register(rexsvr.New(), b); err != nil {
		t.Fatal(err)
	}
	e := &tmuxEnv{
		env: &env{
			rexBin: rexBin,
			rexEnv: rexEnviron(filepath.Join(home, "home")),
			ids:    b.IDs,
		},
		target: srv.Target,
	}
	e.serve(t, b, b.Srv)
	return e
}

// tm runs tmux on the test server and returns its output without the last
// newline.
func (e *tmuxEnv) tm(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "tmux", append(e.target.BaseArgs(), args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

const tmuxPaneFormat = "#{session_id}\t#{session_name}\t#{@rex_session_label}\t#{@rex_synced_name}\t" +
	"#{window_id}\t#{window_name}\t#{window_active}\t#{window_zoomed_flag}\t#{@rex_win_key}\t" +
	"#{window_width}\t#{window_height}\t#{pane_id}\t#{pane_active}\t#{pane_left}\t#{pane_top}\t" +
	"#{pane_width}\t#{pane_height}\t#{@rex_label}\t#{pane_title}"

// native reads tmux session id (such as $1) through tmux itself.
func (e *tmuxEnv) native(t *testing.T, id string) (nSession, bool) {
	t.Helper()
	var n nSession
	found := false
	byWin := map[string]int{}
	for line := range strings.Lines(e.tm(t, "list-panes", "-a", "-F", tmuxPaneFormat)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 19 || f[0] != id {
			continue
		}
		found = true
		n.Label = f[1]
		if f[2] != "" && f[3] == f[1] {
			n.Label = f[2]
		}
		key := f[4]
		if f[8] != "" {
			key = f[8]
		}
		i, ok := byWin[f[4]]
		if !ok {
			i = len(n.Windows)
			byWin[f[4]] = i
			n.Windows = append(n.Windows, nWindow{Key: key, Label: f[5], Zoomed: f[7] == "1", Width: num(f[9]), Height: num(f[10])})
			if f[6] == "1" {
				n.ActiveWin = key
			}
		}
		w := &n.Windows[i]
		if f[12] == "1" {
			w.Focused = f[11]
		}
		w.Panes = append(w.Panes, nPane{ID: f[11], Label: f[17], X: num(f[13]), Y: num(f[14]), W: num(f[15]), H: num(f[16])})
	}
	return n, found
}

// polled waits for check like eventually, but for longer than the bridge's
// 5-second poll, for changes that the multiplexer sends no event for.
func polled(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(pollWait)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v: %v", pollWait, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pollWait is two of the bridge's 5-second polls.
const pollWait = 10 * time.Second

func num(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// agreeTmux reports how the Rex session of tmux session id differs from it.
func (e *tmuxEnv) agreeTmux(t *testing.T, id string) error {
	t.Helper()
	n, ok := e.native(t, id)
	if !ok {
		return fmt.Errorf("no tmux session %s", id)
	}
	return e.agreeWith(t, e.ids.Rex("session", id), n)
}

// TestTmuxToRex changes a session through tmux and checks, after the
// bridge's events, that rex reads the same state.
func TestTmuxToRex(t *testing.T) {
	e := startTmux(t)
	var sess, sid, win1, win2, p1, p2, p3 string
	block := func(pane string) string { return e.ids.Rex("block", pane) }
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
			return e.agreeTmux(t, sess)
		})
	}
	split := func(t *testing.T, pane, flag, percent string) string {
		return e.tm(t, "split-window", flag, "-d", "-t", pane, "-l", percent, "-c", "/tmp", "-P", "-F", "#{pane_id}", "sh")
	}
	window := func(t *testing.T) rex.Window {
		t.Helper()
		for _, w := range e.view(t, sid).Windows {
			if w.WindowID == e.ids.Rex("window", win1) {
				return w
			}
		}
		t.Fatalf("no Rex window for %s", win1)
		return rex.Window{}
	}

	runSteps(t, []step{
		{"session create", func(t *testing.T) {
			change(t, func() {
				f := strings.Fields(e.tm(t, "new-session", "-d", "-s", "t2r", "-x", "120", "-y", "40", "-c", "/tmp",
					"-P", "-F", "#{session_id} #{window_id} #{pane_id}", "sh"))
				sess, win1, p1 = f[0], f[1], f[2]
				sid = e.ids.Rex("session", sess)
			}, func() error {
				if got := e.sessions(t)[sid]; got != "t2r" {
					return fmt.Errorf("session label %q, want t2r", got)
				}
				return nil
			})
		}},
		{"session rename", func(t *testing.T) {
			change(t, func() { e.tm(t, "rename-session", "-t", sess, "t2r-renamed") }, func() error {
				if got := e.sessions(t)[sid]; got != "t2r-renamed" {
					return fmt.Errorf("session label %q, want t2r-renamed", got)
				}
				return nil
			})
		}},
		{"split right", func(t *testing.T) {
			change(t, func() { p2 = split(t, p1, "-h", "30%") }, nil)
		}},
		{"split down", func(t *testing.T) {
			change(t, func() { p3 = split(t, p2, "-v", "60%") }, nil)
		}},
		{"resize", func(t *testing.T) {
			change(t, func() { e.tm(t, "resize-pane", "-t", p1, "-x", "60") }, func() error {
				if r, _ := rectOfBlock(window(t), block(p1)); r[2] < 0.48 || r[2] > 0.52 {
					return fmt.Errorf("rect of %s %.3f, want width 0.5", p1, r)
				}
				return nil
			})
		}},
		{"rename pane", func(t *testing.T) {
			// tmux sends no notification when a pane title changes: the
			// title reaches Rex by the bridge's poll, every 5 seconds.
			e.tm(t, "select-pane", "-t", p2, "-T", "logs")
			polled(t, func() error {
				for _, b := range window(t).Layers[0].Blocks {
					if b.BlockID == block(p2) && b.Label != "logs" {
						return fmt.Errorf("block label %q, want logs", b.Label)
					}
				}
				return e.agreeTmux(t, sess)
			})
		}},
		{"focus", func(t *testing.T) {
			change(t, func() { e.tm(t, "select-pane", "-t", p3) }, func() error {
				if f := deref(window(t).FocusedBlockID); f != block(p3) {
					return fmt.Errorf("focused block %s, want %s", f, block(p3))
				}
				return nil
			})
		}},
		{"zoom on", func(t *testing.T) {
			change(t, func() { e.tm(t, "resize-pane", "-Z", "-t", p3) }, func() error {
				if z := deref(window(t).ZoomedBlockID); z != block(p3) {
					return fmt.Errorf("zoomed block %q, want %s", z, block(p3))
				}
				return nil
			})
		}},
		{"zoom off", func(t *testing.T) {
			change(t, func() { e.tm(t, "resize-pane", "-Z", "-t", p3) }, func() error {
				if z := deref(window(t).ZoomedBlockID); z != "" {
					return fmt.Errorf("zoomed block %q, want none", z)
				}
				return nil
			})
		}},
		{"swap", func(t *testing.T) {
			before, _ := rectOfBlock(window(t), block(p3))
			change(t, func() { e.tm(t, "swap-pane", "-d", "-s", p1, "-t", p3) }, func() error {
				if got, _ := rectOfBlock(window(t), block(p1)); got != before {
					return fmt.Errorf("rect of %s %.3f, want %.3f", p1, got, before)
				}
				return nil
			})
		}},
		{"output", func(t *testing.T) {
			e.tm(t, "send-keys", "-t", p1, "echo t2r-$((6*7))", "Enter")
			eventually(t, func() error {
				out := e.rex(t, nil, "capture", "-s", sid, "-b", block(p1), "--trim")
				if !strings.Contains(out, "t2r-42") {
					return fmt.Errorf("rex capture has no t2r-42:\n%s", out)
				}
				return nil
			})
		}},
		{"window create", func(t *testing.T) {
			change(t, func() {
				win2 = e.tm(t, "new-window", "-d", "-t", sess, "-n", "second", "-c", "/tmp", "-P", "-F", "#{window_id}", "sh")
			}, func() error {
				if n := len(e.view(t, sid).Windows); n != 2 {
					return fmt.Errorf("%d windows, want 2", n)
				}
				return nil
			})
		}},
		{"window rename", func(t *testing.T) {
			change(t, func() { e.tm(t, "rename-window", "-t", win2, "third") }, nil)
		}},
		{"window focus", func(t *testing.T) {
			change(t, func() { e.tm(t, "select-window", "-t", win2) }, func() error {
				if a := deref(e.view(t, sid).ActiveWindowID); a != e.ids.Rex("window", win2) {
					return fmt.Errorf("active window %s, want %s", a, e.ids.Rex("window", win2))
				}
				return nil
			})
		}},
		{"pane close", func(t *testing.T) {
			change(t, func() { e.tm(t, "kill-pane", "-t", p3) }, func() error {
				if n := len(window(t).Layers[0].Blocks); n != 2 {
					return fmt.Errorf("%d blocks, want 2", n)
				}
				return nil
			})
		}},
		{"window close", func(t *testing.T) {
			change(t, func() { e.tm(t, "kill-window", "-t", win2) }, func() error {
				if n := len(e.view(t, sid).Windows); n != 1 {
					return fmt.Errorf("%d windows, want 1", n)
				}
				return nil
			})
		}},
		{"session close", func(t *testing.T) {
			e.drain()
			e.tm(t, "kill-session", "-t", sess)
			e.pushed(t, func() error {
				if _, ok := e.sessions(t)[sid]; ok {
					return fmt.Errorf("rex still lists %s", sid)
				}
				return nil
			})
		}},
	})
}

// TestRexToTmux changes a session through rex and checks that tmux has the
// change and that the two sides then agree.
func TestRexToTmux(t *testing.T) {
	e := startTmux(t)
	var sid, sess, b1, b2, b3, win2, w1 string
	pane := func(t *testing.T, block string) string {
		t.Helper()
		id, ok := e.ids.Native(block)
		if !ok {
			t.Fatalf("no tmux pane for %s", block)
		}
		return id
	}
	// fmtOf reads one tmux format of target.
	fmtOf := func(t *testing.T, target, format string) string {
		t.Helper()
		return e.tm(t, "display-message", "-p", "-t", target, format)
	}
	// win2tmux is the tmux window of the second window's first pane.
	win2tmux := func(t *testing.T) string {
		t.Helper()
		return fmtOf(t, pane(t, w1), "#{window_id}")
	}
	after := func(t *testing.T, want func() error) {
		t.Helper()
		eventually(t, func() error {
			if want != nil {
				if err := want(); err != nil {
					return err
				}
			}
			return e.agreeTmux(t, sess)
		})
	}
	split := func(t *testing.T, anchor, dir, ratio string) string {
		var r struct {
			BlockIDs []string `json:"block_ids"`
		}
		e.rex(t, &r, "split", "-s", sid, "-b", anchor, "--split", dir, "--ratio", ratio, "--focus=false", "--json")
		return r.BlockIDs[0]
	}

	runSteps(t, []step{
		{"new", func(t *testing.T) {
			var r struct {
				SessionID      string `json:"session_id"`
				InitialWindows []struct {
					BlockIDs []string `json:"block_ids"`
				} `json:"initial_windows"`
			}
			e.rex(t, &r, "new", "r2t", "--json")
			sid, b1 = r.SessionID, r.InitialWindows[0].BlockIDs[0]
			sess = fmtOf(t, pane(t, b1), "#{session_id}")
			if name := fmtOf(t, sess, "#{session_name}"); name != "r2t" {
				t.Fatalf("tmux session name %q, want r2t", name)
			}
			after(t, nil)
		}},
		{"session rename", func(t *testing.T) {
			e.rex(t, nil, "session", "rename", sid, "r2t-renamed")
			after(t, func() error {
				if l := e.sessions(t)[sid]; l != "r2t-renamed" {
					return fmt.Errorf("session label %q", l)
				}
				return nil
			})
		}},
		{"split right", func(t *testing.T) {
			b2 = split(t, b1, "right", "30")
			after(t, func() error {
				p1, p2 := pane(t, b1), pane(t, b2)
				if x1, x2 := num(fmtOf(t, p1, "#{pane_left}")), num(fmtOf(t, p2, "#{pane_left}")); x2 <= x1 {
					return fmt.Errorf("tmux pane %s at x=%v is not right of %s at x=%v", p2, x2, p1, x1)
				}
				return nil
			})
		}},
		{"split below", func(t *testing.T) {
			b3 = split(t, b2, "below", "40")
			after(t, func() error {
				p2, p3 := pane(t, b2), pane(t, b3)
				if y2, y3 := num(fmtOf(t, p2, "#{pane_top}")), num(fmtOf(t, p3, "#{pane_top}")); y3 <= y2 {
					return fmt.Errorf("tmux pane %s at y=%v is not below %s at y=%v", p3, y3, p2, y2)
				}
				return nil
			})
		}},
		{"resize", func(t *testing.T) {
			e.rex(t, nil, "api", "call", "-s", sid, "session.resize_pane", fmt.Sprintf(
				`{"before_block_id":%q,"after_block_id":%q,"direction":"vertical","ratio":0.25}`, b2, b3))
			after(t, func() error {
				p2 := pane(t, b2)
				h, wh := num(fmtOf(t, p2, "#{pane_height}")), num(fmtOf(t, p2, "#{window_height}"))
				if h/wh > 0.3 {
					return fmt.Errorf("tmux pane %s is %v of %v rows, want about a quarter", p2, h, wh)
				}
				return nil
			})
		}},
		{"block rename", func(t *testing.T) {
			e.rex(t, nil, "block", "rename", "-s", sid, b2, "logs")
			after(t, func() error {
				if l := fmtOf(t, pane(t, b2), "#{@rex_label}"); l != "logs" {
					return fmt.Errorf("tmux @rex_label %q, want logs", l)
				}
				return nil
			})
		}},
		{"focus", func(t *testing.T) {
			e.rex(t, nil, "focus", "-s", sid, b3)
			after(t, func() error {
				if a := fmtOf(t, pane(t, b3), "#{pane_active}"); a != "1" {
					return fmt.Errorf("tmux pane %s is not active", pane(t, b3))
				}
				return nil
			})
		}},
		{"zoom on", func(t *testing.T) {
			e.rex(t, nil, "zoom", "-s", sid, b3, "--on")
			after(t, func() error {
				if z := fmtOf(t, pane(t, b3), "#{window_zoomed_flag}"); z != "1" {
					return fmt.Errorf("tmux window not zoomed")
				}
				return nil
			})
		}},
		{"zoom off", func(t *testing.T) {
			e.rex(t, nil, "zoom", "-s", sid, b3, "--off")
			after(t, func() error {
				if z := fmtOf(t, pane(t, b3), "#{window_zoomed_flag}"); z != "0" {
					return fmt.Errorf("tmux window still zoomed")
				}
				return nil
			})
		}},
		{"swap", func(t *testing.T) {
			geom := "#{pane_left},#{pane_top},#{pane_width},#{pane_height}"
			g1, g3 := fmtOf(t, pane(t, b1), geom), fmtOf(t, pane(t, b3), geom)
			e.rex(t, nil, "swap", "-s", sid, b1, b3)
			after(t, func() error {
				if n1, n3 := fmtOf(t, pane(t, b1), geom), fmtOf(t, pane(t, b3), geom); n1 != g3 || n3 != g1 {
					return fmt.Errorf("tmux geometry %s and %s, want %s and %s", n1, n3, g3, g1)
				}
				return nil
			})
		}},
		{"send", func(t *testing.T) {
			e.rex(t, nil, "send", "-s", sid, "-b", b1, "echo r2t-$((6*7))\r")
			eventually(t, func() error {
				out := e.tm(t, "capture-pane", "-p", "-t", pane(t, b1))
				if !strings.Contains(out, "r2t-42") {
					return fmt.Errorf("tmux capture-pane has no r2t-42:\n%s", out)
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
				if n := e.tm(t, "display-message", "-p", "-t", sess, "#{session_windows}"); n != "2" {
					return fmt.Errorf("%s tmux windows, want 2", n)
				}
				if l := fmtOf(t, pane(t, r.BlockIDs[0]), "#{window_name}"); l != "second" {
					return fmt.Errorf("tmux window name %q, want second", l)
				}
				return nil
			})
		}},
		{"window rename", func(t *testing.T) {
			e.rex(t, nil, "window", "rename", "-s", sid, win2, "third")
			after(t, func() error {
				if n := e.tm(t, "display-message", "-p", "-t", win2tmux(t), "#{window_name}"); n != "third" {
					return fmt.Errorf("tmux window name %q, want third", n)
				}
				return nil
			})
		}},
		{"window focus", func(t *testing.T) {
			e.rex(t, nil, "window", "focus", "-s", sid, win2)
			after(t, func() error {
				if l := fmtOf(t, sess, "#{window_name}"); l != "third" {
					return fmt.Errorf("tmux active window %q, want third", l)
				}
				return nil
			})
		}},
		{"block close", func(t *testing.T) {
			p3 := pane(t, b3)
			e.rex(t, nil, "block", "close", "-s", sid, b3)
			after(t, func() error {
				if slices.Contains(strings.Fields(e.tm(t, "list-panes", "-a", "-F", "#{pane_id}")), p3) {
					return fmt.Errorf("tmux still has pane %s", p3)
				}
				return nil
			})
		}},
		{"window close", func(t *testing.T) {
			e.rex(t, nil, "window", "close", "-s", sid, win2)
			after(t, func() error {
				if n := e.tm(t, "display-message", "-p", "-t", sess, "#{session_windows}"); n != "1" {
					return fmt.Errorf("%s tmux windows, want 1", n)
				}
				return nil
			})
		}},
		{"kill", func(t *testing.T) {
			e.rex(t, nil, "kill", sid)
			// The last session gone, the tmux server exits too.
			eventually(t, func() error {
				has := exec.CommandContext(t.Context(), "tmux", append(e.target.BaseArgs(), "has-session", "-t", sess)...)
				if has.Run() == nil {
					return fmt.Errorf("tmux still has session %s", sess)
				}
				return nil
			})
		}},
	})
}
