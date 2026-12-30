package common

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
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

	var ls api.TerminalListDirResult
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

	var dl api.TerminalDownloadBeginResult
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
		var up api.TerminalUploadBeginResult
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
	paths, ok := strings.CutPrefix(paste, termcodec.PasteStart)
	paths, ok2 := strings.CutSuffix(paths, termcodec.PasteEnd)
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

// TestFilesEncodedPwd checks that a block whose terminal.pwd is a
// percent-encoded file:// URL, as OSC 7 reports a directory with spaces or
// non-ASCII characters, still resolves relative paths in it.
func TestFilesEncodedPwd(t *testing.T) {
	o, dial, _ := serveFiles(t)
	dir := filepath.Join(o.pwd, "my dir 中文")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hey"), 0o600); err != nil {
		t.Fatal(err)
	}
	o.pwd = (&url.URL{Scheme: "file", Host: "mac", Path: dir}).String()
	if !strings.Contains(o.pwd, "%") {
		t.Fatalf("pwd %q is not percent-encoded", o.pwd)
	}
	conn := dial()
	attach(t, conn)

	var ls api.TerminalListDirResult
	if err := blockCall(t, conn, "list_dir", map[string]any{"files": true}, &ls); err != nil {
		t.Fatal(err)
	}
	if ls.Path != dir || ls.Status != "ok" || len(ls.Entries) != 1 || ls.Entries[0].Name != "b.txt" {
		t.Fatalf("list_dir = %+v; want b.txt in %s", ls, dir)
	}
	var dl api.TerminalDownloadBeginResult
	if err := blockCall(t, conn, "download_begin", map[string]any{"ref": "download:" + uuid.NewString(), "path": "b.txt"}, &dl); err != nil {
		t.Fatal(err)
	}
	if dl.Path != filepath.Join(dir, "b.txt") || dl.Size != 3 {
		t.Fatalf("download_begin = %+v; want b.txt in %s", dl, dir)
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
	var r api.TerminalBlobReadResult
	if err := blockCall(t, conn, "blob_read", map[string]any{"id": *page.ID, "offset": 4}, &r); err != nil || r.Data != "o world" || !r.Eof || r.Total != 11 {
		t.Fatalf("blob_read = %+v, %v", r, err)
	}

	var p termcodec.OSC52Parser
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

type transientViewError struct {
	oneSession
	reads int
}

func (*transientViewError) BlockSessionID(string) string { return "s1" }

func (o *transientViewError) SessionView(ctx context.Context, cl *server.Client, p *api.SessionViewParams) (*api.SessionViewResult, error) {
	o.reads++
	if o.reads == 1 {
		return nil, os.ErrDeadlineExceeded
	}
	return o.oneSession.SessionView(ctx, cl, p)
}

func TestBlockSessionRetriesFailedView(t *testing.T) {
	o := &transientViewError{}
	o.Self = o
	sid, err := o.resolveBlockSession(t.Context(), nil, api.BlockTarget{BlockID: "b1"})
	if err != nil || sid != "s1" || o.reads != 2 {
		t.Fatalf("session = %q, %v after %d reads, want s1 after 2 reads", sid, err, o.reads)
	}
	// A successful view that excludes the block needs no second read.
	sid, err = o.resolveBlockSession(t.Context(), nil, api.BlockTarget{BlockID: "closed"})
	if codeOf(err) != rex.CodeNotFound || sid != "" || o.reads != 3 {
		t.Fatalf("closed block = %q, %v after %d total reads, want not_found after 3", sid, err, o.reads)
	}
}

// The block moved to s1 while the backend still has its old session indexed.
type staleBlockIndex struct{ oneSession }

func (*staleBlockIndex) BlockSessionID(string) string { return "s2" }

func TestBlockSessionAfterMove(t *testing.T) {
	o := &staleBlockIndex{}
	o.Self = o
	target := api.BlockTarget{BlockID: "b1"}
	sid, err := o.resolveBlockSession(t.Context(), nil, target)
	if err != nil || sid != "s1" {
		t.Fatalf("moved block = %q, %v, want s1", sid, err)
	}
	target.SessionID = "s2"
	if _, err := o.resolveBlockSession(t.Context(), nil, target); codeOf(err) != rex.CodeNotFound {
		t.Fatalf("explicit old session = %v, want not_found", err)
	}
}

func TestCommonBlockValidation(t *testing.T) {
	o, dial, _ := serveFiles(t)
	unattached := dial()
	// Non-ticket methods work for an unattached client when the block exists.
	var ls api.TerminalListDirResult
	if err := blockCall(t, unattached, "list_dir", map[string]any{}, &ls); err != nil {
		t.Fatalf("unattached list_dir on valid block: %v", err)
	}
	var ports api.TerminalPortsResult
	if err := blockCall(t, unattached, "ports", map[string]any{}, &ports); err != nil {
		t.Fatalf("unattached ports on valid block: %v", err)
	}
	var rec api.TerminalProgramResumeRecordsResult
	if err := blockCall(t, unattached, "program_resume_records", map[string]any{}, &rec); err != nil {
		t.Fatalf("unattached program_resume_records on valid block: %v", err)
	}

	// Put a live blob on b1 to verify bogus session_id is rejected on blob_read too.
	max := int64(4)
	page, err := o.Page("b1", "hello world", &max)
	if err != nil || page.ID == nil {
		t.Fatalf("Page = %+v, %v", page, err)
	}

	for _, tc := range []struct {
		method string
		args   map[string]any
	}{
		{"list_dir", map[string]any{}},
		{"ports", map[string]any{}},
		{"program_resume_records", map[string]any{}},
		{"size", map[string]any{}},
		{"resize", map[string]any{"columns": 80, "rows": 24}},
		{"blob_read", map[string]any{"id": *page.ID}},
	} {
		// Wrong block_id in valid session -> 404.
		err := unattached.Call(t.Context(), "block.method", map[string]any{
			"session_id": "s1", "block_id": "no-such-block", "method": tc.method, "args": tc.args,
		}, nil)
		if codeOf(err) != rex.CodeNotFound {
			t.Errorf("%s wrong block_id: err=%v, want not_found", tc.method, err)
		}
		// Wrong session_id with real block_id -> 404 (session_not_found).
		err = unattached.Call(t.Context(), "block.method", map[string]any{
			"session_id": "no-such-session", "block_id": "b1", "method": tc.method, "args": tc.args,
		}, nil)
		if codeOf(err) != rex.CodeSessionNotFound && codeOf(err) != rex.CodeNotFound {
			t.Errorf("%s wrong session_id: err=%v, want 404", tc.method, err)
		}
	}
}

// A bare ESC before a multi-byte character drops the ESC, not the
// character, and Page counts the same bytes blob_read serves.
func TestBareEscapeAndPageUTF8(t *testing.T) {
	if got := termcodec.StripANSI("a\x1b中b"); got != "a中b" {
		t.Fatalf("StripANSI = %q; want a中b", got)
	}
	if got := termcodec.StripANSI("a\x1b(Bb\x1bMc"); got != "abc" {
		t.Fatalf("StripANSI = %q; want abc", got)
	}
	o, dial, _ := serveFiles(t)
	conn := dial()
	attach(t, conn)
	max := int64(2)
	page, err := o.Page("b1", "ab\xffcd", &max)
	if err != nil || page.ID == nil || page.Total == nil {
		t.Fatalf("Page = %+v, %v", page, err)
	}
	want := "ab\uFFFDcd"
	if *page.Total != int64(len(want)) {
		t.Fatalf("total = %d; want %d", *page.Total, len(want))
	}
	var r api.TerminalBlobReadResult
	if err := blockCall(t, conn, "blob_read", map[string]any{"id": *page.ID, "offset": len(page.Content)}, &r); err != nil {
		t.Fatal(err)
	}
	if page.Content+r.Data != want || r.Total != *page.Total {
		t.Fatalf("page %q + blob %q (total %d); want %q", page.Content, r.Data, r.Total, want)
	}
}

// blockingFiles is LocalFiles whose discard waits for release, as a remote
// rm over SSH can.
type blockingFiles struct {
	LocalFiles
	release   chan struct{}
	discarded chan string
}

func (f blockingFiles) Store(ctx context.Context, name string, data []byte) (string, func(), error) {
	path, discard, err := f.LocalFiles.Store(ctx, name, data)
	if err != nil {
		return "", nil, err
	}
	return path, func() {
		<-f.release
		discard()
		f.discarded <- path
	}, nil
}

type blockingFileSession struct {
	oneSession
	fs Files
}

func (o *blockingFileSession) BlockFiles(context.Context, api.BlockTarget) (Files, error) {
	return o.fs, nil
}

// Dropping a batch removes what it stored without holding upMu, so other
// uploads go on while a slow discard runs; ForgetBlock and CloseUploads
// drop a block's batches.
func TestUploadDiscardsRunUnlocked(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	bf := blockingFiles{release: make(chan struct{}), discarded: make(chan string, 4)}
	var once sync.Once
	unblock := func() { once.Do(func() { close(bf.release) }) }
	t.Cleanup(unblock) // a failed check must not leave ForgetBlock blocked
	o := &blockingFileSession{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}, fs: bf}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	attach(t, conn)

	// One file of a two-file batch arrives and is stored.
	batch := uuid.NewString()
	var up api.TerminalUploadBeginResult
	if err := blockCall(t, conn, "upload_begin", map[string]any{"ref": "upload:" + uuid.NewString(), "name": "one.txt", "size": 3, "batch": batch, "index": 0, "count": 2}, &up); err != nil {
		t.Fatal(err)
	}
	ws := dataStream(t, hs.URL, up.Ticket)
	if err := ws.Write(t.Context(), websocket.MessageBinary, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, code := drain(t, ws); code != websocket.StatusNormalClosure {
		t.Fatalf("upload closed %d", code)
	}

	done := make(chan struct{})
	go func() {
		o.ForgetBlock("b1")
		close(done)
	}()
	// While the discard blocks, a new upload can still reserve.
	waitFor(t, "the batch to be dropped", func() bool {
		o.upMu.Lock()
		defer o.upMu.Unlock()
		return len(o.uploads) == 0
	})
	reserved := make(chan error, 1)
	go func() {
		reserved <- blockCall(t, conn, "upload_begin", map[string]any{"ref": "upload:" + uuid.NewString(), "name": "two.txt", "size": 1}, nil)
	}()
	select {
	case err := <-reserved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload_begin waited for a discard")
	}
	unblock()
	<-done
	path := <-bf.discarded
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stored file %s still there: %v", path, err)
	}

	o.CloseUploads()
	o.upMu.Lock()
	n := len(o.uploads)
	o.upMu.Unlock()
	if n != 0 {
		t.Fatalf("%d uploads left after CloseUploads", n)
	}
}

// A failed paste of a whole batch's paths removes the files it stored.
func TestUploadPasteFailureDiscards(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	o := &failingWrite{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	attach(t, conn)
	var up api.TerminalUploadBeginResult
	if err := blockCall(t, conn, "upload_begin", map[string]any{"ref": "upload:" + uuid.NewString(), "name": "x.txt", "size": 2}, &up); err != nil {
		t.Fatal(err)
	}
	ws := dataStream(t, hs.URL, up.Ticket)
	if err := ws.Write(t.Context(), websocket.MessageBinary, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	drain(t, ws)
	waitFor(t, "the stored file to be removed", func() bool {
		m, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "herdrex-upload-*"))
		return o.tried.Load() && len(m) == 0
	})
	if err := blockCall(t, conn, "upload_begin", map[string]any{"ref": "upload:" + strings.ToUpper(uuid.NewString()), "name": "y.txt", "size": 1}, nil); codeOf(err) != rex.CodeBadRequest {
		t.Fatalf("upper-case upload ref: %v; want bad_request", err)
	}
}

type failingWrite struct {
	oneSession
	tried atomic.Bool
}

func (o *failingWrite) TerminalWrite(context.Context, *server.Client, api.BlockTarget, *api.TerminalWriteParams) (*api.TerminalWriteResult, error) {
	o.tried.Store(true)
	return nil, rex.NewError(rex.CodeConflict, "the terminal went away", 409)
}
