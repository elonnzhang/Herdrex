package hc

import (
	"encoding/json"
	"testing"
	"time"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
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
