package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
)

func TestMethodsMatchBackend(t *testing.T) {
	iface := reflect.TypeFor[Backend]()
	served := map[string]bool{}
	seen := map[string]bool{}
	for _, m := range api.Methods {
		if seen[m.Rex] {
			t.Errorf("%s is listed twice", m.Rex)
		}
		seen[m.Rex] = true
		if m.ServedBy != "" {
			if m.Go != "" || m.Interface != "" {
				t.Errorf("%s is served by %s but names %s.%s", m.Rex, m.ServedBy, m.Interface, m.Go)
			}
			continue
		}
		if _, ok := iface.MethodByName(m.Go); !ok {
			t.Errorf("%s: Backend has no method %s", m.Rex, m.Go)
		}
		served[m.Go] = true
	}
	extra := map[string]bool{"DataSource": true, "ClientGone": true, "ClientDetached": true}
	for i := range iface.NumMethod() {
		name := iface.Method(i).Name
		if !served[name] && !extra[name] {
			t.Errorf("Backend method %s serves no Rex call", name)
		}
	}
}

func TestDecodeRequiredAndNullable(t *testing.T) {
	var p struct {
		BlockID *string `json:"block_id"`
	}
	if err := decode(json.RawMessage(`{"block_id":null}`), &p, "block_id?"); err != nil {
		t.Fatalf("nullable required field rejected: %v", err)
	}
	if err := decode(json.RawMessage(`{"block_id":null}`), &p, "block_id"); !rex.IsErrorCode(err, rex.CodeBadRequest) {
		t.Fatalf("non-null required field accepted null: %v", err)
	}
	if err := decode(json.RawMessage(`{}`), &p, "block_id"); !rex.IsErrorCode(err, rex.CodeBadRequest) {
		t.Fatalf("missing required field accepted: %v", err)
	}
}

// decodeSchema reports a missing required field as Rex 1.1.0-preview.4's
// viewer input validation does, while keeping decode's other errors.
func TestDecodeSchemaRequired(t *testing.T) {
	var p struct {
		Text string `json:"text"`
	}
	var re *rex.Error
	err := decodeSchema(json.RawMessage(`{}`), &p, "text")
	if want := `validating input: validating root: required: missing properties: ["text"]`; !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Message != want {
		t.Fatalf("decodeSchema {} = %v, want %q", err, want)
	}
	err = decodeSchema(json.RawMessage(`{"text":null}`), &p, "text")
	if !errors.As(err, &re) || re.Message != "text must not be null" {
		t.Fatalf("decodeSchema null = %v, want text must not be null", err)
	}
	if err := decodeSchema(json.RawMessage(`{"text":"alp"}`), &p, "text"); err != nil || p.Text != "alp" {
		t.Fatalf("decodeSchema valid = %q, %v", p.Text, err)
	}
}

// Required fields outside the viewer action methods still report decode's
// own wording.
func TestRequiredFieldKeepsDecodeWording(t *testing.T) {
	srv, err := NewWithBackend(&miniHost{})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	var re *rex.Error
	err = conn.Call(t.Context(), "session.attach", map[string]any{}, nil)
	if !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Message != "session_id is required" {
		t.Fatalf("session.attach {} = %v, want bad_request: session_id is required", err)
	}
}

type miniHost struct {
	Unsupported
	srv    *Server
	mu     sync.Mutex
	writes []string
}

func (m *miniHost) ServerStatus(context.Context, *Client) (*api.ServerStatusResult, error) {
	return &api.ServerStatusResult{PID: 777, HostID: api.Ptr("host:mini")}, nil
}

func (m *miniHost) ServerVersion(context.Context, *Client) (*api.ServerVersionResult, error) {
	return &api.ServerVersionResult{RexVersion: "mini/1.0", APIRevision: api.Ptr(int64(api.APIRevision))}, nil
}

func (m *miniHost) SessionList(context.Context, *Client) (*api.SessionListResult, error) {
	return &api.SessionListResult{
		Sessions: []api.SessionInfo{{SessionID: "session:1", Label: "demo"}},
	}, nil
}

func (m *miniHost) SessionAttach(_ context.Context, c *Client, p *api.SessionAttachParams) (*api.SessionAttachResult, error) {
	m.srv.Attach(c, p.SessionID)
	return &api.SessionAttachResult{
		View: api.View{Revision: 1, SessionID: api.Ptr(p.SessionID), Label: api.Ptr("demo")},
	}, nil
}

func (m *miniHost) SessionView(_ context.Context, _ *Client, p *api.SessionViewParams) (*api.SessionViewResult, error) {
	return &api.SessionViewResult{
		Revision:  1,
		SessionID: api.Ptr(p.SessionID),
		Label:     api.Ptr("demo"),
	}, nil
}

func (m *miniHost) TerminalWrite(_ context.Context, _ *Client, t api.BlockTarget, p *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	m.mu.Lock()
	m.writes = append(m.writes, t.SessionID+"/"+t.BlockID+":"+p.Data)
	m.mu.Unlock()
	SendBlockEvent(m.srv, t.SessionID, t.BlockID, api.TitleChanged{Title: "wrote:" + p.Data})
	return &api.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (m *miniHost) DataSource(_ context.Context, _ *Client, r DataRequest) (func(context.Context, *DataStream), error) {
	return func(ctx context.Context, st *DataStream) {
		_ = st.Send(ctx, []byte("hello from "+r.BlockID))
		st.Close(rex.CloseNormal, "done")
	}, nil
}

func TestNewWithBackendMiddlewareLoggerAndPrincipal(t *testing.T) {
	host := &miniHost{}
	var mwMu sync.Mutex
	var seenMethods []string

	srv, err := NewWithBackend(host, WithMiddleware(func(method string, h Handler) Handler {
		return func(ctx context.Context, c *Client, raw json.RawMessage) (any, error) {
			mwMu.Lock()
			seenMethods = append(seenMethods, method)
			mwMu.Unlock()
			return h(ctx, c, raw)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	host.srv = srv

	var logBuf bytes.Buffer
	srv.Logger = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv.Trace = true
	srv.PrincipalFunc = func(r *http.Request) map[string]any {
		return map[string]any{"kind": "token", "display": "alice"}
	}

	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	ctx := t.Context()
	c, err := client.Dial(ctx, hs.URL, &client.Options{Kind: "cli", Name: "sdk-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	// Typed Server sub-object calls.
	st, err := c.Server.Status(ctx)
	if err != nil || st.PID != 777 || api.Val(st.HostID) != "host:mini" {
		t.Fatalf("Server.Status = %+v, %v", st, err)
	}
	who, err := c.Server.Whoami(ctx)
	if err != nil || who.Principal.Display != "alice" {
		t.Fatalf("Server.Whoami = %+v, %v", who, err)
	}
	helpDoc, err := c.Server.HelpAll(ctx)
	if err != nil || len(*helpDoc) == 0 {
		t.Fatalf("Server.HelpAll = %v, %v", helpDoc, err)
	}

	// Typed Session + Terminal sub-object calls.
	list, err := c.Session.List(ctx)
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].SessionID != "session:1" {
		t.Fatalf("Session.List = %+v, %v", list, err)
	}
	if _, err := c.Session.Attach(ctx, &api.SessionAttachParams{SessionID: "session:1"}); err != nil {
		t.Fatal(err)
	}
	wr, err := c.Terminals.Write(ctx, api.BlockTarget{SessionID: "session:1", BlockID: "block:1"}, &api.TerminalWriteParams{Data: "ls\n"})
	if err != nil || wr.BytesWritten != 3 {
		t.Fatalf("Terminals.Write = %+v, %v", wr, err)
	}

	// Decode emitted block event via Event.Decode().
	var gotTitle string
	for ev := range c.Events() {
		decoded, err := ev.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if dse, ok := decoded.(*api.DecodedSessionEvent); ok && dse.Type == "block_event" {
			if be, ok := dse.Payload.(api.BlockEvent); ok {
				if tc, ok := be.Payload.(api.TitleChanged); ok {
					gotTitle = tc.Title
					break
				}
			}
		}
	}
	if gotTitle != "wrote:ls\n" {
		t.Fatalf("got title event %q, want %q", gotTitle, "wrote:ls\n")
	}

	// Data stream via Terminals.Stream (validates custom PrincipalFunc matches on data handshake).
	stream, err := c.Terminals.Stream(ctx, "session:1", "block:1")
	if err != nil {
		t.Fatal(err)
	}
	parts, err := stream.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out string
	for _, p := range parts {
		if p.Type == "" {
			out += string(p.Output)
		}
	}
	if out != "hello from block:1" || stream.Consumed() == 0 {
		t.Fatalf("stream output = %q consumed = %d", out, stream.Consumed())
	}
	stream.Close()

	// Unsupported method returns CodeNotSupported.
	if _, err := c.Hosts.List(ctx); !rex.IsErrorCode(err, rex.CodeNotSupported) {
		t.Fatalf("Hosts.List err = %v; want not_supported", err)
	}

	// Verify middleware saw the control methods and Logger captured trace output.
	mwMu.Lock()
	sawStatus := false
	for _, m := range seenMethods {
		if m == "server.status" {
			sawStatus = true
		}
	}
	mwMu.Unlock()
	if !sawStatus {
		t.Fatalf("middleware did not observe server.status: %v", seenMethods)
	}
	if !strings.Contains(logBuf.String(), "server.status") {
		t.Fatalf("Logger output missing server.status trace: %s", logBuf.String())
	}
}

func TestResponseWireOrder(t *testing.T) {
	for _, tc := range []struct {
		payload any
		want    string
	}{
		{struct{}{}, `{"type":"response","id":"abc","seq":7,"payload":{}}`},
		{&api.SessionListResult{Sessions: []api.SessionInfo{}}, `{"type":"response","id":"abc","seq":7,"payload":{"sessions":[]}}`},
		{map[string]any{"count": 3, "type": "total"}, `{"type":"response","id":"abc","seq":7,"payload":{"type":"total","count":3}}`},
		{[]any{map[string]any{"a": "b", "id": 4}}, `{"type":"response","id":"abc","seq":7,"payload":[{"id":4,"a":"b"}]}`},
	} {
		got, err := (response{Type: "response", ID: "abc", Seq: 7, Payload: tc.payload}).encode()
		if err != nil || string(got) != tc.want {
			t.Errorf("response = %s, %v, want %s", got, err, tc.want)
		}
	}
}
