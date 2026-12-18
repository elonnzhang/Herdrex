package hc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func redeemBytesTicket(t *testing.T, ctx context.Context, baseURL, ticket string) ([]byte, error) {
	t.Helper()
	rawTicket, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(rawTicket) != 16 {
		return nil, errors.New("invalid ticket encoding")
	}
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(baseURL, "http")+"/api/data", &websocket.DialOptions{
		Subprotocols: []string{rex.DataBytesProtocol},
	})
	if err != nil {
		return nil, err
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageBinary, termstream.Hello([16]byte(rawTicket))); err != nil {
		return nil, err
	}
	_, welcome, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, _, ok := termstream.ParseWelcome(welcome); !ok {
		return nil, errors.New("handshake rejected")
	}
	var out []byte
	for {
		_, chunk, err := ws.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusCode(rex.CloseNormal) {
				return out, nil
			}
			return out, err
		}
		out = append(out, chunk...)
	}
}

func TestTermFormatAndBlobRead(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	dir := t.TempDir()
	addr := fs.AddTerminal(hcctl.Terminal{Name: "fmt", CWD: dir})
	// A second terminal keeps the session alive once addr exits, so the
	// blob_read after ForgetBlock fails for the block, not the session.
	keep := fs.AddTerminal(hcctl.Terminal{Name: "keep", CWD: dir})
	fs.SetHistory(addr, []string{"\x1b[32mhist-line\x1b[0m   "})
	fs.SetScreen(addr, []byte("\x1b[38:2::255:128:0;4:3mhello\x1b[4:0;38:5:196m!\x1b[0m   \nworld & <tag>  \xff"))

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	blockID := b.IDs.Rex("block", addr)
	if b.sessionIDForAddr(keep) != sid {
		t.Fatalf("the two terminals are in sessions %q and %q; want one", sid, b.sessionIDForAddr(keep))
	}

	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "fmt-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	callBlock := func(method string, args map[string]any, out any) error {
		return rc.Call(ctx, "block.method", map[string]any{
			"session_id": sid, "block_id": blockID, "method": method, "args": args,
		}, out)
	}

	var re *rex.Error
	if err := callBlock("format", map[string]any{"format": "markdown"}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("invalid format err = %v, want 400 bad_request", err)
	}
	if err := callBlock("format", map[string]any{"max_bytes": -1}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("negative max_bytes err = %v, want 400 bad_request", err)
	}

	// "text" strips ANSI, trims trailing spaces, sanitizes invalid UTF-8.
	var mText map[string]any
	if err := callBlock("format", map[string]any{"format": "text", "trim": true}, &mText); err != nil {
		t.Fatalf("format text: %v", err)
	}
	if _, hasFmt := mText["format"]; hasFmt {
		t.Fatalf("unexpected non-schema format field in reply: %v", mText)
	}
	wantText := "hist-line\nhello!\nworld & <tag>  \uFFFD"
	if gotText := mText["content"].(string); gotText != wantText {
		t.Fatalf("text format = %q, want %q", gotText, wantText)
	}

	// format="vt" preserves ANSI escapes.
	var mVT map[string]any
	if err := callBlock("format", map[string]any{"format": "vt"}, &mVT); err != nil {
		t.Fatalf("format vt: %v", err)
	}
	if !strings.Contains(mVT["content"].(string), "\x1b[38:2::255:128:0") {
		t.Fatalf("vt format lost escapes: %v", mVT)
	}

	// format="html" converts SGR and escapes HTML.
	var mHTML map[string]any
	if err := callBlock("format", map[string]any{"format": "html", "trim": true}, &mHTML); err != nil {
		t.Fatalf("format html: %v", err)
	}
	htmlStr := mHTML["content"].(string)
	if !strings.HasPrefix(htmlStr, "<pre>") || !strings.HasSuffix(htmlStr, "</pre>") ||
		!strings.Contains(htmlStr, "color:#ff8000") ||
		!strings.Contains(htmlStr, "text-decoration:underline") ||
		!strings.Contains(htmlStr, "color:#ff0000") ||
		!strings.Contains(htmlStr, "&amp; &lt;tag&gt;") {
		t.Fatalf("html format = %q", htmlStr)
	}

	// Paginated format + blob_read reassembly via Common.
	var p1 struct {
		Content string `json:"content"`
		ID      int64  `json:"id"`
		Total   int64  `json:"total"`
		Eof     bool   `json:"eof"`
	}
	if err := callBlock("format", map[string]any{"format": "html", "trim": true, "max_bytes": 2}, &p1); err != nil {
		t.Fatalf("format paginated: %v", err)
	}
	if p1.Content == "" || p1.ID == 0 || p1.Eof || int(p1.Total) != len(htmlStr) {
		t.Fatalf("page1 = %+v", p1)
	}
	var reassembled strings.Builder
	reassembled.WriteString(p1.Content)
	off := len(p1.Content)
	for {
		var r struct {
			Data string `json:"data"`
			Eof  bool   `json:"eof"`
		}
		if err := callBlock("blob_read", map[string]any{"id": p1.ID, "offset": off, "max_bytes": 2}, &r); err != nil {
			t.Fatalf("blob_read off=%d: %v", off, err)
		}
		if r.Data == "" && !r.Eof {
			t.Fatalf("blob_read stalled at offset %d", off)
		}
		reassembled.WriteString(r.Data)
		off += len(r.Data)
		if r.Eof {
			break
		}
	}
	if reassembled.String() != htmlStr {
		t.Fatalf("reassembled len=%d != htmlStr len=%d", reassembled.Len(), len(htmlStr))
	}

	// Mid-UTF-8 offset -> 400 bad_request.
	fffdIdx := strings.Index(htmlStr, "\uFFFD")
	if err := callBlock("blob_read", map[string]any{"id": p1.ID, "offset": fffdIdx + 1}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("mid-UTF8 offset err = %v, want 400 bad_request", err)
	}

	// Unknown ID -> 404 not_found.
	if err := callBlock("blob_read", map[string]any{"id": 99999}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("unknown id err = %v, want 404 not_found", err)
	}

	// Closing terminal invokes ForgetBlock on Common and clears blobs.
	fs.ExitTerminal(addr, 0, "")
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := callBlock("blob_read", map[string]any{"id": p1.ID}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("after ForgetBlock err = %v, want 404 not_found", err)
	}
}

func TestOSC52StreamingClipboardCapture(t *testing.T) {
	fs, b, ts := startTestBackend(t, "")
	addr := fs.AddTerminal(hcctl.Terminal{Name: "clip", CWD: t.TempDir()})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	blockID := b.IDs.Rex("block", addr)

	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "app", Name: "clip-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	h, ch, err := b.ensureHub(ctx, addr, blockID, true)
	if err != nil {
		t.Fatal(err)
	}
	defer h.removeRef(ch)
	h.waitPrimed(ctx)

	readClipEvent := func() map[string]any {
		t.Helper()
		evCtx, evCancel := context.WithTimeout(ctx, 3*time.Second)
		defer evCancel()
		for {
			select {
			case ev, ok := <-rc.Events():
				if !ok {
					t.Fatalf("event channel closed while waiting for clipboard_written")
				}
				if ev.Type != "session_event" {
					continue
				}
				var se rex.SessionEvent
				if json.Unmarshal(ev.Payload, &se) != nil || se.Event.Type != "block_event" {
					continue
				}
				var be rex.BlockEvent
				if json.Unmarshal(se.Event.Payload, &be) != nil || be.Name != "clipboard_written" {
					continue
				}
				var payload map[string]any
				if err := json.Unmarshal(be.Payload, &payload); err != nil {
					t.Fatalf("unmarshal clipboard_written payload: %v", err)
				}
				return payload
			case <-evCtx.Done():
				t.Fatalf("waiting for clipboard_written event: %v", evCtx.Err())
			}
		}
	}

	clipRead := func(args map[string]any) map[string]any {
		t.Helper()
		var out map[string]any
		if err := rc.Call(ctx, "block.method", map[string]any{
			"session_id": sid, "block_id": blockID, "method": "clipboard_read", "args": args,
		}, &out); err != nil {
			t.Fatalf("clipboard_read(%v): %v", args, err)
		}
		return out
	}

	// 1. Chunked OSC 52 with ST split across writes.
	seq1 := "\x1b]0;ignored-title\x07\x1b]52;c;?\x07\x1b]52;c;!!!\x07\x1b]52;c;" +
		base64.StdEncoding.EncodeToString([]byte("hello osc52")) + "\x1b\\"
	for i := 0; i < len(seq1); i += 3 {
		fs.WriteOutput(addr, []byte(seq1[i:min(i+3, len(seq1))]))
	}
	ev1 := readClipEvent()
	if ev1["text"] != "hello osc52" || int(ev1["bytes"].(float64)) != len("hello osc52") || int(ev1["id"].(float64)) <= 0 {
		t.Fatalf("ev1 = %+v", ev1)
	}
	if got1 := clipRead(map[string]any{"id": ev1["id"]}); got1["data"] != "hello osc52" || got1["eof"] != true {
		t.Fatalf("clipboard_read 1 = %+v", got1)
	}

	// 2. Non-UTF-8 payload + aborted OSC 52 resync with BEL.
	bad := []byte{'a', 0xff, 0xfe, 'b'}
	fs.WriteOutput(addr, []byte("\x1b]52;c;aborted\x1b]52;p;"+base64.StdEncoding.EncodeToString(bad)+"\x07"))
	ev2 := readClipEvent()
	wantSanitized := "a\uFFFDb"
	if ev2["text"] != wantSanitized || int(ev2["bytes"].(float64)) != len(wantSanitized) {
		t.Fatalf("ev2 = %+v, want %q", ev2, wantSanitized)
	}

	// 3. Oversized (> 64 KiB): omits "text", readable via clipboard_read.
	big := strings.Repeat("Z", 64<<10+256)
	fs.WriteOutput(addr, []byte("\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(big))+"\x07"))
	ev3 := readClipEvent()
	if _, hasText := ev3["text"]; hasText {
		t.Fatalf("oversized clipboard_written should omit text: %+v", ev3)
	}
	if int(ev3["bytes"].(float64)) != len(big) {
		t.Fatalf("oversized bytes = %v, want %d", ev3["bytes"], len(big))
	}
	if got3 := clipRead(map[string]any{"id": ev3["id"], "max_bytes": 983040}); got3["data"] != big || got3["eof"] != true {
		t.Fatalf("clipboard_read 3 mismatch")
	}

	// 4. Empty OSC 52 omits both "bytes" and "text".
	fs.WriteOutput(addr, []byte("\x1b]52;c;\x07"))
	ev4 := readClipEvent()
	if _, hasBytes := ev4["bytes"]; hasBytes {
		t.Fatalf("empty OSC 52 included bytes: %+v", ev4)
	}
	if _, hasText := ev4["text"]; hasText {
		t.Fatalf("empty OSC 52 included text: %+v", ev4)
	}
	if got4 := clipRead(map[string]any{}); got4["data"] != "" || int(got4["total"].(float64)) != 0 || got4["eof"] != true {
		t.Fatalf("clipboard_read empty = %+v", got4)
	}
}

func TestLocalListDirAndDownloadBegin(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "Beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "alpha"), filepath.Join(dir, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), filepath.Join(dir, "broken-link")); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(dir, "hello%20world.txt")
	wantBytes := []byte("local download content 98765\n")
	if err := os.WriteFile(filePath, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(filePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "named.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	fs, b, ts := startTestBackend(t, "")
	addr := fs.AddTerminal(hcctl.Terminal{Name: "local", CWD: dir})
	otherAddr := fs.AddTerminal(hcctl.Terminal{Name: "other", CWD: t.TempDir()})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	bid := b.IDs.Rex("block", addr)
	otherSID := b.sessionIDForAddr(otherAddr)

	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "dl-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	type dirEntry struct {
		Name    string `json:"name"`
		Symlink bool   `json:"symlink"`
		File    bool   `json:"file"`
	}
	type listDirResp struct {
		Status  string     `json:"status"`
		Entries []dirEntry `json:"entries"`
	}

	var ldRes listDirResp
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"prefix": "b"},
	}, &ldRes); err != nil {
		t.Fatalf("list_dir prefix=b: %v", err)
	}
	if ldRes.Status != "ok" || len(ldRes.Entries) != 1 || ldRes.Entries[0].Name != "Beta" || ldRes.Entries[0].File {
		t.Fatalf("list_dir(prefix=b) = %+v", ldRes)
	}

	var ldAll listDirResp
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"files": true},
	}, &ldAll); err != nil {
		t.Fatalf("list_dir files=true: %v", err)
	}
	byName := map[string]dirEntry{}
	for _, e := range ldAll.Entries {
		byName[e.Name] = e
	}
	if !byName["hello%20world.txt"].File || !byName["link-dir"].Symlink {
		t.Fatalf("unexpected entries: %+v", byName)
	}
	if _, hasBroken := byName["broken-link"]; hasBroken {
		t.Fatalf("broken symlink must be omitted: %+v", byName)
	}

	var ldMiss, ldNotDir listDirResp
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"path": filepath.Join(dir, "nope")},
	}, &ldMiss); err != nil || ldMiss.Status != "missing" {
		t.Fatalf("list_dir missing = %+v, err=%v", ldMiss, err)
	}
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"path": "hello%20world.txt"},
	}, &ldNotDir); err != nil || ldNotDir.Status != "not_dir" {
		t.Fatalf("list_dir not_dir = %+v, err=%v", ldNotDir, err)
	}

	var re *rex.Error
	// Unattached client -> 409 conflict.
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:11111111-1111-4111-8111-111111111111", "path": "hello%20world.txt"},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("unattached download_begin err = %v, want 409 conflict", err)
	}

	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": otherSID}, nil); err != nil {
		t.Fatal(err)
	}

	// Cross-session block -> 404 not_found.
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": otherSID, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:11111111-1111-4111-8111-111111111111", "path": "hello%20world.txt"},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("cross-session download_begin err = %v, want 404 not_found", err)
	}

	// FIFO rejected -> 400 bad_request.
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:11111111-1111-4111-8111-111111111111", "path": "named.pipe"},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("FIFO download_begin err = %v, want 400 bad_request", err)
	}

	// file:// URL with literal %20 downloads exact bytes.
	var dl map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:11111111-1111-4111-8111-111111111111", "path": "file://localhost" + filePath},
	}, &dl); err != nil {
		t.Fatalf("download_begin local: %v", err)
	}
	version, _ := dl["version"].(string)
	ticket, _ := dl["ticket"].(string)
	if dl["name"] != "hello%20world.txt" || int64(dl["size"].(float64)) != int64(len(wantBytes)) || version == "" || ticket == "" {
		t.Fatalf("download_begin reply = %+v", dl)
	}
	got, err := redeemBytesTicket(t, ctx, ts.URL, ticket)
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("redeemBytesTicket got=%q err=%v, want %q", string(got), err, string(wantBytes))
	}

	// if_none_match -> not_modified: true.
	var dlNM map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:22222222-2222-4222-8222-222222222222", "path": "hello%20world.txt", "if_none_match": version},
	}, &dlNM); err != nil || dlNM["not_modified"] != true || dlNM["ticket"] != nil {
		t.Fatalf("if_none_match reply = %+v, err=%v", dlNM, err)
	}

	// Detach revokes pending download ticket.
	var dlRev map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:33333333-3333-4333-8333-333333333333", "path": "hello%20world.txt"},
	}, &dlRev); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := redeemBytesTicket(t, ctx, ts.URL, dlRev["ticket"].(string)); err == nil {
		t.Fatal("expected download ticket to be revoked after session.detach")
	}
}

func TestRemoteListDirAndDownloadBeginViaMachineExec(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "-dashdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "sub dir"), filepath.Join(dir, "link-sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing-target"), filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	weirdName := "line1\nline2\tfile.txt"
	if err := os.WriteFile(filepath.Join(dir, weirdName), []byte("weird"), 0o644); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(dir, "remote.bin")
	wantBytes := []byte{0x00, 0x01, 0x02, 'r', 'e', 'm', 'o', 't', 'e', 0xff, '\n'}
	if err := os.WriteFile(filePath, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(filePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	epochPath := filepath.Join(dir, "epoch0.txt")
	if err := os.WriteFile(epochPath, []byte("epoch0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(epochPath, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "recent.txt"), []byte("fresh"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "remote.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	bigPath := filepath.Join(dir, "huge.bin")
	bf, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := bf.Truncate(maxRemoteDownloadBytes + 1); err != nil {
		bf.Close()
		t.Fatal(err)
	}
	bf.Close()

	fs, b, ts := startTestBackend(t, "")
	fs.AddMachine(hcctl.Machine{Name: "vps", Connected: true})
	addr := fs.AddTerminal(hcctl.Terminal{
		Address: "vps/t1", Host: "vps", Name: "box", CWD: dir,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	bid := b.IDs.Rex("block", addr)

	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "remote-dl"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	type dirEntry struct {
		Name    string `json:"name"`
		Symlink bool   `json:"symlink"`
		File    bool   `json:"file"`
	}
	type listDirResp struct {
		Status  string     `json:"status"`
		Entries []dirEntry `json:"entries"`
	}

	var ldRes listDirResp
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"files": true},
	}, &ldRes); err != nil {
		t.Fatalf("remote list_dir: %v", err)
	}
	if ldRes.Status != "ok" {
		t.Fatalf("remote list_dir status = %v", ldRes.Status)
	}
	byName := map[string]dirEntry{}
	for _, e := range ldRes.Entries {
		byName[e.Name] = e
	}
	if _, ok := byName["-dashdir"]; !ok {
		t.Fatalf("missing -dashdir in remote list_dir: %+v", byName)
	}
	if !byName[weirdName].File {
		t.Fatalf("missing newline/tab file in remote list_dir: %+v", byName)
	}
	if !byName["link-sub"].Symlink {
		t.Fatalf("missing symlink flag on link-sub: %+v", byName)
	}
	if _, hasBroken := byName["broken"]; hasBroken {
		t.Fatalf("broken symlink must be omitted: %+v", byName)
	}

	var ldDash, ldMiss, ldNotDir listDirResp
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"path": "-dashdir"},
	}, &ldDash); err != nil || ldDash.Status != "ok" {
		t.Fatalf("remote list_dir -dashdir = %+v, err=%v", ldDash, err)
	}
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"path": "does-not-exist"},
	}, &ldMiss); err != nil || ldMiss.Status != "missing" {
		t.Fatalf("remote list_dir missing = %+v, err=%v", ldMiss, err)
	}
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "list_dir", "args": map[string]any{"path": "remote.bin"},
	}, &ldNotDir); err != nil || ldNotDir.Status != "not_dir" {
		t.Fatalf("remote list_dir not_dir = %+v, err=%v", ldNotDir, err)
	}

	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}

	var dl map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:44444444-4444-4444-8444-444444444444", "path": "remote.bin"},
	}, &dl); err != nil {
		t.Fatalf("remote download_begin: %v", err)
	}
	version, _ := dl["version"].(string)
	if version == "" || int64(dl["size"].(float64)) != int64(len(wantBytes)) {
		t.Fatalf("remote download_begin = %+v", dl)
	}
	got, err := redeemBytesTicket(t, ctx, ts.URL, dl["ticket"].(string))
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("remote download got=%x err=%v, want %x", got, err, wantBytes)
	}

	var dlNM map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:55555555-5555-4555-8555-555555555555", "path": "remote.bin", "if_none_match": version},
	}, &dlNM); err != nil || dlNM["not_modified"] != true || dlNM["ticket"] != nil {
		t.Fatalf("remote if_none_match = %+v, err=%v", dlNM, err)
	}

	var ep map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:66666666-6666-4666-8666-666666666666", "path": "epoch0.txt"},
	}, &ep); err != nil {
		t.Fatalf("remote epoch0 download_begin: %v", err)
	}
	if ep["modified_at"] != "1970-01-01T00:00:00Z" || ep["version"] == nil || ep["version"] == "" {
		t.Fatalf("epoch0 reply = %+v", ep)
	}

	var dlRecent map[string]any
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:77777777-7777-4777-8777-777777777777", "path": "recent.txt"},
	}, &dlRecent); err != nil {
		t.Fatalf("remote recent download_begin: %v", err)
	}
	if v, has := dlRecent["version"]; has {
		t.Fatalf("recent remote file should omit version, got %v", v)
	}

	var re *rex.Error
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:88888888-8888-4888-8888-888888888888", "path": "remote.fifo"},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("remote FIFO err = %v, want 400 bad_request", err)
	}

	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "download_begin",
		"args": map[string]any{"ref": "download:99999999-9999-4999-8999-999999999999", "path": "huge.bin"},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("remote huge.bin err = %v, want 413 too_large", err)
	}

	// Oversized upload on remote machine (> 8 MiB) rejected with 413 too_large via backend.UploadLimit.
	if err := rc.Call(ctx, "block.method", map[string]any{
		"session_id": sid, "block_id": bid, "method": "upload_begin",
		"args": map[string]any{"ref": "upload:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "name": "huge.bin", "size": maxPutSize + 1},
	}, nil); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("remote huge upload err = %v, want 413 too_large", err)
	}

	rf := remoteFiles{hc: b.HC, machine: "vps", addr: addr}
	var sink bytes.Buffer
	if err := rf.ReadRegular(ctx, bigPath, &sink); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("remote ReadRegular huge.bin err = %v, want 413 too_large", err)
	}
}
