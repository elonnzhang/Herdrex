package hcbridge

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

	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

func serverClientFor(t *testing.T, b *Bridge, rc *rexcli.Conn) *rexsvr.Client {
	t.Helper()
	wantID := rc.Welcome.Client.ID
	for _, cl := range b.srv.Clients() {
		if cl.ID == wantID {
			return cl
		}
	}
	t.Fatalf("server client %q not found", wantID)
	return nil
}

func redeemBytesTicket(t *testing.T, ctx context.Context, baseURL, ticket string) ([]byte, error) {
	t.Helper()
	rawTicket, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(rawTicket) != 16 {
		return nil, errors.New("invalid ticket encoding")
	}
	ws, _, err := websocket.Dial(ctx, baseURL+"/api/data", &websocket.DialOptions{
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
	fs, b, _ := startTestBridge(t, "")
	addr := fs.AddTerminal(hc.Terminal{Name: "fmt", CWD: t.TempDir()})
	fs.SetHistory(addr, []string{"\x1b[32mhist-line\x1b[0m   "})
	fs.SetScreen(addr, []byte("\x1b[38:2::255:128:0;4:3mhello\x1b[4:0;38:5:196m!\x1b[0m   \nworld & <tag>  \xff"))

	ctx := t.Context()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	blockID := b.IDs.Rex("block", addr)

	// Invalid format -> 400 bad_request.
	var re *rex.Error
	if _, err := b.termFormat(ctx, blockID, addr, P{"format": "markdown"}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("invalid format err = %v, want 400 bad_request", err)
	}
	// Negative / non-integer max_bytes -> 400 bad_request.
	if _, err := b.termFormat(ctx, blockID, addr, P{"max_bytes": float64(-1)}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("negative max_bytes err = %v, want 400 bad_request", err)
	}
	if _, err := b.termFormat(ctx, blockID, addr, P{"max_bytes": 1.5}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("fractional max_bytes err = %v, want 400 bad_request", err)
	}

	// Default ("") / "text" strips ANSI, trims trailing spaces, sanitizes invalid UTF-8.
	resText, err := b.termFormat(ctx, blockID, addr, P{"format": "text", "trim": true})
	if err != nil {
		t.Fatalf("termFormat text: %v", err)
	}
	mText := resText.(map[string]any)
	if _, hasFmt := mText["format"]; hasFmt {
		t.Fatalf("unexpected non-schema format field in reply: %v", mText)
	}
	gotText := mText["content"].(string)
	if strings.Contains(gotText, "\x1b") {
		t.Fatalf("text format kept ANSI escapes: %q", gotText)
	}
	wantText := "hist-line\nhello!\nworld & <tag>  \uFFFD"
	if gotText != wantText {
		t.Fatalf("text format = %q, want %q", gotText, wantText)
	}

	// area="visible" / scrollback=false omits scrollback history.
	resVis, err := b.termFormat(ctx, blockID, addr, P{"format": "", "scrollback": false})
	if err != nil {
		t.Fatalf("termFormat scrollback=false: %v", err)
	}
	if strings.Contains(resVis.(map[string]any)["content"].(string), "hist-line") {
		t.Fatalf("scrollback=false included history: %v", resVis)
	}

	// format="vt" preserves ANSI escapes.
	resVT, err := b.termFormat(ctx, blockID, addr, P{"format": "vt"})
	if err != nil {
		t.Fatalf("termFormat vt: %v", err)
	}
	if !strings.Contains(resVT.(map[string]any)["content"].(string), "\x1b[38:2::255:128:0") {
		t.Fatalf("vt format lost escapes: %v", resVT)
	}

	// format="html" converts standard + colon SGR subparams and escapes HTML.
	resHTML, err := b.termFormat(ctx, blockID, addr, P{"format": "html", "trim": true})
	if err != nil {
		t.Fatalf("termFormat html: %v", err)
	}
	htmlStr := resHTML.(map[string]any)["content"].(string)
	if !strings.HasPrefix(htmlStr, "<pre>") || !strings.HasSuffix(htmlStr, "</pre>") ||
		!strings.Contains(htmlStr, "color:#ff8000") ||
		!strings.Contains(htmlStr, "text-decoration:underline") ||
		!strings.Contains(htmlStr, "color:#ff0000") ||
		!strings.Contains(htmlStr, "&amp; &lt;tag&gt;") {
		t.Fatalf("html format = %q", htmlStr)
	}

	// Paginated format with tiny max_bytes=2 (tests cutJSONString forward progress on '<' which escapes to 6 JSON bytes).
	resP1, err := b.termFormat(ctx, blockID, addr, P{"format": "html", "trim": true, "max_bytes": float64(2)})
	if err != nil {
		t.Fatalf("termFormat paginated: %v", err)
	}
	p1 := resP1.(map[string]any)
	chunk1 := p1["content"].(string)
	blobID := p1["id"].(int)
	total := p1["total"].(int)
	if chunk1 == "" || blobID == 0 || p1["eof"].(bool) || total != len(htmlStr) {
		t.Fatalf("page1 = %+v", p1)
	}
	var reassembled strings.Builder
	reassembled.WriteString(chunk1)
	off := len(chunk1)
	for {
		r, err := b.termBlobRead(blockID, false, P{
			"id":        float64(blobID),
			"offset":    float64(off),
			"max_bytes": float64(2),
		})
		if err != nil {
			t.Fatalf("termBlobRead off=%d: %v", off, err)
		}
		rm := r.(map[string]any)
		d := rm["data"].(string)
		if d == "" && !rm["eof"].(bool) {
			t.Fatalf("blob_read stalled at offset %d", off)
		}
		reassembled.WriteString(d)
		off += len(d)
		if rm["eof"].(bool) {
			break
		}
	}
	if reassembled.String() != htmlStr {
		t.Fatalf("reassembled len=%d != htmlStr len=%d", reassembled.Len(), len(htmlStr))
	}

	// Mid-UTF-8 offset -> 400 bad_request.
	// htmlStr ends with "\uFFFD</pre>" where \uFFFD is 3 bytes.
	fffdIdx := strings.Index(htmlStr, "\uFFFD")
	if fffdIdx < 0 {
		t.Fatalf("expected U+FFFD in %q", htmlStr)
	}
	if _, err := b.termBlobRead(blockID, false, P{"id": float64(blobID), "offset": float64(fffdIdx + 1)}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest {
		t.Fatalf("mid-UTF8 offset err = %v, want 400 bad_request", err)
	}

	// Unknown ID -> 404 not_found.
	if _, err := b.termBlobRead(blockID, false, P{"id": float64(99999)}); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("unknown id err = %v, want 404 not_found", err)
	}

	// forgetBlockBlobs clears stored blobs for that block.
	b.forgetBlockBlobs(blockID)
	if _, err := b.termBlobRead(blockID, false, P{}); !errors.As(err, &re) || re.Code != rex.CodeNotFound {
		t.Fatalf("after forgetBlockBlobs err = %v, want 404 not_found", err)
	}

	// Oversized output exceeding blobStore maxBytes -> 413 too_large (no phantom ID).
	b.blobStores().blobs.maxBytes = 16
	if _, err := b.termFormat(ctx, blockID, addr, P{"format": "text", "max_bytes": float64(4)}); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("oversized blob err = %v, want 413 too_large", err)
	}

	// closeBlobStores deletes entry from package registry.
	b.closeBlobStores()
	blobStoresMu.Lock()
	_, stillPresent := blobStoresMap[b.instance]
	blobStoresMu.Unlock()
	if stillPresent {
		t.Fatal("closeBlobStores did not remove instance entry")
	}
}

func TestOSC52StreamingClipboardCapture(t *testing.T) {
	fs, b, ts := startTestBridge(t, "")
	addr := fs.AddTerminal(hc.Terminal{Name: "clip", CWD: t.TempDir()})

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

	// Start controlling hub so termHub.drain watches live KindData frames.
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
			var ev rexcli.Event
			var ok bool
			select {
			case ev, ok = <-rc.Events():
				if !ok {
					t.Fatalf("event channel closed while waiting for clipboard_written")
				}
			case <-evCtx.Done():
				t.Fatalf("waiting for clipboard_written event: %v", evCtx.Err())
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
		}
	}

	// 1. Chunked OSC 52 with ST (\x1b\\) split across writes, preceded by non-52 OSC and query.
	seq1 := "\x1b]0;ignored-title\x07\x1b]52;c;?\x07\x1b]52;c;!!!\x07\x1b]52;c;" +
		base64.StdEncoding.EncodeToString([]byte("hello osc52")) + "\x1b\\"
	for i := 0; i < len(seq1); i += 3 {
		end := min(i+3, len(seq1))
		fs.WriteOutput(addr, []byte(seq1[i:end]))
	}
	ev1 := readClipEvent()
	if ev1["text"] != "hello osc52" || int(ev1["bytes"].(float64)) != len("hello osc52") || int(ev1["id"].(float64)) <= 0 {
		t.Fatalf("ev1 = %+v", ev1)
	}
	got1, err := b.termBlobRead(blockID, true, P{"id": ev1["id"]})
	if err != nil {
		t.Fatalf("clipboard_read 1: %v", err)
	}
	if got1.(map[string]any)["data"] != "hello osc52" || !got1.(map[string]any)["eof"].(bool) {
		t.Fatalf("clipboard_read 1 = %+v", got1)
	}

	// 2. Non-UTF-8 payload + aborted OSC 52 resync with BEL (\x07).
	bad := []byte{'a', 0xff, 0xfe, 'b'}
	seq2 := "\x1b]52;c;aborted\x1b]52;p;" + base64.StdEncoding.EncodeToString(bad) + "\x07"
	fs.WriteOutput(addr, []byte(seq2))
	ev2 := readClipEvent()
	wantSanitized := "a\uFFFDb"
	if ev2["text"] != wantSanitized || int(ev2["bytes"].(float64)) != len(wantSanitized) {
		t.Fatalf("ev2 = %+v, want %q", ev2, wantSanitized)
	}

	// 3. Oversized (> 64 KiB): omits "text", keeps "bytes" and "id", readable via clipboard_read.
	big := strings.Repeat("Z", maxClipboardText+256)
	fs.WriteOutput(addr, []byte("\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(big))+"\x07"))
	ev3 := readClipEvent()
	if _, hasText := ev3["text"]; hasText {
		t.Fatalf("oversized clipboard_written should omit text: %+v", ev3)
	}
	if int(ev3["bytes"].(float64)) != len(big) {
		t.Fatalf("oversized bytes = %v, want %d", ev3["bytes"], len(big))
	}
	got3, err := b.termBlobRead(blockID, true, P{"id": ev3["id"], "max_bytes": float64(maxBlobReadBytes)})
	if err != nil {
		t.Fatalf("clipboard_read 3: %v", err)
	}
	if got3.(map[string]any)["data"] != big || !got3.(map[string]any)["eof"].(bool) {
		t.Fatalf("clipboard_read 3 len=%d eof=%v", len(got3.(map[string]any)["data"].(string)), got3.(map[string]any)["eof"])
	}

	// 4. Empty OSC 52: stores "" and omits BOTH "bytes" and "text".
	fs.WriteOutput(addr, []byte("\x1b]52;c;\x07"))
	ev4 := readClipEvent()
	if _, hasBytes := ev4["bytes"]; hasBytes {
		t.Fatalf("empty OSC 52 included bytes: %+v", ev4)
	}
	if _, hasText := ev4["text"]; hasText {
		t.Fatalf("empty OSC 52 included text: %+v", ev4)
	}
	got4, err := b.termBlobRead(blockID, true, P{})
	if err != nil {
		t.Fatalf("clipboard_read empty: %v", err)
	}
	if got4.(map[string]any)["data"] != "" || got4.(map[string]any)["total"].(int) != 0 || !got4.(map[string]any)["eof"].(bool) {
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
	fifoPath := filepath.Join(dir, "named.pipe")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	fs, b, ts := startTestBridge(t, "")
	addr := fs.AddTerminal(hc.Terminal{Name: "local", CWD: dir})
	otherDir := t.TempDir()
	otherAddr := fs.AddTerminal(hc.Terminal{Name: "other", CWD: otherDir})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)
	otherSID := b.sessionIDForAddr(otherAddr)

	// listDir: subdirs only with case-insensitive prefix, broken symlink omitted.
	ldRes, err := b.listDir(ctx, addr, P{"prefix": "b"})
	if err != nil {
		t.Fatalf("listDir prefix=b: %v", err)
	}
	ldMap := ldRes.(map[string]any)
	entries := ldMap["entries"].([]DirEntry)
	if ldMap["status"] != "ok" || len(entries) != 1 || entries[0].Name != "Beta" || entries[0].File {
		t.Fatalf("listDir(prefix=b) = %+v", ldMap)
	}

	// listDir: files=true includes regular file + valid symlink, omits broken-link.
	ldAll, err := b.listDir(ctx, addr, P{"files": true})
	if err != nil {
		t.Fatalf("listDir files=true: %v", err)
	}
	byName := map[string]DirEntry{}
	for _, e := range ldAll.(map[string]any)["entries"].([]DirEntry) {
		byName[e.Name] = e
	}
	if !byName["hello%20world.txt"].File || !byName["link-dir"].Symlink {
		t.Fatalf("unexpected entries: %+v", byName)
	}
	if _, hasBroken := byName["broken-link"]; hasBroken {
		t.Fatalf("broken symlink must be omitted: %+v", byName)
	}

	// listDir: missing and not_dir statuses.
	ldMissing, err := b.listDir(ctx, addr, P{"path": filepath.Join(dir, "nope")})
	if err != nil || ldMissing.(map[string]any)["status"] != "missing" {
		t.Fatalf("listDir missing = %+v, err=%v", ldMissing, err)
	}
	ldNotDir, err := b.listDir(ctx, addr, P{"path": "hello%20world.txt"})
	if err != nil || ldNotDir.(map[string]any)["status"] != "not_dir" {
		t.Fatalf("listDir not_dir = %+v, err=%v", ldNotDir, err)
	}

	// Dial Rex client for downloadBegin tests.
	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "dl-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	cl := serverClientFor(t, b, rc)

	var re *rex.Error
	// Unattached client -> 409 conflict.
	if _, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:11111111-1111-4111-8111-111111111111",
		"path": "hello%20world.txt",
	}); !errors.As(err, &re) || re.Code != rex.CodeConflict || re.Status != 409 {
		t.Fatalf("unattached downloadBegin err = %v, want 409 conflict", err)
	}

	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": otherSID}, nil); err != nil {
		t.Fatal(err)
	}

	// Cross-session block -> 404 not_found.
	if _, err := b.downloadBegin(ctx, cl, otherSID, addr, P{
		"ref":  "download:11111111-1111-4111-8111-111111111111",
		"path": "hello%20world.txt",
	}); !errors.As(err, &re) || re.Code != rex.CodeNotFound || re.Status != 404 {
		t.Fatalf("cross-session downloadBegin err = %v, want 404 not_found", err)
	}

	// FIFO rejected without blocking -> 400 bad_request.
	if _, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:11111111-1111-4111-8111-111111111111",
		"path": "named.pipe",
	}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("FIFO downloadBegin err = %v, want 400 bad_request", err)
	}

	// file:// URL with literal %20 (must NOT %-unescape!) downloads exact bytes.
	dlRes, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:11111111-1111-4111-8111-111111111111",
		"path": "file://localhost" + filePath,
	})
	if err != nil {
		t.Fatalf("downloadBegin local: %v", err)
	}
	dl := dlRes.(map[string]any)
	version, _ := dl["version"].(string)
	ticket, _ := dl["ticket"].(string)
	if dl["name"] != "hello%20world.txt" || dl["size"].(int64) != int64(len(wantBytes)) || version == "" || ticket == "" {
		t.Fatalf("downloadBegin reply = %+v", dl)
	}
	got, err := redeemBytesTicket(t, ctx, ts.URL, ticket)
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("redeemBytesTicket got=%q err=%v, want %q", string(got), err, string(wantBytes))
	}

	// if_none_match -> not_modified: true with no ticket.
	dlNM, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":           "download:22222222-2222-4222-8222-222222222222",
		"path":          "hello%20world.txt",
		"if_none_match": version,
	})
	if err != nil {
		t.Fatalf("downloadBegin if_none_match: %v", err)
	}
	if nm := dlNM.(map[string]any); nm["not_modified"] != true || nm["ticket"] != nil {
		t.Fatalf("if_none_match reply = %+v", nm)
	}

	// Detach revokes pending download ticket!
	dlRev, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:33333333-3333-4333-8333-333333333333",
		"path": "hello%20world.txt",
	})
	if err != nil {
		t.Fatalf("downloadBegin before detach: %v", err)
	}
	revTicket := dlRev.(map[string]any)["ticket"].(string)
	if err := rc.Call(ctx, "session.detach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatalf("session.detach: %v", err)
	}
	if _, err := redeemBytesTicket(t, ctx, ts.URL, revTicket); err == nil {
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
	// File with newline & tab in name (tests NUL-delimited list_dir script).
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

	// File with epoch 0 mtime (must be preserved as 1970-01-01T00:00:00Z with non-empty version).
	epochPath := filepath.Join(dir, "epoch0.txt")
	if err := os.WriteFile(epochPath, []byte("epoch0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(epochPath, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}

	// Fresh file (<2s old): version must be omitted by cache-poisoning guard.
	recentPath := filepath.Join(dir, "recent.txt")
	if err := os.WriteFile(recentPath, []byte("fresh"), 0o644); err != nil {
		t.Fatal(err)
	}

	// FIFO on remote: must be rejected with 400 bad_request.
	fifoPath := filepath.Join(dir, "remote.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Oversized file (> 8 MiB): must return 413 too_large!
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

	fs, b, ts := startTestBridge(t, "")
	fs.AddMachine(hc.Machine{Name: "vps", Connected: true})
	addr := fs.AddTerminal(hc.Terminal{
		Address: "vps/t1",
		Host:    "vps",
		Name:    "box",
		CWD:     dir,
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	sid := b.sessionIDForAddr(addr)

	// Remote list_dir with files=true preserves newline/tab filenames, -dashdir, valid symlink, omits broken.
	ldRes, err := b.listDir(ctx, addr, P{"files": true})
	if err != nil {
		t.Fatalf("remote listDir: %v", err)
	}
	ldMap := ldRes.(map[string]any)
	if ldMap["status"] != "ok" {
		t.Fatalf("remote listDir status = %v", ldMap["status"])
	}
	byName := map[string]DirEntry{}
	for _, e := range ldMap["entries"].([]DirEntry) {
		byName[e.Name] = e
	}
	if _, ok := byName["-dashdir"]; !ok {
		t.Fatalf("missing -dashdir in remote listDir: %+v", byName)
	}
	if !byName[weirdName].File {
		t.Fatalf("missing newline/tab file in remote listDir: %+v", byName)
	}
	if !byName["link-sub"].Symlink {
		t.Fatalf("missing symlink flag on link-sub: %+v", byName)
	}
	if _, hasBroken := byName["broken"]; hasBroken {
		t.Fatalf("broken symlink must be omitted: %+v", byName)
	}

	// Remote list_dir into -dashdir tests leading-dash cd protection.
	ldDash, err := b.listDir(ctx, addr, P{"path": "-dashdir"})
	if err != nil || ldDash.(map[string]any)["status"] != "ok" {
		t.Fatalf("remote listDir -dashdir = %+v, err=%v", ldDash, err)
	}

	// Remote list_dir missing & not_dir.
	ldMiss, err := b.listDir(ctx, addr, P{"path": "does-not-exist"})
	if err != nil || ldMiss.(map[string]any)["status"] != "missing" {
		t.Fatalf("remote listDir missing = %+v, err=%v", ldMiss, err)
	}
	ldNotDir, err := b.listDir(ctx, addr, P{"path": "remote.bin"})
	if err != nil || ldNotDir.(map[string]any)["status"] != "not_dir" {
		t.Fatalf("remote listDir not_dir = %+v, err=%v", ldNotDir, err)
	}

	// Attach Rex client for remote downloadBegin.
	rc, err := rexcli.Dial(ctx, ts.URL, &rexcli.Options{Kind: "cli", Name: "remote-dl"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if err := rc.Call(ctx, "session.attach", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	cl := serverClientFor(t, b, rc)

	// Download binary regular file over machine.exec + rex.data.bytes.v1.
	dlRes, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:44444444-4444-4444-8444-444444444444",
		"path": "remote.bin",
	})
	if err != nil {
		t.Fatalf("remote downloadBegin: %v", err)
	}
	dl := dlRes.(map[string]any)
	version, _ := dl["version"].(string)
	if version == "" || dl["size"].(int64) != int64(len(wantBytes)) {
		t.Fatalf("remote downloadBegin = %+v", dl)
	}
	got, err := redeemBytesTicket(t, ctx, ts.URL, dl["ticket"].(string))
	if err != nil || !bytes.Equal(got, wantBytes) {
		t.Fatalf("remote download got=%x err=%v, want %x", got, err, wantBytes)
	}

	// if_none_match works on remote file.
	dlNM, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":           "download:55555555-5555-4555-8555-555555555555",
		"path":          "remote.bin",
		"if_none_match": version,
	})
	if err != nil || dlNM.(map[string]any)["not_modified"] != true || dlNM.(map[string]any)["ticket"] != nil {
		t.Fatalf("remote if_none_match = %+v, err=%v", dlNM, err)
	}

	// Epoch 0 file preserves 1970-01-01T00:00:00Z and emits version.
	dlEpoch, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:66666666-6666-4666-8666-666666666666",
		"path": "epoch0.txt",
	})
	if err != nil {
		t.Fatalf("remote epoch0 downloadBegin: %v", err)
	}
	ep := dlEpoch.(map[string]any)
	if ep["modified_at"] != "1970-01-01T00:00:00Z" || ep["version"] == nil || ep["version"] == "" {
		t.Fatalf("epoch0 reply = %+v", ep)
	}

	// Recent (<2s) file omits version (cache-poisoning guard).
	dlRecent, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:77777777-7777-4777-8777-777777777777",
		"path": "recent.txt",
	})
	if err != nil {
		t.Fatalf("remote recent downloadBegin: %v", err)
	}
	if v, has := dlRecent.(map[string]any)["version"]; has {
		t.Fatalf("recent remote file should omit version, got %v", v)
	}

	// Remote FIFO -> 400 bad_request.
	var re *rex.Error
	if _, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:88888888-8888-4888-8888-888888888888",
		"path": "remote.fifo",
	}); !errors.As(err, &re) || re.Code != rex.CodeBadRequest || re.Status != 400 {
		t.Fatalf("remote FIFO err = %v, want 400 bad_request", err)
	}

	// Remote file > 8 MiB -> 413 too_large from downloadBegin.
	if _, err := b.downloadBegin(ctx, cl, sid, addr, P{
		"ref":  "download:99999999-9999-4999-8999-999999999999",
		"path": "huge.bin",
	}); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("remote huge.bin err = %v, want 413 too_large", err)
	}

	// Direct remoteFiles.ReadRegular on > 8 MiB file returns 413 too_large when res.Truncated is true.
	rf := remoteFiles{hc: b.HC, machine: "vps"}
	var sink bytes.Buffer
	if err := rf.ReadRegular(ctx, bigPath, &sink); !errors.As(err, &re) || re.Code != rex.CodeTooLarge || re.Status != 413 {
		t.Fatalf("remote ReadRegular huge.bin err = %v, want 413 too_large", err)
	}
}
