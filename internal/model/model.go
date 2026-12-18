// Package model holds the Rex ids and floating layers of the Herdr and hc
// backends.
package model

import (
	"sync"

	"github.com/google/uuid"
)

var ns = uuid.MustParse("6f1c2f58-8f0e-4c0e-9d57-2d3f1b7a0001")

// IDs gives each Herdr id a stable Rex id and remembers the reverse.
type IDs struct {
	// HostID names the Herdr server as a Rex host. It is also the namespace
	// of every other id, so two Herdr servers never share a Rex id: Rex.app
	// merges hosts that report the same host id.
	HostID string

	host uuid.UUID
	mu   sync.RWMutex
	rev  map[string]string
}

// NewIDs gives the ids of the Herdr server named host, such as the absolute
// path of its socket.
func NewIDs(host string) *IDs {
	h := uuid.NewSHA1(ns, []byte("host/"+host))
	return &IDs{
		HostID: h.String(),
		host:   h,
		rev:    map[string]string{},
	}
}

func (i *IDs) Rex(kind, herdrID string) string {
	id := kind + ":" + uuid.NewSHA1(i.host, []byte(kind+"/"+herdrID)).String()
	i.mu.Lock()
	i.rev[id] = herdrID
	i.mu.Unlock()
	return id
}

func (i *IDs) Herdr(rexID string) (string, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	h, ok := i.rev[rexID]
	return h, ok
}

// Float is a floating layer kept by the bridge. Herdr has no floating
// panes: the pane stays in its tab's Herdr layout, and the Rex view leaves
// it out of the tiled layout and shows it in front, at Bounds.
type Float struct {
	LayerID   string
	PaneID    string
	Bounds    [4]float64
	Minimized bool // session.set_layer_state; the layer stays in the view
}
