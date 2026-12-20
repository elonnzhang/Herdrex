package backend

import "encoding/json"

// P is a JSON object with typed accessors, for request and event payloads
// and untyped layout trees whose shape Rex leaves open.
type P map[string]any

func (p P) Str(k string) string  { s, _ := p[k].(string); return s }
func (p P) Num(k string) float64 { f, _ := p[k].(float64); return f }
func (p P) Obj(k string) P       { m, _ := p[k].(map[string]any); return P(m) }

// PayloadOf reads an event payload as an object.
func PayloadOf(raw []byte) P {
	var p P
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	return p
}

// Convert copies in to out through JSON, for values that pkg/rex/server
// keeps as maps.
func Convert(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func Ptr[T any](v T) *T { return &v }

// Val is *p, or the zero value for nil.
func Val[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// Optional returns nil for the empty string, for fields Rex leaves out.
func Optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
