// Package backend defines what a Rex server provides, as Go interfaces: one
// method per Rex call, grouped by category, with typed parameters and
// results generated from Rex's schema (types_gen.go, api_gen.go; regenerate
// with tools/apidoc/gogen.py).
//
// Each backend implementation (Herdr, hc, tmux) implements Backend, and
// pkg/rex/server decodes each request, calls the method Methods names for
// it, and encodes the result.
//
//	backend impl -> backend -> pkg/rex/server -> Rex
//
// The package follows one Rex server release, RexVersion at RexCommit, at
// API revisions APIMinRevision to APIRevision. To follow a newer Rex, run
// tools/apidoc/update-rex.sh with its rex binary. When the revision rose,
// raise rex.APIRevision too and add the new methods to CATEGORIES and SINCE
// in gogen.py; gogen.py names the methods added and removed, and the compiler
// names every implementation that lacks a method or uses a changed type.
package backend

import (
	"context"

	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Backend is everything a Rex host serves beyond what pkg/rex/server answers
// itself. An implementation embeds Common, which embeds Unsupported, and
// overrides the methods its backend can serve.
type Backend interface {
	Server
	Platform
	Session
	Window
	Block
	Layer
	Focus
	Ownership
	Client
	Hosts
	Target
	Terminal
	Data
	Hooks
}

// Data serves data.connect once pkg/rex/server has checked the ticket
// request: it returns the function that serves the data connection.
type Data interface {
	DataSource(ctx context.Context, c *server.Client, r server.DataRequest) (func(context.Context, *server.DataStream), error)
}

// Hooks run after pkg/rex/server has ended a client's attachments.
type Hooks interface {
	ClientGone(c *server.Client)
	ClientDetached(c *server.Client, sessionID string)
}

// BlockTarget is the block a block.method call is for.
type BlockTarget struct {
	SessionID string
	BlockID   string
}

// Method is one Rex call.
type Method struct {
	Rex       string // the Rex method name
	Go        string // the Go method serving it; empty when ServedBy is set
	Interface string // the interface that declares Go
	// ServedBy is set for calls pkg/rex/server answers or dispatches itself.
	ServedBy string
	// BlockMethod is set for the methods block.method invokes.
	BlockMethod bool
	// Since is the API revision that added the call; 0 when it is at or
	// before APIMinRevision. Older connections get revision_too_low.
	Since int
	// Idempotent is set for calls that take idempotency_key.
	Idempotent bool
}

// Unsupported answers every Rex call with not_supported, ignores the hooks,
// and serves no data streams.
type Unsupported struct{}

func (Unsupported) DataSource(context.Context, *server.Client, server.DataRequest) (func(context.Context, *server.DataStream), error) {
	return nil, notSupported("data.connect")
}

func (Unsupported) ClientGone(*server.Client)             {}
func (Unsupported) ClientDetached(*server.Client, string) {}

func notSupported(method string) error {
	return unsupported(method + " is not supported by this backend")
}
