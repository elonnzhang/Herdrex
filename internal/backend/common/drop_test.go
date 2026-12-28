package common

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

// The expected values below are what Rex 1.1.0-preview.4 did on a shell,
// probed on an isolated server.

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func textItem(s string) map[string]any {
	return map[string]any{"kind": "data", "mime": "text/plain", "data": b64(s)}
}

func dropOn(t *testing.T, conn *client.Conn, items ...map[string]any) (api.TerminalDropResult, error) {
	t.Helper()
	var r api.TerminalDropResult
	if items == nil {
		items = []map[string]any{}
	}
	err := blockCall(t, conn, "drop", map[string]any{"items": items}, &r)
	return r, err
}

// written is what the block b1 was sent, and forgets it.
func (o *oneSession) takeWritten() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.written["b1"]
	delete(o.written, "b1")
	return w
}

func pasted(s string) string { return termcodec.PasteStart + s + termcodec.PasteEnd }

func TestTerminalDropText(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)

	// Every text item, in order, in one paste. A line feed becomes a
	// carriage return, as Enter types it; other C0 controls and DEL become
	// spaces; tabs, carriage returns and C1 characters stay.
	if _, err := dropOn(t, conn, textItem("a\nb\r\nc\rd\x1be\tf\x00g\x7fh"), textItem("E\u0085e\u009be")); err != nil {
		t.Fatal(err)
	}
	if got, want := o.takeWritten(), pasted("a\rb\r\rc\rd e\tf g h"+"E\u0085e\u009be"); got != want {
		t.Errorf("pasted %q, want %q", got, want)
	}
	// A kind Rex does not know is data; the media type is matched without
	// case.
	if _, err := dropOn(t, conn, map[string]any{"kind": "weird", "mime": "TEXT/PLAIN", "data": b64("I")}); err != nil {
		t.Fatal(err)
	}
	if got := o.takeWritten(); got != pasted("I") {
		t.Errorf("pasted %q, want I", got)
	}
	// Nothing, or empty text, types nothing.
	for _, items := range [][]map[string]any{nil, {textItem("")}} {
		if r, err := dropOn(t, conn, items...); err != nil || r.Send != nil {
			t.Errorf("drop %v = %+v, %v; want {}", items, r, err)
		}
	}
	if got := o.takeWritten(); got != "" {
		t.Errorf("an empty drop typed %q", got)
	}
}

func TestTerminalDropRefusals(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	notFile := "refused: an item is not a file or folder, and a terminal only takes files and folders"
	for name, tc := range map[string]struct {
		items []map[string]any
		want  string
	}{
		"html":          {[]map[string]any{{"kind": "data", "mime": "text/html", "data": b64("x")}}, notFile},
		"no mime":       {[]map[string]any{{"kind": "data", "data": b64("x")}}, notFile},
		"charset":       {[]map[string]any{{"kind": "data", "mime": "text/plain; charset=utf-8", "data": b64("x")}}, notFile},
		"html and file": {[]map[string]any{{"kind": "data", "mime": "text/html", "data": b64("x")}, {"kind": "file", "name": "h", "path": "/etc/hosts"}}, notFile},
		"text and file": {[]map[string]any{textItem("x"), {"kind": "file", "name": "h", "path": "/etc/hosts"}}, "refused: a terminal takes text or files in one drop, but not both"},
		"not utf-8":     {[]map[string]any{{"kind": "data", "mime": "text/plain", "data": base64.StdEncoding.EncodeToString([]byte{'A', 0xff, 'B'})}}, "refused: the text is not valid UTF-8, so the terminal can't paste it"},
		"too big":       {[]map[string]any{{"kind": "data", "mime": "text/plain", "size": 2097153}}, "refused: the text is larger than 2 MB, the most a terminal takes in one paste"},
		"too big, sum":  {[]map[string]any{{"kind": "data", "mime": "text/plain", "size": 1500000}, {"kind": "data", "mime": "text/plain", "size": 1500000}}, "refused: the text is larger than 2 MB, the most a terminal takes in one paste"},
		// A size near the end of an int64 must not wrap below the limit.
		"huge size":  {[]map[string]any{{"kind": "data", "mime": "text/plain", "size": int64(math.MaxInt64)}, {"kind": "data", "mime": "text/plain", "size": int64(math.MaxInt64)}}, "refused: the text is larger than 2 MB, the most a terminal takes in one paste"},
		"bad base64": {[]map[string]any{{"kind": "data", "mime": "text/plain", "data": "@@@"}}, "bad_request: decoding input: json: cannot unmarshal string into Go struct field BlockDropInput.items.0.data of type []uint8: illegal base64 data at input byte 0"},
	} {
		_, err := dropOn(t, conn, tc.items...)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	if got := o.takeWritten(); got != "" {
		t.Errorf("refused drops typed %q", got)
	}
}

var dropRefPattern = regexp.MustCompile(`^drop:[A-Z2-7]{26}$`)

func tarOne(name string, body []byte) []byte {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
	w.Write(body)
	w.Close()
	return b.Bytes()
}

// sendRef sends payload on the drop: ref of b1 and returns how the stream
// ended: 1000 when it closed normally.
func sendRef(t *testing.T, conn *client.Conn, ref string, payload []byte) int {
	t.Helper()
	code, err := sendRefCode(conn, ref, payload)
	if err != nil {
		t.Fatalf("sending on %s: %v", ref, err)
	}
	return code
}

// sendRefCode is sendRef without failing the test, for a goroutine: it
// returns how the stream ended, and the error that ended it without a code.
func sendRefCode(conn *client.Conn, ref string, payload []byte) (int, error) {
	var tk struct{ Ticket string }
	if err := conn.Call(context.Background(), "data.connect", map[string]any{"session_id": "s1", "block_id": "b1", "data_ref_id": ref, "subprotocol": rex.DataBytesProtocol}, &tk); err != nil {
		return 0, err
	}
	err := conn.SendData(context.Background(), tk.Ticket, bytes.NewReader(payload))
	if err == nil {
		return rex.CloseNormal, nil
	}
	if ce, ok := errors.AsType[*client.CloseError](err); ok {
		return ce.Code, nil
	}
	return 0, err
}

// waitWritten waits until b1 was sent something, and returns it.
func (o *oneSession) waitWritten(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if w := o.takeWritten(); w != "" {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing was typed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTerminalDropTextByRef(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)

	// 2 MiB is the most; the item with its text inline needs no ref, and
	// the paste waits for the other.
	r, err := dropOn(t, conn, textItem("X"), map[string]any{"kind": "data", "mime": "text/plain", "size": 2097152 - 1})
	if err != nil || len(r.Send) != 1 || r.Send[0].Item != 1 || !dropRefPattern.MatchString(r.Send[0].Ref) {
		t.Fatalf("drop = %+v, %v; want one ref for item 1", r, err)
	}
	if got := o.takeWritten(); got != "" {
		t.Fatalf("typed %q before the content came", got)
	}
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("x", []byte("TAR\nline2"))); code != rex.CloseNormal {
		t.Fatalf("the stream ended with %d", code)
	}
	if got := o.waitWritten(t); got != pasted("XTAR\rline2") {
		t.Errorf("pasted %q, want XTAR\\rline2", got)
	}
	// A ref opens once.
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("x", []byte("again"))); code != rex.CloseProviderUnavailable {
		t.Errorf("a used ref ended with %d, want 1008", code)
	}

	// Content that is not a tar of one file breaks the stream's rules, and
	// text that is not UTF-8 fails it.
	for payload, want := range map[string]int{
		"RAW":                                  rex.ClosePolicy,
		string(tarOne("x", []byte{'A', 0xff})): rex.CloseProviderFailed,
	} {
		r, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"})
		if err != nil || len(r.Send) != 1 {
			t.Fatalf("drop = %+v, %v", r, err)
		}
		if code := sendRef(t, conn, r.Send[0].Ref, []byte(payload)); code != want {
			t.Errorf("payload %q ended with %d, want %d", payload, code, want)
		}
	}
	if got := o.takeWritten(); got != "" {
		t.Errorf("failed streams typed %q", got)
	}
}

func TestTerminalDropFiles(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	dir := t.TempDir()
	for _, n := range []string{"f one.txt", "it's $x", "a=b,c@d+e%f:g^", "(p){b}<i>!~#*?[z]&;|\"\\"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	os.Mkdir(filepath.Join(dir, "ü dir"), 0o755)

	// Files and folders here are pasted as their paths, each with a
	// backslash before the characters a shell would read, and a space
	// after each.
	if _, err := dropOn(t, conn,
		map[string]any{"kind": "file", "name": "f one.txt", "path": filepath.Join(dir, "f one.txt")},
		map[string]any{"kind": "file", "name": "q", "path": filepath.Join(dir, "it's $x")},
		map[string]any{"kind": "file", "name": "s", "path": filepath.Join(dir, "a=b,c@d+e%f:g^")},
		map[string]any{"kind": "file", "name": "p", "path": filepath.Join(dir, "(p){b}<i>!~#*?[z]&;|\"\\")},
		map[string]any{"kind": "directory", "name": "ü dir", "path": filepath.Join(dir, "ü dir")},
	); err != nil {
		t.Fatal(err)
	}
	q := quotePath(dir)
	want := pasted(q + `/f\ one.txt ` + q + `/it\'s\ \$x ` + q + `/a=b,c@d+e%f:g^ ` +
		q + `/\(p\)\{b\}\<i\>\!\~\#\*\?\[z\]\&\;\|\"\\ ` + q + `/ü\ dir `)
	if got := o.takeWritten(); got != want {
		t.Errorf("pasted\n %q\nwant\n %q", got, want)
	}

	// A path with a control character is refused, by the item's name.
	tab := filepath.Join(dir, "a\tb")
	os.WriteFile(tab, nil, 0o644)
	if _, err := dropOn(t, conn, map[string]any{"kind": "file", "name": "q", "path": tab}); err == nil ||
		err.Error() != `refused: the path of "q" has a control character or an invisible character in it, and pasting it could run a command or hide part of the line` {
		t.Errorf("a path with a tab: %v", err)
	}

	// A file that is not here comes on a ref and is pasted as the path of
	// its copy here.
	r, err := dropOn(t, conn, map[string]any{"kind": "file", "name": "remote one.txt", "size": 5})
	if err != nil || len(r.Send) != 1 || r.Send[0].Item != 0 || !dropRefPattern.MatchString(r.Send[0].Ref) {
		t.Fatalf("drop of a file not here = %+v, %v", r, err)
	}
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("whatever", []byte("hello"))); code != rex.CloseNormal {
		t.Fatalf("the stream ended with %d", code)
	}
	got := o.waitWritten(t)
	m := regexp.MustCompile(`^` + regexp.QuoteMeta(termcodec.PasteStart) + `(.*)/remote\\ one\.txt ` + regexp.QuoteMeta(termcodec.PasteEnd) + `$`).FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("pasted %q, want the path of a copy named remote one.txt", got)
	}
	if body, err := os.ReadFile(filepath.Join(m[1], "remote one.txt")); err != nil || string(body) != "hello" {
		t.Errorf("the copy holds %q, %v", body, err)
	}
	os.RemoveAll(m[1])

	// A folder that is not here cannot be copied over a drop yet.
	if _, err := dropOn(t, conn, map[string]any{"kind": "directory", "name": "gone", "path": "/nonexistent/gone"}); err == nil ||
		!strings.HasPrefix(err.Error(), "refused: ") {
		t.Errorf("a folder not here: %v, want refused", err)
	}
	if got := o.takeWritten(); got != "" {
		t.Errorf("typed %q", got)
	}
}

// A drop: ref nobody made ends as unavailable, as Rex's do.
func TestUnknownDropRef(t *testing.T) {
	_, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	if code := sendRef(t, conn, "drop:AAAAAAAAAAAAAAAAAAAAAAAAAA", tarOne("x", nil)); code != rex.CloseProviderUnavailable {
		t.Errorf("an unknown ref ended with %d, want 1008", code)
	}
}

func TestQuotePath(t *testing.T) {
	for in, want := range map[string]string{
		"/tmp/plain.txt": "/tmp/plain.txt",
		"/tmp/ü é.txt":   `/tmp/ü\ é.txt`,
		"/tmp/end~":      `/tmp/end\~`,
		"-dash":          "-dash",
		"/a`b":           "/a\\`b",
	} {
		if got := quotePath(in); got != want {
			t.Errorf("quotePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestPathAbsOnRemotePOSIX checks that a slash-rooted path on a remote POSIX
// machine counts as absolute even when the bridge runs on Windows, whose
// filepath.IsAbs rejects it, while Windows drive paths stay filepath's call.
func TestPathAbsOnRemotePOSIX(t *testing.T) {
	// What Windows filepath.IsAbs accepts: a drive path, but not a POSIX one.
	windowsAbs := func(p string) bool {
		return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
	}
	for _, p := range []string{"/tmp/a.txt", "/", "/a b.txt"} {
		if !pathAbs(p, windowsAbs) {
			t.Errorf("pathAbs(%q, windowsAbs) = false, want true for a POSIX path", p)
		}
	}
	for _, p := range []string{`C:\tmp\a.txt`, "C:/tmp/a.txt"} {
		if !pathAbs(p, windowsAbs) {
			t.Errorf("pathAbs(%q, windowsAbs) = false, want true for a Windows drive path", p)
		}
	}
	for _, p := range []string{"", "a.txt", "./a", "~", "C:relative"} {
		if pathAbs(p, windowsAbs) {
			t.Errorf("pathAbs(%q, windowsAbs) = true, want false", p)
		}
	}
	if !pathAbs("/tmp/a.txt", filepath.IsAbs) || pathAbs("a.txt", filepath.IsAbs) {
		t.Errorf("pathAbs disagrees with filepath.IsAbs on this machine")
	}
}

// dropFiles is a Files that keeps the copy of a file in memory and counts
// what its discard removed, so a test sees whether Common cleaned up.
type dropFiles struct {
	mu        sync.Mutex
	stored    map[string]bool
	discarded int
}

func newDropFiles() *dropFiles { return &dropFiles{stored: map[string]bool{}} }

func (f *dropFiles) HomeDir(context.Context) (string, error) { return "/tmp", nil }

func (f *dropFiles) ListDir(context.Context, string, string, int, bool) (ListDirResult, error) {
	return ListDirResult{Status: "not_found", Entries: []api.Entry{}}, nil
}

func (f *dropFiles) StatRegular(context.Context, string) (FileMeta, error) {
	return FileMeta{}, os.ErrNotExist
}

func (f *dropFiles) ReadRegular(context.Context, string, io.Writer) error { return os.ErrNotExist }

func (f *dropFiles) Store(_ context.Context, name string, _ []byte) (string, func(), error) {
	path := filepath.Join("/tmp/drop-test", name)
	f.mu.Lock()
	f.stored[path] = true
	f.mu.Unlock()
	return path, func() {
		f.mu.Lock()
		delete(f.stored, path)
		f.discarded++
		f.mu.Unlock()
	}, nil
}

// copies is how many stored files are still there, and discards how many
// discards ran.
func (f *dropFiles) copies() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stored)
}

func (f *dropFiles) discards() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.discarded
}

// dropBackend is oneSession with Files of its own, so a test sees the copies
// a drop makes.
type dropBackend struct {
	oneSession
	files *dropFiles
}

func (b *dropBackend) BlockFiles(context.Context, api.BlockTarget) (Files, error) {
	return b.files, nil
}

func serveDropBackend(t *testing.T, files *dropFiles) (*dropBackend, func() *client.Conn) {
	t.Helper()
	o := &dropBackend{oneSession: oneSession{focused: "b1", sizes: map[string]Size{}, written: map[string]string{}}, files: files}
	srv := server.New()
	if err := Register(srv, o); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return o, func() *client.Conn {
		conn, err := client.Dial(t.Context(), hs.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
}

// dropsWaiting is how many refs wait for content, and dropBytes what the
// drops hold.
func (o *oneSession) dropsWaiting() (refs, bytes int) {
	o.dropMu.Lock()
	defer o.dropMu.Unlock()
	return len(o.drops), o.dropBytes
}

// TestTerminalDropTextAcrossRefs checks that the refs of one drop share the
// 2 MiB paste limit: two streams that are each under it, open at the same
// moment, do not together paste over it.
func TestTerminalDropTextAcrossRefs(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	other := dial()
	attach(t, other)
	r, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"}, map[string]any{"kind": "data", "mime": "text/plain"})
	if err != nil || len(r.Send) != 2 {
		t.Fatalf("drop = %+v, %v; want a ref for each item", r, err)
	}
	// Both streams are open at once, each 1.5 MiB: together they make 3 MiB.
	codes := make(chan int, 2)
	for i, c := range []*client.Conn{conn, other} {
		go func() {
			code, _ := sendRefCode(c, r.Send[i].Ref, tarOne("x", bytes.Repeat([]byte("a"), 1536<<10)))
			codes <- code
		}()
	}
	got := []int{<-codes, <-codes}
	if !slices.Contains(got, rex.CloseProviderFailed) {
		t.Errorf("the streams ended with %v, want one to fail at 1011", got)
	}
	if w := o.takeWritten(); w != "" {
		t.Errorf("pasted %d bytes, want nothing", len(w))
	}
	if refs, bytes := o.dropsWaiting(); refs != 0 || bytes != 0 {
		t.Errorf("%d refs and %d bytes left waiting, want none", refs, bytes)
	}
}

// TestTerminalDropTextAcrossRefsWithinLimit checks that the refs of one drop
// may together paste exactly the limit, in item order.
func TestTerminalDropTextAcrossRefsWithinLimit(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	r, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"}, map[string]any{"kind": "data", "mime": "text/plain"})
	if err != nil || len(r.Send) != 2 {
		t.Fatalf("drop = %+v, %v", r, err)
	}
	// The second ref's content comes first, and the paste keeps item order.
	if code := sendRef(t, conn, r.Send[1].Ref, tarOne("x", bytes.Repeat([]byte("b"), 1<<20))); code != rex.CloseNormal {
		t.Fatalf("the second stream ended with %d", code)
	}
	if got := o.takeWritten(); got != "" {
		t.Fatalf("typed %d bytes before the drop was whole", len(got))
	}
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("x", bytes.Repeat([]byte("a"), 1<<20))); code != rex.CloseNormal {
		t.Fatalf("the first stream ended with %d", code)
	}
	got := o.takeWritten()
	want := pasted(strings.Repeat("a", 1<<20) + strings.Repeat("b", 1<<20))
	if got != want {
		t.Errorf("pasted %d bytes, want %d in item order", len(got), len(want))
	}
}

// TestTerminalDropFileFailureRemovesEarlierCopies checks that a copy the drop
// made for one item goes when another item's stream fails: the drop can never
// be pasted whole.
func TestTerminalDropFileFailureRemovesEarlierCopies(t *testing.T) {
	f := newDropFiles()
	o, dial := serveDropBackend(t, f)
	conn := dial()
	attach(t, conn)
	r, err := dropOn(t, conn, map[string]any{"kind": "file", "name": "a.txt"}, map[string]any{"kind": "file", "name": "b.txt"})
	if err != nil || len(r.Send) != 2 {
		t.Fatalf("drop = %+v, %v", r, err)
	}
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("a", []byte("A"))); code != rex.CloseNormal {
		t.Fatalf("the first stream ended with %d", code)
	}
	if n := f.copies(); n != 1 {
		t.Fatalf("%d copies, want 1", n)
	}
	if code := sendRef(t, conn, r.Send[1].Ref, []byte("RAW")); code != rex.ClosePolicy {
		t.Fatalf("the second stream ended with %d, want 4006", code)
	}
	if n := f.copies(); n != 0 {
		t.Errorf("%d copies left after the drop failed, want none", n)
	}
	if n := f.discards(); n != 1 {
		t.Errorf("%d discards ran, want one", n)
	}
	if got := o.takeWritten(); got != "" {
		t.Errorf("pasted %q", got)
	}
}

// TestForgetBlockForgetsDrops checks that a block closing forgets the drops
// waiting on it, gives back their bytes, and removes the copies they kept.
func TestForgetBlockForgetsDrops(t *testing.T) {
	f := newDropFiles()
	o, dial := serveDropBackend(t, f)
	conn := dial()
	attach(t, conn)
	r, err := dropOn(t, conn, map[string]any{"kind": "file", "name": "a.txt"}, map[string]any{"kind": "file", "name": "b.txt"})
	if err != nil || len(r.Send) != 2 {
		t.Fatalf("drop = %+v, %v", r, err)
	}
	// One copy is kept while the drop waits for its other file.
	if code := sendRef(t, conn, r.Send[0].Ref, tarOne("a", []byte("A"))); code != rex.CloseNormal {
		t.Fatalf("the first stream ended with %d", code)
	}
	if n := f.copies(); n != 1 {
		t.Fatalf("%d copies, want 1", n)
	}
	refs, bytes := o.dropsWaiting()
	if refs != 2 || bytes != 1 {
		t.Fatalf("%d refs and %d bytes waiting, want 2 refs and 1 byte", refs, bytes)
	}

	o.ForgetBlock("b1")
	if refs, bytes := o.dropsWaiting(); refs != 0 || bytes != 0 {
		t.Errorf("ForgetBlock left %d refs and %d bytes waiting, want none", refs, bytes)
	}
	if n := f.copies(); n != 0 {
		t.Errorf("%d copies left after ForgetBlock, want none", n)
	}
	if n := f.discards(); n != 1 {
		t.Errorf("%d discards ran, want one", n)
	}
	if code := sendRef(t, conn, r.Send[1].Ref, tarOne("b", []byte("B"))); code != rex.CloseProviderUnavailable {
		t.Errorf("a ref of the forgotten drop ended with %d, want 1008", code)
	}
}

// TestTerminalDropRefChecksTheBlock checks that a drop needing content is a
// call on a block that exists; no ref is made for another.
func TestTerminalDropRefChecksTheBlock(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	_, err := o.TerminalDrop(t.Context(), &server.Client{}, api.BlockTarget{SessionID: "s1", BlockID: "b9"},
		&api.TerminalDropParams{Items: []api.TerminalDropParamsItem{{Kind: "data", Mime: api.Optional("text/plain")}}})
	if err == nil || err.Error() != "not_found: block is not in the session" {
		t.Errorf("a drop on a block that is not there: %v", err)
	}
	if refs, _ := o.dropsWaiting(); refs != 0 {
		t.Errorf("%d refs made for a block that is not there", refs)
	}
}

// TestTerminalDropRefCap checks that drops waiting for content are bounded, so
// their refs cannot grow without end.
func TestTerminalDropRefCap(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	for i := range maxDropRefs {
		r, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"})
		if err != nil || len(r.Send) != 1 {
			t.Fatalf("drop %d = %+v, %v", i, r, err)
		}
	}
	if _, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"}); err == nil ||
		!strings.HasPrefix(err.Error(), "too_large: ") {
		t.Errorf("a drop over the cap: %v, want too_large", err)
	}
	if refs, _ := o.dropsWaiting(); refs != maxDropRefs {
		t.Errorf("%d refs waiting, want %d", refs, maxDropRefs)
	}
}

// TestDropsFollowTheClient checks that the refs a client left waiting go when
// it disconnects or the server closes, so their content cannot strand.
func TestDropsFollowTheClient(t *testing.T) {
	o, dial := serveOneSession(t)
	conn := dial()
	attach(t, conn)
	if _, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"}, textItem("x")); err != nil {
		t.Fatal(err)
	}
	if refs, _ := o.dropsWaiting(); refs != 1 {
		t.Fatalf("%d refs waiting, want 1", refs)
	}
	o.CloseUploads()
	if refs, bytes := o.dropsWaiting(); refs != 0 || bytes != 0 {
		t.Errorf("CloseUploads left %d refs and %d bytes", refs, bytes)
	}

	if _, err := dropOn(t, conn, map[string]any{"kind": "data", "mime": "text/plain"}, textItem("y")); err != nil {
		t.Fatal(err)
	}
	if refs, _ := o.dropsWaiting(); refs != 1 {
		t.Fatalf("%d refs waiting, want 1", refs)
	}
	conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if refs, bytes := o.dropsWaiting(); refs == 0 && bytes == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refs of the client that left were not forgotten")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDropSweptWhileItsContentComes exercises a drop going past its time
// while one of its refs is still bringing content: the sweep and the stream
// meet on the drop, which the race detector watches, and the drop leaves
// nothing behind either way.
func TestDropSweptWhileItsContentComes(t *testing.T) {
	f := newDropFiles()
	o, dial := serveDropBackend(t, f)
	conn := dial()
	attach(t, conn)
	sweeper := dial()
	for i := range 8 {
		r, err := dropOn(t, conn, map[string]any{"kind": "file", "name": "a.txt"}, map[string]any{"kind": "file", "name": "b.txt"})
		if err != nil || len(r.Send) != 2 {
			t.Fatalf("drop %d = %+v, %v", i, r, err)
		}
		// The first ref opens, and the drop's time is over as its content comes.
		var tk struct{ Ticket string }
		call(t, conn, "data.connect", map[string]any{"session_id": "s1", "block_id": "b1", "data_ref_id": r.Send[0].Ref, "subprotocol": rex.DataBytesProtocol}, &tk)
		o.dropMu.Lock()
		for _, x := range o.drops {
			x.d.expires = time.Now().Add(-time.Second)
		}
		o.dropMu.Unlock()
		sent := make(chan error, 1)
		go func() {
			// 1.5 MiB keeps the stream open while the sweeps walk the drop.
			sent <- conn.SendData(t.Context(), tk.Ticket, bytes.NewReader(tarOne("a", bytes.Repeat([]byte("A"), 1536<<10))))
		}()
		for range 16 {
			if _, err := dropOn(t, sweeper, map[string]any{"kind": "file", "name": "c.txt"}); err != nil {
				break // the server takes no more drops waiting for content
			}
		}
		<-sent
		// However the two met, the drop never pasted and kept nothing.
		if w := o.takeWritten(); w != "" {
			t.Errorf("run %d pasted %q", i, w)
		}
		if n := f.copies(); n != 0 {
			t.Errorf("run %d kept %d copies, want none", i, n)
		}
		o.CloseUploads() // the drops the sweeps made, so the next run has room
	}
}
