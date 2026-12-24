package common

import "github.com/elonnzhang/herdrex/pkg/rex/server"

// Register serves b on srv: binds Common when embedded, attaches Common's
// focus/session tracking middleware, and delegates method dispatch,
// block.method, data streams, hooks, and help.all to pkg/rex/server.
func Register(srv *server.Server, b server.Backend) error {
	if c, ok := b.(binder); ok {
		c.bind(srv, b)
	}
	return srv.Register(b, server.WithMiddleware(func(method string, h server.Handler) server.Handler {
		if focusMoving[method] {
			h = trackFocus(b, h)
		}
		switch method {
		case "session.attach":
			h = trackAttach(b, h)
		case "session.bootstrap":
			h = trackBootstrap(b, h)
		case "session.create":
			h = trackCreate(b, h)
		case "session.transfer_window":
			h = trackTransfer(b, h)
		case "session.list_blocks", "session.describe_block":
			h = trackPlacement(b, h)
		}
		return h
	}))
}
