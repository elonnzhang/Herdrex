package herdr

import (
	"bytes"
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Every resize call is followed by a full frame from Herdr: the PTY resize
// brings one when the size changes, and a same-size Resize otherwise.
func TestResizeRepaints(t *testing.T) {
	conn, sent := recordingTerminal(t)
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	// A real pane, since resize without session_id looks the block up.
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	const pane = "w1:p1"
	block := b.IDs.Rex("block", pane)
	sid := b.IDs.Rex("session", "w1")
	h := &hub{
		b: b, pane: pane, conn: conn, control: true, done: make(chan struct{}),
		subs: map[*sub]struct{}{}, size: term.Size{Cols: 80, Rows: 24, CellWidthPx: 8, CellHeightPx: 16},
	}
	b.hubs[pane] = h
	a, other := &rexsvr.Client{ID: "client:a"}, &rexsvr.Client{ID: "client:b"}
	resize := func(c *rexsvr.Client, cols, rows float64) []byte {
		t.Helper()
		cell := int64(8)
		if err := b.TerminalResize(context.Background(), c, backend.BlockTarget{BlockID: block},
			&backend.TerminalResizeParams{Columns: int64(cols), Rows: int64(rows), CellWidthPx: &cell, CellHeightPx: backend.Ptr(int64(16))}); err != nil {
			t.Fatal(err)
		}
		conn.Detach() // marks the end of what the call sent
		var got []byte
		for {
			select {
			case m := <-sent:
				if bytes.Equal(m, []byte{4}) {
					return got
				}
				got = append(got, m...)
			case <-time.After(2 * time.Second):
				t.Fatalf("sent %v, then nothing", got)
			}
		}
	}
	for _, tc := range []struct {
		name       string
		c          *rexsvr.Client
		cols, rows float64
		want       []byte // Resize: cols, rows, cell width and height, pixel mouse
	}{
		{"same size", a, 80, 24, []byte{3, 80, 24, 8, 16, 0}},
		{"new size", a, 100, 30, []byte{3, 100, 30, 8, 16, 0}},
		{"not the owner", other, 120, 40, []byte{3, 100, 30, 8, 16, 0}},
	} {
		if tc.name == "not the owner" {
			b.ClaimCreated(a, sid, block)
		}
		if got := resize(tc.c, tc.cols, tc.rows); !bytes.Equal(got, tc.want) {
			t.Errorf("%s: sent %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Through Common, an owned block takes its owner's size and ignores the
// sizes other clients ask for.
func TestOwnerSizeThroughCommon(t *testing.T) {
	conn, _ := recordingTerminal(t)
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.hubs["w1:p1"] = &hub{
		b: b, pane: "w1:p1", conn: conn, control: true, done: make(chan struct{}),
		subs: map[*sub]struct{}{}, size: term.Size{Cols: 80, Rows: 24, CellWidthPx: 8, CellHeightPx: 16},
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	owner, other := dialSecondClient(t, srv), dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	block := b.IDs.Rex("block", "w1:p1")
	for _, c := range []*client.Conn{owner, other} {
		call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)
	}
	call(t, owner, "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{block}}, nil)
	size := func() (cols, rows int, by string) {
		t.Helper()
		var r struct {
			Columns int    `json:"columns"`
			Rows    int    `json:"rows"`
			Owner   string `json:"owner"`
		}
		call(t, other, rex.TerminalCreator+".size", map[string]any{"session_id": sid, "block_id": block}, &r)
		return r.Columns, r.Rows, r.Owner
	}
	resize := func(c *client.Conn, cols, rows int) {
		t.Helper()
		call(t, c, rex.TerminalCreator+".resize", map[string]any{
			"session_id": sid, "block_id": block, "columns": cols, "rows": rows,
		}, nil)
	}

	resize(other, 120, 40)
	if cols, rows, by := size(); cols != 80 || rows != 24 || by != owner.Welcome.Client.ID {
		t.Fatalf("after the other client's resize: %dx%d owned by %q, want 80x24 owned by %q", cols, rows, by, owner.Welcome.Client.ID)
	}
	resize(owner, 100, 30)
	if cols, rows, _ := size(); cols != 100 || rows != 30 {
		t.Fatalf("after the owner's resize: %dx%d, want 100x30", cols, rows)
	}
}
