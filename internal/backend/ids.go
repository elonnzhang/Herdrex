package backend

import (
	"strings"
	"sync"

	"github.com/google/uuid"
)

var idNamespace = uuid.MustParse("6f1c2f58-8f0e-4c0e-9d57-2d3f1b7a0001")

// IDs gives each native id of a backend, such as a Herdr pane or a tmux
// pane address, a stable Rex id and remembers the reverse.
type IDs struct {
	// HostID names the server as a Rex host. It is also the namespace of
	// every other id, so two servers never share a Rex id: Rex.app merges
	// hosts that report the same host id.
	HostID string

	host    uuid.UUID
	mu      sync.RWMutex
	rev     map[string]string   // rexID -> native
	forward map[objectID]string // bounded memo cache for deterministic SHA1 ids
	bound   map[objectID]string // explicit pre-allocated / persisted bindings
}

type objectID struct{ kind, native string }

// maxForward bounds the forward table. It is pure memo: an id it drops is
// computed again from the host and native id, and rev still answers Native.
const maxForward = 1 << 14

// NewIDs gives the ids of the server named host, such as the absolute path
// of its socket.
func NewIDs(host string) *IDs {
	h := uuid.NewSHA1(idNamespace, []byte("host/"+host))
	return &IDs{
		HostID:  h.String(),
		host:    h,
		rev:     map[string]string{},
		forward: map[objectID]string{},
		bound:   map[objectID]string{},
	}
}

// ValidRexID reports whether id has the form "<kind>:<uuid>".
func ValidRexID(kind, id string) bool {
	_, ok := parseRexID(kind, id)
	return ok
}

func parseRexID(kind, id string) (uuid.UUID, bool) {
	if kind == "" {
		return uuid.Nil, false
	}
	rest, ok := strings.CutPrefix(id, kind+":")
	if !ok || rest == "" {
		return uuid.Nil, false
	}
	u, err := uuid.Parse(rest)
	return u, err == nil && u.String() == rest
}

func (i *IDs) deterministicUUID(kind, native string) uuid.UUID {
	return uuid.NewSHA1(i.host, []byte(kind+"/"+native))
}

// NewRex returns a fresh time-ordered Rex id (UUIDv7) for kind, suitable for
// pre-allocating an id before a backend creates the underlying object.
func (i *IDs) NewRex(kind string) string {
	return kind + ":" + uuid.Must(uuid.NewV7()).String()
}

// Bind associates native of kind with a pre-allocated or persisted Rex id.
// It ignores invalid ids and refuses to hijack a Rex id already bound to a
// different native object. A native object keeps the first id bound to it:
// binding it again to another id fails, so a conflicting report cannot
// redirect its id later.
func (i *IDs) Bind(kind, native, rexID string) bool {
	if native == "" || rexID == "" {
		return false
	}
	key := objectID{kind, native}
	i.mu.RLock()
	if i.bound[key] == rexID && i.rev[rexID] == native {
		i.mu.RUnlock()
		return true
	}
	_, alreadyBound := i.bound[key]
	i.mu.RUnlock()
	if alreadyBound {
		return false
	}
	u, valid := parseRexID(kind, rexID)
	if !valid {
		return false
	}
	// UUIDv5 is reserved for the object's own deterministic id. A stale
	// label can name another object before Rex has registered it in rev.
	if u.Version() == 5 && u != i.deterministicUUID(kind, native) {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if cur, ok := i.bound[key]; ok {
		return cur == rexID && i.rev[rexID] == native
	}
	if prev, ok := i.rev[rexID]; ok && prev != native {
		return false
	}
	// Each forward or bound entry owns one reverse entry. Extra reverse
	// entries can outlive the forward cache, so reconstruct an evicted id
	// before replacing it. A fresh binding normally needs no hash.
	old := i.forward[key]
	if old == "" && len(i.rev) > len(i.forward)+len(i.bound) {
		old = kind + ":" + i.deterministicUUID(kind, native).String()
	}
	if old != "" && i.rev[old] == native {
		delete(i.rev, old)
	}
	delete(i.forward, key)
	i.bound[key] = rexID
	i.rev[rexID] = native
	return true
}

// Bound returns the explicitly bound Rex id of native, if any.
func (i *IDs) Bound(kind, native string) (string, bool) {
	if native == "" {
		return "", false
	}
	i.mu.RLock()
	id, ok := i.bound[objectID{kind, native}]
	i.mu.RUnlock()
	return id, ok
}

// Unbind removes an explicit binding for native of kind, if any.
func (i *IDs) Unbind(kind, native string) {
	if native == "" {
		return
	}
	key := objectID{kind, native}
	i.mu.Lock()
	if old, ok := i.bound[key]; ok {
		delete(i.bound, key)
		if i.rev[old] == native {
			delete(i.rev, old)
		}
	}
	delete(i.forward, key)
	i.mu.Unlock()
}

// UnbindIf removes the binding of native of kind only when it is still
// rexID, so a delayed cleanup never drops a newer binding of the same object.
func (i *IDs) UnbindIf(kind, native, rexID string) bool {
	if native == "" || rexID == "" {
		return false
	}
	key := objectID{kind, native}
	i.mu.Lock()
	defer i.mu.Unlock()
	old, ok := i.bound[key]
	if !ok || old != rexID {
		return false
	}
	delete(i.bound, key)
	if i.rev[old] == native {
		delete(i.rev, old)
	}
	delete(i.forward, key)
	return true
}

// Rex returns the Rex id of the native object of a kind, such as "block".
func (i *IDs) Rex(kind, native string) string {
	// A refresh looks up the same objects for the layout, blocks and events.
	key := objectID{kind, native}
	i.mu.RLock()
	if id, ok := i.bound[key]; ok {
		i.mu.RUnlock()
		return id
	}
	if id, ok := i.forward[key]; ok {
		i.mu.RUnlock()
		return id
	}
	i.mu.RUnlock()

	id := kind + ":" + i.deterministicUUID(kind, native).String()
	i.mu.Lock()
	if bound, ok := i.bound[key]; ok {
		i.mu.Unlock()
		return bound
	}
	i.rev[id] = native
	if len(i.forward) >= maxForward {
		clear(i.forward)
	}
	i.forward[key] = id
	i.mu.Unlock()
	return id
}

// Native returns the native id behind a Rex id that Rex has returned before.
func (i *IDs) Native(rexID string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	n, ok := i.rev[rexID]
	return n, ok
}

// Float is a floating layer kept by the bridge: a pane that the Rex view
// leaves out of the tiled layout and shows in front, at Bounds.
type Float struct {
	LayerID   string
	PaneID    string
	Bounds    [4]float64
	Minimized bool // session.set_layer_state; the layer stays in the view
}
