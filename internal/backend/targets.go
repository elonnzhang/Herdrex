package backend

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// parseTargetKinds reads the kinds of a target.resolve or target.complete
// request: sessions, windows, blocks or clients, each once, and clients alone.
func parseTargetKinds(v any) ([]string, error) {
	raw, _ := v.([]any)
	if len(raw) == 0 {
		return nil, badRequest("target requests require at least one kind")
	}
	out := make([]string, 0, len(raw))
	for i, k := range raw {
		s, _ := k.(string)
		switch s {
		case "session", "window", "block", "client":
		default:
			return nil, badRequest("target requests support sessions, windows, blocks, and clients only")
		}
		if slices.Contains(out, s) {
			return nil, badRequest(fmt.Sprintf("kinds[%d] duplicates %q", i, s))
		}
		out = append(out, s)
	}
	if slices.Contains(out, "client") && len(out) > 1 {
		return nil, badRequest("client targets cannot be resolved together with sessions, windows, or blocks")
	}
	return out, nil
}

// validateTargetScope returns the scope of a target request. The scope must be
// an object without control characters. Session requests take none, and only
// block requests take a window.
func validateTargetScope(p P, kinds []string) (P, error) {
	rawScope, present := p["scope"]
	hasScope := present && rawScope != nil
	var sc P
	if hasScope {
		m, ok := rawScope.(map[string]any)
		if !ok {
			return nil, badRequest("scope must be an object")
		}
		sc = P(m)
	}
	if hasScope && slices.Contains(kinds, "session") {
		return nil, badRequest("session target requests do not accept a scope")
	}
	if sc.Str("window") != "" && (len(kinds) != 1 || kinds[0] != "block") {
		k := kinds[0]
		if k == "block" && len(kinds) > 1 {
			k = kinds[1]
		}
		return nil, badRequest(k + " target requests do not accept a window scope")
	}
	for _, key := range []string{"session", "window"} {
		if hasControlRune(sc.Str(key)) {
			return nil, badRequest(fmt.Sprintf("scope.%s: target %q contains a control character", key, sc.Str(key)))
		}
	}
	return sc, nil
}

// canonicalFullID reads q as a full Rex id, kind:uuid with the kind in lower
// case, and returns the kind and the id in canonical form, or empty strings
// when q is not one.
func canonicalFullID(q string) (kind, canonical string) {
	k := idKind(q)
	if k == "" {
		return "", ""
	}
	u, err := uuid.Parse(q[len(k)+1:])
	if err != nil {
		return "", ""
	}
	return k, k + ":" + u.String()
}

// isHexStr reports whether s is a non-empty run of hex digits.
func isHexStr(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// shortID6 is the last six hex digits of an id, in lower case.
func shortID6(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 6 {
		return h
	}
	return strings.ToLower(h[len(h)-6:])
}

// hasControlRune reports whether s holds a C0 control character or DEL.
func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// target.resolve and target.complete find sessions, windows, blocks and
// clients of a model with native Rex's rules: a query is tried as a full id,
// a label ignoring case, a window position, then the end of an id (4 to 32
// hex digits, dashes ignored), and the first step that matches anything
// wins. An empty query asks for a default. Reasons copy native Rex's. Both
// work on maps, as Rex's results hold only what a query matched, and are
// converted at the end.

type found = map[string]any

// targetSearch is one target request: the model and clients it reads, the
// kinds it may name, and where it looks.
type targetSearch struct {
	m        *Model
	kinds    []string
	clients  []*server.Client
	searched []*ModelSession // sessions searched for windows and blocks
	window   string          // window of scope.window, or ""
	ctxSID   string          // caller's session, from its open block or context.session_id
	ctxBlock string          // block of context.block_id when it is open, or ""
	ctxCli   string
}

// ResolveTargets answers target.resolve from the backend's model, read once
// the request is found valid, and the server's clients.
func ResolveTargets(params *TargetResolveParams, model func() (*Model, error), clients []*server.Client) (*TargetResolveResult, error) {
	if err := checkContextIDs("target.resolve", params.Context); err != nil {
		return nil, err
	}
	var p P
	if err := Convert(params, &p); err != nil {
		return nil, err
	}
	kinds, err := parseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	raw, _ := p["queries"].([]any)
	if len(raw) == 0 {
		return nil, rex.NewError("bad_request", "target resolution requires at least one query", 400)
	}
	queries := make([]string, len(raw))
	for i, qv := range raw {
		q, _ := qv.(string)
		if hasControlRune(q) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("queries[%d]: target %q contains a control character", i, q), 400)
		}
		queries[i] = q
	}
	ts, failed, err := newTargetSearch(p, kinds, model, clients)
	if err != nil {
		return nil, err
	}
	results := make([]found, len(queries))
	for i, q := range queries {
		if failed != nil { // a scope that fails fails every query the same way
			results[i] = found{"query": q}
			maps.Copy(results[i], failed)
		} else {
			results[i] = ts.resolve(q)
		}
	}
	var res TargetResolveResult
	if err := Convert(map[string]any{"results": results}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CompleteTargets answers target.complete from the backend's model, read
// once the request is found valid, and the server's clients: labels, window
// positions and short ids that start with the prefix, grouped by kind in the
// order of kinds; within a kind labels sorted ignoring case, then positions
// in order, then short ids sorted.
func CompleteTargets(params *TargetCompleteParams, model func() (*Model, error), clients []*server.Client) (*TargetCompleteResult, error) {
	if err := checkContextIDs("target.complete", params.Context); err != nil {
		return nil, err
	}
	var p P
	if err := Convert(params, &p); err != nil {
		return nil, err
	}
	kinds, err := parseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	rawPrefix := p.Str("prefix")
	if hasControlRune(rawPrefix) {
		return nil, rex.NewError("bad_request", fmt.Sprintf("target %q contains a control character", rawPrefix), 400)
	}
	prefix := strings.ToLower(strings.TrimSpace(rawPrefix))
	ts, failed, err := newTargetSearch(p, kinds, model, clients)
	if err != nil {
		return nil, err
	}
	res := TargetCompleteResult{Completions: []Completion{}}
	if failed != nil {
		return &res, nil
	}
	var out []found
	wantIDs := isHexStr(prefix) || prefix == ""
	for _, k := range kinds {
		var labels, ords, shorts []found
		for _, it := range ts.filter(k, func(string, string) bool { return true }) {
			if lbl, _ := it["label"].(string); lbl != "" && strings.HasPrefix(strings.ToLower(lbl), prefix) {
				labels = append(labels, found{"value": lbl, "form": "label", "target": it})
			}
			if n, ok := it["ordinal"].(int); ok && strings.HasPrefix(strconv.Itoa(n), prefix) {
				ords = append(ords, found{"value": strconv.Itoa(n), "form": "ordinal", "target": it})
			}
			if sh := shortID6(it[k+"_id"].(string)); wantIDs && strings.HasPrefix(sh, prefix) {
				shorts = append(shorts, found{"value": sh, "form": "id", "target": it})
			}
		}
		sort.SliceStable(labels, func(i, j int) bool {
			return strings.ToLower(labels[i]["value"].(string)) < strings.ToLower(labels[j]["value"].(string))
		})
		sort.SliceStable(ords, func(i, j int) bool {
			return ords[i]["target"].(found)["ordinal"].(int) < ords[j]["target"].(found)["ordinal"].(int)
		})
		sort.SliceStable(shorts, func(i, j int) bool { return shorts[i]["value"].(string) < shorts[j]["value"].(string) })
		out = append(append(append(out, labels...), ords...), shorts...)
	}
	if out == nil {
		return &res, nil
	}
	if err := Convert(out, &res.Completions); err != nil {
		return nil, err
	}
	return &res, nil
}

// checkContextIDs rejects a context id that is not a full id of its kind,
// as native Rex does when it decodes the request, before anything else.
func checkContextIDs(method string, c *Context) error {
	if c == nil {
		return nil
	}
	for _, f := range []struct {
		kind string
		id   *string
	}{{"session", c.SessionID}, {"block", c.BlockID}, {"client", c.ClientID}} {
		if f.id == nil {
			continue
		}
		var why string
		if rest, ok := strings.CutPrefix(*f.id, f.kind+":"); !ok {
			why = fmt.Sprintf("%s ID must start with %q: %q", f.kind, f.kind+":", *f.id)
		} else if _, err := uuid.Parse(rest); err != nil {
			why = fmt.Sprintf("invalid %s ID UUID: %v", f.kind, err)
		} else {
			continue
		}
		return badRequest(fmt.Sprintf("netapi: decoding args for %q: %s", method, why))
	}
	return nil
}

// newTargetSearch checks the scope, reads the model and sets up the search.
// A scope that matches nothing or several things comes back as the status,
// reason and candidates every query gets.
func newTargetSearch(p P, kinds []string, model func() (*Model, error), clients []*server.Client) (*targetSearch, found, error) {
	sc, err := validateTargetScope(p, kinds)
	if err != nil {
		return nil, nil, err
	}
	m, err := model()
	if err != nil {
		return nil, nil, err
	}
	cx := p.Obj("context")
	ts := &targetSearch{m: m, kinds: kinds, ctxCli: fullID(cx.Str("client_id"))}
	if kinds[0] == "client" {
		ts.clients = clients
	}
	if s, _, _ := m.Block(fullID(cx.Str("block_id"))); s != nil {
		ts.ctxBlock, ts.ctxSID = fullID(cx.Str("block_id")), s.ID
	} else if sid := fullID(cx.Str("session_id")); m.Session(sid) != nil {
		ts.ctxSID = sid
	}
	fail := func(status, reason string, cands []found) (*targetSearch, found, error) {
		f := found{"status": status, "reason": reason}
		if cands != nil {
			f["candidates"] = cands
		}
		return nil, f, nil
	}
	switch q := sc.Str("session"); {
	case q != "":
		ss, why := ts.sessionMatches(q)
		if why != "" {
			return fail("not_found", "session scope: "+why, nil)
		}
		switch len(ss) {
		case 0:
			return fail("not_found", fmt.Sprintf("session scope: session %q not found", q), nil)
		case 1:
			ts.searched = ss
		default:
			return fail("ambiguous", fmt.Sprintf("session scope: session %q is ambiguous", q), sessionItems(ss))
		}
		ts.clients = slices.DeleteFunc(slices.Clone(ts.clients), func(c *server.Client) bool { return !c.Attached(ss[0].ID) })
	case ts.ctxSID != "":
		ts.searched = []*ModelSession{m.Session(ts.ctxSID)}
	default:
		for i := range m.Sessions {
			ts.searched = append(ts.searched, &m.Sessions[i])
		}
	}
	if q := sc.Str("window"); q != "" {
		ws := ts.find(q, []string{"window"})
		switch len(ws) {
		case 0:
			return fail("not_found", fmt.Sprintf("window scope: window %q not found", q), nil)
		case 1:
			ts.window = ws[0]["window_id"].(string)
		default:
			return fail("ambiguous", fmt.Sprintf("window scope: window %q is ambiguous", q), ws)
		}
	}
	return ts, nil, nil
}

// idKind is the kind a full id's "<kind>:" prefix names, or "". Rex reads
// the prefix in lower case only.
func idKind(q string) string {
	for _, k := range []string{"session", "window", "block", "client"} {
		if strings.HasPrefix(q, k+":") {
			return k
		}
	}
	return ""
}

// fullID is q in canonical form when it is a full Rex id, else q.
func fullID(q string) string {
	if _, fid := canonicalFullID(q); fid != "" {
		return fid
	}
	return q
}

// kindList writes kinds the way native Rex's reasons do: "block or window",
// "session, window, or block".
func kindList(kinds []string) string {
	if len(kinds) <= 2 {
		return strings.Join(kinds, " or ")
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + ", or " + kinds[len(kinds)-1]
}

func (ts *targetSearch) resolve(q string) found {
	res := found{"query": q}
	var m []found
	reason := ""
	switch t := strings.TrimSpace(q); {
	case t == "":
		m, reason = ts.empty()
	case idKind(t) != "":
		m, reason = ts.byID(t)
	default:
		m = ts.match(t, ts.kinds)
		if len(m) == 0 && len(ts.kinds) > 1 {
			reason = "no " + kindList(ts.kinds) + " matched"
		}
	}
	switch {
	case len(m) == 0:
		res["status"] = "not_found"
	case len(m) == 1 && reason == "":
		res["status"], res["target"] = "resolved", m[0]
		return res
	default: // an empty query that needs a session picked has one candidate per session
		res["status"], res["candidates"] = "ambiguous", m
	}
	if reason != "" {
		res["reason"] = reason
	}
	return res
}

// empty is the default an empty query asks for: the most specific of block,
// window and session in kinds. A reason with matches makes it ambiguous.
func (ts *targetSearch) empty() ([]found, string) {
	switch {
	case ts.kinds[0] == "client":
		return ts.emptyClient()
	case slices.Contains(ts.kinds, "block"):
		if ts.window != "" {
			return ts.focusedIn(ts.window)
		}
		if s, w, b := ts.m.Block(ts.ctxBlock); s != nil && ts.inSearch(s.ID) {
			return []found{ts.blockItem(s, w, b)}, ""
		}
		wid, m, why := ts.emptyWindow()
		if wid == "" {
			return m, why
		}
		return ts.focusedIn(wid)
	case slices.Contains(ts.kinds, "window"):
		wid, m, why := ts.emptyWindow()
		if wid == "" {
			return m, why
		}
		return []found{ts.windowItem(ts.m.Window(wid))}, ""
	}
	ss := ts.all()
	switch {
	case ts.ctxSID != "":
		return sessionItems([]*ModelSession{ts.m.Session(ts.ctxSID)}), ""
	case len(ss) == 0:
		return nil, "no sessions are available"
	case len(ss) > 1:
		return sessionItems(ss), "multiple sessions are available"
	}
	return sessionItems(ss), ""
}

// emptyWindow picks the window holding the caller's block, else the active
// window of the one session searched. Without a window it returns the result.
func (ts *targetSearch) emptyWindow() (string, []found, string) {
	if s, w, _ := ts.m.Block(ts.ctxBlock); s != nil && len(ts.searched) == 1 && s.ID == ts.searched[0].ID {
		return w.ID(), nil, ""
	}
	switch len(ts.searched) {
	case 0:
		return "", nil, "no sessions are available"
	case 1:
		s := ts.searched[0]
		if s.ActiveWindow != "" {
			return s.ActiveWindow, nil, ""
		}
		if len(s.Windows) > 0 {
			return s.Windows[0].ID(), nil, ""
		}
		return "", nil, "session has no windows"
	}
	return "", sessionItems(ts.searched), "multiple sessions are available. Pass -s to select one"
}

// focusedIn is the block a key sent to window wid goes to.
func (ts *targetSearch) focusedIn(wid string) ([]found, string) {
	if s, w, b := ts.m.Block(ts.focusOf(wid)); s != nil && w.ID() == wid {
		return []found{ts.blockItem(s, w, b)}, ""
	}
	return nil, "window has no blocks"
}

func (ts *targetSearch) focusOf(wid string) string {
	if _, w := ts.m.Window(wid); w != nil {
		return w.Focus
	}
	return ""
}

func (ts *targetSearch) emptyClient() ([]found, string) {
	var apps []found
	for _, c := range ts.clients {
		if c.ID == ts.ctxCli {
			return []found{clientItem(c)}, ""
		}
		if kind, _ := c.Info()["kind"].(string); kind == "app" {
			apps = append(apps, clientItem(c))
		}
	}
	switch len(apps) {
	case 0:
		return nil, "no app client is connected"
	case 1:
		return apps, ""
	}
	return apps, "multiple app clients are connected"
}

func (ts *targetSearch) all() []*ModelSession {
	out := make([]*ModelSession, len(ts.m.Sessions))
	for i := range ts.m.Sessions {
		out[i] = &ts.m.Sessions[i]
	}
	return out
}

func sessionItems(ss []*ModelSession) []found {
	out := make([]found, len(ss))
	for i, s := range ss {
		out[i] = found{"kind": "session", "session_id": s.ID, "label": s.Label}
	}
	return out
}

// windowItem is window w of session s. Its place names the session when the
// search spans several.
func (ts *targetSearch) windowItem(s *ModelSession, w *ModelWindow) found {
	f := found{
		"kind": "window", "session_id": s.ID, "window_id": w.ID(),
		"label": w.Label(), "ordinal": ordinal(s, w),
	}
	if len(ts.searched) > 1 {
		f["where"] = "in " + s.Label
	}
	return f
}

func (ts *targetSearch) blockItem(s *ModelSession, w *ModelWindow, b *ModelBlock) found {
	where := fmt.Sprintf("window %d", ordinal(s, w))
	if len(ts.searched) > 1 {
		where += " of " + s.Label
	}
	return found{
		"kind": "block", "session_id": s.ID, "window_id": w.ID(),
		"block_id": b.ID, "label": b.Label, "where": where,
	}
}

// ordinal is w's 1-based position in s.
func ordinal(s *ModelSession, w *ModelWindow) int {
	return slices.IndexFunc(s.Windows, func(o ModelWindow) bool { return o.ID() == w.ID() }) + 1
}

// clientItem is client c; its place is the program, name then version.
func clientItem(c *server.Client) found {
	info := c.Info()
	label, _ := info["label"].(string)
	name, _ := info["name"].(string)
	version, _ := info["version"].(string)
	return found{"kind": "client", "client_id": c.ID, "label": label, "where": strings.TrimSpace(name + " " + version)}
}

// byID looks up full id q. When kinds has session but not block, the id of
// a block names its session.
func (ts *targetSearch) byID(q string) ([]found, string) {
	k := idKind(q)
	if k == "block" && slices.Contains(ts.kinds, "session") && !slices.Contains(ts.kinds, "block") {
		ss, why := ts.sessionMatches(q)
		return sessionItems(ss), why
	}
	if !slices.Contains(ts.kinds, k) {
		if len(ts.kinds) == 1 {
			return nil, fmt.Sprintf("%q is a %s ID, not a %s", q, k, ts.kinds[0])
		}
		return nil, fmt.Sprintf("%q is a %s ID; expected %s", q, k, kindList(ts.kinds))
	}
	_, canonical := canonicalFullID(q)
	if canonical == "" {
		return nil, fmt.Sprintf("%q is not a valid %s ID", q, k)
	}
	return ts.filter(k, func(id, _ string) bool { return id == canonical }), ""
}

// match runs the label, position and id-end steps for kinds.
func (ts *targetSearch) match(q string, kinds []string) []found {
	var m []found
	for _, k := range kinds {
		m = append(m, ts.filter(k, func(_, label string) bool { return strings.EqualFold(label, q) })...)
	}
	if len(m) > 0 {
		return m
	}
	if n, err := strconv.Atoi(q); err == nil && n > 0 && q[0] != '+' && slices.Contains(kinds, "window") {
		for _, s := range ts.searched {
			if n <= len(s.Windows) {
				m = append(m, ts.windowItem(s, &s.Windows[n-1]))
			}
		}
		if len(m) > 0 {
			return m
		}
	}
	if end := strings.ToLower(strings.ReplaceAll(q, "-", "")); len(end) >= 4 && len(end) <= 32 && isHexStr(end) {
		for _, k := range kinds {
			m = append(m, ts.filter(k, func(id, _ string) bool {
				return strings.HasSuffix(strings.ReplaceAll(id, "-", ""), end)
			})...)
		}
	}
	return m
}

// filter lists the searched things of kind k whose Rex id and label pass ok.
// Sessions are all searched; windows and blocks only in the searched
// sessions, and blocks only in the scope's window.
func (ts *targetSearch) filter(k string, ok func(id, label string) bool) []found {
	var m []found
	switch k {
	case "session":
		for _, s := range ts.all() {
			if ok(s.ID, s.Label) {
				m = append(m, sessionItems([]*ModelSession{s})...)
			}
		}
	case "window":
		for _, s := range ts.searched {
			for i := range s.Windows {
				if w := &s.Windows[i]; ok(w.ID(), w.Label()) {
					m = append(m, ts.windowItem(s, w))
				}
			}
		}
	case "block":
		for _, s := range ts.searched {
			for i := range s.Windows {
				w := &s.Windows[i]
				if ts.window != "" && w.ID() != ts.window {
					continue
				}
				for j := range w.Blocks {
					if b := &w.Blocks[j]; ok(b.ID, b.Label) {
						m = append(m, ts.blockItem(s, w, b))
					}
				}
			}
		}
	case "client":
		for _, c := range ts.clients {
			if label, _ := c.Info()["label"].(string); ok(c.ID, label) {
				m = append(m, clientItem(c))
			}
		}
	}
	return m
}

func (ts *targetSearch) inSearch(sid string) bool {
	return slices.ContainsFunc(ts.searched, func(s *ModelSession) bool { return s.ID == sid })
}

// find looks q up among kinds without the empty-query and reason rules; it
// is how scopes are resolved.
func (ts *targetSearch) find(q string, kinds []string) []found {
	if k := idKind(q); k != "" {
		_, canonical := canonicalFullID(q)
		if !slices.Contains(kinds, k) || canonical == "" {
			return nil
		}
		return ts.filter(k, func(id, _ string) bool { return id == canonical })
	}
	return ts.match(q, kinds)
}

// sessionMatches finds the sessions q names. The full id of a block names
// the session that holds it, and a reason says why one names none.
func (ts *targetSearch) sessionMatches(q string) ([]*ModelSession, string) {
	q = strings.TrimSpace(q)
	if idKind(q) == "block" {
		_, canonical := canonicalFullID(q)
		if canonical == "" {
			return nil, fmt.Sprintf("%q is not a valid block ID", q)
		}
		s, _, _ := ts.m.Block(canonical)
		if s == nil {
			return nil, fmt.Sprintf("no open block has ID %q", q)
		}
		q = s.ID
	}
	var out []*ModelSession
	for _, f := range ts.find(q, []string{"session"}) {
		out = append(out, ts.m.Session(f["session_id"].(string)))
	}
	return out, ""
}
