// Package client is a Rex client for rex.control.v1, rex.data.terminal.v1,
// and rex.data.bytes.v1. It works with the real Rex server over its Unix
// socket and with any server on HTTP, such as Herdrex or custom servers built
// with pkg/rex/server.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/coder/websocket"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// Options configure Dial and fill the hello handshake.
type Options struct {
	Kind    string // app, cli, agent or other (the default)
	Name    string // defaults to "rex-go"
	Version string
	Label   string
	// APIRevision is the newest revision to offer; 0 offers rex.APIRevision.
	APIRevision int
	// APIMinRevision is the oldest revision acceptable to this client;
	// 0 leaves it unset so the server accepts down to its minimum.
	APIMinRevision int
	// ReconnectToken resumes a previous client session within the server's
	// reconnect window.
	ReconnectToken string
	// HTTPClient overrides the HTTP client used for WebSocket handshakes.
	// When nil and DialContext is set, a client using DialContext is built.
	HTTPClient *http.Client
	// DialContext supplies a custom network dialer (such as an SSH tunnel or
	// Tailscale dialer) for http/https/ws/wss connections when HTTPClient is nil.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// DisableEvents discards incoming server events instead of queuing them.
	// Use this for RPC-only clients that never read Events().
	DisableEvents bool
	// EventBuffer bounds the internal event queue when > 0. When full, the
	// oldest queued event is dropped (and OnEventDrop is called if non-nil).
	// When 0, events queue without bound until taken.
	EventBuffer int
	// OnEventDrop is called synchronously when an event is dropped due to
	// EventBuffer being full.
	OnEventDrop func(Event)
}

// Event is an event message. Seq counts the connection's events from 1.
type Event struct {
	Seq uint64
	rex.Event
}

// Decode parses the event payload into a typed api event struct
// (*api.SessionCreated, *api.SessionDestroyed, *api.SessionMoved,
// *api.DecodedSessionEvent, or *api.UnknownEvent).
func (e Event) Decode() (any, error) {
	return api.ParseEvent(e.Event)
}

// CloseError is how the server closed a connection.
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string { return fmt.Sprintf("closed: %d %s", e.Code, e.Reason) }

// Conn is a Rex control connection with categorized typed API clients.
type Conn struct {
	// Welcome is the server's first message: the client ID, the limits and
	// the API revision of the connection.
	Welcome rex.Welcome

	// Categorized typed RPC clients bound to this connection.
	Server    ServerClient
	Platform  PlatformClient
	Session   SessionClient
	Window    WindowClient
	Block     BlockClient
	Layer     LayerClient
	Focus     FocusClient
	Ownership OwnershipClient
	Client    ClientService
	Hosts     HostsClient
	Target    TargetClient
	Terminals TerminalClient
	Viewers   ViewerClient

	base          string       // ws:// or wss:// URL of the server
	http          *http.Client // dials the Unix socket or custom transport, or nil
	ws            *websocket.Conn
	n             atomic.Uint64
	disableEvents bool
	eventBuffer   int
	onEventDrop   func(Event)

	mu      sync.Mutex
	cond    *sync.Cond
	pending map[string]chan rex.Response
	queue   []Event
	err     error // why the connection ended
	ended   bool
	closed  bool          // Close was called
	closing chan struct{} // closed by Close
	events  chan Event
	done    chan struct{}
}

// DialEnv connects to the Rex server named by the REX_SERVER environment
// variable, which Rex sets inside managed terminals.
func DialEnv(ctx context.Context, opts *Options) (*Conn, error) {
	addr := strings.TrimSpace(os.Getenv("REX_SERVER"))
	if addr == "" {
		return nil, errors.New("REX_SERVER is not set")
	}
	return Dial(ctx, addr, opts)
}

// Dial connects to a server and does the hello. server is unix:///path for
// a Unix socket (as rex server status prints it), http://host:port or
// https://host:port.
func Dial(ctx context.Context, server string, opts *Options) (*Conn, error) {
	if opts == nil {
		opts = &Options{}
	}
	c := &Conn{
		pending:       map[string]chan rex.Response{},
		events:        make(chan Event),
		closing:       make(chan struct{}),
		done:          make(chan struct{}),
		disableEvents: opts.DisableEvents,
		eventBuffer:   opts.EventBuffer,
		onEventDrop:   opts.OnEventDrop,
	}
	c.cond = sync.NewCond(&c.mu)
	c.initServices()

	u, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "unix":
		path := u.Path
		c.base = "ws://rex"
		if opts.HTTPClient != nil {
			c.http = opts.HTTPClient
		} else {
			c.http = &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", path)
				},
			}}
		}
	case "http", "ws":
		c.base = "ws://" + u.Host
		c.http = customHTTPClient(opts)
	case "https", "wss":
		c.base = "wss://" + u.Host
		c.http = customHTTPClient(opts)
	default:
		return nil, fmt.Errorf("rex server %q: want unix, http or https", server)
	}
	c.ws, _, err = websocket.Dial(ctx, c.base+"/api/control", &websocket.DialOptions{
		HTTPClient: c.http, Subprotocols: []string{rex.ControlProtocol},
	})
	if err != nil {
		return nil, err
	}
	if err := c.hello(ctx, opts); err != nil {
		c.ws.CloseNow()
		return nil, err
	}
	go c.read()
	go c.pump()
	return c, nil
}

func customHTTPClient(opts *Options) *http.Client {
	if opts.HTTPClient != nil {
		return opts.HTTPClient
	}
	if opts.DialContext != nil {
		return &http.Client{Transport: &http.Transport{
			DialContext: opts.DialContext,
		}}
	}
	return nil
}

func (c *Conn) hello(ctx context.Context, opts *Options) error {
	info := map[string]any{"kind": opts.Kind, "platform": platform(), "name": opts.Name}
	if opts.Kind == "" {
		info["kind"] = "other"
	}
	if opts.Name == "" {
		info["name"] = "rex-go"
	}
	if opts.Version != "" {
		info["version"] = opts.Version
	}
	if opts.Label != "" {
		info["label"] = opts.Label
	}
	rev := opts.APIRevision
	if rev == 0 {
		rev = rex.APIRevision
	}
	b, _ := json.Marshal(rex.Hello{
		Type:           "hello",
		APIRevision:    rev,
		APIMinRevision: opts.APIMinRevision,
		ReconnectToken: opts.ReconnectToken,
		Client:         info,
	})
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return err
	}
	_, data, err := c.ws.Read(ctx)
	if err != nil {
		return closeErr(err)
	}
	if err := json.Unmarshal(data, &c.Welcome); err != nil {
		return err
	}
	if c.Welcome.Type != "welcome" || c.Welcome.Protocol != rex.ControlProtocol {
		return fmt.Errorf("first message is %.100s, not a welcome", data)
	}
	limit := c.Welcome.Limits.MaxMessageBytes
	if limit <= 0 {
		limit = rex.MaxMessageBytes
	}
	c.ws.SetReadLimit(int64(limit))
	return nil
}

func platform() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "linux", "windows", "freebsd":
		return runtime.GOOS
	}
	return "other"
}

// Call sends a request and decodes the result into out, which may be nil.
// A failed request returns its *rex.Error.
func (c *Conn) Call(ctx context.Context, method string, payload, out any) error {
	r, err := c.Do(ctx, method, payload)
	if err != nil {
		return err
	}
	if r.Error != nil {
		return r.Error
	}
	if out != nil && len(r.Payload) > 0 {
		return json.Unmarshal(r.Payload, out)
	}
	return nil
}

// Do sends a request and returns the response, failed or not. To merge
// results and events, apply the result, drop events with seq up to the
// response's Seq, and apply later ones.
func (c *Conn) Do(ctx context.Context, method string, payload any) (*rex.Response, error) {
	return c.do(ctx, "", method, payload)
}

// CallForwarded is Call with the request frame's forwarded_for set, as a
// client forwarding a request for another client does.
func (c *Conn) CallForwarded(ctx context.Context, forwardedFor, method string, payload, out any) error {
	r, err := c.DoForwarded(ctx, forwardedFor, method, payload)
	if err != nil {
		return err
	}
	if r.Error != nil {
		return r.Error
	}
	if out != nil && len(r.Payload) > 0 {
		return json.Unmarshal(r.Payload, out)
	}
	return nil
}

// DoForwarded is Do with the request frame's forwarded_for set.
func (c *Conn) DoForwarded(ctx context.Context, forwardedFor, method string, payload any) (*rex.Response, error) {
	return c.do(ctx, forwardedFor, method, payload)
}

func (c *Conn) do(ctx context.Context, forwardedFor, method string, payload any) (*rex.Response, error) {
	id := strconv.FormatUint(c.n.Add(1), 10)
	req := map[string]any{"type": "request", "id": id, "method": method}
	if forwardedFor != "" {
		req["forwarded_for"] = forwardedFor
	}
	if payload != nil {
		req["payload"] = payload
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan rex.Response, 1)
	c.mu.Lock()
	if c.ended {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		return &r, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return nil, c.err
	}
}

// Events delivers the connection's events in order. It closes after the
// connection ends and every event was taken, or at Close.
func (c *Conn) Events() <-chan Event { return c.events }

// Err is why the connection ended, or nil while it is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection with a normal close.
func (c *Conn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closing)
		c.cond.Broadcast()
	}
	c.mu.Unlock()
	return c.ws.Close(websocket.StatusNormalClosure, "")
}

func (c *Conn) read() {
	var err error
	for {
		var data []byte
		var typ websocket.MessageType
		typ, data, err = c.ws.Read(context.Background())
		if err != nil {
			break
		}
		if typ != websocket.MessageText {
			continue
		}
		var m rex.Response // an event has the same type, seq and payload fields
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type { // other types are skipped, as the protocol asks
		case "response":
			c.mu.Lock()
			ch := c.pending[m.ID]
			c.mu.Unlock()
			if ch != nil {
				select { // buffered for one; a repeated id is dropped
				case ch <- m:
				default:
				}
			}
		case "event":
			if c.disableEvents {
				continue
			}
			var e rex.Event
			if json.Unmarshal(m.Payload, &e) != nil {
				continue
			}
			ev := Event{Seq: m.Seq, Event: e}
			var dropped *Event
			c.mu.Lock()
			if c.eventBuffer > 0 && len(c.queue) >= c.eventBuffer {
				d := c.queue[0]
				dropped = &d
				c.queue = append(c.queue[1:], ev)
			} else {
				c.queue = append(c.queue, ev)
			}
			c.cond.Broadcast()
			c.mu.Unlock()
			if dropped != nil && c.onEventDrop != nil {
				c.onEventDrop(*dropped)
			}
		}
	}
	c.mu.Lock()
	c.err, c.ended = closeErr(err), true
	c.cond.Broadcast()
	c.mu.Unlock()
	close(c.done)
}

// pump hands queued events to Events, so a slow reader never holds up
// responses.
func (c *Conn) pump() {
	defer close(c.events)
	for {
		c.mu.Lock()
		for len(c.queue) == 0 && !c.ended && !c.closed {
			c.cond.Wait()
		}
		if c.closed || len(c.queue) == 0 {
			c.mu.Unlock()
			return
		}
		e := c.queue[0]
		c.queue = c.queue[1:]
		c.mu.Unlock()
		select {
		case c.events <- e:
		case <-c.closing:
			return
		}
	}
}

func closeErr(err error) error {
	if ce, ok := errors.AsType[websocket.CloseError](err); ok {
		return &CloseError{Code: int(ce.Code), Reason: ce.Reason}
	}
	return err
}
