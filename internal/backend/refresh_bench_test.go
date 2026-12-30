package backend

import (
	"fmt"
	"slices"
	"testing"
)

// Alternate two separately built models, with either no change or one move.
func BenchmarkSessionRefresh(b *testing.B) {
	for _, n := range []int{8, 128, 1024} {
		for _, move := range []bool{false, true} {
			for _, name := range []string{"Order", "Apply"} {
				b.Run(fmt.Sprintf("%s/%d/move=%t", name, n, move), func(b *testing.B) {
					var models [2]*Model
					for j := range models {
						sessions := make([]ModelSession, n)
						for i := range sessions {
							id := fmt.Sprintf("session:00000000-0000-0000-0000-%012d", i)
							w := window("window:"+id, ModelBlock{ID: "block:" + id})
							sessions[i] = ModelSession{ID: id, Label: "shell", ActiveWindow: w.ID(), Windows: []ModelWindow{w}}
						}
						if j == 1 && move {
							sessions = slices.Insert(sessions[1:], n-1, sessions[0])
						}
						models[j] = NewModel(sessions)
					}
					tr := NewTracker(func(string) string { return "" }, TrackerOptions{})
					tr.Apply(models[0], noExit)
					b.ReportAllocs()
					want := 0
					if move {
						want = 1
					}
					j := 0
					for b.Loop() {
						j ^= 1
						var events Events
						if name == "Order" {
							sessionMoves(&events, models[1-j], models[j])
						} else {
							events = tr.Apply(models[j], noExit)
						}
						if len(events) != want {
							b.Fatalf("got %d events", len(events))
						}
					}
				})
			}
		}
	}
}
