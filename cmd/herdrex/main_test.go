package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestAddHostFlag(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    string
		wantErr bool
	}{
		{args: nil, want: ""},
		{args: []string{"--add-host"}, want: defaultHost},
		{args: []string{"--add-host=studio"}, want: "studio"},
		{args: []string{"--add-host", "studio"}, wantErr: true}, // the name needs =
	} {
		cmd := command()
		cmd.SetArgs(tc.args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		var got string
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			got, _ = cmd.Flags().GetString("add-host")
			return nil
		}
		err := cmd.Execute()
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%v: %q, error %v; want %q, error %v", tc.args, got, err, tc.want, tc.wantErr)
		}
	}
}

// A --daemon child finds its ready descriptor in the environment, and
// takes it out so that what it starts does not see it.
func TestDaemonReady(t *testing.T) {
	t.Setenv(readyEnv, "")
	os.Unsetenv(readyEnv)
	if f := daemonReady(); f != nil {
		t.Fatalf("daemonReady() = %v outside a --daemon child", f)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fd, err := syscall.Dup(int(w.Fd()))
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(readyEnv, strconv.Itoa(fd))
	f := daemonReady()
	if f == nil {
		t.Fatal("daemonReady() = nil in a --daemon child")
	}
	if _, ok := os.LookupEnv(readyEnv); ok {
		t.Errorf("%s still set", readyEnv)
	}
	f.WriteString(readyMsg)
	f.Close()
	if msg, _ := io.ReadAll(r); string(msg) != readyMsg {
		t.Errorf("read %q, want %q", msg, readyMsg)
	}
	// The descriptor was the ready file's alone, so a file that reuses its
	// number stays open after everything else has been collected.
	other, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for range 3 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := other.Stat(); err != nil {
		t.Errorf("a file opened after the ready one closed: %v", err)
	}
}

// A start that fails must leave the socket alone: it may be another
// server's. Only the directories the start made go.
func TestStartHerdrFailureKeepsSocket(t *testing.T) {
	t.Setenv("HERDR_BIN_PATH", filepath.Join(t.TempDir(), "no-herdr"))
	dir := filepath.Join(t.TempDir(), "run")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "x.sock")
	for _, f := range []string{sock, filepath.Join(dir, "x-client.sock")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := startHerdr(t.Context(), sock); err == nil {
		t.Fatal("startHerdr with no herdr binary succeeded")
	}
	for _, f := range []string{sock, filepath.Join(dir, "x-client.sock")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: %v; a failed start must keep it", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "x.d")); !os.IsNotExist(err) {
		t.Errorf("x.d is still there (%v); the failed start made it", err)
	}
}

// clean, after the server stops, removes its sockets and the directories
// the run made, but not a directory that was there before.
func TestHerdrServerClean(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "x.d")
	sock := filepath.Join(base, "x.sock")
	for _, d := range []string{filepath.Join(dir, "config")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{sock, filepath.Join(base, "x-client.sock"), filepath.Join(base, "keep")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := &herdrServer{
		sock: sock,
		dir:  dir,
		made: []string{base, dir}, // base is not empty: it holds keep
	}
	if err := h.clean(); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(base)
	if len(entries) != 1 || entries[0].Name() != "keep" {
		t.Errorf("left %v, want only keep", entries)
	}
}

func TestNewFlagConflicts(t *testing.T) {
	for _, prefix := range [][]string{nil, {"herdr"}} {
		for _, args := range [][]string{
			{"--new", "--start"},
			{"--new", "--herdr-socket", "/tmp/x.sock"},
			{"--start"},
			{"--log", "/tmp/a.log"},
		} {
			args = append(slices.Clone(prefix), args...)
			cmd := command()
			cmd.SetArgs(args)
			cmd.SilenceErrors = true
			cmd.SetOut(io.Discard)
			if err := cmd.Execute(); err == nil {
				t.Errorf("herdrex %v: no error", args)
			}
		}
	}
}

func TestHerdrDirAndTempSocket(t *testing.T) {
	for sock, want := range map[string]string{"/tmp/x.sock": "/tmp/x.d", "/tmp/a.b/x": "/tmp/a.b/x.d", "/tmp/x": "/tmp/x.d"} {
		if got := herdrDir(sock); got != want {
			t.Errorf("herdrDir(%q) = %q, want %q", sock, got, want)
		}
	}
	a, err := newTempSocket()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newTempSocket()
	if !strings.HasPrefix(a, "/tmp/herdrex-") || !strings.HasSuffix(a, "/herdr.sock") || a == b {
		t.Errorf("newTempSocket gave %q and %q", a, b)
	}
}

func TestAllowForNeedsAllow(t *testing.T) {
	for _, args := range [][]string{{"--allow-for", "1h"}, {"--allow", "all", "--allow-for", "-1m"}} {
		cmd := command()
		cmd.SetArgs(args)
		cmd.SilenceErrors = true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--allow-for") {
			t.Errorf("herdrex %v: err = %v, want an --allow-for error", args, err)
		}
	}
}

func TestUnixListen(t *testing.T) {
	for in, want := range map[string]string{
		"unix:///tmp/hx/rex.sock":     "/tmp/hx/rex.sock",
		"unix:///tmp/a%20b/rex.sock":  "/tmp/a b/rex.sock",
		"unix:/tmp/hx/../hx/rex.sock": "/tmp/hx/rex.sock",
	} {
		if got, ok, err := unixListen(in); err != nil || !ok || got != want {
			t.Errorf("unixListen(%q) = %q, %v, %v; want %q", in, got, ok, err, want)
		}
	}
	for _, in := range []string{"unix://tmp/rex.sock", "unix:rex.sock", "unix:///tmp/rex.sock?x=1", "unix:///tmp/rex.sock#f"} {
		if _, ok, err := unixListen(in); !ok || err == nil {
			t.Errorf("unixListen(%q): ok %v, err %v; want an error", in, ok, err)
		}
	}
	if _, ok, err := unixListen("127.0.0.1:7388"); ok || err != nil {
		t.Errorf("a TCP address is read as a socket: %v %v", ok, err)
	}
	if got := unixURL("/tmp/a b/rex.sock"); got != "unix:///tmp/a%20b/rex.sock" {
		t.Errorf("unixURL = %q", got)
	}
}

// TestUnixListenConflicts: the socket's mode is its access control, so the
// TCP flags are refused beside --listen unix://.
func TestUnixListenConflicts(t *testing.T) {
	for _, args := range [][]string{
		{"--listen", "unix:///tmp/hx.sock", "--ts"},
		{"--listen", "unix:///tmp/hx.sock", "--lan"},
		{"--listen", "unix:///tmp/hx.sock", "--allow", "all"},
		{"--listen", "unix:///tmp/hx.sock", "--port", "7390"},
		{"--listen", "unix://relative.sock"},
	} {
		cmd := command()
		// A socket that does not exist, so that a check that let these
		// through could not reach the user's Herdr.
		cmd.SetArgs(normalizeLANArgs(append(args, "--herdr-socket", "/nonexistent/hx/herdr.sock")))
		cmd.SilenceErrors = true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--listen") {
			t.Errorf("herdrex %v: %v, want --listen refused", args, err)
		}
	}
}

func TestSSHEndpoint(t *testing.T) {
	got := sshEndpoint("/home/me/.cache/herdrex/a b.sock")
	if !strings.HasPrefix(got, "ssh://") || !strings.HasSuffix(got, "/home/me/.cache/herdrex/a%20b.sock") {
		t.Errorf("sshEndpoint = %q", got)
	}
}
