package herdr

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

// uploader drives the Rex side of a file drop: upload_begin on a control
// connection, then a rex.data.bytes.v1 stream per file.
type uploader struct {
	t       *testing.T
	b       *Backend
	url     string
	session string
	block   string
}

func newUploader(t *testing.T, f *recordHerdr) *uploader {
	t.Helper()
	b := registered(f.Socket)
	server := httptest.NewServer(b.Handler())
	t.Cleanup(server.Close)
	return &uploader{t: t, b: b, url: server.URL, session: b.IDs.Rex("session", "w1"), block: b.IDs.Rex("block", "w1:p1")}
}

// control opens a control connection attached to the session.
func (u *uploader) control() *client.Conn {
	u.t.Helper()
	conn, err := client.Dial(u.t.Context(), u.url, nil)
	if err != nil {
		u.t.Fatal(err)
	}
	u.t.Cleanup(func() { conn.Close() })
	if err := conn.Call(u.t.Context(), "session.attach", map[string]any{"session_id": u.session}, nil); err != nil {
		u.t.Fatal(err)
	}
	return conn
}

// begin reserves a file and returns its ticket, or the error.
func (u *uploader) begin(conn *client.Conn, args map[string]any) (string, error) {
	if args["ref"] == nil {
		args["ref"] = "upload:" + uuid.NewString()
	}
	var r struct {
		Ticket string `json:"ticket"`
	}
	err := conn.Call(u.t.Context(), "block.method", map[string]any{
		"session_id": u.session, "block_id": u.block, "method": "upload_begin", "args": args,
	}, &r)
	return r.Ticket, err
}

// stream opens the data connection for a ticket.
func (u *uploader) stream(ticket string) *websocket.Conn {
	u.t.Helper()
	ctx := u.t.Context()
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		u.t.Fatal(err)
	}
	ws, _, err := websocket.Dial(ctx, u.url+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataBytesProtocol}})
	if err != nil {
		u.t.Fatal(err)
	}
	u.t.Cleanup(func() { ws.CloseNow() })
	if err := ws.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
		u.t.Fatal(err)
	}
	if _, msg, err := ws.Read(ctx); err != nil {
		u.t.Fatal(err)
	} else if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		u.t.Fatal("no data welcome")
	}
	return ws
}

// closed waits for the bridge to close a stream and returns the close code.
func closed(ctx context.Context, ws *websocket.Conn) websocket.StatusCode {
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// send writes data to a stream and waits for the bridge to close it.
func (u *uploader) send(ws *websocket.Conn, data string) websocket.StatusCode {
	u.t.Helper()
	if err := ws.Write(u.t.Context(), websocket.MessageBinary, []byte(data)); err != nil {
		u.t.Fatal(err)
	}
	return closed(u.t.Context(), ws)
}

// pastedTexts returns the texts the bridge typed into Herdr panes.
func pastedTexts(calls []herdrCall) []string {
	var out []string
	for _, c := range calls {
		if c.Method == "pane.send_text" {
			text, _ := c.Params["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// Dropped files are typed once the whole batch has arrived, in index order,
// as one line of shell words separated by spaces, without a newline: a program with bracketed paste off gets no Enter, so
// the shell runs none of the paths.
func TestUploadTypesPathsOnOneLine(t *testing.T) {
	f := newRecordHerdr(t, nil)
	u := newUploader(t, f)
	store := &fakeStore{got: map[string][]byte{}}
	u.b.Files = store
	conn := u.control()
	var streams []*websocket.Conn
	for i, name := range []string{"a b.png", "c.png"} {
		ticket, err := u.begin(conn, map[string]any{"name": name, "size": 1, "batch": "drop", "index": i, "count": 2})
		if err != nil {
			t.Fatal(err)
		}
		streams = append(streams, u.stream(ticket))
	}
	if code := u.send(streams[1], "z"); code != websocket.StatusNormalClosure {
		t.Fatalf("file 1 closed with %d", code)
	}
	if got := pastedTexts(f.inputs(0)); len(got) != 0 {
		t.Fatalf("half a batch typed %q", got)
	}
	if code := u.send(streams[0], "z"); code != websocket.StatusNormalClosure {
		t.Fatalf("file 0 closed with %d", code)
	}
	got := pastedTexts(f.inputs(500 * time.Millisecond))
	want := `'/remote/tmp/herdrex-upload-x/a b.png' /remote/tmp/herdrex-upload-x/c.png`
	if len(got) != 1 || got[0] != want {
		t.Fatalf("typed %q, want [%q]", got, want)
	}
	if string(store.got["a b.png"]) != "z" || string(store.got["c.png"]) != "z" {
		t.Errorf("stored %q", store.got)
	}
}

// A file the store cannot keep fails its stream with 1011, and its batch
// types nothing.
func TestUploadStoreFails(t *testing.T) {
	f := newRecordHerdr(t, nil)
	u := newUploader(t, f)
	u.b.Files = &fakeStore{got: map[string][]byte{}, err: errors.New("disk full")}
	ticket, err := u.begin(u.control(), map[string]any{"name": "a.png", "size": 1})
	if err != nil {
		t.Fatal(err)
	}
	if code := u.send(u.stream(ticket), "z"); code != websocket.StatusInternalError {
		t.Errorf("closed with %d, want 1011", code)
	}
	if got := pastedTexts(f.inputs(0)); len(got) != 0 {
		t.Errorf("a failed file typed %q", got)
	}
}

// fakeStore records what it was asked to store, as a remote store would.
type fakeStore struct {
	backend.LocalFiles
	got map[string][]byte
	err error
}

func (s *fakeStore) Store(_ context.Context, name string, data []byte) (string, func(), error) {
	if s.err != nil {
		return "", nil, s.err
	}
	s.got[name] = data
	return "/remote/tmp/herdrex-upload-x/" + name, nil, nil
}
