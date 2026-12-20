package backend

import (
	"testing"
)

func TestPayloadAccessors(t *testing.T) {
	p := PayloadOf([]byte(`{"text":"hi","n":3,"key":{"code":"KeyA"},"bad":7}`))
	if got := p.Str("text"); got != "hi" {
		t.Errorf("Str(text) = %q, want hi", got)
	}
	if got := p.Str("bad"); got != "" {
		t.Errorf("Str(bad) = %q, want empty for a number", got)
	}
	if got := p.Num("n"); got != 3 {
		t.Errorf("Num(n) = %v, want 3", got)
	}
	if got := p.Num("text"); got != 0 {
		t.Errorf("Num(text) = %v, want 0 for a string", got)
	}
	if got := p.Obj("key").Str("code"); got != "KeyA" {
		t.Errorf("Obj(key).Str(code) = %q, want KeyA", got)
	}
	if got := p.Obj("missing"); got != nil {
		t.Errorf("Obj(missing) = %v, want nil", got)
	}
	if got := PayloadOf(nil); got != nil {
		t.Errorf("PayloadOf(nil) = %v, want nil", got)
	}
	if got := PayloadOf([]byte(`[1]`)); got != nil {
		t.Errorf("PayloadOf(array) = %v, want nil", got)
	}
}

func TestOptionalPtrVal(t *testing.T) {
	if Optional("") != nil {
		t.Error("Optional(\"\") is not nil")
	}
	if s := Optional("x"); s == nil || *s != "x" {
		t.Errorf("Optional(x) = %v, want pointer to x", s)
	}
	if got := Val[int](nil); got != 0 {
		t.Errorf("Val(nil) = %d, want 0", got)
	}
	if got := Val(Ptr(7)); got != 7 {
		t.Errorf("Val(Ptr(7)) = %d, want 7", got)
	}
	var out struct{ A int }
	if err := Convert(map[string]any{"A": 2}, &out); err != nil || out.A != 2 {
		t.Errorf("Convert = %+v, %v, want A=2", out, err)
	}
}
