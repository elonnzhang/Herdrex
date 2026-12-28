package viewer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTerm is a Term whose input the test writes and whose output it reads.
type fakeTerm struct {
	in      *io.PipeReader
	feed    *io.PipeWriter
	mu      sync.Mutex
	out     bytes.Buffer
	resized chan os.Signal
}

func newFakeTerm() *fakeTerm {
	r, w := io.Pipe()
	return &fakeTerm{in: r, feed: w, resized: make(chan os.Signal, 1)}
}

func (f *fakeTerm) Read(p []byte) (int, error) { return f.in.Read(p) }
func (f *fakeTerm) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}
func (f *fakeTerm) Size() (int, int, error)   { return 80, 10, nil }
func (f *fakeTerm) Resized() <-chan os.Signal { return f.resized }
func (f *fakeTerm) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

// waitFor waits until the terminal's output contains want.
func waitFor(t *testing.T, f *fakeTerm, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(f.output(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never had %q:\n%q", want, f.output())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The program draws the file, names it in the terminal's title, shows what
// its control socket is sent instead, refuses what it cannot show without
// changing, and ends on q.
func TestRun(t *testing.T) {
	d := stamped(t)
	sock := filepath.Join(t.TempDir(), "v.sock")
	term := newFakeTerm()
	done := make(chan error, 1)
	go func() {
		done <- Run(t.Context(), term, []Item{{Kind: "file", Path: d + "/a.txt"}}, 0, sock)
	}()
	waitFor(t, term, "\x1b]2;a.txt\x07")
	waitFor(t, term, "hello viewer")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if declined, err := Send(ctx, sock, []Item{{Kind: "file", Path: d + "/t.csv"}}, 0); declined || err != nil {
		t.Fatalf("Send t.csv = %v, %v", declined, err)
	}
	waitFor(t, term, "\x1b]2;t.csv\x07")
	waitFor(t, term, "apple")

	_, err := Send(ctx, sock, []Item{{Kind: "file", Path: "relative.txt"}}, 0)
	var refused *ErrRefused
	if !errors.As(err, &refused) || refused.Reason != "cannot open relative.txt: its path is not absolute" {
		t.Fatalf("Send relative = %v", err)
	}
	if declined, err := Send(ctx, sock, []Item{{Kind: "data"}}, 0); !declined || err != nil {
		t.Fatalf("Send data = %v, %v; want declined", declined, err)
	}

	term.feed.Write([]byte("q"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("q did not end the program")
	}
	if !strings.HasSuffix(term.output(), "\x1b[?1049l") {
		t.Error("the program did not leave the alternate screen")
	}
	if _, err := os.Stat(sock); err == nil {
		t.Error("the control socket is still there")
	}
}

// A truncated escape sequence left in the input does not swallow the next
// key after the escape wait ends.
func TestRunDropsIncompleteEscape(t *testing.T) {
	d := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	p := filepath.Join(d, "long.txt")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	term := newFakeTerm()
	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), term, []Item{{Kind: "file", Path: p}}, 0, "") }()
	waitFor(t, term, "row 1")

	term.feed.Write([]byte("\x1b["))
	time.Sleep(80 * time.Millisecond)
	term.feed.Write([]byte("j"))
	waitFor(t, term, "2-9/200")

	term.feed.Write([]byte("q"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("q did not end the program")
	}
}

// A lone escape closes the viewer once no sequence follows it.
func TestRunEscape(t *testing.T) {
	d := stamped(t)
	term := newFakeTerm()
	done := make(chan error, 1)
	go func() { done <- Run(t.Context(), term, []Item{{Kind: "file", Path: d + "/a.txt"}}, 0, "") }()
	waitFor(t, term, "hello viewer")
	term.feed.Write([]byte("\x1b[B"))
	time.Sleep(60 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("an arrow key closed the viewer")
	default:
	}
	term.feed.Write([]byte("\x1b"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("escape did not close the viewer")
	}
}
