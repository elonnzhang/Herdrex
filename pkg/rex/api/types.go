// Package api holds the typed Rex API contract generated from Rex's schema:
// request/response structs, session and block event payloads, and method
// metadata. Both pkg/rex/client and pkg/rex/server share these types.
package api

// BlockTarget identifies the block a block.method call targets.
type BlockTarget struct {
	SessionID string
	BlockID   string
}

// Method describes one Rex API call.
type Method struct {
	Rex       string // the Rex method name
	Go        string // the Go method serving it; empty when ServedBy is set
	Interface string // the interface that declares Go
	// ServedBy is set for calls pkg/rex/server answers or dispatches itself.
	ServedBy string
	// BlockMethod is set for the methods block.method invokes.
	BlockMethod bool
	// Creator is the block creator whose blocks a block method serves, such
	// as com.superlogical.terminal.
	Creator string
	// Since is the API revision that added the call; 0 when it is at or
	// before APIMinRevision. Older connections get revision_too_low.
	Since int
	// Idempotent is set for calls that take idempotency_key.
	Idempotent bool
}

// Ptr returns a pointer to v.
func Ptr[T any](v T) *T { return new(v) }

// Val returns *p, or the zero value of T when p is nil.
func Val[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// Optional returns nil for the empty string, for fields Rex omits.
func Optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
