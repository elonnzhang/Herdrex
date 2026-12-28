package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
)

// viewerHost has block:v, a viewer, and block:t, a terminal, and records
// which of its methods each call reached.
type viewerHost struct {
	Unsupported
	mu      sync.Mutex
	reached []string
}

func (h *viewerHost) note(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reached = append(h.reached, s)
}

func (h *viewerHost) reachedNow() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reached)
}

func (h *viewerHost) BlockCreator(_ context.Context, _ *Client, t api.BlockTarget) (string, error) {
	switch t.BlockID {
	case "block:v":
		return rex.ViewerCreator, nil
	case "block:t":
		return rex.TerminalCreator, nil
	}
	return "", rex.NewError(rex.CodeNotFound, "block not found", 404)
}

func (h *viewerHost) ViewerOpen(_ context.Context, _ *Client, t api.BlockTarget, p *api.ViewerOpenParams) (*api.ViewerOpenResult, error) {
	h.note("ViewerOpen " + t.BlockID + " " + api.Val(p.Items[0].Path))
	return &api.ViewerOpenResult{}, nil
}

func (h *viewerHost) ViewerFilter(_ context.Context, _ *Client, t api.BlockTarget, p *api.ViewerFilterParams) error {
	h.note("ViewerFilter " + t.BlockID + " " + p.Text)
	return nil
}

func (h *viewerHost) ViewerShowView(_ context.Context, _ *Client, t api.BlockTarget, p *api.ViewerShowViewParams) error {
	h.note("ViewerShowView " + t.BlockID + " " + p.View)
	return nil
}

func (h *viewerHost) TerminalTitle(_ context.Context, _ *Client, t api.BlockTarget) (*api.TerminalTitleResult, error) {
	h.note("TerminalTitle " + t.BlockID)
	return &api.TerminalTitleResult{Title: "x"}, nil
}

func (h *viewerHost) TerminalPorts(_ context.Context, _ *Client, t api.BlockTarget) (*api.TerminalPortsResult, error) {
	h.note("TerminalPorts " + t.BlockID)
	return &api.TerminalPortsResult{}, nil
}

func serveViewerHost(t *testing.T) (*viewerHost, *client.Conn) {
	t.Helper()
	h := &viewerHost{}
	srv, err := NewWithBackend(h)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return h, conn
}

// block.method sends a call to the methods of the block's own creator, as
// native Rex does: a viewer answers open and the terminal methods it shares,
// such as title, and refuses the terminal's own, such as ports, with
// method_not_found. A terminal has no open. The method may carry its
// creator's prefix, and the full name works as a top-level call too.
func TestBlockMethodRoutesByCreator(t *testing.T) {
	open := map[string]any{"items": []map[string]any{{"kind": "file", "path": "/f"}}}
	for _, test := range []struct {
		name    string
		method  string
		block   string
		args    any
		code    string
		reached string
	}{
		{"viewer open", "open", "block:v", open, "", "ViewerOpen block:v /f"},
		{"viewer open with prefix", "com.superlogical.viewer.open", "block:v", open, "", "ViewerOpen block:v /f"},
		{"viewer shares title", "title", "block:v", nil, "", "TerminalTitle block:v"},
		{"viewer has no ports", "ports", "block:v", nil, rex.CodeMethodNotFound, ""},
		{"viewer refuses the terminal prefix", "com.superlogical.terminal.title", "block:v", nil, rex.CodeMethodNotFound, ""},
		{"terminal has no open", "open", "block:t", open, rex.CodeMethodNotFound, ""},
		{"terminal ports", "ports", "block:t", nil, "", "TerminalPorts block:t"},
		{"unknown block", "title", "block:gone", nil, rex.CodeNotFound, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, conn := serveViewerHost(t)
			req := map[string]any{"session_id": "session:1", "block_id": test.block, "method": test.method}
			if test.args != nil {
				req["args"] = test.args
			}
			err := conn.Call(t.Context(), "block.method", req, nil)
			if test.code == "" && err != nil || test.code != "" && !rex.IsErrorCode(err, test.code) {
				t.Fatalf("err = %v, want code %q", err, test.code)
			}
			var want []string
			if test.reached != "" {
				want = []string{test.reached}
			}
			if len(h.reached) != len(want) || len(want) == 1 && h.reached[0] != want[0] {
				t.Errorf("reached %q, want %q", h.reached, want)
			}
		})
	}

	h, conn := serveViewerHost(t)
	full := map[string]any{"session_id": "session:1", "block_id": "block:v", "args": open}
	if err := conn.Call(t.Context(), "com.superlogical.viewer.open", full, nil); err != nil {
		t.Fatalf("com.superlogical.viewer.open: %v", err)
	}
	if len(h.reached) != 1 || h.reached[0] != "ViewerOpen block:v /f" {
		t.Errorf("top-level open reached %q", h.reached)
	}
}

// A Backend that does not name its blocks' creators serves terminals only,
// as before.
func TestBlockMethodWithoutCreatorsIsTerminal(t *testing.T) {
	srv, err := NewWithBackend(&miniHost{})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	err = conn.Call(t.Context(), "block.method", map[string]any{
		"session_id": "session:1", "block_id": "block:1", "method": "open",
		"args": map[string]any{"items": []map[string]any{{"kind": "file", "path": "/f"}}},
	}, nil)
	if !rex.IsErrorCode(err, rex.CodeMethodNotFound) {
		t.Fatalf("open on a terminal: %v, want method_not_found", err)
	}
	err = conn.Call(t.Context(), "com.superlogical.viewer.title", map[string]any{
		"session_id": "session:1", "block_id": "block:1",
	}, nil)
	if !rex.IsErrorCode(err, rex.CodeMethodNotFound) {
		t.Fatalf("com.superlogical.viewer.title without creators: %v, want method_not_found", err)
	}
}

// Rex 1.1.0-preview.4 validates a viewer action's input against its schema
// before checking state: a missing required property is reported as
// validating input: validating root: required: missing properties: [...],
// through block.method and a top-level name alike. Other methods keep their
// own required-field error.
func TestViewerRequiredArgsMatchPreview4(t *testing.T) {
	filterMissing := `validating input: validating root: required: missing properties: ["text"]`
	viewMissing := `validating input: validating root: required: missing properties: ["view"]`
	for _, test := range []struct {
		name    string
		method  string
		block   string
		args    map[string]any
		top     bool // call the full method name instead of block.method
		code    string
		message string
		reached string
	}{
		{"block.method filter missing text", "filter", "block:v", map[string]any{}, false,
			rex.CodeBadRequest, filterMissing, ""},
		{"block.method filter no args", "filter", "block:v", nil, false,
			rex.CodeBadRequest, filterMissing, ""},
		{"block.method show_view missing view", "show_view", "block:v", map[string]any{}, false,
			rex.CodeBadRequest, viewMissing, ""},
		{"block.method show_view no args", "show_view", "block:v", nil, false,
			rex.CodeBadRequest, viewMissing, ""},
		{"top-level filter missing text", "com.superlogical.viewer.filter", "block:v", map[string]any{}, true,
			rex.CodeBadRequest, filterMissing, ""},
		{"top-level show_view missing view", "com.superlogical.viewer.show_view", "block:v", map[string]any{}, true,
			rex.CodeBadRequest, viewMissing, ""},
		{"block.method filter", "filter", "block:v", map[string]any{"text": "alp"}, false,
			"", "", "ViewerFilter block:v alp"},
		{"block.method show_view", "show_view", "block:v", map[string]any{"view": "hex"}, false,
			"", "", "ViewerShowView block:v hex"},
		{"top-level filter", "com.superlogical.viewer.filter", "block:v", map[string]any{"text": "alp"}, true,
			"", "", "ViewerFilter block:v alp"},
		{"top-level show_view", "com.superlogical.viewer.show_view", "block:v", map[string]any{"view": "hex"}, true,
			"", "", "ViewerShowView block:v hex"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, conn := serveViewerHost(t)
			var err error
			if test.top {
				payload := map[string]any{"session_id": "session:1", "block_id": test.block}
				for k, v := range test.args {
					payload[k] = v
				}
				err = conn.Call(t.Context(), test.method, payload, nil)
			} else {
				req := map[string]any{"session_id": "session:1", "block_id": test.block, "method": test.method}
				if test.args != nil {
					req["args"] = test.args
				}
				err = conn.Call(t.Context(), "block.method", req, nil)
			}
			if test.code == "" {
				if err != nil {
					t.Fatalf("err = %v, want success", err)
				}
			} else {
				var re *rex.Error
				if !errors.As(err, &re) || re.Code != test.code || re.Message != test.message {
					t.Fatalf("err = %v, want %s %q", err, test.code, test.message)
				}
			}
			var want []string
			if test.reached != "" {
				want = []string{test.reached}
			}
			if got := h.reachedNow(); !slices.Equal(got, want) {
				t.Errorf("reached %q, want %q", got, want)
			}
		})
	}
}

// The terminal methods a viewer block shares are served on it through
// block.method, as session.describe_block lists them, not as top-level
// com.superlogical.viewer.* names: the schema gives them only the terminal's
// invoke name, com.superlogical.terminal.*. Terminal top-level names keep
// working for terminals.
func TestViewerSharedTerminalMethodsNotTopLevel(t *testing.T) {
	h, conn := serveViewerHost(t)
	if err := conn.Call(t.Context(), "com.superlogical.terminal.title", map[string]any{
		"session_id": "session:1", "block_id": "block:t",
	}, nil); err != nil {
		t.Fatalf("com.superlogical.terminal.title on a terminal: %v", err)
	}
	err := conn.Call(t.Context(), "com.superlogical.viewer.title", map[string]any{
		"session_id": "session:1", "block_id": "block:v",
	}, nil)
	var re *rex.Error
	if !errors.As(err, &re) || re.Code != rex.CodeMethodNotFound || re.Message != "unknown method com.superlogical.viewer.title" {
		t.Fatalf("com.superlogical.viewer.title = %v, want method_not_found: unknown method", err)
	}
	if err := conn.Call(t.Context(), "block.method", map[string]any{
		"session_id": "session:1", "block_id": "block:v", "method": "title",
	}, nil); err != nil {
		t.Fatalf("block.method title on a viewer: %v", err)
	}
	want := []string{"TerminalTitle block:t", "TerminalTitle block:v"}
	if got := h.reachedNow(); !slices.Equal(got, want) {
		t.Errorf("reached %q, want %q", got, want)
	}
}
