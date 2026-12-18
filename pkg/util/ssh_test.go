package util

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRemoteCommandQuoting(t *testing.T) {
	// The line runs through a login shell first, then sh -c: check both.
	out, err := exec.Command("sh", "-c", RemoteCommand(`printf '%s|%s' "$1" "$2"`, "it's", "a b")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), "it's|a b"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRemoteCommandMultiline: a script of several lines is sent on one line,
// since a relay may drop a remote command with a newline, and still runs
// with its arguments, stdin and exit status.
func TestRemoteCommandMultiline(t *testing.T) {
	script := "read -r line\nprintf '%s|%s|%s' \"$1\" \"$2\" \"$line\"\nexit 3\n"
	line := RemoteCommand(script, "it's", "a b")
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("command line has a newline: %q", line)
	}
	cmd := exec.Command("sh", "-c", line)
	cmd.Stdin = strings.NewReader("from stdin\n")
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("exit: %v, want status 3", err)
	}
	if got, want := string(out), "it's|a b|from stdin"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRemoteCommandMultilineArg(t *testing.T) {
	line := RemoteCommand(`printf '%s|%s' "$1" "$2"`, "line1\nline2", "it's")
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("command line has a newline: %q", line)
	}
	out, err := exec.Command("sh", "-c", line).Output()
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	if got, want := string(out), "line1\nline2|it's"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestRemoteCommandForeignLoginShell: the line reaches a login shell that
// may be fish or csh, so with any argument, or a script beyond plain words, it
// holds no backslash, !, newline or nested single quote, and still runs under
// sh with every argument intact.
func TestRemoteCommandForeignLoginShell(t *testing.T) {
	args := []string{`a\'b`, "x!y", "a\nb", `$(touch /tmp/pwned)`, `\\`, "", "it's"}
	for _, line := range []string{
		RemoteCommand(`printf '%s|' "$@"`, args...),
		RemoteCommand("uname -n", "one"),
		RemoteCommand(`printf '%s' "$PATH"`),
		RemoteCommand("echo !!"),
	} {
		if strings.ContainsAny(line, "\\!\r\n") || strings.Count(line, "'") != 2 {
			t.Fatalf("line is not safe for every login shell: %q", line)
		}
	}
	out, err := exec.Command("sh", "-c", RemoteCommand(`printf '%s|' "$@"`, args...)).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), strings.Join(args, "|")+"|"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := RemoteCommand("uname -n"), "sh -c 'uname -n' sh"; got != want {
		t.Fatalf("plain script: got %q, want %q", got, want)
	}
	for _, sh := range []string{"fish", "csh", "bash", "zsh"} {
		path, err := exec.LookPath(sh)
		if err != nil {
			continue
		}
		out, err := exec.Command(path, "-c", RemoteCommand(`printf '%s|' "$@"`, args...)).Output()
		if err != nil {
			t.Fatalf("%s: %v", sh, err)
		}
		if got, want := string(out), strings.Join(args, "|")+"|"; got != want {
			t.Fatalf("%s: got %q, want %q", sh, got, want)
		}
	}
}

func TestTailWriter(t *testing.T) {
	w := NewTailWriter("READY")
	w.Write([]byte("noise REA"))
	select {
	case <-w.Marker():
		t.Fatal("marker closed before the text was complete")
	default:
	}
	w.Write([]byte("DY\n"))
	select {
	case <-w.Marker():
	default:
		t.Fatal("marker not closed after a marker split over two writes")
	}
	w.Write([]byte(strings.Repeat("x", 10000)))
	if got := len(w.String()); got != 4096 {
		t.Fatalf("kept %d bytes, want 4096", got)
	}
}

func TestLockDir(t *testing.T) {
	// The prefix is unique per run: t.TempDir's base name is always 001, so a
	// shared prefix collided with a concurrent run or one a crash left behind.
	prefix := fmt.Sprintf("herdrex-test-%d-%s-", os.Getpid(), rand.Text()[:8])
	dir, unlock, err := LockDir(prefix, "seed", "a.sock", "b.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if _, _, err := LockDir(prefix, "seed"); !errors.Is(err, ErrLocked) {
		t.Fatalf("second LockDir err = %v, want ErrLocked", err)
	}
	unlock()

	// A stale socket goes; anything else stays and is refused.
	ln, err := net.Listen("unix", filepath.Join(dir, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if err := os.WriteFile(filepath.Join(dir, "b.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LockDir(prefix, "seed", "a.sock", "b.sock"); err == nil || !strings.Contains(err.Error(), "non-socket") {
		t.Fatalf("err = %v, want refusal to replace a non-socket", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a.sock")); !os.IsNotExist(err) {
		t.Fatalf("stale socket still there: %v", err)
	}
}

func TestMuxScriptReadyLine(t *testing.T) {
	if !strings.Contains(muxScript, ReadyLine) {
		t.Fatalf("muxScript does not print %q", ReadyLine)
	}
}

func TestTailWriterBoundedAndFindsSplitMarker(t *testing.T) {
	w := NewTailWriter("READY-MARK")
	w.Write(bytes.Repeat([]byte("x"), 100<<10)) // far more than it keeps, before the marker
	if n := len(w.String()); n > 4096 {
		t.Fatalf("kept %d bytes before the marker, want at most 4096", n)
	}
	w.Write([]byte("..READY-"))
	select {
	case <-w.Marker():
		t.Fatal("marker reported before it was complete")
	default:
	}
	w.Write([]byte("MARK.."))
	select {
	case <-w.Marker():
	default:
		t.Fatal("marker split between two writes was not found")
	}
}

func TestMuxStreamQueueIsBounded(t *testing.T) {
	s := &muxStream{}
	s.cond = sync.NewCond(&s.mu)
	chunk := make([]byte, 1<<20)
	for i := range muxMaxQueue >> 20 {
		if !s.push(chunk) {
			t.Fatalf("push %d refused before the queue was full", i)
		}
	}
	if s.push(chunk) {
		t.Fatal("push past muxMaxQueue accepted")
	}
	if len(s.queue) != 0 || !s.closed {
		t.Errorf("after overflow: %d chunks queued, closed %v; want none queued and closed", len(s.queue), s.closed)
	}
}
