package hc

import (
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
