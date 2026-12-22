package backend

import (
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// help is the Rex server's API document re-exported from pkg/rex/api.
var help = api.HelpJSON

// Register serves b on srv: binds Common when embedded, attaches Common's
// focus/session tracking middleware, and delegates method dispatch,
// block.method, data streams, hooks, and help.all to pkg/rex/server.
func Register(srv *server.Server, b Backend) error {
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
		}
		return h
	}))
}
