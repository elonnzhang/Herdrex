package herdr

import (
	"fmt"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/backend/bench"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
)

// Use the last workspace so an accidental scan of all sessions shows up.
// Refresh includes a full session.snapshot RPC and the fake's JSON encoding.
func BenchmarkWatched(b *testing.B) {
	for _, n := range []int{8, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			f := newFakeHerdr(b)
			f.edit(func(s *fakeState) {
				for i := range n {
					w := fmt.Sprintf("w%d", i)
					s.addWorkspace(w, w)
					s.addTab(w, w+":t1", w+":p1")
				}
			})
			h := registered(f.api)
			ctx := b.Context()
			if err := h.Refresh(ctx); err != nil {
				b.Fatal(err)
			}
			h.watching.Store(true)
			ws := fmt.Sprintf("w%d", n-1)
			sid, block := h.IDs.Rex("session", ws), h.IDs.Rex("block", ws+":p1")
			b.Run("Sessions", func(b *testing.B) {
				for b.Loop() {
					r, err := h.SessionList(ctx, nil)
					if err != nil || len(r.Sessions) != n || r.Sessions[n-1].Label != ws {
						b.Fatalf("list: %v", err)
					}
				}
			})
			b.Run("Blocks", func(b *testing.B) {
				p := &backend.SessionListBlocksParams{SessionID: sid}
				for b.Loop() {
					r, err := h.SessionListBlocks(ctx, nil, p)
					if err != nil || len(r.Blocks) != 1 || backend.Val(r.Blocks[0].BlockID) != block {
						b.Fatalf("blocks: %v", err)
					}
				}
			})
			b.Run("Focus", func(b *testing.B) {
				for b.Loop() {
					at, err := h.FocusPlace(ctx, sid)
					if err != nil || at.BlockID != block {
						b.Fatalf("focus: %v, %v", at, err)
					}
				}
			})
			b.Run("Refresh", func(b *testing.B) {
				for b.Loop() {
					if err := h.Refresh(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("Rename", func(b *testing.B) {
				label := ws
				for b.Loop() {
					if label == ws {
						label = "renamed"
					} else {
						label = ws
					}
					f.edit(func(s *fakeState) { s.snap.Workspaces[n-1].Label = label })
					if err := h.Refresh(ctx); err != nil || h.reusable.Sessions[n-1].Label != label {
						b.Fatalf("rename: %v", err)
					}
				}
			})
			b.Run("Detached", func(b *testing.B) {
				bench.TerminalSize(b, h.Srv, block, 80, 24)
			})
			// A controlling terminal has its own PTY size, independent
			// of the 80x24 rectangle reported by session.snapshot.
			h.hubs[ws+":p1"] = &hub{control: true, size: term.Size{Cols: 120, Rows: 30}}
			b.Run("AttachedSize", func(b *testing.B) {
				target := backend.BlockTarget{SessionID: sid, BlockID: block}
				for b.Loop() {
					size, err := h.BlockSize(ctx, target)
					if err != nil || size.Cols != 120 || size.Rows != 30 {
						b.Fatalf("attached size: %v, %v", size, err)
					}
				}
			})
			bench.TerminalSize(b, h.Srv, block, 120, 30)
		})
	}
}

// A size query by block ID must check the live layout even for an
// attached terminal. Its session may contain many unrelated tabs.
func BenchmarkSizeByTabCount(b *testing.B) {
	for _, n := range []int{1, 32, 512, 1024} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			f := newFakeHerdr(b)
			f.edit(func(s *fakeState) {
				s.addWorkspace("w", "one")
				for i := range n {
					s.addTab("w", fmt.Sprintf("t%d", i), fmt.Sprintf("p%d", i))
				}
			})
			h := registered(f.api)
			if err := h.Refresh(b.Context()); err != nil {
				b.Fatal(err)
			}
			h.watching.Store(true)
			pane := fmt.Sprintf("p%d", n-1)
			h.hubs[pane] = &hub{control: true, size: term.Size{Cols: 120, Rows: 30}}
			bench.TerminalSize(b, h.Srv, h.IDs.Rex("block", pane), 120, 30)
		})
	}
}

// Measure a reconnect over WebSocket before Watch has subscribed.
func BenchmarkBootstrap(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			f := newFakeHerdr(b)
			h := registered(f.api)
			ids := make([]string, n)
			f.edit(func(s *fakeState) {
				for i := range n {
					w := fmt.Sprintf("w%d", i)
					s.addWorkspace(w, w)
					s.addTab(w, w+":t1", w+":p1")
					ids[i] = h.IDs.Rex("session", w)
				}
			})
			if err := h.Refresh(b.Context()); err != nil {
				b.Fatal(err)
			}
			conn, _ := rexTestClient(b, h)
			p := backend.SessionBootstrapParams{EventScope: "session", AttachSessionIDs: ids}
			b.ReportAllocs()
			for b.Loop() {
				var r backend.SessionBootstrapResult
				if err := conn.Call(b.Context(), "session.bootstrap", p, &r); err != nil || len(r.AttachedSessions) != n {
					b.Fatalf("restored %d sessions, want %d: %v", len(r.AttachedSessions), n, err)
				}
			}
		})
	}
}
