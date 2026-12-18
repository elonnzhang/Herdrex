package backend

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// rex-help.json is the Rex server's API document the generated code follows,
// served as help.all.
//
//go:embed rex-help.json
var help []byte

// blockHandler serves one terminal block method; raw is the call's args.
type blockHandler func(ctx context.Context, c *server.Client, t BlockTarget, raw json.RawMessage) (any, error)

// Register serves b on srv: every Rex call in Methods that pkg/rex/server
// does not answer itself, block.method and the top-level form of each
// terminal method, data streams, and the disconnect and detach hooks.
func Register(srv *server.Server, b Backend) error {
	if c, ok := b.(binder); ok {
		c.bind(srv, b)
	}
	srv.Data = b.DataSource
	srv.OnDisconnect = b.ClientGone
	srv.OnDetach = b.ClientDetached
	for _, m := range Methods {
		if m.ServedBy != "" || m.BlockMethod {
			continue
		}
		h := handlers[m.Rex](b)
		if focusMoving[m.Rex] {
			h = trackFocus(b, h)
		}
		switch m.Rex {
		case "session.attach":
			h = trackAttach(b, h)
		case "session.bootstrap":
			h = trackBootstrap(b, h)
		case "session.create":
			h = trackCreate(b, h)
		case "session.transfer_window":
			h = trackTransfer(b, h)
		}
		if m.Idempotent {
			srv.HandleIdempotent(m.Rex, m.Since, h)
		} else {
			srv.HandleSince(m.Rex, m.Since, h)
		}
	}
	blocks := make(map[string]blockHandler, len(blockMethods))
	for name, h := range blockMethods {
		blocks[name] = h(b)
		srv.Handle(rex.TerminalCreator+"."+name, topLevel(blocks[name]))
	}
	srv.Handle("block.method", blockMethod(blocks))
	return srv.SetHelp(help)
}

// blockMethod serves block.method: the method names a terminal block method,
// with or without the creator prefix, and args are its arguments.
func blockMethod(blocks map[string]blockHandler) server.Handler {
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		var p struct {
			SessionID string          `json:"session_id"`
			BlockID   string          `json:"block_id"`
			Method    string          `json:"method"`
			Args      json.RawMessage `json:"args"`
		}
		if err := decode(raw, &p, "session_id", "block_id", "method"); err != nil {
			return nil, err
		}
		if err := checkObject(p.Args); err != nil {
			return nil, badRequest("args must be an object")
		}
		h := blocks[strings.TrimPrefix(p.Method, rex.TerminalCreator+".")]
		if h == nil {
			return nil, rex.NewError("method_not_found", "block method not supported: "+p.Method, 404)
		}
		return h(ctx, c, BlockTarget{p.SessionID, p.BlockID}, p.Args)
	}
}

// topLevel serves a terminal block method called by its full name. Its
// arguments are in args, or else are the payload's fields other than
// session_id and block_id.
func topLevel(h blockHandler) server.Handler {
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		var fields map[string]json.RawMessage
		if len(raw) > 0 && json.Unmarshal(raw, &fields) != nil {
			return nil, badRequest("the payload must be an object")
		}
		var t BlockTarget
		if err := decode(raw, &struct {
			SessionID *string `json:"session_id"`
			BlockID   *string `json:"block_id"`
		}{&t.SessionID, &t.BlockID}); err != nil {
			return nil, err
		}
		if t.BlockID == "" {
			return nil, badRequest("block_id is required")
		}
		args, wrapped := fields["args"]
		if wrapped {
			if err := checkObject(args); err != nil {
				return nil, badRequest("args must be an object")
			}
		} else {
			delete(fields, "session_id")
			delete(fields, "block_id")
			args, _ = json.Marshal(fields)
		}
		return h(ctx, c, t, args)
	}
}

// decode reads the payload raw into p, after checking that it holds each of
// the required fields and that none of them is null, unless its name ends
// in ? to say the schema allows null. An absent or null payload is an empty
// object.
func decode(raw json.RawMessage, p any, required ...string) error {
	if isNull(raw) {
		raw = json.RawMessage("{}")
	}
	if len(required) > 0 {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return badRequest("the payload must be an object")
		}
		for _, k := range required {
			name, mayBeNull := strings.CutSuffix(k, "?")
			v, ok := fields[name]
			if !ok {
				return badRequest(name + " is required")
			}
			if !mayBeNull && isNull(v) {
				return badRequest(name + " must not be null")
			}
		}
	}
	if err := json.Unmarshal(raw, p); err != nil {
		return badRequest(err.Error())
	}
	return nil
}

// checkObject checks that a payload with no fields to read is absent, null
// or an object.
func checkObject(raw json.RawMessage) error {
	if isNull(raw) {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return badRequest("the payload must be an object")
	}
	return nil
}

// isNull reports whether raw is absent or JSON null.
func isNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || string(t) == "null"
}

// result returns r as a handler result: nil, sent as {}, when r is nil.
func result[T any](r *T, err error) (any, error) {
	if err != nil || r == nil {
		return nil, err
	}
	return r, nil
}

func badRequest(msg string) error {
	return rex.NewError(rex.CodeBadRequest, msg, 400)
}
