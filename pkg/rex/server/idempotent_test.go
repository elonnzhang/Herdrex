package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// A repeated idempotency_key from the same caller returns the first result
// without running the method again, also on a new connection; a failed call
// is not remembered; keys over 128 bytes are refused, as on the real server.
func TestIdempotencyKey(t *testing.T) {
	s, url := newServer(t)
	runs := 0
	fail := false
	s.HandleIdempotent("x.create", 0, func(ctx context.Context, c *rexsvr.Client, _ json.RawMessage) (any, error) {
		runs++
		if fail {
			return nil, rex.NewError(rex.CodeConflict, "no", 400)
		}
		return map[string]any{"n": runs}, nil
	})
	call := func(key string) (int, error) {
		var r struct{ N int }
		err := dial(t, url, "").Call(ctx(t), "x.create", map[string]any{"idempotency_key": key}, &r)
		return r.N, err
	}
	if n, err := call("a"); err != nil || n != 1 {
		t.Fatalf("first: %d %v", n, err)
	}
	if n, err := call("a"); err != nil || n != 1 || runs != 1 {
		t.Fatalf("repeat: %d %v runs=%d", n, err, runs)
	}
	if n, _ := call("b"); n != 2 {
		t.Fatalf("other key: %d", n)
	}
	fail = true
	if _, err := call("c"); err == nil {
		t.Fatal("failing call succeeded")
	}
	fail = false
	if n, err := call("c"); err != nil || n != 4 {
		t.Fatalf("retry after failure: %d %v", n, err)
	}
	var re *rex.Error
	_, err := call(strings.Repeat("k", 129))
	if !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Message != "idempotency_key is 129 bytes, and the limit is 128" {
		t.Fatalf("long key: %v", err)
	}
}

// ReverseFocus goes to the newest other place, and the cursor it returns
// steps further back; filters skip places, and gone places are skipped.
func TestFocusHistory(t *testing.T) {
	s, url := newServer(t)
	var c *rexsvr.Client
	s.Handle("x.who", func(ctx context.Context, cl *rexsvr.Client, _ json.RawMessage) (any, error) {
		c = cl
		return nil, nil
	})
	if err := dial(t, url, "").Call(ctx(t), "x.who", nil, nil); err != nil {
		t.Fatal(err)
	}
	at := func(w, b string) rexsvr.Place { return rexsvr.Place{SessionID: "session:1", WindowID: w, BlockID: b} }
	A, B, D, C := at("window:1", "block:a"), at("window:1", "block:b"), at("window:2", "block:d"), at("window:1", "block:c")
	for _, p := range []rexsvr.Place{A, B, D, C} {
		s.RecordFocus(c, p)
	}
	all := func(rexsvr.Place) bool { return true }
	p, cur, ok := s.ReverseFocus(c, C, rexsvr.PlaceFilter{}, 0, all)
	if !ok || p != D {
		t.Fatalf("first step: %v %v", p, ok)
	}
	s.RecordFocus(c, D)
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, 0, all); p != C {
		t.Fatalf("toggle: %v", p)
	}
	p, cur, _ = s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, cur, all)
	if p != B {
		t.Fatalf("cursor step: %v", p)
	}
	p, cur, _ = s.ReverseFocus(c, B, rexsvr.PlaceFilter{}, cur, all)
	if p != A {
		t.Fatalf("second cursor step: %v", p)
	}
	if _, _, ok := s.ReverseFocus(c, A, rexsvr.PlaceFilter{}, cur, all); ok {
		t.Fatal("stepped past the oldest place")
	}
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{NotWindowID: "window:1"}, 0, all); p != (rexsvr.Place{}) {
		t.Fatalf("not_window_id: %v", p)
	}
	gone := func(p rexsvr.Place) bool { return p != C }
	if p, _, _ := s.ReverseFocus(c, D, rexsvr.PlaceFilter{}, 0, gone); p != B {
		t.Fatalf("skipping a gone place: %v", p)
	}
}
