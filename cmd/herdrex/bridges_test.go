package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/programstatus"
	"github.com/elonnzhang/herdrex/internal/registry"
)

func TestPrintBridgesShowsDaemonMode(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	records := []registry.Record{
		{PID: 101, StartedAt: now, URLs: []string{"http://127.0.0.1:7388"}, Backend: registry.BackendHerdr, HerdrSocket: "/tmp/h.sock", Daemon: false},
		{PID: 102, StartedAt: now, URLs: []string{"http://127.0.0.1:7389"}, Backend: registry.BackendHC, HerdrSocket: "/tmp/hc.sock", Daemon: true, Log: "/tmp/hc.log"},
	}

	var jsonOut bytes.Buffer
	if err := printBridges(&jsonOut, records, true); err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, jsonOut.String())
	}
	if len(decoded) != 2 {
		t.Fatalf("len = %d, want 2", len(decoded))
	}
	if v, ok := decoded[0]["daemon"]; !ok || v != false {
		t.Errorf("record[0] daemon = %v (present=%v), want false", v, ok)
	}
	if v, ok := decoded[1]["daemon"]; !ok || v != true {
		t.Errorf("record[1] daemon = %v (present=%v), want true", v, ok)
	}

	var tableOut bytes.Buffer
	if err := printBridges(&tableOut, records, false); err != nil {
		t.Fatal(err)
	}
	table := tableOut.String()
	for _, want := range []string{"BACKEND", "MODE", "foreground", "daemon"} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}
	if strings.Contains(table, "HERDR") {
		t.Errorf("table should use BACKEND instead of HERDR:\n%s", table)
	}
}

func TestDaemonRestartArgs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rawArgs []string
		o       options
		urls    []string
		logFile string
		want    []string
	}{
		{
			name:    "auto port pinned and local herdr socket pinned",
			rawArgs: []string{"--daemon"},
			o:       options{daemon: true, autoPort: true, backend: registry.BackendHerdr, sock: "/tmp/herdr.sock"},
			urls:    []string{"http://127.0.0.1:7395"},
			logFile: "/tmp/herdrex-7388-123.log",
			want:    []string{"--daemon", "--log", "/tmp/herdrex-7388-123.log", "--port", "7395", "--herdr-socket", "/tmp/herdr.sock"},
		},
		{
			name:    "unix listen does not add port",
			rawArgs: []string{"--listen", "unix:///tmp/rex.sock", "--daemon"},
			o:       options{daemon: true, socket: "/tmp/rex.sock", backend: registry.BackendHerdr, sock: "/tmp/herdr.sock"},
			urls:    []string{"unix:///tmp/rex.sock"},
			logFile: "/tmp/unix.log",
			want:    []string{"--listen", "unix:///tmp/rex.sock", "--daemon", "--log", "/tmp/unix.log", "--herdr-socket", "/tmp/herdr.sock"},
		},
		{
			name:    "bare lan normalized before appending flags",
			rawArgs: []string{"--daemon", "--lan"},
			o:       options{daemon: true, autoPort: true, backend: registry.BackendHerdr, sock: "/tmp/h.sock"},
			urls:    []string{"http://127.0.0.1:7388"},
			logFile: "/tmp/h.log",
			want:    []string{"--daemon", "--lan=bare", "--log", "/tmp/h.log", "--port", "7388", "--herdr-socket", "/tmp/h.sock"},
		},
		{
			name:    "plugin ssh daemon without --daemon flag gets --daemon and --log",
			rawArgs: []string{"--remote", "ssh://dev@box"},
			o:       options{autoPort: true, backend: registry.BackendHerdr, sshHost: "dev@box", sock: "/tmp/fwd.sock"},
			urls:    []string{"http://127.0.0.1:17388"},
			logFile: "/Users/u/Library/Logs/herdrex/ssh-dev_box.log",
			want:    []string{"--remote", "ssh://dev@box", "--daemon", "--log", "/Users/u/Library/Logs/herdrex/ssh-dev_box.log", "--port", "17388"},
		},
		{
			name:    "tmux socket pinned unless -S or -L already given",
			rawArgs: []string{"tmux", "--daemon"},
			o:       options{daemon: true, autoPort: true, backend: registry.BackendTmux, sock: "/tmp/tmux-501/work"},
			urls:    []string{"http://127.0.0.1:7390"},
			logFile: "/tmp/tmux.log",
			want:    []string{"tmux", "--daemon", "--log", "/tmp/tmux.log", "--port", "7390", "--tmux-socket", "/tmp/tmux-501/work"},
		},
		{
			name:    "tmux -L not duplicated",
			rawArgs: []string{"tmux", "-L", "work", "--port", "7390", "--daemon", "--log", "/tmp/tmux.log"},
			o:       options{daemon: true, backend: registry.BackendTmux, sock: "/tmp/tmux-501/work"},
			urls:    []string{"http://127.0.0.1:7390"},
			logFile: "/tmp/tmux.log",
			want:    []string{"tmux", "-L", "work", "--port", "7390", "--daemon", "--log", "/tmp/tmux.log"},
		},
		{
			name:    "hc connect pins session",
			rawArgs: []string{"hc", "--connect", "--daemon"},
			o:       options{daemon: true, autoPort: true, backend: registry.BackendHC, sock: "connect:dev"},
			urls:    []string{"http://127.0.0.1:7389"},
			logFile: "/tmp/hc.log",
			want:    []string{"hc", "--connect", "--daemon", "--log", "/tmp/hc.log", "--port", "7389", "--hc-session", "dev"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := daemonRestartArgs(tc.rawArgs, tc.o, tc.urls, tc.logFile)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

type stubHost struct {
	options
	name    string
	openErr error
	lostCh  chan struct{}
	lostErr error
	onWatch func()
}

func (s *stubHost) opts() *options { return &s.options }
func (s *stubHost) info() hostInfo {
	name := s.name
	if name == "" {
		name = "herdr"
	}
	return hostInfo{name: name, title: "stub", defaultHost: name, backend: registry.BackendHerdr}
}
func (s *stubHost) addFlags(*pflag.FlagSet)          {}
func (s *stubHost) testFlags(*pflag.FlagSet)         {}
func (s *stubHost) check(*pflag.FlagSet, bool) error { return nil }
func (s *stubHost) open(_ context.Context, _ *remote, _ *undoStack) (*opened, error) {
	if s.openErr != nil {
		return nil, s.openErr
	}
	return &opened{
		handler:      http.NewServeMux(),
		setListeners: func([]backend.Listener) {},
		watch: func(context.Context) {
			if s.onWatch != nil {
				s.onWatch()
			}
		},
		label: "/tmp/stub.sock",
		lost:  s.lostCh,
		lostErr: func() error {
			return s.lostErr
		},
	}, nil
}

func shortTempSock(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "hxs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d + "/rex.sock"
}

func TestServeHostForegroundProgramStatus(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	t.Run("working on start and listen then idle on cancel", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var buf bytes.Buffer
		oldReporter := newStatusReporter
		newStatusReporter = func(title string) *programstatus.Reporter {
			return programstatus.NewReporterForWriter(&buf, title)
		}
		t.Cleanup(func() { newStatusReporter = oldReporter })

		ctx, cancel := context.WithCancel(t.Context())
		h := &stubHost{
			options: options{socket: shortTempSock(t)},
			onWatch: func() {
				go func() {
					time.Sleep(30 * time.Millisecond)
					cancel()
				}()
			},
		}
		if err := serveHost(ctx, h, nil); err != nil {
			t.Fatalf("serveHost: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "\x1b]7501;state=working:app=herdrex:title="+b64("herdrex")+":msg="+b64("starting")+"\x1b\\") {
			t.Errorf("missing starting working status in %q", out)
		}
		if !strings.Contains(out, "\x1b]7501;state=working:app=herdrex:title="+b64("herdrex")+":msg="+b64("listening on unix://"+h.socket)+"\x1b\\") {
			t.Errorf("missing listening working status in %q", out)
		}
		if !strings.HasSuffix(out, "\x1b]7501;state=idle:app=herdrex:title="+b64("herdrex")+"\x1b\\") {
			t.Errorf("expected idle suffix on cancel, got %q", out)
		}
	})

	t.Run("working then error on open failure", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var buf bytes.Buffer
		oldReporter := newStatusReporter
		newStatusReporter = func(title string) *programstatus.Reporter {
			return programstatus.NewReporterForWriter(&buf, title)
		}
		t.Cleanup(func() { newStatusReporter = oldReporter })

		h := &stubHost{
			name:    "hc",
			options: options{socket: shortTempSock(t)},
			openErr: errors.New("cannot reach hc:\nconnection refused"),
		}
		if err := serveHost(t.Context(), h, nil); err == nil {
			t.Fatal("expected error")
		}
		out := buf.String()
		wantErr := "\x1b]7501;state=error:app=herdrex:title=" + b64("herdrex hc") + ":msg=" + b64("cannot reach hc: connection refused") + "\x1b\\"
		if !strings.HasSuffix(out, wantErr) {
			t.Fatalf("got %q, want suffix %q", out, wantErr)
		}
	})

	t.Run("working then error on ssh disconnect", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var buf bytes.Buffer
		oldReporter := newStatusReporter
		newStatusReporter = func(title string) *programstatus.Reporter {
			return programstatus.NewReporterForWriter(&buf, title)
		}
		t.Cleanup(func() { newStatusReporter = oldReporter })

		lost := make(chan struct{})
		h := &stubHost{
			name:    "tmux",
			options: options{socket: shortTempSock(t)},
			lostCh:  lost,
			lostErr: errors.New("SSH connection to box ended: eof"),
			onWatch: func() {
				go func() {
					time.Sleep(30 * time.Millisecond)
					close(lost)
				}()
			},
		}
		if err := serveHost(t.Context(), h, nil); err == nil {
			t.Fatal("expected lostErr")
		}
		out := buf.String()
		wantErr := "\x1b]7501;state=error:app=herdrex:title=" + b64("herdrex tmux") + ":msg=" + b64("SSH connection to box ended: eof") + "\x1b\\"
		if !strings.HasSuffix(out, wantErr) {
			t.Fatalf("got %q, want suffix %q", out, wantErr)
		}
	})

	t.Run("daemon child does not emit osc 7501", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var buf bytes.Buffer
		oldReporter := newStatusReporter
		newStatusReporter = func(title string) *programstatus.Reporter {
			return programstatus.NewReporterForWriter(&buf, title)
		}
		t.Cleanup(func() { newStatusReporter = oldReporter })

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
		t.Setenv(daemonLogEnv, "/tmp/test-daemon.log")

		ctx, cancel := context.WithCancel(t.Context())
		h := &stubHost{
			options: options{daemon: true, socket: shortTempSock(t)},
			onWatch: func() {
				go func() {
					time.Sleep(30 * time.Millisecond)
					cancel()
				}()
			},
		}
		if err := serveHost(ctx, h, nil); err != nil {
			t.Fatalf("serveHost: %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("daemon child emitted OSC 7501: %q", buf.String())
		}
	})
}
