package backend

import (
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
	rev     map[string]string
	forward map[objectID]string
}

type objectID struct{ kind, native string }

// maxForward bounds the forward table. It is pure memo: an id it drops is
// computed again from the host and native id, and rev still answers Native.
const maxForward = 1 << 14

// NewIDs gives the ids of the server named host, such as the absolute path
// of its socket.
func NewIDs(host string) *IDs {
	h := uuid.NewSHA1(idNamespace, []byte("host/"+host))
	return &IDs{HostID: h.String(), host: h, rev: map[string]string{}, forward: map[objectID]string{}}
}

// Rex returns the Rex id of the native object of a kind, such as "block".
func (i *IDs) Rex(kind, native string) string {
	// A refresh looks up the same objects for the layout, blocks and events.
	key := objectID{kind, native}
	i.mu.RLock()
	id, ok := i.forward[key]
	i.mu.RUnlock()
	if ok {
		return id
	}
	id = kind + ":" + uuid.NewSHA1(i.host, []byte(kind+"/"+native)).String()
	i.mu.Lock()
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
