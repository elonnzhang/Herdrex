package common

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// creatorSession is oneSession whose block b2 is a viewer: block actions of
// the terminal run on b1 and those of the viewer on b2.
type creatorSession struct {
	oneSession
	viewerCalls []string
	cleared     []string
}

func (o *creatorSession) BlockCreator(_ context.Context, _ *server.Client, t api.BlockTarget) (string, error) {
	if t.BlockID == "b2" {
		return rex.ViewerCreator, nil
	}
	return rex.TerminalCreator, nil
}

func (o *creatorSession) ViewerScrollDown(_ context.Context, _ *server.Client, t api.BlockTarget) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.viewerCalls = append(o.viewerCalls, t.BlockID)
	return nil
}

func (o *creatorSession) TerminalClear(_ context.Context, _ *server.Client, t api.BlockTarget) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cleared = append(o.cleared, t.BlockID)
	return nil
}

func serveCreatorSession(t *testing.T) (*creatorSession, *client.Conn) {
	t.Helper()
	o := &creatorSession{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return o, conn
}

// client.action runs the block actions of both creators on the blocks of
// those creators, as client.keymap lists them, and refuses one on a block of
// the other creator.
func TestClientActionDispatchesBothCreators(t *testing.T) {
	o, conn := serveCreatorSession(t)
	var res api.ClientActionResult
	call(t, conn, "client.action", map[string]any{
		"action": rex.ViewerCreator + ".scroll_down", "session_id": "s1", "block_id": "b2",
	}, &res)
	if len(o.viewerCalls) != 1 || o.viewerCalls[0] != "b2" {
		t.Fatalf("viewer.scroll_down ran on %q, want b2", o.viewerCalls)
	}
	if res.ClientActions == nil {
		t.Fatalf("client.action result = %+v, want client_actions", res)
	}

	// With no block_id, the focused block's creator decides.
	call(t, conn, "session.focus_block", map[string]any{"session_id": "s1", "block_id": "b2"}, nil)
	call(t, conn, "client.action", map[string]any{
		"action": rex.ViewerCreator + ".scroll_down", "session_id": "s1",
	}, &res)
	if len(o.viewerCalls) != 2 || o.viewerCalls[1] != "b2" {
		t.Fatalf("focused viewer.scroll_down ran on %q, want b2", o.viewerCalls)
	}

	call(t, conn, "client.action", map[string]any{
		"action": rex.TerminalCreator + ".write", "session_id": "s1", "block_id": "b1",
		"args": map[string]any{"data": "ls\r"},
	}, &res)
	if o.written["b1"] != "ls\r" {
		t.Fatalf("terminal.write wrote %q on b1, want ls", o.written["b1"])
	}
	call(t, conn, "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "session_id": "s1", "block_id": "b1",
	}, &res)
	if len(o.cleared) != 1 || o.cleared[0] != "b1" {
		t.Fatalf("terminal.clear cleared %q, want b1", o.cleared)
	}

	// clear takes no arguments.
	err := conn.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".clear", "session_id": "s1", "block_id": "b1",
		"args": map[string]any{"x": 1},
	}, nil)
	if err == nil || err.Error() != "bad_request: block action "+rex.TerminalCreator+".clear takes no arguments" {
		t.Errorf("clear with args = %v, want bad_request", err)
	}
	if len(o.cleared) != 1 {
		t.Errorf("clear with args ran, cleared %q", o.cleared)
	}

	// An action of the other creator does not run on this block.
	err = conn.Call(t.Context(), "client.action", map[string]any{
		"action": rex.ViewerCreator + ".scroll_down", "session_id": "s1", "block_id": "b1",
	}, nil)
	if codeOf(err) != rex.CodeNotFound {
		t.Errorf("viewer action on a terminal block = %v, want not_found", err)
	}
	err = conn.Call(t.Context(), "client.action", map[string]any{
		"action": rex.TerminalCreator + ".write", "session_id": "s1", "block_id": "b2",
		"args": map[string]any{"data": "ls\r"},
	}, nil)
	if codeOf(err) != rex.CodeNotFound {
		t.Errorf("terminal action on a viewer block = %v, want not_found", err)
	}
	if o.written["b2"] != "" {
		t.Errorf("terminal.write ran on the viewer block: %q", o.written["b2"])
	}
	if len(o.viewerCalls) != 2 {
		t.Errorf("rejected actions ran: %q", o.viewerCalls)
	}

	if err := conn.Call(t.Context(), "client.action", map[string]any{"action": "app.unknown"}, nil); codeOf(err) != rex.CodeNotFound {
		t.Errorf("unknown action: %v, want not_found", err)
	}
}

// focusMoving lists session.open_items, which moves focus to the viewer it
// makes.
func TestFocusMovingIncludesOpenItems(t *testing.T) {
	if !focusMoving["session.open_items"] {
		t.Fatal("session.open_items is not tracked in the focus history")
	}
}
