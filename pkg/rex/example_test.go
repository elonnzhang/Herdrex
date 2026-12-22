package rex_test

import (
	"context"
	"fmt"
	"net/http/httptest"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

type echoHost struct {
	server.Unsupported
	srv *server.Server
}

func (h *echoHost) SessionList(context.Context, *server.Client) (*api.SessionListResult, error) {
	return &api.SessionListResult{
		Sessions: []api.SessionInfo{{SessionID: "session:demo", Label: "demo"}},
	}, nil
}

func (h *echoHost) SessionAttach(_ context.Context, c *server.Client, p *api.SessionAttachParams) (*api.SessionAttachResult, error) {
	h.srv.Attach(c, p.SessionID)
	return &api.SessionAttachResult{
		View: api.View{Revision: 1, SessionID: api.Ptr(p.SessionID), Label: api.Ptr("demo")},
	}, nil
}

func (h *echoHost) TerminalWrite(_ context.Context, _ *server.Client, t api.BlockTarget, p *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	return &api.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (h *echoHost) DataSource(_ context.Context, _ *server.Client, _ server.DataRequest) (func(context.Context, *server.DataStream), error) {
	return func(ctx context.Context, st *server.DataStream) {
		_ = st.Send(ctx, []byte("ok"))
		st.Close(rex.CloseNormal, "")
	}, nil
}

func Example() {
	host := &echoHost{}
	srv, err := server.NewWithBackend(host)
	if err != nil {
		panic(err)
	}
	host.srv = srv

	hs := httptest.NewServer(srv)
	defer hs.Close()

	ctx := context.Background()
	c, err := client.Dial(ctx, hs.URL, &client.Options{Kind: "cli", Name: "example"})
	if err != nil {
		panic(err)
	}
	defer c.Close()

	sessions, _ := c.Session.List(ctx)
	_, _ = c.Session.Attach(ctx, &api.SessionAttachParams{SessionID: sessions.Sessions[0].SessionID})
	w, _ := c.Terminals.Write(ctx, api.BlockTarget{SessionID: "session:demo", BlockID: "block:1"}, &api.TerminalWriteParams{Data: "echo hi\n"})

	st, _ := c.Terminals.Stream(ctx, "session:demo", "block:1")
	parts, _ := st.Read(ctx)
	st.Close()

	var out string
	for _, p := range parts {
		if p.Type == "" {
			out += string(p.Output)
		}
	}
	fmt.Printf("session=%s wrote=%d stream=%s\n", sessions.Sessions[0].Label, w.BytesWritten, out)
	// Output:
	// session=demo wrote=8 stream=ok
}
