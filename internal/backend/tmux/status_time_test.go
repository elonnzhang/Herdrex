package tmux

import (
	"testing"
	"time"
)

// updated_at carries this machine's UTC offset, as native Rex writes it:
// 2026-12-20T13:32:10.214767+08:00, not the same moment in UTC with Z.
func TestStatusUpdatedAtLocalOffset(t *testing.T) {
	at := time.Date(2026, 12, 20, 5, 32, 10, 214767000, time.UTC)
	got := statusRecordOf(statusState{at: at}).UpdatedAt
	if want := at.Local().Format(time.RFC3339Nano); got != want {
		t.Fatalf("updated_at = %s; want %s", got, want)
	}
}
