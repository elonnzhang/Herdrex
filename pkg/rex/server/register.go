package server

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// blockHandler serves one terminal block method; raw is the call's args.
type blockHandler func(ctx context.Context, c *Client, t api.BlockTarget, raw json.RawMessage) (any, error)

// RegisterOption configures how Server.Register wires a Backend.
type RegisterOption func(*registerConfig)

type registerConfig struct {
	middlewares []func(method string, h Handler) Handler
	help        []byte
	hasHelp     bool
}

// WithMiddleware wraps every registered control handler (excluding block
// methods) before it is installed on the server. Middlewares are applied in
// the order provided.
func WithMiddleware(mw func(method string, h Handler) Handler) RegisterOption {
	return func(cfg *registerConfig) {
		if mw != nil {
			cfg.middlewares = append(cfg.middlewares, mw)
		}
	}
}

// WithHelp overrides the schema document installed for help.all. When not
// set, Register installs api.HelpJSON.
func WithHelp(catalog []byte) RegisterOption {
	return func(cfg *registerConfig) {
		cfg.help = catalog
		cfg.hasHelp = true
	}
}

// NewWithBackend returns a new Server with b registered on it.
func NewWithBackend(b Backend, opts ...RegisterOption) (*Server, error) {
	s := New()
	if err := s.Register(b, opts...); err != nil {
		return nil, err
	}
	return s, nil
}

// Register serves b on s: every Rex call in api.Methods that Server does not
// answer itself, block.method and the top-level form of each terminal method,
// data streams, and disconnect/detach hooks.
func (s *Server) Register(b Backend, opts ...RegisterOption) error {
	var cfg registerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	s.Data = b.DataSource
	if u, ok := b.(DataUploads); ok {
		s.Uploads = u.DataUpload
	}
	s.OnDisconnect = b.ClientGone
	s.OnDetach = b.ClientDetached
	for _, m := range api.Methods {
		if m.ServedBy != "" || m.BlockMethod {
			continue
		}
		h := handlers[m.Rex](b)
		for _, mw := range cfg.middlewares {
			h = mw(m.Rex, h)
		}
		if m.Idempotent {
			s.HandleIdempotent(m.Rex, m.Since, h)
		} else {
			s.HandleSince(m.Rex, m.Since, h)
		}
	}
	blocks := blocksOf(b)
	for creator, methods := range blocks {
		for name := range methods {
			s.Handle(creator+"."+name, topLevel(routed(b, blocks, creator+"."+name)))
		}
	}
	s.Handle("block.method", blockMethod(b, blocks))
	catalog := api.HelpJSON
	if cfg.hasHelp {
		catalog = cfg.help
	}
	if len(catalog) > 0 {
		return s.SetHelp(catalog)
	}
	return nil
}

// DispatchBlockMethod invokes one block method on block t of b by name, with
// or without its creator's prefix. A method the block's creator does not
// serve returns a *rex.Error with code rex.CodeMethodNotFound.
func DispatchBlockMethod(ctx context.Context, b Backend, c *Client, t api.BlockTarget, method string, args json.RawMessage) (any, error) {
	if err := checkObject(args); err != nil {
		return nil, badRequest("args must be an object")
	}
	return routed(b, blocksOf(b), method)(ctx, c, t, args)
}

// routed serves method on whichever block it is called for, by that block's
// creator.
func routed(b Backend, blocks blockTable, method string) blockHandler {
	return func(ctx context.Context, c *Client, t api.BlockTarget, args json.RawMessage) (any, error) {
		creator, err := creatorOf(ctx, b, c, t)
		if err != nil {
			return nil, err
		}
		h := blocks.find(creator, method)
		if h == nil {
			return nil, rex.NewError(rex.CodeMethodNotFound, "block method not supported: "+method, 404)
		}
		return h(ctx, c, t, args)
	}
}

// blockMethod serves block.method: the method names a method of the block's
// creator, with or without the creator's prefix, and args are its arguments.
func blockMethod(b Backend, blocks blockTable) Handler {
	return func(ctx context.Context, c *Client, raw json.RawMessage) (any, error) {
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
		return routed(b, blocks, p.Method)(ctx, c, api.BlockTarget{SessionID: p.SessionID, BlockID: p.BlockID}, p.Args)
	}
}

// topLevel serves a terminal block method called by its full name. Its
// arguments are in args, or else are the payload's fields other than
// session_id and block_id.
func topLevel(h blockHandler) Handler {
	return func(ctx context.Context, c *Client, raw json.RawMessage) (any, error) {
		var fields map[string]json.RawMessage
		if len(raw) > 0 && json.Unmarshal(raw, &fields) != nil {
			return nil, badRequest("the payload must be an object")
		}
		var t api.BlockTarget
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
