package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os/user"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

var currentAccount = func() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}()

// Client is one control connection.
type Client struct {
	ID          string
	s           *Server
	principal   map[string]any
	connectedAt time.Time
	out         *outbox
	revision    int // the API revision agreed in the welcome

	mu              sync.Mutex
	info            map[string]any       // the hello's client object; replaced, never changed in place
	actions         []map[string]any     // client-declared actions from client.keymap
	actionsDeclared bool                 // whether client.keymap explicitly declared actions
	attached        map[string]time.Time // session id -> when it attached
	attachAll       bool
	eventAll        bool // attach_all with event_scope "all"
}

func cloneActions(actions []map[string]any) []map[string]any {
	if len(actions) == 0 {
		return nil
	}
	cp := make([]map[string]any, len(actions))
	for i, a := range actions {
		cp[i] = maps.Clone(a)
	}
	return cp
}

// SetActions replaces the client's declared actions from client.keymap.
func (c *Client) SetActions(actions []map[string]any) {
	cp := cloneActions(actions)
	c.mu.Lock()
	c.actions = cp
	c.actionsDeclared = true
	c.mu.Unlock()
}

// HasDeclaredActions reports whether the client has explicitly declared its
// actions via SetActions (even if empty).
func (c *Client) HasDeclaredActions() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.actionsDeclared
}

// ActionsState returns a copy of the client's declared actions and whether
// they were explicitly declared.
func (c *Client) ActionsState() ([]map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneActions(c.actions), c.actionsDeclared
}

// Actions returns a copy of the client's declared actions.
func (c *Client) Actions() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneActions(c.actions)
}

// SendEvent queues a top-level event directly to this client.
func (c *Client) SendEvent(typ string, payload map[string]any) {
	c.push(map[string]any{"type": typ, "payload": payload})
}

// Info is the client object from the hello, with the label client.set_label
// last set. Callers must not change it.
func (c *Client) Info() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

func (c *Client) Principal() map[string]any { return c.principal }

// Revision is the API revision the connection agreed on. Every message on
// it takes that revision's shapes.
func (c *Client) Revision() int { return c.revision }

// Attached reports whether the client attached to the session itself, by
// session.attach or session.bootstrap. Attaching to every session does not
// count: data connections and block ownership need a session attachment.
func (c *Client) Attached(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.attached[sid]
	return ok
}

// Describe is the client as a client.list item. With sid set it is a
// session.list_clients item: connected_at is when the client attached and
// there are no session_ids.
func (c *Client) Describe(sid string) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := map[string]any{
		"client_id":        c.ID,
		"principal":        c.principal,
		"info":             c.info,
		"connected_at":     stamp(c.connectedAt),
		"connection_state": "connected",
	}
	if sid != "" {
		m["connected_at"] = stamp(c.attached[sid])
		return m
	}
	var ids []string
	for id := range c.attached {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		m["session_ids"] = ids
	}
	return m
}

// wants: events of a session, other than block_event, go to clients
// attached to it or to every session.
func (c *Client) wants(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.attached[sid]
	return c.attachAll || ok
}

// wantsBlockEvents: block_event goes to clients attached to the session or
// attached to everything with event_scope "all".
func (c *Client) wantsBlockEvents(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.attached[sid]
	return c.eventAll || ok
}

func (c *Client) isAttachAll() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attachAll
}

func (c *Client) wantsAll() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.eventAll
}

func (c *Client) write(v any) error {
	b, err := marshal(v)
	if err != nil {
		return err
	}
	c.out.send(b)
	return nil
}

// push queues an event with the connection's next seq; it never waits for
// the client.
func (c *Client) push(payload any) {
	seq := c.out.event(payload)
	if c.s.Trace {
		c.s.tracef("event client=%s seq=%d %v", c.ID, seq, payload)
	}
}

func (s *Server) principalOf(r *http.Request) map[string]any {
	if s.PrincipalFunc != nil {
		if p := s.PrincipalFunc(r); p != nil {
			return p
		}
	}
	return principal(r)
}

func (s *Server) tracef(format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Debug(fmt.Sprintf(format, args...))
		return
	}
	log.Printf(format, args...)
}

func (s *Server) errorf(format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Error(fmt.Sprintf(format, args...))
		return
	}
	log.Printf(format, args...)
}

// principal is how the caller of r is shown. The server does no
// authentication, so every principal is anonymous. A caller on a Unix socket
// has no network address, and Rex leaves remote_addr out for it.
func principal(r *http.Request) map[string]any {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && a.Network() == "unix" {
		return map[string]any{"kind": "anonymous", "transport": "unix", "display": "unix socket"}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return map[string]any{"kind": "anonymous", "transport": "tcp", "display": host, "remote_addr": r.RemoteAddr}
}

func stamp(t time.Time) string { return t.Format(time.RFC3339Nano) }

// AttachAll records session.attach_all or the attach_all part of
// session.bootstrap. The scope must be "session" or "all".
func (s *Server) AttachAll(c *Client, scope string) error {
	if scope != "all" && scope != "session" {
		return rex.NewError(rex.CodeBadRequest, `event_scope must be "all" or "session"`, 400)
	}
	c.mu.Lock()
	c.attachAll = true
	c.eventAll = c.eventAll || scope == "all"
	c.mu.Unlock()
	return nil
}

// Attach records that c attached to the session. The first attach sends
// client_connected to the session, the attaching client included.
func (s *Server) Attach(c *Client, sid string) {
	c.mu.Lock()
	at, again := c.attached[sid]
	if !again {
		at = time.Now()
		c.attached[sid] = at
	}
	c.mu.Unlock()
	if !again {
		s.SessionEvent(sid, "client_connected",
			map[string]any{
				"client_id":    c.ID,
				"principal":    c.principal,
				"connected_at": stamp(at),
			})
	}
}

// Detach ends c's attachment to the session, revokes the data tickets it
// was issued for the session and sends client_disconnected.
func (s *Server) Detach(c *Client, sid string) {
	s.detach(c, sid, true)
}

func (s *Server) detach(c *Client, sid string, callHook bool) {
	c.mu.Lock()
	_, was := c.attached[sid]
	delete(c.attached, sid)
	c.mu.Unlock()
	s.mu.Lock()
	maps.DeleteFunc(s.tickets, func(_ string, t ticket) bool {
		return t.client == c && (t.serve != nil || t.upload != nil) && t.req.SessionID == sid
	})
	if callHook {
		s.cancelSessionStreamsLocked(c.ID, sid)
	}
	s.mu.Unlock()
	if was {
		s.SessionEvent(sid, "client_disconnected", map[string]any{"client_id": c.ID, "principal": c.principal})
		if callHook && s.OnDetach != nil {
			s.OnDetach(c, sid)
		}
	}
}

// joined tells event_scope "all" clients that c connected.
func (s *Server) joined(c *Client) {
	ev := map[string]any{"type": "client_joined", "payload": map[string]any{"client": c.Describe("")}}
	for _, o := range s.Clients() {
		if o != c && o.wantsAll() {
			o.push(ev)
		}
	}
}

// left ends c's attachments and tells event_scope "all" clients it is gone.
func (s *Server) left(c *Client) {
	c.mu.Lock()
	var sids []string
	for sid := range c.attached {
		sids = append(sids, sid)
	}
	c.mu.Unlock()
	for _, sid := range sids {
		s.detach(c, sid, false)
	}
	s.Emit("client_left", "", map[string]any{"client_id": c.ID})
}

func whoami(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
	out := map[string]any{"principal": c.principal}
	if currentAccount != "" {
		out["account"] = currentAccount
	}
	return out, nil
}

// setLabel sets the client's info.label; an empty label removes it.
func setLabel(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
	var p struct {
		Label string `json:"label"`
	}
	if err := decode(payload, &p); err != nil {
		return nil, err
	}
	c.mu.Lock()
	info := map[string]any{}
	maps.Copy(info, c.info)
	if p.Label != "" {
		info["label"] = p.Label
	} else {
		delete(info, "label")
	}
	c.info = info
	c.mu.Unlock()
	c.s.Emit("client_changed", "", map[string]any{"client": c.Describe("")})
	return map[string]any{}, nil
}

// clientList lists clients, optionally only those attached to session_id
// and those whose info.kind is in kinds.
func (s *Server) clientList(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"session_id"`
		Kinds     []any  `json:"kinds"`
	}
	if err := decode(payload, &p); err != nil {
		return nil, err
	}
	kinds := map[string]bool{}
	for _, k := range p.Kinds {
		if k, ok := k.(string); ok {
			kinds[k] = true
		}
	}
	out := []map[string]any{}
	for _, o := range s.Clients() {
		if p.SessionID != "" && !o.Attached(p.SessionID) {
			continue
		}
		d := o.Describe("")
		if kind, _ := d["info"].(map[string]any)["kind"].(string); len(kinds) > 0 && !kinds[kind] {
			continue
		}
		out = append(out, d)
	}
	return map[string]any{"clients": out}, nil
}

func (s *Server) sessionDetach(ctx context.Context, c *Client, payload json.RawMessage) (any, error) {
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := decode(payload, &p); err != nil {
		return nil, err
	}
	s.Detach(c, p.SessionID)
	return nil, nil
}

// decode reads the payload raw into v, after checking that it holds each of
// the required fields and that none of them is null, unless its name ends
// in ? to say the schema allows null. An absent or null payload is an empty
// object.
func decode(raw json.RawMessage, v any, required ...string) error {
	return decodeWith(raw, v, func(name string) error {
		return badRequest(name + " is required")
	}, required...)
}

// decodeSchema reads raw into v like decode, but reports a missing required
// field the way Rex 1.1.0-preview.4 validates a viewer action's input:
// validating input: validating root: required: missing properties: ["name"].
func decodeSchema(raw json.RawMessage, v any, required ...string) error {
	return decodeWith(raw, v, func(name string) error {
		return badRequest(fmt.Sprintf(`validating input: validating root: required: missing properties: [%q]`, name))
	}, required...)
}

func decodeWith(raw json.RawMessage, v any, missing func(string) error, required ...string) error {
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
			val, ok := fields[name]
			if !ok {
				return missing(name)
			}
			if !mayBeNull && isNull(val) {
				return badRequest(name + " must not be null")
			}
		}
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return badRequest(err.Error())
	}
	return nil
}
