package programstatus

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestEncodeStatesAndFields(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	for _, tc := range []struct {
		name string
		rep  Report
		want string
	}{
		{
			name: "working with title and msg",
			rep:  Report{State: StateWorking, App: AppName, Title: "herdrex", Message: "listening on http://127.0.0.1:7388"},
			want: "\x1b]7501;state=working:app=herdrex:title=" + b64("herdrex") + ":msg=" + b64("listening on http://127.0.0.1:7388") + "\x1b\\",
		},
		{
			name: "idle with utf8 title",
			rep:  Report{State: StateIdle, App: AppName, Title: "herdrex 中文"},
			want: "\x1b]7501;state=idle:app=herdrex:title=" + b64("herdrex 中文") + "\x1b\\",
		},
		{
			name: "done",
			rep:  Report{State: StateDone, App: AppName, Title: "herdrex update"},
			want: "\x1b]7501;state=done:app=herdrex:title=" + b64("herdrex update") + "\x1b\\",
		},
		{
			name: "blocked with kind",
			rep:  Report{State: StateBlocked, Kind: KindPermission, App: AppName, Title: "herdrex", Message: "approve"},
			want: "\x1b]7501;state=blocked:kind=permission:app=herdrex:title=" + b64("herdrex") + ":msg=" + b64("approve") + "\x1b\\",
		},
		{
			name: "error",
			rep:  Report{State: StateError, App: AppName, Title: "herdrex", Message: "connection refused"},
			want: "\x1b]7501;state=error:app=herdrex:title=" + b64("herdrex") + ":msg=" + b64("connection refused") + "\x1b\\",
		},
		{
			name: "clear with app",
			rep:  Report{State: StateClear, App: AppName},
			want: "\x1b]7501;state=clear:app=herdrex\x1b\\",
		},
		{
			name: "clear without app",
			rep:  Report{State: StateClear},
			want: "\x1b]7501;state=clear\x1b\\",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Encode(tc.rep)
			if err != nil {
				t.Fatalf("Encode(%+v) error: %v", tc.rep, err)
			}
			if got != tc.want {
				t.Fatalf("Encode(%+v) = %q, want %q", tc.rep, got, tc.want)
			}
		})
	}
}

func TestEncodeValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		rep  Report
	}{
		{"invalid state", Report{State: "running"}},
		{"kind on working", Report{State: StateWorking, Kind: KindAuth}},
		{"invalid kind", Report{State: StateBlocked, Kind: "unknown"}},
		{"clear with title", Report{State: StateClear, Title: "x"}},
		{"clear with msg", Report{State: StateClear, Message: "x"}},
		{"app too long", Report{State: StateWorking, App: strings.Repeat("a", MaxAppBytes+1)}},
		{"app invalid char", Report{State: StateWorking, App: "herd rex"}},
		{"title too long", Report{State: StateWorking, Title: strings.Repeat("a", MaxTitleBytes+1)}},
		{"title control char", Report{State: StateWorking, Title: "a\nb"}},
		{"title invalid utf8", Report{State: StateWorking, Title: string([]byte{0xff})}},
		{"msg too long", Report{State: StateWorking, Message: strings.Repeat("a", MaxMessageBytes+1)}},
		{"msg control char", Report{State: StateWorking, Message: "line1\nline2"}},
		{"msg invalid utf8", Report{State: StateWorking, Message: string([]byte{0xfe})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := Encode(tc.rep); err == nil {
				t.Fatalf("Encode(%+v) succeeded with %q, want error", tc.rep, got)
			}
		})
	}
}

func TestReporterLifecycleAndDeduplication(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	t.Run("deduplicates and clears on clean exit", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewReporterForWriter(&buf, "herdrex")
		r.Report(StateWorking, "starting")
		r.Report(StateWorking, "starting") // deduplicated
		r.Report(StateWorking, "listening on http://127.0.0.1:7388")
		r.Finish(nil, false)
		r.Clear() // already inactive

		want := "\x1b]7501;state=working:app=herdrex:title=" + b64("herdrex") + ":msg=" + b64("starting") + "\x1b\\" +
			"\x1b]7501;state=working:app=herdrex:title=" + b64("herdrex") + ":msg=" + b64("listening on http://127.0.0.1:7388") + "\x1b\\" +
			"\x1b]7501;state=clear:app=herdrex\x1b\\"
		if buf.String() != want {
			t.Fatalf("got:\n%q\nwant:\n%q", buf.String(), want)
		}
	})

	t.Run("emits idle on interrupt with context.Canceled", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewReporterForWriter(&buf, "herdrex hc")
		r.Report(StateWorking, "starting")
		r.Finish(context.Canceled, true)

		want := "\x1b]7501;state=working:app=herdrex:title=" + b64("herdrex hc") + ":msg=" + b64("starting") + "\x1b\\" +
			"\x1b]7501;state=idle:app=herdrex:title=" + b64("herdrex hc") + "\x1b\\"
		if buf.String() != want {
			t.Fatalf("got:\n%q\nwant:\n%q", buf.String(), want)
		}
	})

	t.Run("sanitizes multiline and long errors on error exit", func(t *testing.T) {
		var buf bytes.Buffer
		r := NewReporterForWriter(&buf, "herdrex tmux")
		r.Report(StateWorking, "starting")
		r.Finish(errors.New("ssh failed:\n\tpermission denied\r\n"+strings.Repeat("中", 1000)), false)

		out := buf.String()
		if !strings.Contains(out, "\x1b]7501;state=error:app=herdrex:title="+b64("herdrex tmux")+":msg=") {
			t.Fatalf("missing error sequence in %q", out)
		}
		if strings.Contains(out, "\n") {
			t.Fatalf("sequence must not contain raw newline: %q", out)
		}
	})

	t.Run("nil and disabled reporter are no-ops", func(t *testing.T) {
		var nilReporter *Reporter
		nilReporter.SetTitle("x")
		nilReporter.Report(StateWorking, "x")
		nilReporter.Clear()
		nilReporter.Finish(errors.New("boom"), false)

		disabled := NewReporterForWriter(nil, "x")
		disabled.Report(StateWorking, "x")
		disabled.Finish(nil, true)
	})
}

func TestIsTTYNonTerminalFiles(t *testing.T) {
	if isTTY(nil) {
		t.Fatal("nil file reported as TTY")
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	if isTTY(devNull) {
		t.Fatal("/dev/null reported as TTY")
	}
	f, err := os.CreateTemp(t.TempDir(), "not-tty-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTTY(f) {
		t.Fatal("regular file reported as TTY")
	}
	t.Setenv("TERM", "dumb")
	if r := NewReporter("herdrex"); r.enabled {
		t.Fatal("TERM=dumb reporter should be disabled")
	}
}

func TestReporterConcurrent(t *testing.T) {
	var buf bytes.Buffer
	r := NewReporterForWriter(&buf, "herdrex")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if i%2 == 0 {
				r.SetTitle("herdrex")
				r.Report(StateWorking, "running")
			} else {
				r.Report(StateWorking, "listening")
			}
		})
	}
	wg.Wait()
	r.Finish(nil, false)
	if !strings.HasSuffix(buf.String(), "\x1b]7501;state=clear:app=herdrex\x1b\\") {
		t.Fatalf("expected clear suffix, got %q", buf.String())
	}
}

func TestReporterSetApp(t *testing.T) {
	var buf bytes.Buffer
	r := NewReporterForWriter(&buf, "task")
	r.SetApp("my-cli")
	r.SetApp("bad app!") // ignored
	r.Report(StateWorking, "running")
	if !strings.Contains(buf.String(), ":app=my-cli:") {
		t.Fatalf("expected custom app in output, got %q", buf.String())
	}
	r.Clear()
	if !strings.HasSuffix(buf.String(), "\x1b]7501;state=clear:app=my-cli\x1b\\") {
		t.Fatalf("expected custom app clear suffix, got %q", buf.String())
	}
}
