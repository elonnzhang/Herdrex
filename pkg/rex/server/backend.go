package server

import (
	"context"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Backend is everything a Rex host serves beyond what Server answers itself.
// Implementations embed Unsupported and override the methods they support,
// then attach to a Server via NewWithBackend or Server.Register.
type Backend interface {
	ServerHandler
	PlatformHandler
	SessionHandler
	WindowHandler
	BlockHandler
	LayerHandler
	FocusHandler
	OwnershipHandler
	ClientHandler
	HostsHandler
	TargetHandler
	TerminalHandler
	Data
	Hooks
}

// Data serves data.connect once Server has checked the ticket request: it
// returns the function that serves the accepted data connection.
type Data interface {
	DataSource(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error)
}

// Hooks run after Server has ended a client's attachments.
type Hooks interface {
	ClientGone(c *Client)
	ClientDetached(c *Client, sessionID string)
}

// Unsupported answers every Rex call with not_supported, ignores the hooks,
// and serves no data streams. Embed it in a Backend implementation so only
// supported methods need to be implemented.
type Unsupported struct{}

func (Unsupported) DataSource(context.Context, *Client, DataRequest) (func(context.Context, *DataStream), error) {
	return nil, notSupported("data.connect")
}

func (Unsupported) ClientGone(*Client)             {}
func (Unsupported) ClientDetached(*Client, string) {}

func notSupported(method string) error {
	return rex.NewError(rex.CodeNotSupported, method+" is not supported by this backend", 501)
}
