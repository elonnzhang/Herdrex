package common

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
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
		"bad base64":    {[]map[string]any{{"kind": "data", "mime": "text/plain", "data": "@@@"}}, "bad_request: decoding input: json: cannot unmarshal string into Go struct field BlockDropInput.items.0.data of type []uint8: illegal base64 data at input byte 0"},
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
	var tk struct{ Ticket string }
	call(t, conn, "data.connect", map[string]any{"session_id": "s1", "block_id": "b1", "data_ref_id": ref, "subprotocol": rex.DataBytesProtocol}, &tk)
	err := conn.SendData(t.Context(), tk.Ticket, bytes.NewReader(payload))
	if err == nil {
		return rex.CloseNormal
	}
	if ce, ok := errors.AsType[*client.CloseError](err); ok {
		return ce.Code
	}
	t.Fatalf("sending on %s: %v", ref, err)
	return 0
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
