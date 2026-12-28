package tmux

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cliPastePattern returns n bytes that include every byte tmux can hold, UTF-8
// text, shell syntax, and both kinds of line ending.
func cliPastePattern(n int) []byte {
	unit := make([]byte, 0, 320)
	for c := 1; c < 256; c++ {
		unit = append(unit, byte(c))
	}
	unit = append(unit, "中文 $HOME #{pane_id} \"q\" \\ ; {x}\r\n"...)
	out := make([]byte, 0, n)
	for len(out)+len(unit) <= n {
		out = append(out, unit...)
	}
	if len(out) < n {
		out = append(out, unit[:n-len(out)]...)
	}
	return out
}

// realTmuxPasteDriver starts an isolated tmux server under a temporary
// TMUX_TMPDIR and returns a driver that has no control-mode client attached.
func realTmuxPasteDriver(t *testing.T, via ...string) (*CLIDriver, context.Context) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	t.Setenv("TMUX", "")
	// Keep tmux's socket and configuration away from the user's. A short path
	// under /tmp stays within the Unix socket path limit.
	tmp, err := os.MkdirTemp("/tmp", "hrx-tmux-paste-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMUX_TMPDIR", tmp)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	srv, err := StartIsolatedServer(ctx, via...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Stop(context.Background()) })
	return NewCLIDriver(srv.Target), ctx
}

// pasteReader starts a plain pane that writes the next n bytes it receives to
// a file, and waits until it is ready.
func pasteReader(t *testing.T, ctx context.Context, d *CLIDriver, name string, n int, pre string) (SpawnResult, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "got")
	a, err := d.NewSession(ctx, SpawnParams{
		SessionName: name, Width: 80, Height: 24,
		Argv: []string{"sh", "-c",
			pre + `stty raw -echo -iexten; printf ready; head -c "$1" > "$2"; exec sleep 60`,
			"sh", fmt.Sprintf("%d", n), out},
	})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		screen, err := d.FormatPane(ctx, a.PaneID, false, false, false, 0)
		if err == nil && strings.Contains(screen, "ready") {
			return a, out
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pane did not get ready: %q, %v", screen, err)
		}
	}
}

func waitPasted(t *testing.T, out string, want []byte) {
	t.Helper()
	var got []byte
	for deadline := time.Now().Add(30 * time.Second); len(got) < len(want) && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(out)
	}
	if !bytes.Equal(got, want) {
		i := 0
		for i < min(len(got), len(want)) && got[i] == want[i] {
			i++
		}
		t.Fatalf("pasted %d bytes, want %d; they differ from byte %d: % x", len(got), len(want), i, got[i:min(len(got), i+48)])
	}
}

// TestRealTmuxCLIPasteLarge pastes through the fallback used when no
// control-mode client is attached, as on a freshly created session. tmux's
// command line rejects arguments over its 16 KiB command message, so data
// must stay off the set-buffer command line.
func TestRealTmuxCLIPasteLarge(t *testing.T) {
	d, ctx := realTmuxPasteDriver(t)
	for _, tc := range []struct {
		name string
		size int
	}{
		{"100KiB", 100 << 10},
		{"1.5MiB", 1536 << 10},
		{"2MiB", 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := cliPastePattern(tc.size)
			a, out := pasteReader(t, ctx, d, fmt.Sprintf("p%d", tc.size), len(want), "")
			if s := d.ctl.Load(); s != nil {
				t.Fatal("a control client is attached; the CLI fallback is not being tested")
			}
			if err := d.Paste(ctx, a.PaneID, want); err != nil {
				t.Fatal(err)
			}
			waitPasted(t, out, want)
			if bufs, err := d.exec(ctx, []string{"list-buffers"}); err != nil || bufs != "" {
				t.Fatalf("buffers left: %q, %v", bufs, err)
			}
		})
	}
}

// TestRealTmuxCLIPasteVia runs the fallback through a shell, as Target.Via
// does over ssh, where the data must not be quoted into the command line.
func TestRealTmuxCLIPasteVia(t *testing.T) {
	d, ctx := realTmuxPasteDriver(t, "/bin/sh", "-c")
	want := cliPastePattern(100 << 10)
	a, out := pasteReader(t, ctx, d, "via", len(want), "")
	if err := d.Paste(ctx, a.PaneID, want); err != nil {
		t.Fatal(err)
	}
	waitPasted(t, out, want)
}

// TestRealTmuxCLIPasteBracketed checks the fallback's small-paste semantics:
// tmux wraps the payload in bracketed-paste markers only when the pane's
// program enabled them, and -r keeps line feeds as they are.
func TestRealTmuxCLIPasteBracketed(t *testing.T) {
	d, ctx := realTmuxPasteDriver(t)
	data := "hello\nworld\r\n中文"
	want := "\x1b[200~" + data + "\x1b[201~"
	a, out := pasteReader(t, ctx, d, "bracketed", len(want), `printf '\033[?2004h'; `)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		snap, err := d.Snapshot(ctx)
		if err == nil && len(snap.Panes) == 1 && snap.Panes[0].BracketPaste {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pane did not enable bracketed paste: %+v, %v", snap, err)
		}
	}
	if err := d.Paste(ctx, a.PaneID, []byte(data)); err != nil {
		t.Fatal(err)
	}
	waitPasted(t, out, []byte(want))
}
