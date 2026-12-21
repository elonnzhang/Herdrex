package util

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// procArgs2 is a kern.procargs2 buffer: argc, the exec path, NUL padding,
// then argv and the environment.
func procArgs2(argc uint32, rest string) []byte {
	b := binary.NativeEndian.AppendUint32(nil, argc)
	return append(b, rest...)
}

func TestParseProcArgs(t *testing.T) {
	for _, c := range []struct {
		buf  []byte
		want string
	}{
		{procArgs2(2, "/bin/sleep\x00\x00\x00\x00sleep\x00600\x00PATH=/bin\x00"), "sleep"},
		// A login shell: argv[0] keeps the dash the exec path has not.
		{procArgs2(1, "/bin/zsh\x00\x00-zsh\x00HOME=/Users/a\x00"), "-zsh"},
		// argv[0] may hold a space.
		{procArgs2(1, "/Applications/Helper\x00Google Chrome Helper\x00"), "Google Chrome Helper"},
	} {
		got, err := parseProcArgs(c.buf)
		if err != nil || got != c.want {
			t.Errorf("parseProcArgs(%q) = %q, %v, want %q", c.buf, got, err, c.want)
		}
	}
	for _, buf := range [][]byte{
		nil,
		{2, 0},
		procArgs2(0, "/bin/sleep\x00\x00"),
		procArgs2(1, "/bin/sleep\x00\x00\x00"),
	} {
		if got, err := parseProcArgs(buf); err == nil {
			t.Errorf("parseProcArgs(%q) = %q, want an error", buf, got)
		}
	}
}

func TestParseStat(t *testing.T) {
	// A comm may hold ')' and spaces: the fields start after the last ')'.
	line := "4242 (a) b c) S 1 4242 4242 34817 5678 4194304 120 0 0 0 0 0 0 0 20 0 1 0 100 1000 10\n"
	comm, tpgid, err := parseStat([]byte(line))
	if err != nil || comm != "a) b c" || tpgid != 5678 {
		t.Fatalf("parseStat = %q, %d, %v, want \"a) b c\", 5678", comm, tpgid, err)
	}
	// No controlling terminal: tpgid is -1.
	if _, tpgid, err := parseStat([]byte("7 (kworker/0:1) I 2 0 0 0 -1 69238880 0 0\n")); err != nil || tpgid != -1 {
		t.Fatalf("parseStat of a process without a terminal = %d, %v, want -1", tpgid, err)
	}
	for _, line := range []string{"", "12 (sh", "12 (sh) S 1 12"} {
		if _, _, err := parseStat([]byte(line)); err == nil {
			t.Errorf("parseStat(%q) gave no error", line)
		}
	}
}

func TestParseStatID(t *testing.T) {
	line := "4242 (a) b c) S 2523 4242 4242 34817 5678 4194304 120 0 0 0 0 0 0 0 20 0 1 0 9876543210 1000 10\n"
	got, err := parseStatID([]byte(line))
	want := ProcessID{Start: 9876543210, PPID: 2523, Name: "a) b c"}
	if err != nil || got != want {
		t.Fatalf("parseStatID = %+v, %v, want %+v", got, err, want)
	}
	// Large uint64 starttime still parses cleanly.
	big := "4242 (node) S 10 4242 4242 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 18446744073709551615 0 0\n"
	if got, err := parseStatID([]byte(big)); err != nil || got.Start != -1 || got.PPID != 10 || got.Name != "node" {
		t.Fatalf("parseStatID(big) = %+v, %v", got, err)
	}
	for _, bad := range []string{
		"",
		"12 (sh",
		"12 (sh) S 1 12",
		"12 (sh) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18",
		"12 (sh) S bad 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19",
		"12 (sh) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 bad",
	} {
		if _, err := parseStatID([]byte(bad)); err == nil {
			t.Errorf("parseStatID(%q) gave no error", bad)
		}
	}
}

// The foreground of a tmux pane, read from its pane_pid alone, is the
// program the pane runs, with its name and argv0, as ps reports it.
func TestForegroundOfTmuxPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	if _, err := ForegroundGroup(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	t.Setenv("TMUX", "")
	id := make([]byte, 6)
	rand.Read(id)
	tmux := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "tmux", append([]string{"-L", "herdrex-test-" + hex.EncodeToString(id), "-f", "/dev/null"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tmux("new-session", "-d", "sleep 600")
	t.Cleanup(func() {
		exec.Command("tmux", "-L", "herdrex-test-"+hex.EncodeToString(id), "kill-server").Run()
	})
	pid, err := strconv.Atoi(tmux("display-message", "-p", "#{pane_pid}"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var p Process
	for ctx.Err() == nil {
		var pgid int
		if pgid, err = ForegroundGroup(pid); err == nil {
			if p, err = GroupLeader(pgid); err == nil && p.Name == "sleep" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || p.Name != "sleep" || p.Argv0 != "sleep" || p.PID <= 0 {
		t.Fatalf("foreground of pane_pid %d = %+v, %v, want name sleep, argv0 sleep", pid, p, err)
	}
	if _, err := ForegroundGroup(1 << 30); !errors.Is(err, ErrNoForeground) {
		t.Errorf("ForegroundGroup of no process = %v, want ErrNoForeground", err)
	}
}
