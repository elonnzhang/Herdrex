package common

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// recordWrites keeps every terminal.write it gets, one entry per call.
type recordWrites struct {
	Common
	mu     sync.Mutex
	writes []string
}

func (r *recordWrites) TerminalWrite(_ context.Context, _ *server.Client, _ api.BlockTarget, p *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, p.Data)
	return &api.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (r *recordWrites) took() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.writes)
}

func serveRecordWrites(t *testing.T) (*recordWrites, *client.Conn) {
	t.Helper()
	r := &recordWrites{}
	srv := server.New()
	if err := Register(srv, r); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return r, conn
}

func input(t *testing.T, conn *client.Conn, parts ...map[string]any) (*api.TerminalInputResult, error) {
	t.Helper()
	var out api.TerminalInputResult
	err := conn.Call(t.Context(), "block.method", map[string]any{
		"session_id": "s1", "block_id": "b1", "method": "input", "args": map[string]any{"parts": parts},
	}, &out)
	return &out, err
}

// terminal.input sends text as given, keys as their bytes, and each paste as
// a bracketed paste of its own, which every backend's terminal.write turns
// into the paste the program asked for. Text and keys next to each other go
// in one write.
func TestTerminalInputEncodesParts(t *testing.T) {
	for _, test := range []struct {
		name   string
		parts  []map[string]any
		writes []string
		bytes  int64
	}{
		{
			"paste then enter, as rex send --submit sends it",
			[]map[string]any{{"paste": "make test"}, {"key": "enter"}},
			[]string{"\x1b[200~make test\x1b[201~", "\r"},
			6 + 9 + 6 + 1,
		},
		{
			"text, a key and text in one write",
			[]map[string]any{{"text": "echo hi"}, {"key": "ctrl+c"}, {"text": "ls"}, {"key": "enter"}},
			[]string{"echo hi\x03ls\r"},
			7 + 1 + 2 + 1,
		},
		{
			"text kept exactly, escapes and all",
			[]map[string]any{{"text": "\x1b[A"}},
			[]string{"\x1b[A"},
			3,
		},
		{
			"a paste loses the escapes that could end it early",
			[]map[string]any{{"paste": "a\x1b[201~b"}},
			[]string{"\x1b[200~a[201~b\x1b[201~"},
			6 + 7 + 6,
		},
		{
			"no parts",
			nil,
			nil,
			0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, conn := serveRecordWrites(t)
			out, err := input(t, conn, test.parts...)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.took(); !slices.Equal(got, test.writes) {
				t.Errorf("writes = %q, want %q", got, test.writes)
			}
			if out.BytesWritten != test.bytes {
				t.Errorf("bytes_written = %d, want %d", out.BytesWritten, test.bytes)
			}
		})
	}
}

// A part that is not exactly one of text, paste or key, or names a key
// with no encoding, fails the call before anything is sent.
func TestTerminalInputRejectsBadPartsAndSendsNothing(t *testing.T) {
	for name, bad := range map[string]map[string]any{
		"two kinds":   {"text": "a", "key": "enter"},
		"no kind":     {},
		"unknown key": {"key": "nosuchkey"},
		"empty key":   {"key": ""},
	} {
		t.Run(name, func(t *testing.T) {
			r, conn := serveRecordWrites(t)
			_, err := input(t, conn, map[string]any{"text": "first"}, bad)
			if codeOf(err) != rex.CodeBadRequest {
				t.Fatalf("err = %v, want bad_request", err)
			}
			if got := r.took(); len(got) != 0 {
				t.Errorf("sent %q before failing", got)
			}
		})
	}
}
