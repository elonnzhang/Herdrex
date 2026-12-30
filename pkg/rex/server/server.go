// Package server serves Rex's control protocol rex.control.v1 and data
// protocol rex.data.terminal.v1. It does the parts every
// Rex server shares: the hello and welcome, per-connection event seq and the
// seq of responses, attachments and the events they select, client presence,
// and data tickets and handshakes. Handlers registered with Handle decide
// what each method does.
//
// Requests on one connection run one at a time in arrival order. The server does
// no authentication. Listen on loopback, or put a check on the caller's
// address in front of it. It refuses a browser handshake, one with an Origin
// header, whose Host is not an IP address or localhost.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Handler serves one method. payload is the request's raw payload, nil when
// absent. A *rex.Error is sent as is; any other error becomes a conflict.
// A nil result is sent as {}.
type Handler func(ctx context.Context, c *Client, payload json.RawMessage) (any, error)

type Server struct {
	// Data checks a data.connect request, without side effects. On success
	// it returns the function that serves the data connection that redeems
	// the ticket. When nil, data.connect fails with not_found.
	Data func(ctx context.Context, c *Client, r DataRequest) (func(ctx context.Context, st *DataStream), error)

	// Uploads checks a data.connect request for a ref that takes bytes on
	// rex.data.bytes.v1, such as a viewer's drop: ref. It returns the
	// function that serves the connection, or nil to leave the request to
	// Data. When nil, data.connect serves no such refs.
	Uploads func(ctx context.Context, c *Client, r DataRequest) (func(ctx context.Context, st *UploadStream), error)

	// OnDisconnect runs after a client is gone: its attachments are ended
	// and other clients told.
	OnDisconnect func(c *Client)

	// OnDetach runs after a client detaches from one session.
	OnDetach func(c *Client, sid string)

	// Trace logs every request with its payload and every event, so the log
	// holds what clients type and paste. Leave it off except for debugging.
	Trace bool

	// Logger receives structured server logs when non-nil. When nil, server
	// logs fall back to the standard log package.
	Logger *slog.Logger

	// PrincipalFunc extracts the caller principal from an incoming WebSocket
	// HTTP request. When nil, connections are recorded as anonymous using
	// their transport (unix socket or TCP remote address).
	PrincipalFunc func(*http.Request) map[string]any

	mu           sync.Mutex
	handlers     map[string]Handler
	since        map[string]int // the first API revision that has a method
	clients      map[*Client]struct{}
	reconnects   map[string]savedClient
	tickets      map[string]ticket
	ticketSweep  time.Time
	streams      map[[16]byte]*resumableStream
	streamKeep   time.Duration // optional override for tests; 0 uses defaultStreamKeep
	streamBufCap int           // optional override for tests; 0 uses defaultStreamBufCap
	help         helpCatalog
	idem         idempotency
	focus        focusHistory
}

const reconnectTTL = 60 * time.Second

type savedClient struct {
	id              string
	principal       string
	actions         []map[string]any
	actionsDeclared bool
	expires         time.Time
}

// New returns a server with the built-in methods: server.whoami,
// client.set_label, client.list, session.detach and data.connect.
func New() *Server {
	s := &Server{
		handlers:   map[string]Handler{},
		since:      map[string]int{},
		clients:    map[*Client]struct{}{},
		reconnects: map[string]savedClient{},
		tickets:    map[string]ticket{},
		streams:    map[[16]byte]*resumableStream{},
	}
	s.Handle("server.whoami", whoami)
	s.Handle("client.set_label", setLabel)
	s.Handle("client.list", s.clientList)
	s.Handle("session.detach", s.sessionDetach)
	s.Handle("data.connect", s.dataConnect)
	s.Handle("help.all", s.helpAll)
	return s
}

// Handle registers a method, replacing any handler it had.
func (s *Server) Handle(method string, h Handler) {
	s.HandleSince(method, 0, h)
}

// HandleSince registers a method that API revision rev added. A connection
// at an older revision gets revision_too_low, as from the real server.
func (s *Server) HandleSince(method string, rev int, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[method] = h
	s.since[method] = rev
}

// ServeHTTP serves /api/control, /api/data, /api/help and /llms.txt.
// forwardedForKey is the context key of a request frame's forwarded_for.
type forwardedForKey struct{}

// ForwardedFor returns the request frame's forwarded_for as the caller sent
// it: empty, or the client:c-NNN ID naming the client the request is for.
func ForwardedFor(ctx context.Context) string {
	v, _ := ctx.Value(forwardedForKey{}).(string)
	return v
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/control":
		s.serveControl(w, r)
	case "/api/data":
		s.serveData(w, r)
	case "/api/help":
		s.serveHelp(w, r)
	case "/llms.txt":
		s.serveLLMsTxt(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveControl(w http.ResponseWriter, r *http.Request) {
	if !trustedHost(w, r) {
		return
	}
	// Match the real Rex server by negotiating permessage-deflate without
	// context takeover when offered; Rex.app over HTTP (CFNetwork) closes
	// with 1009 on uncompressed control messages larger than 64 KiB, such
	// as block_creator.list.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{rex.ControlProtocol},
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != rex.ControlProtocol {
		conn.Close(websocket.StatusProtocolError, "protocol error")
		return
	}
	conn.SetReadLimit(rex.MaxMessageBytes)
	c := &Client{
		ID:        "client:" + uuid.NewString(),
		s:         s,
		out:       newOutbox(),
		attached:  map[string]time.Time{},
		principal: s.principalOf(r), connectedAt: time.Now(),
	}
	ctx := r.Context()
	hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	typ, data, err := conn.Read(hctx)
	cancel()
	var hello rex.Hello
	if err != nil || typ != websocket.MessageText || json.Unmarshal(data, &hello) != nil || hello.Type != "hello" {
		conn.Close(websocket.StatusProtocolError, "protocol error")
		return
	}
	revision := min(hello.APIRevision, rex.APIRevision)
	if revision < max(hello.APIMinRevision, rex.APIMinRevision) {
		side := "client"
		if hello.APIMinRevision > rex.APIRevision {
			side = "server"
		}
		conn.Close(websocket.StatusPolicyViolation, "no common API revision: update the "+side)
		return
	}
	c.revision = revision
	resumed := false
	if hello.ReconnectToken != "" {
		now := time.Now()
		pkey := principalKey(c.principal)
		s.mu.Lock()
		maps.DeleteFunc(s.reconnects, func(_ string, sc savedClient) bool { return !now.Before(sc.expires) })
		if saved, ok := s.reconnects[hello.ReconnectToken]; ok && saved.principal == pkey {
			inUse := false
			for existing := range s.clients {
				if existing.ID == saved.id {
					inUse = true
					break
				}
			}
			if !inUse {
				delete(s.reconnects, hello.ReconnectToken)
				c.ID = saved.id
				c.actions = saved.actions
				c.actionsDeclared = saved.actionsDeclared
				resumed = true
			}
		}
		s.mu.Unlock()
	}
	if s.Trace {
		s.tracef("hello client=%s api_revision=%d api_min_revision=%d -> revision %d resumed=%v", c.ID, hello.APIRevision, hello.APIMinRevision, revision, resumed)
	}
	go c.out.run(conn)
	defer c.out.close(websocket.StatusNormalClosure, "")
	tok := make([]byte, 16)
	rand.Read(tok)
	tokenStr := base64.RawURLEncoding.EncodeToString(tok)
	c.write(map[string]any{
		"type":     "welcome",
		"protocol": rex.ControlProtocol,
		"limits":   map[string]any{"max_message_bytes": rex.MaxMessageBytes},
		"client": map[string]any{
			"id":              c.ID,
			"reconnect_token": tokenStr,
			"resumed":         resumed,
		},
		"api_revision":        revision,
		"api_server_revision": rex.APIRevision,
		"api_min_revision":    rex.APIMinRevision,
	})
	c.info = hello.Client
	if c.info == nil {
		c.info = map[string]any{}
	}
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.mu.Unlock()
	s.joined(c)
	defer func() {
		s.mu.Lock()
		delete(s.clients, c)
		maps.DeleteFunc(s.tickets, func(_ string, t ticket) bool { return t.client == c })
		s.cancelLiveStreamsLocked(c.ID)
		s.mu.Unlock()
		acts, declared := c.ActionsState()
		s.left(c)
		if s.OnDisconnect != nil {
			s.OnDisconnect(c)
		}
		now := time.Now()
		s.mu.Lock()
		maps.DeleteFunc(s.reconnects, func(_ string, sc savedClient) bool { return !now.Before(sc.expires) })
		inUse := false
		for existing := range s.clients {
			if existing.ID == c.ID {
				inUse = true
				break
			}
		}
		if !inUse {
			s.reconnects[tokenStr] = savedClient{
				id:              c.ID,
				principal:       principalKey(c.principal),
				actions:         acts,
				actionsDeclared: declared,
				expires:         now.Add(reconnectTTL),
			}
		}
		s.mu.Unlock()
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			conn.Close(websocket.StatusUnsupportedData, "protocol error")
			return
		}
		var req rex.Request
		if json.Unmarshal(data, &req) != nil || req.ID == "" || req.Method == "" {
			conn.Close(websocket.StatusProtocolError, "protocol error")
			return
		}
		if req.Method == "client.reply" || req.Method == "client.perform" {
			go s.dispatch(ctx, c, req)
			continue
		}
		s.dispatch(ctx, c, req) // in order: Rex requires it for block.event and others
	}
}

// A typed response keeps Rex's envelope order and encodes generated
// results directly into the same buffer. Dynamic handlers still need
// marshal's ordering for nested maps.
type response struct {
	Type    string     `json:"type"`
	ID      string     `json:"id"`
	Seq     uint64     `json:"seq"`
	Payload any        `json:"payload,omitempty"`
	Error   *rex.Error `json:"error,omitempty"`
}

func (r response) encode() ([]byte, error) {
	switch r.Payload.(type) {
	case map[string]any, []any:
		return marshal(map[string]any{"type": r.Type, "id": r.ID, "seq": r.Seq, "payload": r.Payload})
	}
	return json.Marshal(r)
}

func (s *Server) dispatch(ctx context.Context, c *Client, req rex.Request) {
	out := response{Type: "response", ID: req.ID}
	s.mu.Lock()
	h, ok := s.handlers[req.Method]
	since := s.since[req.Method]
	s.mu.Unlock()
	if !ok {
		log.Printf("unknown method %q with a %d-byte payload", req.Method, len(req.Payload))
		out.Seq = c.out.lastSeq()
		out.Error = rex.NewError(rex.CodeMethodNotFound, "unknown method "+req.Method, 404)
		c.write(out)
		return
	}
	if c.revision < since {
		out.Seq = c.out.lastSeq()
		out.Error = rex.NewError(rex.CodeRevisionTooLow, fmt.Sprintf(
			"method %q needs API revision %d, but this connection uses revision %d (the server supports %d to %d)",
			req.Method, since, c.revision, rex.APIMinRevision, rex.APIRevision), 400)
		c.write(out)
		return
	}
	timeout := 15 * time.Second
	if req.Method == "client.perform" {
		timeout = 35 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cctx = context.WithValue(cctx, forwardedForKey{}, req.ForwardedFor)
	// The response seq is the last event queued before the request started,
	// so events the handler itself emits are still applied by the client.
	out.Seq = c.out.lastSeq()
	res, err := h(cctx, c, req.Payload)
	if s.Trace {
		s.tracef("req client=%s %s %s %s -> seq=%v err=%v", c.ID, req.ID, req.Method, req.Payload, out.Seq, err)
	}
	if err != nil {
		if re, ok := err.(*rex.Error); ok {
			out.Error = re
		} else {
			out.Error = rex.NewError(rex.CodeConflict, err.Error(), 400)
			s.errorf("%s: %v", req.Method, err)
		}
	} else {
		if res == nil {
			res = struct{}{}
		}
		out.Payload = res
	}
	b, err := out.encode()
	if err == nil && len(b) > rex.MaxMessageBytes {
		out.Payload = nil
		out.Error = rex.NewError(rex.CodeTooLarge, "result exceeds the message limit", 413)
		b, err = out.encode()
	}
	if err != nil {
		s.errorf("encode response: %v", err)
		return
	}
	c.out.send(b)
}

// trustedHost answers 403, and reports false, to a browser whose Host is a
// name other than localhost. A browser sends Origin on every WebSocket
// handshake and native Rex clients send none. A page served from a name that
// rebinds to this machine sends that name as both Origin and Host, which
// passes websocket.Accept's same-origin check; an IP address or localhost
// cannot be rebound. A Unix socket's callers are exempt: ssh:// forwards them
// with whatever Host the client chose.
func trustedHost(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Origin") == "" {
		return true
	}
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && a.Network() == "unix" {
		return true
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if _, err := netip.ParseAddr(host); err == nil || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	log.Printf("refused a browser handshake for Host %q from %s: only an IP address or localhost cannot be rebound", r.Host, r.RemoteAddr)
	http.Error(w, "forbidden: a browser may connect only by IP address or localhost", http.StatusForbidden)
	return false
}

// Clients lists the connected clients, oldest first.
func (s *Server) Clients() []*Client {
	s.mu.Lock()
	cs := make([]*Client, 0, len(s.clients))
	for c := range s.clients {
		cs = append(cs, c)
	}
	s.mu.Unlock()
	sort.Slice(cs, func(i, j int) bool { return cs[i].connectedAt.Before(cs[j].connectedAt) })
	return cs
}

// SessionEvent sends a session_event to the clients that get the session's
// events: those attached to it, and those attached to
// every session, which get block_event only with event_scope "all".
func (s *Server) SessionEvent(sid, typ string, payload any) {
	for _, c := range s.Clients() {
		c.SessionEvent(sid, typ, payload)
	}
}

// SessionEvent delivers an event to this client under its session subscription.
func (c *Client) SessionEvent(sid, typ string, payload any) {
	if typ == "block_event" && c.wantsBlockEvents(sid) || typ != "block_event" && c.wants(sid) {
		c.push(map[string]any{"type": "session_event", "payload": map[string]any{
			"session_id": sid,
			"event":      map[string]any{"type": typ, "payload": payload},
		}})
	}
}

// Emit sends a top-level event to its subscribers. sid is the session the
// event is about, or empty. It sends session_destroyed to those attached to the session or to every
// session; keymap_changed and hosts_changed to everyone; client_joined,
// client_changed and client_left to event_scope "all"; anything else, such as session_created
// and session_moved, to clients attached to every session.
func (s *Server) Emit(typ, sid string, payload any) {
	msg := map[string]any{"type": typ, "payload": payload}
	for _, c := range s.Clients() {
		var ok bool
		switch typ {
		case "session_destroyed":
			ok = c.wants(sid)
		case "keymap_changed", "hosts_changed":
			ok = true
		case "client_joined", "client_left", "client_changed", "client_performed":
			ok = c.wantsAll()
		default:
			ok = c.isAttachAll()
		}
		if ok {
			c.push(msg)
		}
	}
}

// keyRank orders envelope keys the way the real Rex server writes them:
// tag and routing fields first, the body last.
var keyRank = map[string]int{"type": -4, "id": -3, "seq": -2, "session_id": -1, "payload": 1, "error": 1}

// marshal works like json.Marshal, but orders map keys by keyRank and then
// by name, so messages match the real server's field order.
func marshal(v any) ([]byte, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keyRank[keys[i]] != keyRank[keys[j]] {
				return keyRank[keys[i]] < keyRank[keys[j]]
			}
			return keys[i] < keys[j]
		})
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			vb, err := marshal(x[k])
			if err != nil {
				return nil, err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')
		return buf.Bytes(), nil
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			eb, err := marshal(e)
			if err != nil {
				return nil, err
			}
			buf.Write(eb)
		}
		buf.WriteByte(']')
		return buf.Bytes(), nil
	}
	return json.Marshal(v)
}
