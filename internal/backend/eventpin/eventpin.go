// Package eventpin records the events a Rex client attached to every session
// receives from a backend, in a stable form, and compares them with a golden
// file. Backend tests use it to pin what they send to Rex.
package eventpin

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

var update = flag.Bool("update-events", false, "rewrite the eventpin golden files")

const markSession = "session:eventpin"

// Recorder is a client attached to every session with event_scope "all".
type Recorder struct {
	srv    *server.Server
	conn   *rexcli.Conn
	native func(string) (string, bool)
	mark   string // the session marks go to
	marks  int
	steps  []step
}

type step struct {
	name      string
	err       string
	events    []json.RawMessage
	unordered bool
}

// Attach connects a recorder to srv and drops the events of connecting.
// native names a backend's Rex ids, as IDs.Native does, so the golden file
// shows the native object each id stands for.
func Attach(t *testing.T, srv *server.Server, native func(string) (string, bool)) *Recorder {
	t.Helper()
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	c, err := rexcli.Dial(t.Context(), ts.URL, &rexcli.Options{Kind: "cli", Name: "eventpin"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Call(t.Context(), "session.attach_all", map[string]any{"event_scope": "all"}, nil); err != nil {
		t.Fatal(err)
	}
	return Listen(t, srv, c, markSession, native)
}

// Listen records the events conn receives. Marks go to session sid, which
// conn must receive events of.
func Listen(t *testing.T, srv *server.Server, conn *rexcli.Conn, sid string, native func(string) (string, bool)) *Recorder {
	t.Helper()
	r := &Recorder{srv: srv, conn: conn, mark: sid, native: native}
	r.collect(t)
	return r
}

// Step records under name every event sent since the last step.
func (r *Recorder) Step(t *testing.T, name string) {
	t.Helper()
	r.steps = append(r.steps, step{name: name, events: r.collect(t)})
}

// StepUnordered is Step for events whose order the backend leaves to map
// iteration; they are recorded sorted.
func (r *Recorder) StepUnordered(t *testing.T, name string) {
	t.Helper()
	r.steps = append(r.steps, step{name: name, events: r.collect(t), unordered: true})
}

// collect returns the events that arrive before a mark it sends, which
// follows every event sent before it.
func (r *Recorder) collect(t *testing.T) []json.RawMessage {
	t.Helper()
	r.marks++
	r.srv.SessionEvent(r.mark, "eventpin_mark", map[string]any{"n": r.marks})
	out := []json.RawMessage{}
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-r.conn.Events():
			if !ok {
				t.Fatalf("eventpin: connection closed: %v", r.conn.Err())
			}
			raw, err := json.Marshal(ev.Event)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(ev.Type, "client_") {
				continue
			}
			if ev.Type == "session_event" && bytes.Contains(raw, []byte(`"eventpin_mark"`)) {
				if bytes.Contains(raw, []byte(`"n":`+strconv.Itoa(r.marks)+`}`)) {
					return out
				}
				continue
			}
			if ev.Type == "session_event" && bytes.Contains(raw, []byte(`"type":"client_`)) {
				continue
			}
			out = append(out, raw)
		case <-timeout:
			t.Fatalf("eventpin: mark %d never arrived", r.marks)
		}
	}
}

// Check compares the recorded steps, normalized, with testdata/NAME.json.
// go test -update-events rewrites the file.
func (r *Recorder) Check(t *testing.T, name string) {
	t.Helper()
	n := newNormalizer(r.native)
	type out struct {
		Step   string `json:"step"`
		Error  string `json:"error,omitempty"`
		Events []any  `json:"events"`
	}
	var doc []out
	for _, s := range r.steps {
		o := out{Step: s.name, Error: s.err, Events: []any{}}
		for _, raw := range s.events {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			o.Events = append(o.Events, n.walk("", v))
		}
		if s.unordered {
			slices.SortFunc(o.Events, func(a, b any) int {
				x, _ := json.Marshal(a)
				y, _ := json.Marshal(b)
				return bytes.Compare(x, y)
			})
		}
		doc = append(doc, o)
	}
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v; run go test -run %s -update-events", err, t.Name())
	}
	if !bytes.Equal(got, want) {
		t.Errorf("events differ from %s:\n%s", path, diff(string(want), string(got)))
	}
}

var (
	idPattern = regexp.MustCompile(`^(session|window|block|client|layer|split|host):[0-9a-f-]{36}$`)
	// tokenPattern finds the random part of a native id, such as a window
	// key a backend makes up.
	tokenPattern = regexp.MustCompile(`[0-9a-f]{8,}`)
	timePattern  = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d`)
)

// A normalizer gives stable stand-ins for what differs between runs and
// machines: an id the backend knows becomes kind/native, other ids are
// numbered by first appearance, times and revisions are replaced, and this
// machine's host name, user and uid are named. Object keys come out
// sorted, so key order does not count.
func newNormalizer(native func(string) (string, bool)) *normalizer {
	n := &normalizer{native: native, tokens: map[string]string{}, ids: map[string]string{}, count: map[string]int{}}
	n.host, _ = os.Hostname()
	if u, err := user.Current(); err == nil {
		n.user = u.Username
	}
	return n
}

type normalizer struct {
	native     func(string) (string, bool)
	tokens     map[string]string
	ids        map[string]string
	count      map[string]int
	host, user string
}

func (n *normalizer) walk(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		// In key order, so ids are numbered the same way every run.
		for _, k := range slices.Sorted(maps.Keys(x)) {
			x[k] = n.walk(k, x[k])
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = n.walk(key, e)
		}
		return x
	case float64:
		switch {
		case key == "revision":
			return "<revision>"
		case key == "user_id" && int(x) == os.Getuid() && x != 0:
			return "<uid>"
		}
		return x
	case string:
		if idPattern.MatchString(x) {
			kind := x[:strings.IndexByte(x, ':')]
			if n.native != nil {
				if id, ok := n.native(x); ok {
					return kind + "/" + tokenPattern.ReplaceAllStringFunc(id, n.token)
				}
			}
			if s, ok := n.ids[x]; ok {
				return s
			}
			n.count[kind]++
			s := fmt.Sprintf("%s:%d", kind, n.count[kind])
			n.ids[x] = s
			return s
		}
		if timePattern.MatchString(x) {
			return "<time>"
		}
		if key == "home" && x != "" {
			return "<home>"
		}
		if key == "remote_addr" {
			return "<addr>"
		}
		if key == "user" && n.user != "" && x == n.user {
			return "<user>"
		}
		if n.host != "" {
			x = strings.ReplaceAll(x, n.host, "<host>")
		}
		return x
	}
	return v
}

// token names a random token by its first appearance.
func (n *normalizer) token(s string) string {
	if t, ok := n.tokens[s]; ok {
		return t
	}
	t := fmt.Sprintf("<token%d>", len(n.tokens)+1)
	n.tokens[s] = t
	return t
}

// diff lists the lines of want and got that differ, with line numbers.
func diff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	var b strings.Builder
	shown := 0
	for i := 0; i < max(len(w), len(g)) && shown < 40; i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			fmt.Fprintf(&b, "line %d\n- %s\n+ %s\n", i+1, wl, gl)
			shown++
		}
	}
	return b.String()
}

// Call makes a Rex call as the recorder's client.
func (r *Recorder) Call(t *testing.T, method string, params, out any) {
	t.Helper()
	if err := r.conn.Call(t.Context(), method, params, out); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

// Do makes a Rex call and records its events as step name. A call that
// fails is recorded with its error code, and Do reports false.
func (r *Recorder) Do(t *testing.T, name, method string, params, out any) bool {
	t.Helper()
	err := r.conn.Call(t.Context(), method, params, out)
	st := step{name: name, events: r.collect(t)}
	if err != nil {
		st.err = err.Error()
		if re, ok := err.(*rex.Error); ok {
			st.err = re.Code
		}
	}
	r.steps = append(r.steps, st)
	return err == nil
}

// Result records the result of a terminal block method as step name, to
// pin the results that share a type with an event payload.
func (r *Recorder) Result(t *testing.T, name, sid, block, method string) {
	t.Helper()
	var out json.RawMessage
	r.Call(t, "block.method", map[string]any{"session_id": sid, "block_id": block, "method": method}, &out)
	r.steps = append(r.steps, step{name: name, events: append([]json.RawMessage{out}, r.collect(t)...)})
}

// RexScenario runs, as the recorder's client, the Rex calls every backend
// answers on a session with one window and one block: ownership, a resize to
// cols x rows, windows, labels, focus, a split and closing it.
func (r *Recorder) RexScenario(t *testing.T, sid, block string, cols, rows int) {
	t.Helper()
	var view struct {
		Windows []struct {
			WindowID string `json:"window_id"`
		} `json:"windows"`
	}
	r.Call(t, "session.view", map[string]any{"session_id": sid}, &view)
	first := view.Windows[0].WindowID
	r.Do(t, "attach", "session.attach", map[string]any{"session_id": sid}, nil)
	r.Do(t, "own block", "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{block}, "mode": "take"}, nil)
	r.Do(t, "resize", "block.method", map[string]any{"session_id": sid, "block_id": block, "method": "resize",
		"args": map[string]any{"columns": cols, "rows": rows, "cell_width_px": 8, "cell_height_px": 16}}, nil)
	r.Do(t, "disown block", "session.disown_block", map[string]any{"session_id": sid, "block_ids": []string{block}}, nil)
	r.Do(t, "own block again", "session.own_block", map[string]any{"session_id": sid, "block_ids": []string{block}}, nil)
	shell := map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell"}}
	var win struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if r.Do(t, "new window", "session.new_window", map[string]any{"session_id": sid, "window_label": "second", "layout": shell}, &win) {
		r.Do(t, "window label", "session.set_window_label", map[string]any{"session_id": sid, "window_id": win.WindowID, "label": "renamed"}, nil)
		r.Do(t, "focus first window", "session.focus_window", map[string]any{"session_id": sid, "window_id": first}, nil)
	}
	var split struct {
		BlockIDs []string `json:"block_ids"`
	}
	if r.Do(t, "split", "session.new_split", map[string]any{"session_id": sid, "anchor_id": block, "direction": "horizontal", "side": "after", "layout": shell}, &split) && len(split.BlockIDs) > 0 {
		r.Do(t, "close split", "block.close", map[string]any{"session_id": sid, "block_id": split.BlockIDs[0]}, nil)
	}
	if win.WindowID != "" {
		r.Do(t, "close window", "session.close_window", map[string]any{"session_id": sid, "window_id": win.WindowID}, nil)
	}
	r.Do(t, "session label", "session.set_label", map[string]any{"session_id": sid, "label": "relabeled"}, nil)
}
