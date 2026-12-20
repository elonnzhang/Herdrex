package herdr

import (
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// updated_at carries this machine's UTC offset, as native Rex writes it:
// 2026-12-20T13:32:10.214767+08:00, not the same moment in UTC with Z.
func TestStatusUpdatedAtLocalOffset(t *testing.T) {
	b := New("")
	rec := b.statusRecord(jsonapi.Pane{ID: "w1:p1", AgentStatus: "working"})
	at, err := time.Parse(time.RFC3339Nano, rec.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if want := at.Local().Format(time.RFC3339Nano); rec.UpdatedAt != want {
		t.Fatalf("updated_at = %s; want %s", rec.UpdatedAt, want)
	}
}
