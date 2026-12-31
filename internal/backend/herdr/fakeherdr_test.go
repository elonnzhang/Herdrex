package herdr

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// fakeHerdr serves the parts of Herdr's JSON API and direct terminal
// protocol that the bridge uses, from state the test edits.
type fakeHerdr struct {
	t   testing.TB
	api string // the API socket; the client socket sits beside it

	mu       sync.Mutex
	st       fakeState
	terms    chan *fakeTerm  // each terminal connection once it picked a pane
	scrollCh []chan struct{} // open pane.scroll_changed subscriptions
	readHold chan struct{}   // when set, the next pane.read signals it once answered, then waits on it
	// afterResult runs without the state lock after a request is handled and
	// before its reply is sent.
	afterResult func(method string, params map[string]any)
}

type fakeState struct {
	snap        jsonapi.Snapshot
	layouts     map[string]*jsonapi.LayoutNode               // tab -> split tree; missing is layout_not_found
	layoutErr   string                                       // when set, every layout.export fails with this code
	firstFrame  map[string]time.Duration                     // pane -> wait before the first frame
	detachDelay map[string]time.Duration                     // pane -> wait before answering Detach
	controlled  map[string]int                               // pane -> open controlling connections
	external    map[string]bool                              // panes another Herdr client controls
	splits      []map[string]any                             // the params of every pane.split
	sentTexts   []map[string]any                             // the params of every pane.send_text
	onCommand   func(argv []string)                          // when set, runs for each pane layout.apply starts with a command, without the lock
	applies     []map[string]any                             // the params of every layout.apply
	metadata    []map[string]any                             // the params of every pane.report_metadata
	wsMetadata  []map[string]any                             // the params of every workspace.report_metadata
	tabCreates  []map[string]any                             // the params of every tab.create
	wsCreates   []map[string]any                             // the params of every workspace.create
	clears      []string                                     // pane IDs passed to pane.clear
	failMethod  func(method string, p map[string]any) string // optional error code injector
	screens     map[string]*fakeScreen                       // pane -> rows that pane.get and pane.read report
	reads       int                                          // pane.read calls answered from screens
	scrolls     int                                          // pane.scroll calls for panes with screens
	procs       map[string]map[string]any                    // pane -> its pane.process_info; missing is unsupported
	procReads   int                                          // pane.process_info calls
	procIDs     []string                                     // the pane of each pane.process_info call
}

func newFakeHerdr(t testing.TB) *fakeHerdr {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxf") // Unix socket paths are short on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeHerdr{t: t, api: filepath.Join(dir, "herdr.sock"), terms: make(chan *fakeTerm, 16)}
	f.st = fakeState{
		layouts:     map[string]*jsonapi.LayoutNode{},
		firstFrame:  map[string]time.Duration{},
		detachDelay: map[string]time.Duration{},
		controlled:  map[string]int{},
		external:    map[string]bool{},
		screens:     map[string]*fakeScreen{},
	}
	f.serve(f.api, f.answer)
	f.serve(herdr.ClientSocket(f.api), f.terminal)
	return f
}

func (f *fakeHerdr) serve(path string, handle func(net.Conn)) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
}

func (f *fakeHerdr) edit(change func(*fakeState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.st)
}

// addWorkspace adds a workspace whose first tab is active.
func (s *fakeState) addWorkspace(id, label string) {
	s.snap.Workspaces = append(s.snap.Workspaces, jsonapi.Workspace{ID: id, Label: label})
}

// addTab adds a tab whose panes sit side by side, each 80x24.
func (s *fakeState) addTab(ws, tab string, panes ...string) {
	s.snap.Tabs = append(s.snap.Tabs, jsonapi.Tab{ID: tab, WorkspaceID: ws, Label: tab})
	for i := range s.snap.Workspaces {
		if w := &s.snap.Workspaces[i]; w.ID == ws && w.ActiveTabID == "" {
			w.ActiveTabID = tab
		}
	}
	l := jsonapi.TabLayout{TabID: tab, WorkspaceID: ws, FocusedPaneID: panes[0]}
	for i, p := range panes {
		s.snap.Panes = append(s.snap.Panes, jsonapi.Pane{ID: p, TabID: tab, WorkspaceID: ws})
		l.Panes = append(l.Panes, jsonapi.LayoutPane{PaneID: p, Rect: jsonapi.Rect{X: 80 * i, Width: 80, Height: 24}})
	}
	s.snap.Layouts = append(s.snap.Layouts, l)
	s.layouts[tab] = row(panes...)
	s.layouts[tab].Focused = panes[0]
}

// row is a layout of panes side by side.
func row(panes ...string) *jsonapi.LayoutNode {
	n := &jsonapi.LayoutNode{Type: "pane", PaneID: panes[len(panes)-1]}
	for _, p := range slices.Backward(panes[:len(panes)-1]) {
		n = &jsonapi.LayoutNode{Type: "split", Direction: "right", Ratio: 0.5,
			First: &jsonapi.LayoutNode{Type: "pane", PaneID: p}, Second: n}
	}
	return n
}

// answer serves one JSON API request.
func (f *fakeHerdr) answer(c net.Conn) {
	defer c.Close()
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		ID     string         `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if json.Unmarshal(line, &req) != nil {
		return
	}
	if req.Method == "events.subscribe" && f.subscribeScroll(c, req.ID, req.Params) {
		return
	}
	result, code := f.result(req.Method, req.Params)
	if f.afterResult != nil {
		f.afterResult(req.Method, req.Params)
	}
	if req.Method == "pane.read" {
		f.mu.Lock()
		hold := f.readHold
		f.readHold = nil
		f.mu.Unlock()
		if hold != nil {
			hold <- struct{}{}
			<-hold
		}
	}
	reply := map[string]any{"id": req.ID, "result": result}
	if code != "" {
		reply = map[string]any{"id": req.ID, "error": map[string]any{"code": code, "message": req.Method + " failed"}}
	}
	out, _ := json.Marshal(reply)
	c.Write(append(out, '\n'))
}

// replaceLeaf splits target's leaf in n into a directional split holding target
// on the first side and newPane on the second, preserving root Focused/Zoomed.
func replaceLeaf(n *jsonapi.LayoutNode, target, dir string, ratio float64, newPane string) (*jsonapi.LayoutNode, bool) {
	if n == nil {
		return nil, false
	}
	if n.Type == "pane" || n.First == nil {
		if n.PaneID != target {
			return n, false
		}
		return &jsonapi.LayoutNode{
			Type:      "split",
			Direction: dir,
			Ratio:     ratio,
			Focused:   n.Focused,
			Zoomed:    n.Zoomed,
			First:     &jsonapi.LayoutNode{Type: "pane", PaneID: target},
			Second:    &jsonapi.LayoutNode{Type: "pane", PaneID: newPane},
		}, true
	}
	if f, ok := replaceLeaf(n.First, target, dir, ratio, newPane); ok {
		n.First = f
		return n, true
	}
	if s, ok := replaceLeaf(n.Second, target, dir, ratio, newPane); ok {
		n.Second = s
		return n, true
	}
	return n, false
}

// removeLeaf drops target from layout tree n, collapsing its parent split to
// the sibling, and preserving root Focused/Zoomed.
func removeLeaf(n *jsonapi.LayoutNode, target string) (*jsonapi.LayoutNode, bool) {
	if n == nil {
		return nil, false
	}
	if n.Type == "pane" || n.First == nil {
		if n.PaneID == target {
			return nil, true
		}
		return n, false
	}
	if f, ok := removeLeaf(n.First, target); ok {
		if f == nil {
			out := *n.Second
			out.Focused, out.Zoomed = n.Focused, n.Zoomed
			return &out, true
		}
		n.First = f
		return n, true
	}
	if s, ok := removeLeaf(n.Second, target); ok {
		if s == nil {
			out := *n.First
			out.Focused, out.Zoomed = n.Focused, n.Zoomed
			return &out, true
		}
		n.Second = s
		return n, true
	}
	return n, false
}

// swapLeaves swaps PaneIDs a and b in layout tree n.
func swapLeaves(n *jsonapi.LayoutNode, a, b string) int {
	if n == nil {
		return 0
	}
	if n.Type == "pane" || n.First == nil {
		switch n.PaneID {
		case a:
			n.PaneID = b
			return 1
		case b:
			n.PaneID = a
			return 1
		}
		return 0
	}
	return swapLeaves(n.First, a, b) + swapLeaves(n.Second, a, b)
}

func (f *fakeHerdr) result(method string, p map[string]any) (any, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &f.st
	if s.failMethod != nil {
		if code := s.failMethod(method, p); code != "" {
			return nil, code
		}
	}
	if r, ok := s.screenResult(method, p); ok {
		return r, ""
	}
	switch method {
	case "pane.process_info":
		s.procReads++
		id, _ := p["pane_id"].(string)
		s.procIDs = append(s.procIDs, id)
		if info, ok := s.procs[id]; ok {
			return map[string]any{"type": "pane_process_info", "process_info": info}, ""
		}
		return nil, "unsupported"
	case "ping":
		return map[string]any{"type": "pong", "version": "0.9.5", "protocol": 22}, ""
	case "session.snapshot":
		return map[string]any{"type": "session_snapshot", "snapshot": s.snap}, ""
	case "layout.export":
		tab, _ := p["tab_id"].(string)
		l := s.layouts[tab]
		if s.layoutErr != "" {
			return nil, s.layoutErr
		}
		if l == nil {
			return nil, "layout_not_found"
		}
		return map[string]any{"type": "layout_export", "layout": map[string]any{
			"root": l, "focused_pane_id": l.Focused, "zoomed": l.Zoomed}}, ""
	case "pane.get":
		id, _ := p["pane_id"].(string)
		for _, x := range s.snap.Panes {
			if x.ID == id {
				return map[string]any{"type": "pane_info", "pane": x}, ""
			}
		}
		return nil, "pane_not_found"
	case "pane.split":
		target, _ := p["target_pane_id"].(string)
		dir, _ := p["direction"].(string)
		if dir != "down" && dir != "right" {
			dir = "right"
		}
		ratio := 0.5
		if r, ok := p["ratio"].(float64); ok && r > 0 && r < 1 {
			ratio = r
		}
		focus, _ := p["focus"].(bool)
		for _, x := range s.snap.Panes {
			if x.ID != target {
				continue
			}
			s.splits = append(s.splits, p)
			nextIdx := len(s.snap.Panes) + 1
			newID := fmt.Sprintf("%s:p%d", x.WorkspaceID, nextIdx)
			for slices.ContainsFunc(s.snap.Panes, func(pp jsonapi.Pane) bool { return pp.ID == newID }) {
				nextIdx++
				newID = fmt.Sprintf("%s:p%d", x.WorkspaceID, nextIdx)
			}
			n := jsonapi.Pane{ID: newID, TabID: x.TabID, WorkspaceID: x.WorkspaceID}
			if cwd, _ := p["cwd"].(string); cwd != "" {
				n.CWD = cwd
			}
			s.snap.Panes = append(s.snap.Panes, n)
			if l := s.layouts[x.TabID]; l != nil {
				l.Zoomed = false
				if replaced, ok := replaceLeaf(l, target, dir, ratio, n.ID); ok {
					s.layouts[x.TabID] = replaced
				}
				if focus {
					s.layouts[x.TabID].Focused = n.ID
				}
			}
			for i := range s.snap.Layouts {
				if l := &s.snap.Layouts[i]; l.TabID == x.TabID {
					l.Panes = append(l.Panes, jsonapi.LayoutPane{PaneID: n.ID, Rect: jsonapi.Rect{Width: 80, Height: 24}})
					l.Zoomed = false
					if focus {
						l.FocusedPaneID = n.ID
					}
				}
			}
			return map[string]any{"type": "pane_info", "pane": n}, ""
		}
		return nil, "pane_not_found"
	case "pane.swap":
		src, _ := p["source_pane_id"].(string)
		dst, _ := p["target_pane_id"].(string)
		var srcPane, dstPane *jsonapi.Pane
		for i := range s.snap.Panes {
			if s.snap.Panes[i].ID == src {
				srcPane = &s.snap.Panes[i]
			}
			if s.snap.Panes[i].ID == dst {
				dstPane = &s.snap.Panes[i]
			}
		}
		if srcPane == nil || dstPane == nil {
			return nil, "pane_not_found"
		}
		if srcPane.TabID != dstPane.TabID {
			return map[string]any{"type": "pane_swap", "swap": map[string]any{
				"changed": false, "reason": "cross_tab",
				"source_pane_id": src, "target_pane_id": dst,
			}}, ""
		}
		if l := s.layouts[srcPane.TabID]; l != nil {
			swapLeaves(l, src, dst)
			if l.Focused != src {
				l.Zoomed = false
			}
			l.Focused = src
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == srcPane.TabID {
					s.snap.Layouts[i].FocusedPaneID = src
					s.snap.Layouts[i].Zoomed = l.Zoomed
					for j := range s.snap.Layouts[i].Panes {
						switch s.snap.Layouts[i].Panes[j].PaneID {
						case src:
							s.snap.Layouts[i].Panes[j].PaneID = dst
						case dst:
							s.snap.Layouts[i].Panes[j].PaneID = src
						}
					}
				}
			}
		}
		return map[string]any{"type": "pane_swap", "swap": map[string]any{
			"changed": true, "source_pane_id": src, "target_pane_id": dst, "focused_pane_id": src,
		}}, ""
	case "pane.move":
		id, _ := p["pane_id"].(string)
		dest, _ := p["destination"].(map[string]any)
		focus, _ := p["focus"].(bool)
		paneIdx := -1
		for i := range s.snap.Panes {
			if s.snap.Panes[i].ID == id {
				paneIdx = i
				break
			}
		}
		if paneIdx < 0 {
			return nil, "pane_not_found"
		}
		srcTab := s.snap.Panes[paneIdx].TabID
		if sl := s.layouts[srcTab]; sl != nil && sl.Zoomed {
			return map[string]any{"type": "pane_move", "move_result": map[string]any{
				"changed": false, "reason": "zoomed_tab",
				"previous_pane_id": id, "previous_tab_id": srcTab,
				"pane": s.snap.Panes[paneIdx],
			}}, ""
		}
		destType, _ := dest["type"].(string)
		var dstTab, targetPane, dir string
		ratio := 0.5
		switch destType {
		case "tab":
			dstTab, _ = dest["tab_id"].(string)
			if dstTab == srcTab {
				return map[string]any{"type": "pane_move", "move_result": map[string]any{
					"changed": false, "reason": "same_tab",
					"previous_pane_id": id, "previous_tab_id": srcTab,
					"pane": s.snap.Panes[paneIdx],
				}}, ""
			}
			dl := s.layouts[dstTab]
			if dl == nil {
				return nil, "tab_not_found"
			}
			if dl.Zoomed {
				return map[string]any{"type": "pane_move", "move_result": map[string]any{
					"changed": false, "reason": "zoomed_tab",
					"previous_pane_id": id, "previous_tab_id": srcTab,
					"pane": s.snap.Panes[paneIdx],
				}}, ""
			}
			targetPane, _ = dest["target_pane_id"].(string)
			if targetPane == "" {
				targetPane = dl.Focused
			}
			dir, _ = dest["split"].(string)
			if dir != "down" && dir != "right" {
				dir = "right"
			}
			if r, ok := dest["ratio"].(float64); ok && r > 0 && r < 1 {
				ratio = r
			}
		case "new_tab":
			ws, _ := dest["workspace_id"].(string)
			if ws == "" {
				ws = s.snap.Panes[paneIdx].WorkspaceID
			}
			nextIdx := len(s.snap.Tabs) + 1
			dstTab = fmt.Sprintf("%s:t%d", ws, nextIdx)
			for slices.ContainsFunc(s.snap.Tabs, func(tt jsonapi.Tab) bool { return tt.ID == dstTab }) {
				nextIdx++
				dstTab = fmt.Sprintf("%s:t%d", ws, nextIdx)
			}
			s.snap.Tabs = append(s.snap.Tabs, jsonapi.Tab{ID: dstTab, WorkspaceID: ws, Label: dstTab})
			s.snap.Layouts = append(s.snap.Layouts, jsonapi.TabLayout{TabID: dstTab, WorkspaceID: ws, FocusedPaneID: id})
			s.layouts[dstTab] = &jsonapi.LayoutNode{Type: "pane", PaneID: id, Focused: id}
		default:
			return nil, "invalid_params"
		}
		// Remove from source tab.
		closedTab := ""
		if sl := s.layouts[srcTab]; sl != nil {
			rem, _ := removeLeaf(sl, id)
			if rem == nil {
				closedTab = srcTab
				delete(s.layouts, srcTab)
				s.snap.Tabs = slices.DeleteFunc(s.snap.Tabs, func(t jsonapi.Tab) bool { return t.ID == srcTab })
				s.snap.Layouts = slices.DeleteFunc(s.snap.Layouts, func(l jsonapi.TabLayout) bool { return l.TabID == srcTab })
			} else {
				remLeaves := leaves(rem, nil)
				if rem.Focused == id && len(remLeaves) > 0 {
					rem.Focused = remLeaves[0]
					rem.Zoomed = false
				}
				s.layouts[srcTab] = rem
				for i := range s.snap.Layouts {
					if s.snap.Layouts[i].TabID == srcTab {
						s.snap.Layouts[i].Panes = slices.DeleteFunc(s.snap.Layouts[i].Panes, func(lp jsonapi.LayoutPane) bool { return lp.PaneID == id })
						s.snap.Layouts[i].FocusedPaneID = rem.Focused
						s.snap.Layouts[i].Zoomed = rem.Zoomed
					}
				}
			}
		}
		// Place in destination tab.
		s.snap.Panes[paneIdx].TabID = dstTab
		if destType == "tab" {
			if replaced, ok := replaceLeaf(s.layouts[dstTab], targetPane, dir, ratio, id); ok {
				s.layouts[dstTab] = replaced
			}
			if focus {
				s.layouts[dstTab].Focused = id
			}
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == dstTab {
					s.snap.Layouts[i].Panes = append(s.snap.Layouts[i].Panes, jsonapi.LayoutPane{PaneID: id, Rect: jsonapi.Rect{Width: 80, Height: 24}})
					if focus {
						s.snap.Layouts[i].FocusedPaneID = id
					}
				}
			}
		} else {
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == dstTab {
					s.snap.Layouts[i].Panes = []jsonapi.LayoutPane{{PaneID: id, Rect: jsonapi.Rect{Width: 80, Height: 24}}}
				}
			}
		}
		if focus {
			for i := range s.snap.Workspaces {
				if s.snap.Workspaces[i].ID == s.snap.Panes[paneIdx].WorkspaceID {
					s.snap.Workspaces[i].ActiveTabID = dstTab
				}
			}
		}
		res := map[string]any{
			"changed":          true,
			"previous_pane_id": id,
			"previous_tab_id":  srcTab,
			"pane":             s.snap.Panes[paneIdx],
			"focused_pane_id":  s.layouts[dstTab].Focused,
		}
		if closedTab != "" {
			res["closed_tab_id"] = closedTab
		}
		return map[string]any{"type": "pane_move", "move_result": res}, ""
	case "pane.clear":
		id, _ := p["pane_id"].(string)
		found := false
		for _, x := range s.snap.Panes {
			if x.ID == id {
				found = true
				break
			}
		}
		if !found {
			return nil, "pane_not_found"
		}
		s.clears = append(s.clears, id)
		if sc := s.screens[id]; sc != nil {
			sc.rows = nil
		}
		return map[string]any{"type": "ok"}, ""
	case "pane.read":
		return map[string]any{"type": "pane_read", "read": map[string]any{"text": ""}}, ""
	case "pane.send_text":
		s.sentTexts = append(s.sentTexts, p)
		return map[string]any{"type": "pane_text_sent"}, ""
	case "layout.apply":
		// Only what the viewer needs: a new tab of one pane, which may
		// start with a command.
		s.applies = append(s.applies, p)
		ws, _ := p["workspace_id"].(string)
		root, _ := p["root"].(map[string]any)
		if typ, _ := root["type"].(string); typ != "pane" {
			return nil, "invalid_layout"
		}
		if !slices.ContainsFunc(s.snap.Workspaces, func(w jsonapi.Workspace) bool { return w.ID == ws }) {
			return nil, "workspace_not_found"
		}
		nextTab := len(s.snap.Tabs) + 1
		tab := fmt.Sprintf("%s:t%d", ws, nextTab)
		for slices.ContainsFunc(s.snap.Tabs, func(t jsonapi.Tab) bool { return t.ID == tab }) {
			nextTab++
			tab = fmt.Sprintf("%s:t%d", ws, nextTab)
		}
		nextPane := len(s.snap.Panes) + 1
		pane := fmt.Sprintf("%s:p%d", ws, nextPane)
		for slices.ContainsFunc(s.snap.Panes, func(pp jsonapi.Pane) bool { return pp.ID == pane }) {
			nextPane++
			pane = fmt.Sprintf("%s:p%d", ws, nextPane)
		}
		s.addTab(ws, tab, pane)
		var argv []string
		if cmd, ok := root["command"].([]any); ok {
			for _, a := range cmd {
				if s, ok := a.(string); ok {
					argv = append(argv, s)
				}
			}
		}
		if hook := s.onCommand; hook != nil && len(argv) > 0 {
			f.mu.Unlock()
			hook(argv)
			f.mu.Lock()
		}
		return map[string]any{"type": "layout_apply", "layout": map[string]any{
			"workspace_id": ws, "tab_id": tab, "focused_pane_id": pane,
			"root": map[string]any{"type": "pane", "pane_id": pane, "command": argv},
		}}, ""
	case "workspace.report_metadata":
		s.wsMetadata = append(s.wsMetadata, p)
		id, _ := p["workspace_id"].(string)
		tokens, _ := p["tokens"].(map[string]any)
		if src, _ := p["source"].(string); src == "" || len(tokens) == 0 {
			return nil, "invalid_metadata_request"
		}
		for i := range s.snap.Workspaces {
			if x := &s.snap.Workspaces[i]; x.ID == id {
				for k, v := range tokens {
					if x.Tokens == nil {
						x.Tokens = map[string]string{}
					}
					if v == nil {
						delete(x.Tokens, k)
					} else {
						x.Tokens[k], _ = v.(string)
					}
				}
				return map[string]any{"type": "ok"}, ""
			}
		}
		return nil, "workspace_not_found"
	case "pane.report_metadata":
		s.metadata = append(s.metadata, p)
		id, _ := p["pane_id"].(string)
		tokens, _ := p["tokens"].(map[string]any)
		if src, _ := p["source"].(string); src == "" || len(tokens) == 0 {
			return nil, "invalid_metadata_request"
		}
		for i := range s.snap.Panes {
			if x := &s.snap.Panes[i]; x.ID == id {
				for k, v := range tokens {
					if x.Tokens == nil {
						x.Tokens = map[string]string{}
					}
					if v == nil {
						delete(x.Tokens, k)
					} else {
						x.Tokens[k], _ = v.(string)
					}
				}
				return map[string]any{"type": "ok"}, ""
			}
		}
		return nil, "pane_not_found"
	case "pane.focus":
		id, _ := p["pane_id"].(string)
		for _, x := range s.snap.Panes {
			if x.ID != id {
				continue
			}
			zoomed := false
			if l := s.layouts[x.TabID]; l != nil {
				if l.Focused != id {
					l.Zoomed = false // Herdr unzooms when focus moves to another pane
				}
				l.Focused = id
				zoomed = l.Zoomed
			}
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == x.TabID {
					s.snap.Layouts[i].FocusedPaneID = id
					s.snap.Layouts[i].Zoomed = zoomed
				}
			}
			for i := range s.snap.Workspaces {
				if s.snap.Workspaces[i].ID == x.WorkspaceID {
					s.snap.Workspaces[i].ActiveTabID = x.TabID
				}
			}
			return map[string]any{"type": "ok"}, ""
		}
		return nil, "pane_not_found"
	case "tab.focus":
		id, _ := p["tab_id"].(string)
		for _, t := range s.snap.Tabs {
			if t.ID != id {
				continue
			}
			for i := range s.snap.Workspaces {
				if s.snap.Workspaces[i].ID == t.WorkspaceID {
					s.snap.Workspaces[i].ActiveTabID = id
				}
			}
			return map[string]any{"type": "ok"}, ""
		}
		return nil, "tab_not_found"
	case "pane.zoom":
		id, _ := p["pane_id"].(string)
		mode, _ := p["mode"].(string)
		for _, x := range s.snap.Panes {
			if x.ID != id {
				continue
			}
			l := s.layouts[x.TabID]
			if l == nil {
				return nil, "layout_not_found"
			}
			l.Focused = id
			switch mode {
			case "on":
				l.Zoomed = true
			case "off":
				l.Zoomed = false
			default:
				l.Zoomed = !l.Zoomed
			}
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == x.TabID {
					s.snap.Layouts[i].FocusedPaneID = id
					s.snap.Layouts[i].Zoomed = l.Zoomed
				}
			}
			return map[string]any{"type": "pane_zoom", "zoom": map[string]any{"zoomed": l.Zoomed}}, ""
		}
		return nil, "pane_not_found"
	case "tab.create":
		ws, _ := p["workspace_id"].(string)
		s.tabCreates = append(s.tabCreates, p)
		tabID := fmt.Sprintf("%s:t%d", ws, len(s.snap.Tabs)+1)
		paneID := fmt.Sprintf("%s:p%d", ws, len(s.snap.Panes)+1)
		s.addTab(ws, tabID, paneID)
		if label, _ := p["label"].(string); label != "" {
			s.snap.Tabs[len(s.snap.Tabs)-1].Label = label
		}
		if cwd, _ := p["cwd"].(string); cwd != "" {
			s.snap.Panes[len(s.snap.Panes)-1].CWD = cwd
		}
		if focus, ok := p["focus"].(bool); !ok || focus {
			for i := range s.snap.Workspaces {
				if s.snap.Workspaces[i].ID == ws {
					s.snap.Workspaces[i].ActiveTabID = tabID
				}
			}
		}
		return map[string]any{
			"type":      "tab_created",
			"tab":       s.snap.Tabs[len(s.snap.Tabs)-1],
			"root_pane": s.snap.Panes[len(s.snap.Panes)-1],
		}, ""
	case "tab.rename":
		id, _ := p["tab_id"].(string)
		label, _ := p["label"].(string)
		for i := range s.snap.Tabs {
			if s.snap.Tabs[i].ID == id {
				s.snap.Tabs[i].Label = label
				return map[string]any{"type": "ok"}, ""
			}
		}
		return nil, "tab_not_found"
	case "pane.rename":
		id, _ := p["pane_id"].(string)
		label, _ := p["label"].(string)
		for i := range s.snap.Panes {
			if s.snap.Panes[i].ID == id {
				s.snap.Panes[i].Label = label
				return map[string]any{"type": "ok"}, ""
			}
		}
		return nil, "pane_not_found"
	case "pane.close":
		id, _ := p["pane_id"].(string)
		idx := -1
		for i, x := range s.snap.Panes {
			if x.ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, "pane_not_found"
		}
		closed := s.snap.Panes[idx]
		s.snap.Panes = append(s.snap.Panes[:idx], s.snap.Panes[idx+1:]...)
		var rem []string
		for _, x := range s.snap.Panes {
			if x.TabID == closed.TabID {
				rem = append(rem, x.ID)
			}
		}
		if len(rem) > 0 {
			for i := range s.snap.Layouts {
				if s.snap.Layouts[i].TabID == closed.TabID {
					var lp []jsonapi.LayoutPane
					for _, x := range s.snap.Layouts[i].Panes {
						if x.PaneID != id {
							lp = append(lp, x)
						}
					}
					s.snap.Layouts[i].Panes = lp
					if s.snap.Layouts[i].FocusedPaneID == id {
						s.snap.Layouts[i].FocusedPaneID = rem[0]
						s.snap.Layouts[i].Zoomed = false
					}
				}
			}
			focused := rem[0]
			zoomed := false
			if l := s.layouts[closed.TabID]; l != nil && l.Focused != id {
				focused = l.Focused
				zoomed = l.Zoomed
			}
			s.layouts[closed.TabID] = row(rem...)
			s.layouts[closed.TabID].Focused = focused
			s.layouts[closed.TabID].Zoomed = zoomed
		} else {
			delete(s.layouts, closed.TabID)
		}
		return map[string]any{"type": "ok"}, ""
	case "tab.close":
		id, _ := p["tab_id"].(string)
		s.snap.Tabs = slices.DeleteFunc(s.snap.Tabs, func(t jsonapi.Tab) bool { return t.ID == id })
		s.snap.Panes = slices.DeleteFunc(s.snap.Panes, func(x jsonapi.Pane) bool { return x.TabID == id })
		s.snap.Layouts = slices.DeleteFunc(s.snap.Layouts, func(l jsonapi.TabLayout) bool { return l.TabID == id })
		delete(s.layouts, id)
		return map[string]any{"type": "ok"}, ""
	case "workspace.close":
		id, _ := p["workspace_id"].(string)
		s.snap.Workspaces = slices.DeleteFunc(s.snap.Workspaces, func(w jsonapi.Workspace) bool { return w.ID == id })
		for _, t := range s.snap.Tabs {
			if t.WorkspaceID == id {
				delete(s.layouts, t.ID)
			}
		}
		s.snap.Tabs = slices.DeleteFunc(s.snap.Tabs, func(t jsonapi.Tab) bool { return t.WorkspaceID == id })
		s.snap.Panes = slices.DeleteFunc(s.snap.Panes, func(x jsonapi.Pane) bool { return x.WorkspaceID == id })
		s.snap.Layouts = slices.DeleteFunc(s.snap.Layouts, func(l jsonapi.TabLayout) bool { return l.WorkspaceID == id })
		return map[string]any{"type": "ok"}, ""
	case "workspace.create":
		s.wsCreates = append(s.wsCreates, p)
		n := len(s.snap.Workspaces) + 1
		ws := fmt.Sprintf("w%d", n)
		label, _ := p["label"].(string)
		s.addWorkspace(ws, label)
		s.addTab(ws, ws+":t1", ws+":p1")
		if cwd, _ := p["cwd"].(string); cwd != "" {
			s.snap.Panes[len(s.snap.Panes)-1].CWD = cwd
		}
		last := len(s.snap.Panes) - 1
		return map[string]any{"type": "workspace_created", "workspace": s.snap.Workspaces[n-1],
			"tab": s.snap.Tabs[len(s.snap.Tabs)-1], "root_pane": s.snap.Panes[last]}, ""
	}
	if strings.HasPrefix(method, "events.") {
		return nil, "unsupported"
	}
	return map[string]any{"type": "ok"}, ""
}
