package backend

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func blockCall(t *testing.T, conn *client.Conn, method string, args map[string]any, out any) error {
	t.Helper()
	return conn.Call(t.Context(), "block.method", map[string]any{"session_id": "s1", "block_id": "b1", "method": method, "args": args}, out)
}

// dataStream opens the rex.data.bytes.v1 connection for a ticket.
func dataStream(t *testing.T, url, ticket string) *websocket.Conn {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := websocket.Dial(t.Context(), url+"/api/data", &websocket.DialOptions{Subprotocols: []string{rex.DataBytesProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	if err := ws.Write(t.Context(), websocket.MessageBinary, termstream.Hello([16]byte(raw))); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := ws.Read(t.Context()); err != nil {
		t.Fatal(err)
	} else if _, _, _, ok := termstream.ParseWelcome(msg); !ok {
		t.Fatal("no data welcome")
	}
	return ws
}

// drain reads a stream to its end and returns the bytes and the close code.
func drain(t *testing.T, ws *websocket.Conn) (string, websocket.StatusCode) {
	t.Helper()
	var got strings.Builder
	for {
		_, msg, err := ws.Read(t.Context())
		if err != nil {
			return got.String(), websocket.CloseStatus(err)
		}
		got.Write(msg)
	}
}

func TestFiles(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	o, dial, url := serveFiles(t)
	conn := dial()
	attach(t, conn)

	var ls TerminalListDirResult
	if err := blockCall(t, conn, "list_dir", map[string]any{"files": true}, &ls); err != nil {
		t.Fatal(err)
	}
	if ls.Path != o.pwd || ls.Status != "ok" || len(ls.Entries) != 2 {
		t.Fatalf("list_dir = %+v; want a.txt and sub in %s", ls, o.pwd)
	}
	for _, e := range ls.Entries {
		if (e.File != nil) != (e.Name == "a.txt") {
			t.Errorf("entry %+v: file flag wrong", e)
		}
	}

	var dl TerminalDownloadBeginResult
	if err := blockCall(t, conn, "download_begin", map[string]any{"ref": "download:" + uuid.NewString(), "path": "a.txt"}, &dl); err != nil {
		t.Fatal(err)
	}
	if dl.Ticket == nil || dl.Size != 5 || dl.Name != "a.txt" {
		t.Fatalf("download_begin = %+v", dl)
	}
	if got, code := drain(t, dataStream(t, url, *dl.Ticket)); got != "hello" || code != websocket.StatusNormalClosure {
		t.Fatalf("download read %q, closed %d", got, code)
	}
	if err := blockCall(t, conn, "download_begin", map[string]any{"ref": "download:x", "path": "a.txt"}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("download with a bad ref: %v", err)
	}

	batch := uuid.NewString()
	var tickets []string
	for i, name := range []string{"one.txt", "two words.txt"} {
		var up TerminalUploadBeginResult
		if err := blockCall(t, conn, "upload_begin", map[string]any{
			"ref": "upload:" + uuid.NewString(), "name": name, "size": 3, "batch": batch, "index": i, "count": 2,
		}, &up); err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, up.Ticket)
	}
	for i, ticket := range tickets {
		ws := dataStream(t, url, ticket)
		if err := ws.Write(t.Context(), websocket.MessageBinary, []byte{'a' + byte(i), 'b', 'c'}); err != nil {
			t.Fatal(err)
		}
		if _, code := drain(t, ws); code != websocket.StatusNormalClosure {
			t.Fatalf("upload %d closed %d", i, code)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for o.writtenTo("b1") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	paste := o.writtenTo("b1")
	paths, ok := strings.CutPrefix(paste, pasteStart)
	paths, ok2 := strings.CutSuffix(paths, pasteEnd)
	first, second, ok3 := strings.Cut(paths, " ")
	if !ok || !ok2 || !ok3 || filepath.Base(first) != "one.txt" || !strings.HasSuffix(second, "/two words.txt'") {
		t.Fatalf("pasted %q; want both paths in order, the second quoted", paste)
	}
	if b, err := os.ReadFile(first); err != nil || string(b) != "abc" {
		t.Fatalf("stored %q, %v", b, err)
	}
	if err := blockCall(t, conn, "upload_begin", map[string]any{"ref": "upload:" + uuid.NewString(), "name": "../x", "size": 1}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("upload of a path: %v", err)
	}
}

func TestBlobsAndClipboard(t *testing.T) {
	o, dial, _ := serveFiles(t)
	conn := dial()
	attach(t, conn)

	max := int64(4)
	page, err := o.Page("b1", "hello world", &max)
	if err != nil || page.Content != "hell" || page.ID == nil || *page.Eof {
		t.Fatalf("Page = %+v, %v", page, err)
	}
	var r TerminalBlobReadResult
	if err := blockCall(t, conn, "blob_read", map[string]any{"id": *page.ID, "offset": 4}, &r); err != nil || r.Data != "o world" || !r.Eof || r.Total != 11 {
		t.Fatalf("blob_read = %+v, %v", r, err)
	}

	var p OSC52Parser
	for _, b64 := range p.Feed([]byte("x\x1b]52;c;aGk=\x07y")) {
		o.ClipboardWritten("s1", "b1", b64)
	}
	nextEvent(t, conn, "session_event")
	if err := blockCall(t, conn, "clipboard_read", map[string]any{}, &r); err != nil || r.Data != "hi" {
		t.Fatalf("clipboard_read = %+v, %v", r, err)
	}
	o.ForgetBlock("b1")
	if err := blockCall(t, conn, "clipboard_read", map[string]any{}, nil); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("clipboard_read after the block closed: %v", err)
	}
}

func serveFiles(t *testing.T) (*oneSession, func() *client.Conn, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	os.Chtimes(filepath.Join(dir, "a.txt"), old, old)
	o, dial, url := serveOneSessionURL(t)
	o.pwd, _ = filepath.EvalSymlinks(dir)
	return o, dial, url
}

func (o *oneSession) writtenTo(block string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.written[block]
}
