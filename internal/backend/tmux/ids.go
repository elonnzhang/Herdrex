package tmux

import (
	"sync"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
)

var idNamespace = uuid.MustParse("6f1c2f58-8f0e-4c0e-9d57-2d3f1b7a0001")

// IDs gives each tmux id a stable Rex id and remembers the reverse.
type IDs struct {
	// HostID names the tmux server as a Rex host. It is also the namespace of
	// every other id, so two servers never share a Rex id.
	HostID string

	host uuid.UUID
	mu   sync.RWMutex
	rev  map[string]string
}

// NewIDs gives the ids of the tmux server named host, such as the path of its
// socket.
func NewIDs(host string) *IDs {
	h := uuid.NewSHA1(idNamespace, []byte("host/"+host))
	return &IDs{HostID: h.String(), host: h, rev: map[string]string{}}
}

// Rex returns the Rex id of the tmux object of a kind, such as "block".
func (i *IDs) Rex(kind, native string) string {
	id := kind + ":" + uuid.NewSHA1(i.host, []byte(kind+"/"+native)).String()
	i.mu.Lock()
	i.rev[id] = native
	i.mu.Unlock()
	return id
}

// Native returns the tmux id behind a Rex id that Rex has returned before.
func (i *IDs) Native(rexID string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	n, ok := i.rev[rexID]
	return n, ok
}

// Creator is the block_creator.list entry for tmux panes.
func (i *IDs) Creator() backend.Creator {
	return backend.TerminalCreator(i.HostID)
}

func ptr[T any](v T) *T { return &v }

// optional returns nil for the empty string, for fields Rex leaves out.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func val[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// Float is a floating layer: a pane that lies over its window.
type Float struct {
	LayerID   string
	PaneID    string
	Bounds    [4]float64
	Minimized bool
}
