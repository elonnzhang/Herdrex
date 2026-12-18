package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

type writeImpl struct {
	fakeImpl
	target BlockTarget
	data   string
}

func (w *writeImpl) TerminalWrite(_ context.Context, _ *server.Client, t BlockTarget, p *TerminalWriteParams) (*TerminalWriteResult, error) {
	w.target, w.data = t, p.Data
	return &TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func TestRegister(t *testing.T) {
	impl := &writeImpl{}
	impl.Version = "herdrex/test"
	srv := server.New()
	if err := Register(srv, impl); err != nil {
		t.Fatal(err)
	}
	if impl.Srv != srv || impl.Self != Backend(impl) {
		t.Fatal("Register did not bind the server and the implementation into Common")
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	ctx := t.Context()

	var st ServerStatusResult
	if err := conn.Call(ctx, "server.status", nil, &st); err != nil || st.PID != 42 {
		t.Errorf("server.status = %+v, %v; want the implementation's", st, err)
	}
	var v ServerVersionResult
	if err := conn.Call(ctx, "server.version", nil, &v); err != nil || v.RexVersion != "herdrex/test" {
		t.Errorf("server.version = %+v, %v; want Common's", v, err)
	}
	if err := conn.Call(ctx, "session.view", map[string]any{"session_id": "s"}, nil); codeOf(err) != rex.CodeNotSupported {
		t.Errorf("session.view: %v; want not_supported from Unsupported", err)
	}
	if err := conn.Call(ctx, "block.event", map[string]any{"session_id": "s"}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Errorf("block.event without block_id: %v; want bad_request", err)
	}

	for _, call := range []struct {
		method  string
		payload map[string]any
	}{
		{"block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": "write", "args": map[string]any{"data": "hi"}}},
		{"block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": rex.TerminalCreator + ".write", "args": map[string]any{"data": "hi"}}},
		{rex.TerminalCreator + ".write", map[string]any{"session_id": "s1", "block_id": "b1", "data": "hi"}},
		{rex.TerminalCreator + ".write", map[string]any{"session_id": "s1", "block_id": "b1", "args": map[string]any{"data": "hi"}}},
	} {
		impl.target, impl.data = BlockTarget{}, ""
		var w TerminalWriteResult
		if err := conn.Call(ctx, call.method, call.payload, &w); err != nil {
			t.Errorf("%s %v: %v", call.method, call.payload, err)
			continue
		}
		if impl.target != (BlockTarget{"s1", "b1"}) || impl.data != "hi" || w.BytesWritten != 2 {
			t.Errorf("%s %v wrote %q to %+v (%d bytes)", call.method, call.payload, impl.data, impl.target, w.BytesWritten)
		}
	}
	if err := conn.Call(ctx, "block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": "nope"}, nil); codeOf(err) != "method_not_found" {
		t.Errorf("unknown block method: %v; want method_not_found", err)
	}
	if err := conn.Call(ctx, rex.TerminalCreator+".write", map[string]any{"session_id": "s1", "block_id": "b1"}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Errorf("write without data: %v; want bad_request", err)
	}
	if err := conn.Call(ctx, "help.all", nil, nil); err != nil {
		t.Errorf("help.all: %v", err)
	}
}

func codeOf(err error) string {
	if e, ok := err.(*rex.Error); ok {
		return e.Code
	}
	return ""
}

func TestRegisterRejectsNullsAndNonObjects(t *testing.T) {
	_, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	ctx := t.Context()
	for _, tc := range []struct {
		method  string
		payload any
	}{
		{"session.view", map[string]any{"session_id": nil}},
		{"session.attach", map[string]any{"session_id": nil}},
		{"server.version", []int{1}},
		{"server.version", "x"},
		{"block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": "size", "args": []int{1}}},
		{rex.TerminalCreator + ".size", map[string]any{"session_id": "s1"}},
		{rex.TerminalCreator + ".size", map[string]any{"session_id": "s1", "block_id": "b1", "args": "x"}},
		{rex.TerminalCreator + ".write", map[string]any{"session_id": "s1", "block_id": "b1", "data": nil}},
	} {
		if err := conn.Call(ctx, tc.method, tc.payload, nil); codeOf(err) != rex.CodeBadRequest {
			t.Errorf("%s %v: %v; want bad_request", tc.method, tc.payload, err)
		}
	}
	// A required field the schema lets be null still passes decode.
	var p struct {
		BlockID *string `json:"block_id"`
	}
	if err := decode(json.RawMessage(`{"block_id":null}`), &p, "block_id?"); err != nil {
		t.Errorf("decode of a nullable required field: %v", err)
	}
	for _, payload := range []any{nil, map[string]any{}} {
		if err := conn.Call(ctx, "server.version", payload, nil); err != nil {
			t.Errorf("server.version %v: %v", payload, err)
		}
	}
}
