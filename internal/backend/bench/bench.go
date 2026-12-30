// Package bench measures the same Rex operations against the backends' test servers.
package bench

import (
	"net/http/httptest"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Session measures a single-session read and revision change without transport.
func Session(b *testing.B, h backend.Backend, sid, want string, bump func() int64) {
	p := &backend.SessionViewParams{SessionID: sid}
	b.Run("View", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, err := h.SessionView(b.Context(), nil, p)
			if err != nil || backend.Val(v.Label) != want || len(v.Windows) != 1 || v.Windows[0].FocusedBlockID == nil {
				b.Fatalf("view = %+v, %v", v, err)
			}
		}
	})
	b.Run("Bump", func(b *testing.B) {
		v, err := h.SessionView(b.Context(), nil, p)
		if err != nil {
			b.Fatal(err)
		}
		previous := v.Revision
		b.ReportAllocs()
		for b.Loop() {
			rev := bump()
			if rev <= previous {
				b.Fatalf("revision did not advance: %d -> %d", previous, rev)
			}
			previous = rev
		}
	})
}

// TerminalSize measures a full WebSocket round trip with just a block ID.
// The server must find the session and check the block is still in its view.
func TerminalSize(b *testing.B, srv *server.Server, block string, cols, rows int64) {
	b.Run("SizeByBlockRPC", func(b *testing.B) {
		ts := httptest.NewServer(srv)
		defer ts.Close()
		conn, err := client.Dial(b.Context(), ts.URL, nil)
		if err != nil {
			b.Fatal(err)
		}
		defer conn.Close()
		p := backend.P{"block_id": block}
		b.ReportAllocs()
		for b.Loop() {
			var size backend.TerminalSizeResult
			err := conn.Call(b.Context(), "com.superlogical.terminal.size", p, &size)
			if err != nil || size.Columns != cols || size.Rows != rows {
				b.Fatalf("size = %+v, %v", size, err)
			}
		}
	})
}
