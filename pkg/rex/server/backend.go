package server

import (
	"context"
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
	ViewerHandler
	Data
	Hooks
}

// Data serves data.connect once Server has checked the ticket request: it
// returns the function that serves the accepted data connection.
type Data interface {
	DataSource(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *DataStream), error)
}

// DataUploads is implemented by a Backend whose blocks take bytes on data
// refs that data.connect opens with rex.data.bytes.v1. DataUpload returns
// nil for a ref it does not serve. Register sets Server.Uploads to it.
type DataUploads interface {
	DataUpload(ctx context.Context, c *Client, r DataRequest) (func(context.Context, *UploadStream), error)
}

// Hooks run after Server has ended a client's attachments.
type Hooks interface {
	ClientGone(c *Client)
	ClientDetached(c *Client, sessionID string)
}
