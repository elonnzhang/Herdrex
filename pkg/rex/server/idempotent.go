package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// idempotencyTTL is how long a repeated idempotency_key returns the earlier
// response. Rex says only "a short time later".
const idempotencyTTL = 5 * time.Minute

// maxIdempotencyKey is the real server's limit on idempotency_key, in bytes.
const maxIdempotencyKey = 128

type idemKey struct{ principal, method, key string }

type idemEntry struct {
	result any // the handler's result; handlers build a new one per call
	at     time.Time
}

// idempotency remembers the successful results of calls that carried an
// idempotency_key. The key is per principal and method, so a retry on a new
// connection by the same caller gets the same answer, as on the real server.
type idempotency struct {
	mu      sync.Mutex
	entries map[idemKey]idemEntry
}

// key reads idempotency_key from payload. It is "" when absent.
func idempotencyKey(payload json.RawMessage) (string, error) {
	var p struct {
		Key *string `json:"idempotency_key"`
	}
	if len(payload) == 0 || json.Unmarshal(payload, &p) != nil || p.Key == nil {
		return "", nil
	}
	if len(*p.Key) > maxIdempotencyKey {
		return "", rex.NewError(rex.CodeBadRequest,
			fmt.Sprintf("idempotency_key is %d bytes, and the limit is %d", len(*p.Key), maxIdempotencyKey), 400)
	}
	return *p.Key, nil
}

func (m *idempotency) get(k idemKey) (any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, e := range m.entries {
		if now.Sub(e.at) > idempotencyTTL {
			delete(m.entries, key)
		}
	}
	e, ok := m.entries[k]
	return e.result, ok
}

func (m *idempotency) put(k idemKey, result any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[idemKey]idemEntry{}
	}
	m.entries[k] = idemEntry{result: result, at: time.Now()}
}

// principalKey names who made a call: the principal without the port of a
// TCP peer, which changes with each connection. A Tailscale principal is
// named by its stable IDs, not its display: display repeats for tagged
// devices and changes when a login is renamed. A tagged device is a machine,
// so it is named by its node, with the stable node ID preferred over the
// node's name, which changes on a rename.
func principalKey(p map[string]any) string {
	kind, transport, display := p["kind"], p["transport"], p["display"]
	if kind != "tailscale" {
		return fmt.Sprint(kind, "|", transport, "|", display)
	}
	// A numeric field reads as its decimal string, as the principal's values
	// are strings.
	uid := principalField(p, "user_id")
	if !principalTagged(p) && uid != "" && uid != "0" {
		return "tailscale|user:" + uid
	}
	if nodeID := principalField(p, "node_id"); nodeID != "" {
		return "tailscale|node:" + nodeID
	}
	if node := principalField(p, "node"); node != "" {
		return "tailscale|node:" + node
	}
	if uid != "" && uid != "0" {
		return "tailscale|user:" + uid
	}
	// Not a principal this server builds; compare what it has.
	return fmt.Sprint(kind, "|", transport, "|", display)
}

// principalTagged reports whether the principal is a tagged Tailscale device.
// Any tag means a machine, not a person, even when an owning user is named.
func principalTagged(p map[string]any) bool {
	switch tags := p["tags"].(type) {
	case []string:
		return len(tags) > 0
	case []any:
		return len(tags) > 0
	}
	return false
}

// principalField reads one principal field as a string, "" when absent.
func principalField(p map[string]any, name string) string {
	if v := p[name]; v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// HandleIdempotent registers a method that API revision rev added and that
// takes idempotency_key (session.create and the new_* methods).
func (s *Server) HandleIdempotent(method string, rev int, h Handler) {
	s.HandleSince(method, rev, func(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
		key, err := idempotencyKey(payload)
		if err != nil || key == "" {
			if err != nil {
				return nil, err
			}
			return h(ctx, c, payload)
		}
		k := idemKey{principalKey(c.principal), method, key}
		if r, ok := s.idem.get(k); ok {
			return r, nil
		}
		res, err := h(ctx, c, payload)
		if err == nil {
			s.idem.put(k, res)
		}
		return res, err
	})
}
