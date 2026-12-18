// Command tuiprobe checks a full-screen program in a window of three panes,
// the way Rex.app shows it. It owns the blocks, gives each the size its
// layout rect has in a window of a fixed pixel size, and sends that size
// again whenever the view changes. It then checks that:
//
//   - once the program runs, nothing resizes any more;
//   - a change of the window resizes the program once, not once per block;
//   - after the window is resized, and resized back, what the terminal
//     stream drew is what the pane shows. The stream, resizes included, is
//     replayed into a tmux server of the probe's own, at a socket under
//     $TMPDIR, and its screen is compared with the pane's.
//
// It destroys the session it made; point it only at an isolated bridge.
//
//	tuiprobe [-run btop] [-for 8s] http://127.0.0.1:7391
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/util"
)

var (
	run    = flag.String("run", "btop", "program to run in the third pane")
	steady = flag.Duration("for", 8*time.Second, "how long the program must keep its size")
	win    = flag.String("win", "1600x960", "the window, in pixels")
	cell   = flag.String("cell", "8x16", "the cell, in pixels")
	gutter = flag.Float64("gutter", 4, "pixels around a block's terminal")
	header = flag.Float64("header", 0, "pixels of a block's header")
	round  = flag.Bool("round", false, "round a block's cells instead of flooring them")
	dump   = flag.String("dump", "", "directory to write the two screens to when they differ")
)

func dims(s string) (float64, float64) {
	var w, h float64
	if _, err := fmt.Sscanf(s, "%gx%g", &w, &h); err != nil || w <= 0 || h <= 0 {
		fail("%q is not WxH", s)
	}
	return w, h
}

type layout struct {
	Rect    []float64 `json:"rect"`
	BlockID *string   `json:"block_id"`
	Split   *struct {
		Before *layout `json:"before"`
		After  *layout `json:"after"`
	} `json:"split"`
}

type view struct {
	Windows []struct {
		Layers []struct {
			Kind   string  `json:"kind"`
			Layout *layout `json:"layout"`
		} `json:"layers"`
	} `json:"windows"`
}

func leaves(l *layout, out map[string][]float64) {
	switch {
	case l == nil:
	case l.BlockID != nil:
		out[*l.BlockID] = l.Rect
	case l.Split != nil:
		leaves(l.Split.Before, out)
		leaves(l.Split.After, out)
	}
}

type size struct{ cols, rows int }

// A part of the recorded stream: output, or a resize when out is nil.
type part struct {
	at   time.Time
	out  []byte
	size size
}

type recorder struct {
	mu    sync.Mutex
	parts []part
}

func (r *recorder) add(p part) {
	r.mu.Lock()
	r.parts = append(r.parts, p)
	r.mu.Unlock()
}

func (r *recorder) snapshot() []part {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]part(nil), r.parts...)
}

func (r *recorder) lastOutput() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.parts) - 1; i >= 0; i-- {
		if r.parts[i].out != nil {
			return r.parts[i].at
		}
	}
	return time.Time{}
}

func resizesIn(ps []part) []string {
	var out []string
	for _, p := range ps {
		if p.out == nil {
			out = append(out, fmt.Sprintf("%dx%d", p.size.cols, p.size.rows))
		}
	}
	return out
}

func main() {
	flag.Parse()
	if flag.NArg() != 1 || flag.Arg(0) == "" {
		fmt.Fprintln(os.Stderr, "usage: tuiprobe [flags] URL")
		flag.PrintDefaults()
		os.Exit(2)
	}
	url := flag.Arg(0)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var c *rexcli.Conn
	var err error
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		if c, err = rexcli.Dial(ctx, url, &rexcli.Options{Kind: "gui", Name: "tuiprobe"}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fail("dial %s: %v", url, err)
		}
	}
	defer c.Close()
	call := func(method string, p, out any) {
		if err := c.Call(ctx, method, p, out); err != nil {
			fail("%s: %v", method, err)
		}
	}
	shell := map[string]any{"block": map[string]any{"flavor": rex.ShellFlavor, "options": map[string]any{"cwd": "/tmp"}}}
	var created struct {
		SessionID      string `json:"session_id"`
		InitialWindows []struct {
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	call("session.create", map[string]any{"label": "tuiprobe", "initial_windows": []any{map[string]any{"layout": shell}}}, &created)
	sid := created.SessionID
	defer func() {
		if err := c.Call(context.Background(), "session.destroy", map[string]any{"session_id": sid}, nil); err != nil {
			fmt.Println("  session.destroy:", err)
		}
	}()
	call("session.attach", map[string]any{"session_id": sid}, nil)
	a := created.InitialWindows[0].BlockIDs[0]
	split := func(anchor, dir string) string {
		var sp struct {
			BlockIDs []string `json:"block_ids"`
		}
		call("session.new_split", map[string]any{"session_id": sid, "anchor_id": anchor, "direction": dir, "side": "after", "layout": shell}, &sp)
		if len(sp.BlockIDs) == 0 {
			fail("session.new_split gave no block")
		}
		return sp.BlockIDs[0]
	}
	b := split(a, "horizontal")
	tui := split(b, "vertical")
	call("session.own_block", map[string]any{"session_id": sid}, nil)

	// The GUI's side: size every block from the view, again on each event.
	var (
		mu           sync.Mutex
		winW, winH   = dims(*win)
		cellW, cellH = dims(*cell)
		sent         = map[string]size{}
		resizes      atomic.Int64
	)
	cells := func(px, per float64) int {
		if *round {
			return int(math.Round(px / per))
		}
		return int(math.Floor(px / per))
	}
	layoutOnce := func() {
		var v view
		if err := c.Call(ctx, "session.view", map[string]any{"session_id": sid}, &v); err != nil {
			return
		}
		rects := map[string][]float64{}
		for _, w := range v.Windows {
			for _, l := range w.Layers {
				if l.Kind == "tiled" {
					leaves(l.Layout, rects)
				}
			}
		}
		for id, r := range rects {
			if len(r) != 4 {
				continue
			}
			mu.Lock()
			s := size{
				cols: cells(r[2]*winW-*gutter, cellW),
				rows: cells(r[3]*winH-*gutter-*header, cellH),
			}
			same := sent[id] == s
			sent[id] = s
			mu.Unlock()
			if same {
				continue
			}
			resizes.Add(1)
			_ = c.Call(ctx, "block.method", map[string]any{"session_id": sid, "block_id": id, "method": "resize",
				"args": map[string]any{"columns": s.cols, "rows": s.rows, "cell_width_px": cellW, "cell_height_px": cellH}}, nil)
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-c.Events():
				if !ok {
					return
				}
			}
			layoutOnce()
		}
	}()
	layoutOnce()

	stream, err := c.Terminal(ctx, sid, tui)
	if err != nil {
		fail("terminal stream: %v", err)
	}
	defer stream.Close()
	rec := &recorder{}
	streamErr := make(chan error, 1)
	go func() {
		first := true
		for {
			parts, err := stream.Read(ctx)
			if err != nil {
				streamErr <- err
				return
			}
			for _, p := range parts {
				switch {
				case p.Type == "resize":
					var m struct{ Cols, Rows int }
					json.Unmarshal(p.Message, &m)
					rec.add(part{at: time.Now(), size: size{m.Cols, m.Rows}})
				case p.Type != "":
				case first: // the blank Ghostty snapshot
					first = false
				default:
					rec.add(part{at: time.Now(), out: p.Output})
				}
			}
		}
	}()

	time.Sleep(2 * time.Second)
	fmt.Printf("  three panes: %d resizes, stream sizes %v\n", resizes.Load(), resizesIn(rec.snapshot()))
	write := func(data string) {
		call("block.method", map[string]any{"session_id": sid, "block_id": tui, "method": "write", "args": map[string]any{"data": data}}, nil)
	}
	write(*run + "\r")
	time.Sleep(2 * time.Second)

	r0, n0 := resizes.Load(), len(rec.snapshot())
	time.Sleep(*steady)
	dr, later := resizes.Load()-r0, resizesIn(rec.snapshot()[n0:])
	var ts struct{ Columns, Rows int }
	call("block.method", map[string]any{"session_id": sid, "block_id": tui, "method": "size"}, &ts)
	mu.Lock()
	want := sent[tui]
	mu.Unlock()
	fmt.Printf("  %s for %v: %d resizes sent, resize frames %v; pane %dx%d, the block %dx%d\n",
		*run, *steady, dr, later, ts.Columns, ts.Rows, want.cols, want.rows)
	steadyOK := dr == 0 && len(later) == 0 && ts.Columns == want.cols && ts.Rows == want.rows

	fullW, fullH := winW, winH
	changes := []float64{0.75, 1}
	for _, k := range changes {
		mu.Lock()
		winW, winH = fullW*k, fullH*k
		mu.Unlock()
		layoutOnce()
		time.Sleep(3 * time.Second)
	}
	call("block.method", map[string]any{"session_id": sid, "block_id": tui, "method": "size"}, &ts)
	mu.Lock()
	want = sent[tui]
	mu.Unlock()
	during := resizesIn(rec.snapshot()[n0:])
	fmt.Printf("  window resized and back: stream sizes %v; pane %dx%d, the block %dx%d\n",
		during, ts.Columns, ts.Rows, want.cols, want.rows)
	steadyOK = steadyOK && ts.Columns == want.cols && ts.Rows == want.rows
	// Each change of the window may resize the program once, not once for
	// each block.
	onceOK := len(during) <= len(changes)

	// Compare the pane and the replayed stream between two of its frames.
	var screen string
	var parts []part
	for try := 0; ; try++ {
		for time.Since(rec.lastOutput()) < 400*time.Millisecond {
			time.Sleep(50 * time.Millisecond)
		}
		t0 := time.Now()
		var fm struct {
			Content string `json:"content"`
		}
		call("block.method", map[string]any{"session_id": sid, "block_id": tui, "method": "format", "args": map[string]any{"format": "text", "trim": true}}, &fm)
		if time.Since(rec.lastOutput()) > time.Since(t0)+200*time.Millisecond {
			screen, parts = fm.Content, rec.snapshot()
			break
		}
		if try == 10 {
			fail("%s never paused long enough to compare its screen", *run)
		}
	}
	select {
	case err := <-streamErr:
		fail("terminal stream ended: %v", err)
	default:
	}
	replayed, err := replay(ctx, parts)
	if err != nil {
		fail("replay: %v", err)
	}
	write("q")
	same := compare(screen, replayed)
	if !same && *dump != "" {
		os.WriteFile(filepath.Join(*dump, "pane.txt"), []byte(screen), 0o644)
		os.WriteFile(filepath.Join(*dump, "stream.txt"), []byte(replayed), 0o644)
		fmt.Printf("  wrote the two screens to %s\n", *dump)
	}
	if !steadyOK {
		fail("the pane kept changing size, or has a size other than its block's")
	}
	if !onceOK {
		fail("the pane was resized %d times for %d changes of the window", len(during), len(changes))
	}
	if !same {
		fail("what the stream drew is not what the pane shows")
	}
	fmt.Println("PASS")
}

// replay writes the parts into a tmux pane of their sizes and returns what
// it shows.
func replay(ctx context.Context, parts []part) (string, error) {
	// /tmp, not $TMPDIR: the tmux socket's path must fit in sun_path.
	dir, err := os.MkdirTemp("/tmp", "tuiprobe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "ref.sock")
	tmux := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "tmux", append([]string{"-u", "-S", sock, "-f", "/dev/null"}, args...)...).CombinedOutput()
	}
	defer tmux("kill-server")
	var script strings.Builder
	script.WriteString("stty raw -echo\n")
	var seg []byte
	n := 0
	flush := func() error {
		if len(seg) == 0 {
			return nil
		}
		name := filepath.Join(dir, fmt.Sprint(n))
		n++
		if err := os.WriteFile(name, seg, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(&script, "cat %s\n", util.ShellQuote(name))
		seg = nil
		return nil
	}
	for _, p := range parts {
		if p.out != nil {
			seg = append(seg, p.out...)
			continue
		}
		if err := flush(); err != nil {
			return "", err
		}
		// tmux reads what cat wrote before it takes the next command.
		fmt.Fprintf(&script, "sleep 0.2; tmux -u -S %s resize-window -t ref -x %d -y %d; sleep 0.2\n", util.ShellQuote(sock), p.size.cols, p.size.rows)
	}
	if err := flush(); err != nil {
		return "", err
	}
	fmt.Fprintf(&script, "sleep 0.2; tmux -u -S %s wait-for -S tuiprobe-done; exec sleep 600\n", util.ShellQuote(sock))
	sh := filepath.Join(dir, "replay.sh")
	if err := os.WriteFile(sh, []byte(script.String()), 0o600); err != nil {
		return "", err
	}
	if out, err := tmux("new-session", "-d", "-s", "ref", "-x", "80", "-y", "24", "sh "+util.ShellQuote(sh)); err != nil {
		return "", fmt.Errorf("start the reference tmux: %v: %s", err, out)
	}
	if out, err := tmux("wait-for", "tuiprobe-done"); err != nil {
		return "", fmt.Errorf("wait for the replay: %v: %s", err, out)
	}
	out, err := tmux("capture-pane", "-p", "-t", "ref")
	return string(out), err
}

// compare reports whether two screens have the same text, ignoring
// trailing spaces and blank lines, and prints where they differ.
func compare(pane, replayed string) bool {
	lines := func(s string) []string {
		l := strings.Split(strings.TrimRight(s, "\n "), "\n")
		for i := range l {
			l[i] = strings.TrimRight(l[i], " ")
		}
		return l
	}
	p, r := lines(pane), lines(replayed)
	diff := 0
	for i := range max(len(p), len(r)) {
		var a, b string
		if i < len(p) {
			a = p[i]
		}
		if i < len(r) {
			b = r[i]
		}
		if a != b {
			if diff < 8 {
				fmt.Printf("  row %d differs:\n    pane:   %q\n    stream: %q\n", i+1, a, b)
			}
			diff++
		}
	}
	if diff == 0 {
		fmt.Printf("  the stream drew what the pane shows (%d rows)\n", len(p))
		return true
	}
	fmt.Printf("  %d of %d rows differ\n", diff, max(len(p), len(r)))
	return false
}

func fail(f string, a ...any) {
	fmt.Printf("FAIL: "+f+"\n", a...)
	os.Exit(1)
}
