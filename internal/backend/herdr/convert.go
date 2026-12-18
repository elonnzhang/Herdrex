package herdr

import (
	"context"
	"encoding/json"

	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// The handlers carried over from the bridge read their payload as a P and
// answer with maps. params and typed turn the generated types into a P and
// a handler's answer into a generated result.

type handler func(ctx context.Context, b *Backend, c *rexsvr.Client, p P) (any, error)

// P is a request payload with typed accessors.
type P map[string]any

func (p P) str(k string) string  { s, _ := p[k].(string); return s }
func (p P) num(k string) float64 { f, _ := p[k].(float64); return f }
func (p P) obj(k string) P       { m, _ := p[k].(map[string]any); return P(m) }

// params is p, a generated params value, as a P. Optional fields the caller
// left out stay out.
func params(p any) P {
	out := P{}
	if p == nil {
		return out
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return out
	}
	json.Unmarshal(raw, &out)
	return out
}

// typed decodes a handler's answer into a generated result.
func typed[R any](v any, err error) (*R, error) {
	if err != nil {
		return nil, err
	}
	out := new(R)
	if v == nil {
		return out, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, err
	}
	return out, nil
}

// serve runs a carried-over handler with a generated params value and
// decodes its answer.
func serve[R any](ctx context.Context, b *Backend, c *rexsvr.Client, h handler, p any) (*R, error) {
	return typed[R](h(ctx, b, c, params(p)))
}

// run runs a carried-over handler for a call without a result.
func run(ctx context.Context, b *Backend, c *rexsvr.Client, h handler, p any) error {
	_, err := h(ctx, b, c, params(p))
	return err
}

func ptr[T any](v T) *T { return &v }
