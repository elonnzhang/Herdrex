package hc

import (
	"encoding/json"
	"os/user"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// updated_at carries this machine's UTC offset, as native Rex writes it:
// 2026-12-20T13:32:10.214767+08:00, not the same moment in UTC with Z.
func TestStatusUpdatedAtLocalOffset(t *testing.T) {
	ms := time.Date(2026, 12, 20, 5, 32, 10, 214000000, time.UTC).UnixMilli()
	b := New(nil, "core", "")
	rec := b.statusRecord(hcctl.Terminal{Address: "t1", Status: hcctl.Status{State: "working"}, StatusMS: &ms})
	if want := time.UnixMilli(ms).Local().Format(time.RFC3339Nano); rec == nil || rec.UpdatedAt != want {
		t.Fatalf("record = %+v; want updated_at %s", rec, want)
	}
}

// A program that exits with a status other than 0 says so in error, as
// native Rex sent {"exit_code":3,"error":"exit status 3"} for a command
// that ran exit 3.
func TestChildExitedErrorForStatus(t *testing.T) {
	for _, c := range []struct {
		code int
		want string
	}{{3, `{"exit_code":3,"error":"exit status 3"}`}, {0, `{"exit_code":0}`}} {
		raw, _ := json.Marshal(childExited(hcctl.Terminal{ExitCode: &c.code}))
		if string(raw) != c.want {
			t.Errorf("child_exited = %s; want %s", raw, c.want)
		}
	}
}

// A local terminal's foreground names its user, as native Rex's
// process_changed does ("user":"elon" next to "user_id":501); a remote
// one leaves it out.
func TestForegroundNamesLocalUser(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	b := New(nil, "core", "")
	fg, _ := b.foreground(hcctl.Terminal{Address: "t1", Foreground: &hcctl.Foreground{PID: 42, Name: "zsh"}})
	if fg == nil || fg.User == nil || *fg.User != u.Username {
		t.Fatalf("foreground = %+v; want user %s", fg, u.Username)
	}
	if fg, _ := b.foreground(hcctl.Terminal{Address: "gpu/t1", Host: "gpu", Foreground: &hcctl.Foreground{PID: 42, Name: "zsh"}}); fg.User != nil {
		t.Fatalf("remote foreground user = %s; want none", *fg.User)
	}
}

// A local terminal's foreground names its executable and its ancestors up
// to the terminal's own process, as native Rex sent btop's path,
// invoked_path and ancestors; a remote one has neither.
func TestForegroundPathAndAncestors(t *testing.T) {
	b := New(nil, "core", "")
	b.Procs.Describe = func(pid int) (util.ProcessInfo, error) {
		switch pid {
		case 100:
			return util.ProcessInfo{PPID: 1, UID: 501, Name: "zsh", Path: "/bin/zsh", InvokedPath: "/bin/zsh"}, nil
		case 101:
			return util.ProcessInfo{PPID: 100, UID: 501, Name: "btop", Path: "/opt/homebrew/Cellar/btop/1.4.8/bin/btop", InvokedPath: "/opt/homebrew/bin/btop"}, nil
		}
		return util.ProcessInfo{}, util.ErrNoForeground
	}
	term := hcctl.Terminal{Address: "t1", PID: 100, Foreground: &hcctl.Foreground{PID: 101, Name: "btop"}}
	fg, anc := b.foreground(term)
	if backend.Val(fg.Path) != "/opt/homebrew/Cellar/btop/1.4.8/bin/btop" || backend.Val(fg.InvokedPath) != "/opt/homebrew/bin/btop" {
		t.Fatalf("foreground = %+v", fg)
	}
	if len(anc) != 1 || anc[0].PID != 100 || anc[0].Name != "zsh" {
		t.Fatalf("ancestors = %+v", anc)
	}
	term.Address, term.Host = "gpu/t1", "gpu"
	if fg, anc := b.foreground(term); fg.Path != nil || anc != nil {
		t.Fatalf("remote foreground = %+v, ancestors %+v", fg, anc)
	}
}
