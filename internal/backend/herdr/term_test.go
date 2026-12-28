package herdr

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// recordedReq is one JSON API request line the test server received.
type recordedReq struct {
	line   []byte // without the trailing newline
	method string
	params map[string]any
}

// requestHerdr answers Herdr's JSON API for pane.get and pane.send_text and
// records every request line as sent, so a test can check its size against
// jsonapi.MaxRequest. A line over the limit gets no reply, as Herdr drops it.
type requestHerdr struct {
	Socket string
	mu     sync.Mutex
	reqs   []recordedReq
}

func newRequestHerdr(t *testing.T) *requestHerdr {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxf") // Unix socket paths are short on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &requestHerdr{Socket: filepath.Join(dir, "api.sock")}
	ln, err := net.Listen("unix", f.Socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *requestHerdr) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		var req struct {
			ID     string         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedReq{line: line, method: req.Method, params: req.Params})
		f.mu.Unlock()
		if len(line) > jsonapi.MaxRequest {
			return // Herdr reads no line over MaxRequest: it drops the connection.
		}
		result := map[string]any{"type": "ok"}
		switch req.Method {
		case "pane.send_text":
			result = map[string]any{"type": "pane_text_sent"}
		case "pane.get":
			pane, _ := req.Params["pane_id"].(string)
			result = map[string]any{"type": "pane_info", "pane": map[string]any{"pane_id": pane}}
		}
		out, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if _, err := c.Write(append(out, '\n')); err != nil {
			return
		}
	}
}

func (f *requestHerdr) recorded() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

// sendTexts returns the text of every pane.send_text request, checking that
// none was over MaxRequest, that each names pane, and that no piece cut a
// rune (all test texts are valid UTF-8).
func (f *requestHerdr) sendTexts(t *testing.T, pane string) []string {
	t.Helper()
	var out []string
	for _, r := range f.recorded() {
		if len(r.line) > jsonapi.MaxRequest {
			t.Errorf("%s request of %d bytes exceeds Herdr's %d", r.method, len(r.line), jsonapi.MaxRequest)
		}
		if r.method != "pane.send_text" {
			continue
		}
		if p, _ := r.params["pane_id"].(string); p != pane {
			t.Errorf("pane_id = %q, want %q", p, pane)
		}
		text, _ := r.params["text"].(string)
		if !utf8.ValidString(text) {
			t.Errorf("a piece of %d bytes is not valid UTF-8", len(text))
		}
		out = append(out, text)
	}
	return out
}

func TestPasteInputChunksLongTextWithoutAttach(t *testing.T) {
	unit := "héllo \"wörld\"\\\n\t<>&日本語"
	cases := []struct {
		name string
		text string
	}{
		{"1.5 MiB mixed runes and escapes", strings.Repeat(unit, (1536<<10)/len(unit)+1)},
		{"2 MiB of two-byte runes", strings.Repeat("é", 1<<20)},
		{"200 KiB of control characters encoded six times each", strings.Repeat("\x01", 200<<10)},
		{"U+2028 line separators encoded six times each", strings.Repeat("\u2028", 500<<10)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestHerdr(t)
			b := New(f.Socket)
			if err := b.pasteInput(t.Context(), "w1:p1", pasteStart+tc.text+pasteEnd, tc.text); err != nil {
				t.Fatal(err)
			}
			got := f.sendTexts(t, "w1:p1")
			if len(got) < 2 {
				t.Fatalf("%d pane.send_text request(s) for %d bytes of text, want more than one",
					len(got), len(tc.text))
			}
			if joined := strings.Join(got, ""); joined != tc.text {
				t.Errorf("sent %d bytes in %d pieces, want the %d bytes pasted unchanged",
					len(joined), len(got), len(tc.text))
			}
			// The pieces fill the room a request has, rather than stopping
			// far short of the limit.
			near := false
			for _, r := range f.recorded() {
				if r.method == "pane.send_text" && len(r.line) > jsonapi.MaxRequest-1024 {
					near = true
				}
			}
			if !near {
				t.Errorf("no request within 1024 bytes of Herdr's %d byte limit", jsonapi.MaxRequest)
			}
		})
	}
}

func TestPasteInputSmallTextOneRequest(t *testing.T) {
	for _, tc := range []struct {
		name, text string
	}{
		{"small text", "hello world"},
		{"empty text", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestHerdr(t)
			b := New(f.Socket)
			if err := b.pasteInput(t.Context(), "w1:p1", pasteStart+tc.text+pasteEnd, tc.text); err != nil {
				t.Fatal(err)
			}
			got := f.sendTexts(t, "w1:p1")
			if len(got) != 1 || got[0] != tc.text {
				t.Errorf("sent %q, want one request with %q", got, tc.text)
			}
		})
	}
}

// A drop pastes a bracketed write through TerminalWrite, which takes the
// pasteInput path with no controlling terminal attached.
func TestTerminalWritePastesLongTextInChunks(t *testing.T) {
	f := newRequestHerdr(t)
	b := New(f.Socket)
	blockID := b.IDs.Rex("block", "w1:p1")
	text := strings.Repeat("é", 1<<19) // 1 MiB of two-byte runes
	data := pasteStart + text + pasteEnd
	res, err := b.TerminalWrite(t.Context(), nil, backend.BlockTarget{BlockID: blockID},
		&backend.TerminalWriteParams{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if res.BytesWritten != int64(len(data)) {
		t.Errorf("BytesWritten = %d, want %d", res.BytesWritten, len(data))
	}
	got := f.sendTexts(t, "w1:p1")
	if len(got) < 2 {
		t.Fatalf("%d pane.send_text request(s) for %d bytes of text, want more than one", len(got), len(text))
	}
	if joined := strings.Join(got, ""); joined != text {
		t.Errorf("sent %d bytes in %d pieces, want the %d bytes pasted unchanged", len(joined), len(got), len(text))
	}
}

func TestBlockEventPasteChunksLongText(t *testing.T) {
	f := newRequestHerdr(t)
	b := New(f.Socket)
	blockID := b.IDs.Rex("block", "w1:p1")
	text := strings.Repeat("paste-é\n", (1500<<10)/len("paste-é\n")+1)
	_, err := hBlockEvent(t.Context(), b, nil, backend.P{
		"block_id": blockID,
		"event": map[string]any{
			"type":    "paste",
			"payload": map[string]any{"text": text},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := f.sendTexts(t, "w1:p1")
	if len(got) < 2 {
		t.Fatalf("%d pane.send_text request(s) for %d bytes of text, want more than one", len(got), len(text))
	}
	if joined := strings.Join(got, ""); joined != text {
		t.Errorf("sent %d bytes in %d pieces, want the %d bytes pasted unchanged", len(joined), len(got), len(text))
	}
}

// An invalid UTF-8 byte grows in a JSON string: JSON v1 writes it as \ufffd
// (six bytes) and Go's JSON v2 writes U+FFFD (three bytes). Chunking must
// reserve the larger size so no request exceeds MaxRequest, and the pieces
// must decode to the same text as one request carrying the whole string.
func TestSendTextInvalidUTF8ChunksWithinLimit(t *testing.T) {
	unit := "é\xff\xe2\x82A\x80日\x01"
	text := strings.Repeat(unit, (600<<10)/len(unit)+1)
	f := newRequestHerdr(t)
	b := New(f.Socket)
	if err := b.pasteInput(t.Context(), "w1:p1", pasteStart+text+pasteEnd, text); err != nil {
		t.Fatal(err)
	}
	got := f.sendTexts(t, "w1:p1")
	if len(got) < 2 {
		t.Fatalf("%d pane.send_text request(s) for %d bytes of invalid UTF-8, want more than one", len(got), len(text))
	}
	raw, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	var want string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(got, ""); joined != want {
		t.Errorf("pieces decode to %d bytes, want the %d bytes one request decodes to", len(joined), len(want))
	}
}

func TestJSONRuneLenInvalidUTF8WorstCase(t *testing.T) {
	for _, tc := range []struct {
		r    rune
		size int
		want int
	}{
		{'a', 1, 1},
		{'é', 2, 2},
		{'日', 3, 3},
		{utf8.RuneError, 3, 3}, // a valid U+FFFD needs no escape
		{'"', 1, 2},
		{'\\', 1, 2},
		{'\n', 1, 2},
		{'\x01', 1, 6},
		{'\u2028', 3, 6},
		{utf8.RuneError, 1, len(`\ufffd`)}, // invalid byte, escaped by JSON v1
	} {
		if got := jsonRuneLen(tc.r, tc.size); got != tc.want {
			t.Errorf("jsonRuneLen(%q, %d) = %d; want %d", tc.r, tc.size, got, tc.want)
		}
	}
}
