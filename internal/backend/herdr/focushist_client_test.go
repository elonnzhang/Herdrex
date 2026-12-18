package herdr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
)

func TestFocusHistoryPerClientIsolationAndAttachCheck(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "w2:p1", "w2:p2")
	})

	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	c1, err := client.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c1.Close() })
	c2, err := client.Dial(t.Context(), srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c2.Close() })

	s1 := b.IDs.Rex("session", "w1")
	s2 := b.IDs.Rex("session", "w2")
	b11 := b.IDs.Rex("block", "w1:p1")
	b12 := b.IDs.Rex("block", "w1:p2")
	b21 := b.IDs.Rex("block", "w2:p1")
	b22 := b.IDs.Rex("block", "w2:p2")

	// Unattached client calling focus_history.reverse with session_id -> conflict (409).
	var re *rex.Error
	if err := c1.Call(t.Context(), "focus_history.reverse", map[string]any{"session_id": s1}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("unattached focus_history.reverse: err=%v, want conflict(409)", err)
	}

	// Attach c1 to s1 only, c2 to s2 only.
	call(t, c1, "session.attach", map[string]any{"session_id": s1}, nil)
	call(t, c2, "session.attach", map[string]any{"session_id": s2}, nil)

	// c1 moves focus in s1: b11 -> b12.
	call(t, c1, "session.focus_block", map[string]any{"session_id": s1, "block_id": b12}, nil)
	// c2 moves focus in s2: b21 -> b22.
	call(t, c2, "session.focus_block", map[string]any{"session_id": s2, "block_id": b22}, nil)

	// c1 reverses: must step back to b11 (NOT polluted by c2's s2 history).
	var r1 reversed
	call(t, c1, "focus_history.reverse", map[string]any{}, &r1)
	if !r1.Reversed || r1.SessionID != s1 || r1.BlockID != b11 {
		t.Fatalf("c1 reverse = %+v, want session=%s block=%s", r1, s1, b11)
	}

	// c2 reverses: must step back to b21 (NOT polluted by c1's s1 history).
	var r2 reversed
	call(t, c2, "focus_history.reverse", map[string]any{}, &r2)
	if !r2.Reversed || r2.SessionID != s2 || r2.BlockID != b21 {
		t.Fatalf("c2 reverse = %+v, want session=%s block=%s", r2, s2, b21)
	}
}

func TestFocusHistoryUnminimizesFloatingTarget(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	call(t, c, "session.attach", map[string]any{"session_id": sid}, nil)

	var fl struct {
		LayerID string `json:"layer_id"`
	}
	call(t, c, "session.float_block", map[string]any{
		"session_id": sid, "block_id": b2, "bounds": []float64{0.1, 0.1, 0.5, 0.5},
	}, &fl)
	call(t, c, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil)
	call(t, c, "session.set_layer_state", map[string]any{
		"session_id": sid, "layer_id": fl.LayerID, "state": "minimized",
	}, nil)

	// Reversing focus from b1 back to minimized float b2 must unminimize b2.
	var r reversed
	call(t, c, "focus_history.reverse", map[string]any{"session_id": sid}, &r)
	if !r.Reversed || r.BlockID != b2 {
		t.Fatalf("reverse = %+v, want %s (from %s)", r, b2, b1)
	}
	var v rex.View
	call(t, c, "session.view", map[string]any{"session_id": sid}, &v)
	if len(v.Windows[0].Layers) != 2 || v.Windows[0].Layers[1].State == "minimized" {
		t.Fatalf("floating layer still minimized after focus_history.reverse: %+v", v.Windows[0].Layers)
	}
}

func TestClientReplyWrongCallerRejected(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	target := dialSecondClient(t, srv)
	requester := dialSecondClient(t, srv)
	impostor := dialSecondClient(t, srv)

	call(t, target, "client.keymap", map[string]any{
		"actions": []any{map[string]any{"name": "app.ping"}},
	}, nil)

	callIDCh := make(chan string, 1)
	go func() {
		for ev := range target.Events() {
			if ev.Type != "client_perform_requested" {
				continue
			}
			var req struct {
				CallID string `json:"call_id"`
			}
			_ = json.Unmarshal(ev.Payload, &req)
			callIDCh <- req.CallID
			return
		}
	}()

	type perfRes struct {
		PerformedBy string         `json:"performed_by"`
		Result      map[string]any `json:"result"`
	}
	done := make(chan error, 1)
	var got perfRes
	go func() {
		done <- requester.Call(context.Background(), "client.perform", map[string]any{
			"client_id": target.Welcome.Client.ID, "action": "app.ping", "timeout_ms": 3000,
		}, &got)
	}()

	var callID string
	select {
	case callID = <-callIDCh:
	case <-time.After(2 * time.Second):
		t.Fatal("target did not receive client_perform_requested")
	}

	// Impostor tries to answer target's call_id -> refused (403), and pending call stays alive!
	var re *rex.Error
	err := impostor.Call(t.Context(), "client.reply", map[string]any{
		"call_id": callID, "result": map[string]any{"hijacked": true},
	}, nil)
	if !errors.As(err, &re) || re.Code != rex.CodeRefused || re.Status != 403 {
		t.Fatalf("impostor client.reply: err=%v, want refused(403)", err)
	}

	// Real target answers and requester receives the genuine result.
	call(t, target, "client.reply", map[string]any{
		"call_id": callID, "result": map[string]any{"genuine": true},
	}, nil)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("client.perform failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client.perform timed out")
	}
	if got.PerformedBy != target.Welcome.Client.ID || got.Result["genuine"] != true {
		t.Fatalf("client.perform result = %+v", got)
	}
}

func TestFocusHistoryFreshAttachedClientUsesPrincipalFallback(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1", "w1:p2", "w1:p3")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)

	c1 := dialSecondClient(t, srv)
	sid := b.IDs.Rex("session", "w1")
	b1 := b.IDs.Rex("block", "w1:p1")
	b2 := b.IDs.Rex("block", "w1:p2")
	b3 := b.IDs.Rex("block", "w1:p3")

	call(t, c1, "session.attach", map[string]any{"session_id": sid}, nil)
	call(t, c1, "session.focus_block", map[string]any{"session_id": sid, "block_id": b2}, nil)
	call(t, c1, "session.focus_block", map[string]any{"session_id": sid, "block_id": b3}, nil)

	// Fresh same-principal client attaches to sid and steps back twice with cursor.
	c2 := dialSecondClient(t, srv)
	call(t, c2, "session.attach", map[string]any{"session_id": sid}, nil)

	var r1 reversed
	call(t, c2, "focus_history.reverse", map[string]any{"session_id": sid}, &r1)
	if !r1.Reversed || r1.BlockID != b2 || r1.Cursor == 0 {
		t.Fatalf("first fallback reverse = %+v, want block=%s with cursor", r1, b2)
	}

	var r2 reversed
	call(t, c2, "focus_history.reverse", map[string]any{"session_id": sid, "cursor": r1.Cursor}, &r2)
	if !r2.Reversed || r2.BlockID != b1 {
		t.Fatalf("second fallback reverse = %+v, want block=%s", r2, b1)
	}
}

func TestDataConnectRejectsCrossSessionBlock(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "one")
		s.addTab("w1", "w1:t1", "w1:p1")
		s.addWorkspace("w2", "two")
		s.addTab("w2", "w2:t1", "w2:p1")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	s1 := b.IDs.Rex("session", "w1")
	b2 := b.IDs.Rex("block", "w2:p1")
	call(t, c, "session.attach", map[string]any{"session_id": s1}, nil)

	var re *rex.Error
	err := c.Call(t.Context(), "data.connect", map[string]any{
		"session_id": s1, "block_id": b2, "data_ref_id": "terminal",
	}, nil)
	if !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("cross-session data.connect: err=%v, want not_found(404)", err)
	}
}

// reversed is a focus_history.reverse answer.
type reversed struct {
	Reversed  bool   `json:"reversed"`
	Cursor    int    `json:"cursor,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	BlockID   string `json:"block_id,omitempty"`
}
