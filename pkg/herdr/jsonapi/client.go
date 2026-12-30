package jsonapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net"
	"sync/atomic"
)

// MaxRequest is the longest request line Herdr reads, not counting the
// newline (src/api/server.rs:34). Herdr drops a longer one without a reply.
const MaxRequest = 1 << 20

// MaxReply is the longest reply or event line the client reads, not counting
// the newline. Herdr sets no limit; the largest reply is pane.read of a whole
// scrollback, 10 MB by default (src/config.rs:76), and 64 MiB holds that
// even with every byte escaped to six (\u001b).
const MaxReply = 64 << 20

// ErrTooLarge reports a request over MaxRequest, of which nothing was sent,
// or a reply over MaxReply.
var ErrTooLarge = errors.New("herdr: request too large")

// Error is an error reply from Herdr. Code is a string such as
// pane_not_found or events_lost.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Client calls the JSON API on the socket at Socket. It keeps no connection
// open, so goroutines can share one. Don't copy a Client after first use.
type Client struct {
	Socket string
	n      atomic.Uint64
}

type response struct {
	Result json.RawMessage `json:"result"`
	Error  *Error          `json:"error"`
}

// typed is the type field that every result carries.
type typed struct {
	Type string `json:"type"`
}

// is checks that a result has the type Herdr sends for method.
func (t typed) is(method, want string) error {
	if t.Type != want {
		return fmt.Errorf("%s: result type %q, want %q", method, t.Type, want)
	}
	return nil
}

// marshal encodes v without HTML escaping, which would grow each <, > and &
// to six bytes. Herdr reads plain JSON.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// request encodes one request line, newline included.
func request(id, method string, params any) ([]byte, error) {
	p, err := marshal(params)
	if err != nil {
		return nil, err
	}
	if string(p) == "null" { // nil, or a typed nil such as a nil map
		p = []byte("{}")
	}
	// Write the already encoded params directly. Running them through
	// json.RawMessage would rescan the entire paste for escaping.
	line, err := marshal(struct {
		ID     string `json:"id"`
		Method string `json:"method"`
	}{id, method})
	if err != nil {
		return nil, err
	}
	line = append(line[:len(line)-1], `,"params":`...)
	line = append(line, p...)
	line = append(line, '}')
	if len(line) > MaxRequest {
		return nil, fmt.Errorf("%w: %s request of %d bytes exceeds Herdr's %d byte limit",
			ErrTooLarge, method, len(line), MaxRequest)
	}
	return append(line, '\n'), nil
}

// decode returns the result in a reply line, or the error it carries.
func decode(method string, line []byte) (json.RawMessage, error) {
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	if len(resp.Result) == 0 || string(resp.Result) == "null" {
		return nil, fmt.Errorf("%s: reply has neither result nor error", method)
	}
	return resp.Result, nil
}

// Call sends one request and decodes the result into out (may be nil). Nil
// params go as {}. A Herdr error comes back as *Error, and a request over
// MaxRequest as ErrTooLarge. ctx bounds the whole call, so it also ends
// methods such as events.wait that reply late.
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	line, err := c.exchange(ctx, method, params)
	if err != nil {
		return err
	}
	result, err := decode(method, line)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(result, out)
}

// callResult decodes a known result with its envelope, avoiding a second
// JSON scan and a copy of large snapshots and scrollbacks. Call retains
// its two-stage decode for arbitrary callers' existing output objects.
func callResult[T any](c *Client, ctx context.Context, method string, params any, out *T) error {
	line, err := c.exchange(ctx, method, params)
	if err != nil {
		return err
	}
	var resp struct {
		Result *T     `json:"result"`
		Error  *Error `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return resp.Error
	}
	if resp.Result == nil {
		return fmt.Errorf("%s: reply has neither result nor error", method)
	}
	*out = *resp.Result
	return nil
}

func (c *Client) exchange(ctx context.Context, method string, params any) ([]byte, error) {
	req, err := request(fmt.Sprintf("b%d", c.n.Add(1)), method, params)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_, err = conn.Write(req)
	var line []byte
	if err == nil {
		line, err = readLine(bufio.NewReader(conn), method)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return line, nil
}

// Event is one pushed event from events.subscribe. Name is the kind as
// pushed: tab_renamed for lifecycle events, pane.agent_status_changed for the
// filtered ones. Data holds the raw payload; treat
// it as a hint to reread state, since events and snapshots share no sequence
// number.
type Event struct {
	Name string          `json:"event"`
	Data json.RawMessage `json:"data"`
}

// Subscribe opens an event subscription to the given types, such as
// "tab.renamed". It returns once Herdr confirms the subscription, with the
// events as a sequence to range over once. The sequence ends with one pair
// whose error says why: io.EOF when Herdr closes the connection, an *Error
// such as events_lost, a line that does not decode, or ctx.Err(). Ending the
// loop early or ctx ending closes the connection; until one of them, or the
// end of the sequence, the connection stays open.
func (c *Client) Subscribe(ctx context.Context, types []string) (iter.Seq2[Event, error], error) {
	subs := make([]map[string]any, len(types))
	for i, t := range types {
		subs[i] = map[string]any{"type": t}
	}
	return c.SubscribeTo(ctx, subs)
}

// SubscribeTo is Subscribe with whole subscription objects, for events that
// need a filter, such as {"type": "pane.agent_status_changed", "pane_id": p}.
// Herdr ignores a second events.subscribe on a connection, so a changed set
// needs a new subscription.
func (c *Client) SubscribeTo(ctx context.Context, subs []map[string]any) (iter.Seq2[Event, error], error) {
	req, err := request("sub", "events.subscribe", map[string]any{"subscriptions": subs})
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	r := bufio.NewReader(conn)
	_, err = conn.Write(req)
	var line []byte
	if err == nil {
		line, err = readLine(r, "events.subscribe")
	}
	if err == nil {
		err = ack(line)
	}
	if err != nil {
		stop()
		conn.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, err
	}
	return func(yield func(Event, error) bool) {
		defer stop()
		defer conn.Close()
		for {
			e, err := readEvent(r)
			if err != nil {
				if ctx.Err() != nil {
					err = ctx.Err()
				}
				yield(Event{}, err)
				return
			}
			if !yield(e, nil) {
				return
			}
		}
	}, nil
}

// readEvent reads one pushed event, or the error that ends the subscription.
func readEvent(r *bufio.Reader) (Event, error) {
	line, err := readLine(r, "events.subscribe")
	if err != nil {
		return Event{}, err
	}
	var e struct {
		Event
		Error *Error `json:"error"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return Event{}, fmt.Errorf("events.subscribe: undecodable event line: %w", err)
	}
	if e.Error != nil {
		return Event{}, e.Error
	}
	return e.Event, nil
}

// readLine reads one line, newline included, of at most MaxReply bytes
// before the newline. The result is valid until the next read from r.
func readLine(r *bufio.Reader, method string) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(bytes.TrimSuffix(chunk, []byte("\n"))) > MaxReply {
			return nil, fmt.Errorf("%w: %s reply exceeds %d bytes", ErrTooLarge, method, MaxReply)
		}
		if line == nil && err != bufio.ErrBufferFull {
			return chunk, err
		}
		// Scrollback can span thousands of chunks. Double the buffer to
		// avoid repeatedly copying most of it, leaving room for the newline.
		if need := len(line) + len(chunk); need > cap(line) {
			grown := make([]byte, len(line), min(max(2*cap(line), 2*len(chunk)+1), MaxReply+1))
			copy(grown, line)
			line = grown
		}
		line = append(line, chunk...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

// ack checks the reply that confirms a subscription.
func ack(line []byte) error {
	result, err := decode("events.subscribe", line)
	if err != nil {
		return err
	}
	var r typed
	if err := json.Unmarshal(result, &r); err != nil {
		return err
	}
	return r.is("events.subscribe", "subscription_started")
}

// Ping reports the server's version, its direct terminal protocol version and
// its capabilities.
func (c *Client) Ping(ctx context.Context) (*Pong, error) {
	var r struct {
		typed
		Pong
	}
	if err := callResult(c, ctx, "ping", nil, &r); err != nil {
		return nil, err
	}
	if err := r.is("ping", "pong"); err != nil {
		return nil, err
	}
	return &r.Pong, nil
}

// Snapshot fetches the whole workspace/tab/pane state.
func (c *Client) Snapshot(ctx context.Context) (*Snapshot, error) {
	var r struct {
		typed
		Snapshot *Snapshot `json:"snapshot"`
	}
	if err := callResult(c, ctx, "session.snapshot", nil, &r); err != nil {
		return nil, err
	}
	if err := r.is("session.snapshot", "session_snapshot"); err != nil {
		return nil, err
	}
	if r.Snapshot == nil {
		return nil, errors.New("session.snapshot: no snapshot")
	}
	return r.Snapshot, nil
}

// Layout returns a tab's split tree from layout.export. The root also holds
// the tab's focused pane and zoom state.
func (c *Client) Layout(ctx context.Context, tabID string) (*LayoutNode, error) {
	var r struct {
		typed
		Layout struct {
			Root          *LayoutNode `json:"root"`
			FocusedPaneID string      `json:"focused_pane_id"`
			Zoomed        bool        `json:"zoomed"`
		} `json:"layout"`
	}
	if err := callResult(c, ctx, "layout.export", map[string]any{"tab_id": tabID}, &r); err != nil {
		return nil, err
	}
	if err := r.is("layout.export", "layout_export"); err != nil {
		return nil, err
	}
	n := r.Layout.Root
	if n == nil {
		return nil, fmt.Errorf("layout.export %s: no root", tabID)
	}
	n.Focused, n.Zoomed = r.Layout.FocusedPaneID, r.Layout.Zoomed
	return n, nil
}

// PaneRead reads a pane's screen or scrollback with pane.read.
func (c *Client) PaneRead(ctx context.Context, p PaneReadParams) (*PaneReadResult, error) {
	var r struct {
		typed
		Read *PaneReadResult `json:"read"`
	}
	if err := callResult(c, ctx, "pane.read", p, &r); err != nil {
		return nil, err
	}
	if err := r.is("pane.read", "pane_read"); err != nil {
		return nil, err
	}
	if r.Read == nil {
		return nil, errors.New("pane.read: no read")
	}
	return r.Read, nil
}

// ReadPane is PaneRead with Herdr's default length: the whole visible
// screen, or the last 80 rows of a recent source. It returns only the text.
func (c *Client) ReadPane(ctx context.Context, pane, source, format string) (string, error) {
	r, err := c.PaneRead(ctx, PaneReadParams{PaneID: pane, Source: source, Format: format})
	if err != nil {
		return "", err
	}
	return r.Text, nil
}
