// Command revprobe records the shape of a Rex server's responses and events
// at one API revision, so two revisions can be diffed (docs/PROTOCOL.md 7.1).
// It creates one session on the server and destroys it at the end; point it
// only at an isolated server.
//
//	go run ./tools/revprobe -server unix:///tmp/rex.sock -rev 7 > r7.txt
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type probe struct {
	ws    *websocket.Conn
	n     int
	mu    sync.Mutex
	wait  map[string]chan map[string]any
	lines []string
}

var idRe = regexp.MustCompile(`^(session|window|block|split|layer|client|host):`)

// shape is v with every value replaced by its type and ids by their kind.
func shape(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := map[string]any{}
		for k, e := range x {
			m[k] = shape(e)
		}
		return m
	case []any:
		if len(x) == 0 {
			return []any{}
		}
		// Merge the shapes of all elements into one.
		seen := []string{}
		var out []any
		for _, e := range x {
			s := shape(e)
			b, _ := json.Marshal(s)
			if !slices.Contains(seen, string(b)) {
				seen = append(seen, string(b))
				out = append(out, s)
			}
		}
		return out
	case string:
		if m := idRe.FindStringSubmatch(x); m != nil {
			return "<" + m[1] + "-id>"
		}
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case nil:
		return "null"
	}
	return fmt.Sprintf("%T", v)
}

func (p *probe) record(kind string, v any) {
	b, _ := json.Marshal(shape(v))
	p.mu.Lock()
	p.lines = append(p.lines, kind+" "+string(b))
	p.mu.Unlock()
}

func (p *probe) call(ctx context.Context, method string, payload any) map[string]any {
	p.n++
	id := fmt.Sprint(p.n)
	ch := make(chan map[string]any, 1)
	p.mu.Lock()
	p.wait[id] = ch
	p.mu.Unlock()
	msg := map[string]any{"type": "request", "id": id, "method": method}
	if payload != nil {
		msg["payload"] = payload
	}
	b, _ := json.Marshal(msg)
	if err := p.ws.Write(ctx, websocket.MessageText, b); err != nil {
		log.Fatal(err)
	}
	select {
	case r := <-ch:
		time.Sleep(150 * time.Millisecond) // let the call's events arrive first
		if e, ok := r["error"].(map[string]any); ok {
			p.mu.Lock()
			p.lines = append(p.lines, fmt.Sprintf("ERR %s %v: %v", method, e["code"], e["message"]))
			p.mu.Unlock()
			return nil
		}
		pl, _ := r["payload"].(map[string]any)
		p.record("RES "+method, r["payload"])
		return pl
	case <-time.After(10 * time.Second):
		p.record("TIMEOUT "+method, nil)
		return nil
	}
}

func (p *probe) read(ctx context.Context) {
	for {
		_, b, err := p.ws.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		switch m["type"] {
		case "response":
			p.mu.Lock()
			ch := p.wait[m["id"].(string)]
			p.mu.Unlock()
			ch <- m
		case "event":
			outer, _ := m["payload"].(map[string]any)
			name := fmt.Sprint(outer["type"])
			if pl, ok := outer["payload"].(map[string]any); ok && name == "session_event" {
				if e, ok := pl["event"].(map[string]any); ok {
					name += "/" + fmt.Sprint(e["type"])
					if e["type"] == "block_event" {
						if be, ok := e["payload"].(map[string]any); ok {
							name += "/" + fmt.Sprint(be["name"])
						}
					}
				}
			}
			delete(m, "seq")
			p.record("EVT "+name, m)
		default:
			p.record("MSG", m)
		}
	}
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func main() {
	server := flag.String("server", "", "unix:///PATH or http://HOST:PORT")
	rev := flag.Int("rev", 31, "api_revision to send in hello")
	min := flag.Int("min", 0, "api_min_revision to send in hello")
	flag.Parse()
	ctx := context.Background()
	url, client := *server, http.DefaultClient
	if path, ok := strings.CutPrefix(url, "unix://"); ok {
		client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}
		url = "http://rex"
	}
	ws, _, err := websocket.Dial(ctx, url+"/api/control", &websocket.DialOptions{HTTPClient: client, Subprotocols: []string{"rex.control.v1"}})
	if err != nil {
		log.Fatal(err)
	}
	ws.SetReadLimit(1 << 22)
	hello, _ := json.Marshal(map[string]any{"type": "hello", "api_revision": *rev, "api_min_revision": *min,
		"client": map[string]any{"kind": "cli", "name": "revprobe", "version": "0"}})
	ws.Write(ctx, websocket.MessageText, hello)
	_, b, err := ws.Read(ctx)
	if err != nil {
		log.Fatal(err)
	}
	p := &probe{ws: ws, wait: map[string]chan map[string]any{}}
	var welcome map[string]any
	json.Unmarshal(b, &welcome)
	p.record("WELCOME", welcome)
	fmt.Fprintln(os.Stderr, "negotiated", welcome["api_revision"])
	go p.read(ctx)

	for _, m := range []string{"server.status", "server.version", "server.whoami", "hosts.list", "block_creator.list", "client.keymap", "client.list", "session.list"} {
		p.call(ctx, m, map[string]any{})
	}
	p.call(ctx, "session.attach_all", map[string]any{"event_scope": "all"})
	cr := p.call(ctx, "session.create", map[string]any{"label": "probe", "initial_windows": []any{map[string]any{
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": map[string]any{}}}}}})
	sid := str(cr, "session_id")
	p.call(ctx, "session.attach", map[string]any{"session_id": sid})
	v := p.call(ctx, "session.view", map[string]any{"session_id": sid})
	var win, blk string
	if ws, ok := v["windows"].([]any); ok && len(ws) > 0 {
		w := ws[0].(map[string]any)
		win, blk = str(w, "window_id"), str(w, "focused_block_id")
	}
	S := func(m map[string]any) map[string]any { m["session_id"] = sid; return m }
	p.call(ctx, "session.bootstrap", map[string]any{"event_scope": "all", "attach_session_ids": []string{sid},
		"data_tickets": []any{map[string]any{"creator_name": "com.superlogical.terminal", "data_ref_id": "terminal", "subprotocol": "rex.data.terminal.v1"}}})
	p.call(ctx, "session.list", map[string]any{})
	p.call(ctx, "session.list_blocks", S(map[string]any{}))
	p.call(ctx, "session.describe_block", S(map[string]any{"block_id": blk}))
	p.call(ctx, "session.list_clients", S(map[string]any{}))
	sp := p.call(ctx, "session.new_split", S(map[string]any{"anchor_id": blk, "direction": "horizontal", "side": "after", "ratio": 0.5,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": map[string]any{}}}}))
	var b2 string
	if ids, ok := sp["block_ids"].([]any); ok && len(ids) > 0 {
		b2, _ = ids[0].(string)
	}
	p.call(ctx, "session.focus_block", S(map[string]any{"block_id": blk}))
	p.call(ctx, "session.zoom_block", S(map[string]any{"block_id": blk, "mode": "toggle"}))
	p.call(ctx, "session.zoom_block", S(map[string]any{"block_id": blk, "mode": "toggle"}))
	p.call(ctx, "session.swap_blocks", S(map[string]any{"block_id": blk, "other_block_id": b2}))
	p.call(ctx, "session.focus_direction", S(map[string]any{"direction": "right"}))
	p.call(ctx, "session.focus_next_pane", S(map[string]any{}))
	p.call(ctx, "session.set_label", S(map[string]any{"label": "probe2"}))
	p.call(ctx, "session.set_block_label", S(map[string]any{"block_id": blk, "label": "b"}))
	p.call(ctx, "session.set_window_label", S(map[string]any{"window_id": win, "label": "w"}))
	p.call(ctx, "session.own_block", S(map[string]any{"block_id": blk}))
	for _, m := range []string{"title", "pwd", "size", "process", "program_status", "modes"} {
		p.call(ctx, "block.method", S(map[string]any{"block_id": blk, "method": m}))
	}
	p.call(ctx, "block.method", S(map[string]any{"block_id": blk, "method": "format", "args": map[string]any{"format": "text"}}))
	p.call(ctx, "block.method", S(map[string]any{"block_id": blk, "method": "write", "args": map[string]any{"data": "echo hi\r"}}))
	p.call(ctx, "block.method", S(map[string]any{"block_id": blk, "method": "resize", "args": map[string]any{"columns": 100, "rows": 30}}))
	p.call(ctx, "com.superlogical.terminal.title", S(map[string]any{"block_id": blk}))
	p.call(ctx, "client.key", S(map[string]any{"block_id": blk, "key": map[string]any{"key": "a", "code": "KeyA", "text": "a", "mods": ""}}))
	p.call(ctx, "data.connect", S(map[string]any{"block_id": blk, "data_ref_id": "terminal", "subprotocol": "rex.data.terminal.v1"}))
	p.call(ctx, "target.resolve", map[string]any{"queries": []string{"probe2", ""}, "kinds": []string{"session"}})
	p.call(ctx, "target.complete", map[string]any{"prefix": "p", "kinds": []string{"session"}})
	fl := p.call(ctx, "session.float_block", S(map[string]any{"block_id": b2, "bounds": []float64{0.1, 0.1, 0.5, 0.5}}))
	p.call(ctx, "session.view", S(map[string]any{}))
	if l := str(fl, "layer_id"); l != "" {
		p.call(ctx, "session.resize_layer", S(map[string]any{"layer_id": l, "bounds": []float64{0.2, 0.2, 0.5, 0.5}}))
		p.call(ctx, "session.set_layer_state", S(map[string]any{"layer_id": l, "state": "minimized"}))
		p.call(ctx, "session.view", S(map[string]any{}))
		p.call(ctx, "session.close_layer", S(map[string]any{"layer_id": l}))
	}
	nw := p.call(ctx, "session.new_window", S(map[string]any{"window_label": "two",
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": map[string]any{}}}}))
	p.call(ctx, "session.focus_window", S(map[string]any{"window_id": win}))
	p.call(ctx, "session.move_window", S(map[string]any{"window_id": str(nw, "window_id"), "before_window_id": win}))
	p.call(ctx, "session.focus_next_window", S(map[string]any{}))
	p.call(ctx, "session.close_window", S(map[string]any{"window_id": str(nw, "window_id")}))
	p.call(ctx, "block.close", S(map[string]any{"block_id": blk}))
	p.call(ctx, "session.view", S(map[string]any{}))
	p.call(ctx, "session.detach", S(map[string]any{}))
	p.call(ctx, "session.attach", S(map[string]any{}))
	p.call(ctx, "session.destroy", S(map[string]any{}))
	time.Sleep(500 * time.Millisecond)
	p.mu.Lock()
	for _, l := range p.lines {
		fmt.Println(l)
	}
	p.mu.Unlock()
	ws.Close(websocket.StatusNormalClosure, "")
}
