package backend

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// ParseTargetKinds reads the kinds of a target.resolve or target.complete
// request: sessions, windows, blocks or clients, each once, and clients alone.
func ParseTargetKinds(v any) ([]string, error) {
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

// ValidateTargetScope returns the scope of a target request. The scope must be
// an object without control characters. Session requests take none, and only
// block requests take a window.
func ValidateTargetScope(p P, kinds []string) (P, error) {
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
		if HasControlRune(sc.Str(key)) {
			return nil, badRequest(fmt.Sprintf("scope.%s: target %q contains a control character", key, sc.Str(key)))
		}
	}
	return sc, nil
}

// CanonicalFullID reads q as a full Rex id, kind:uuid, and returns the kind
// and the id in canonical form, or empty strings when q is not one.
func CanonicalFullID(q string) (kind, canonical string) {
	prefix, rest, ok := strings.Cut(q, ":")
	if !ok {
		return "", ""
	}
	switch strings.ToLower(prefix) {
	case "session", "window", "block", "client":
		u, err := uuid.Parse(rest)
		if err != nil {
			return "", ""
		}
		k := strings.ToLower(prefix)
		return k, k + ":" + u.String()
	}
	return "", ""
}

// IsHexStr reports whether s is a non-empty run of hex digits.
func IsHexStr(s string) bool {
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

// ShortID6 is the last six hex digits of an id, in lower case.
func ShortID6(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 6 {
		return h
	}
	return strings.ToLower(h[len(h)-6:])
}

// HasControlRune reports whether s holds a C0 control character or DEL.
func HasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// target.resolve and target.complete find sessions, windows, blocks and
// clients of a model by id, label, ordinal or the tail of an id. Both work
// on maps, as Rex's results hold only what a query matched, and are
// converted at the end.

type found = map[string]any

// targetSearch is the model and the clients that a target request searches.
type targetSearch struct {
	m       *Model
	clients []*server.Client
}

// ResolveTargets answers target.resolve from the backend's model, read once
// the request is found valid, and the server's clients.
func ResolveTargets(params *TargetResolveParams, model func() (*Model, error), clients []*server.Client) (*TargetResolveResult, error) {
	var p P
	if err := Convert(params, &p); err != nil {
		return nil, err
	}
	kinds, err := ParseTargetKinds(p["kinds"])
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
		if HasControlRune(q) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("queries[%d]: target %q contains a control character", i, q), 400)
		}
		queries[i] = q
	}
	scope, err := ValidateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	m, err := model()
	if err != nil {
		return nil, err
	}
	ts := targetSearch{m, clients}
	ctxObj := p.Obj("context")
	effScope, scopeStatus, scopeReason, scopeCands := ts.resolveScope(kinds, scope, ctxObj)
	results := make([]found, len(queries))
	if scopeStatus != "" {
		for i, q := range queries {
			r := found{"query": q, "status": scopeStatus, "reason": scopeReason}
			if scopeCands != nil {
				r["candidates"] = scopeCands
			}
			results[i] = r
		}
	} else {
		for i, q := range queries {
			results[i] = ts.resolveOne(kinds, effScope, ctxObj, q)
		}
	}
	var res TargetResolveResult
	if err := Convert(map[string]any{"results": results}, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// CompleteTargets answers target.complete from the backend's model, read
// once the request is found valid, and the server's clients.
func CompleteTargets(params *TargetCompleteParams, model func() (*Model, error), clients []*server.Client) (*TargetCompleteResult, error) {
	var p P
	if err := Convert(params, &p); err != nil {
		return nil, err
	}
	kinds, err := ParseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	rawPrefix := p.Str("prefix")
	if HasControlRune(rawPrefix) {
		return nil, rex.NewError("bad_request", fmt.Sprintf("target %q contains a control character", rawPrefix), 400)
	}
	scope, err := ValidateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	prefix := strings.ToLower(strings.TrimSpace(rawPrefix))
	m, err := model()
	if err != nil {
		return nil, err
	}
	ts := targetSearch{m, clients}
	effScope, scopeStatus, _, _ := ts.resolveScope(kinds, scope, p.Obj("context"))
	out := []found{}
	if scopeStatus == "" {
		wantIDs := prefix == "" || IsHexStr(prefix)
		for _, k := range kinds {
			var labels, ords, shorts []found
			for _, it := range ts.list(k, effScope) {
				if lbl, _ := it["label"].(string); lbl != "" && strings.HasPrefix(strings.ToLower(lbl), prefix) {
					labels = append(labels, found{"value": lbl, "form": "label", "target": it})
				}
				if n, ok := it["ordinal"].(int); ok && strings.HasPrefix(strconv.Itoa(n), prefix) {
					ords = append(ords, found{"value": strconv.Itoa(n), "form": "ordinal", "target": it})
				}
				if id, _ := it[k+"_id"].(string); wantIDs && id != "" {
					if sh := ShortID6(id); strings.HasPrefix(sh, prefix) {
						shorts = append(shorts, found{"value": sh, "form": "id", "target": it})
					}
				}
			}
			sort.SliceStable(labels, func(i, j int) bool {
				return strings.ToLower(labels[i]["value"].(string)) < strings.ToLower(labels[j]["value"].(string))
			})
			sort.SliceStable(ords, func(i, j int) bool {
				return ords[i]["target"].(found)["ordinal"].(int) < ords[j]["target"].(found)["ordinal"].(int)
			})
			sort.SliceStable(shorts, func(i, j int) bool {
				return shorts[i]["value"].(string) < shorts[j]["value"].(string)
			})
			out = append(out, labels...)
			out = append(out, ords...)
			out = append(out, shorts...)
		}
	}
	var res TargetCompleteResult
	if err := Convert(map[string]any{"completions": out}, &res); err != nil {
		return nil, err
	}
	if res.Completions == nil {
		res.Completions = []Completion{}
	}
	return &res, nil
}

// fullID is q in canonical form when it is a full Rex id, else q.
func fullID(q string) string {
	if _, fid := CanonicalFullID(q); fid != "" {
		return fid
	}
	return q
}

// blockSession is the session of the block of id, or "".
func (ts targetSearch) blockSession(id string) string {
	if s, _, _ := ts.m.Block(id); s != nil {
		return s.ID
	}
	return ""
}

func (ts targetSearch) resolveScope(kinds []string, scope, ctxObj P) (P, string, string, []found) {
	eff := P{}
	sessQ := strings.TrimSpace(scope.Str("session"))
	if sessQ != "" {
		// scope.session takes a block id (a UUID in any case) too, as Rex does.
		if fk, fid := CanonicalFullID(sessQ); fk == "block" {
			if sid := ts.blockSession(fid); sid != "" {
				sessQ = sid
			} else {
				return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
			}
		} else if strings.HasPrefix(strings.ToLower(sessQ), "block:") {
			return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
		}
		matches := matchTargets(ts.list("session", nil), sessQ)
		switch len(matches) {
		case 0:
			return nil, "not_found", fmt.Sprintf("session scope: session %q not found", sessQ), nil
		case 1:
			eff["session"] = matches[0]["session_id"].(string)
		default:
			return nil, "ambiguous", fmt.Sprintf("session scope: session %q is ambiguous", sessQ), matches
		}
	} else if !slices.Contains(kinds, "session") {
		if sid := ts.contextSession(ctxObj); sid != "" {
			eff["session"] = sid
		}
	}
	if winQ := strings.TrimSpace(scope.Str("window")); winQ != "" {
		matches := matchTargets(ts.list("window", eff), winQ)
		switch len(matches) {
		case 0:
			return nil, "not_found", fmt.Sprintf("window scope: window %q not found", winQ), nil
		case 1:
			eff["window"] = matches[0]["window_id"].(string)
		default:
			return nil, "ambiguous", fmt.Sprintf("window scope: window %q is ambiguous", winQ), matches
		}
	}
	return eff, "", "", nil
}

// contextSession is the session of the caller's block or, without a live
// one, the caller's session, or "".
func (ts targetSearch) contextSession(ctxObj P) string {
	if ctxObj == nil {
		return ""
	}
	if bid := ctxObj.Str("block_id"); bid != "" {
		if sid := ts.blockSession(fullID(bid)); sid != "" {
			return sid
		}
	}
	if sid := ctxObj.Str("session_id"); sid != "" {
		if sid = fullID(sid); ts.m.Session(sid) != nil {
			return sid
		}
	}
	return ""
}

func (ts targetSearch) searched(scope P) []ModelSession {
	if sid := scope.Str("session"); sid != "" {
		if s := ts.m.Session(sid); s != nil {
			return []ModelSession{*s}
		}
		return nil
	}
	return ts.m.Sessions
}

func (ts targetSearch) list(kind string, scope P) []found {
	var out []found
	scopedSess := scope.Str("session")
	scopedWin := scope.Str("window")
	matchSess := func(s ModelSession) bool {
		return scopedSess == "" || s.ID == scopedSess || strings.EqualFold(s.Label, scopedSess)
	}
	switch kind {
	case "session":
		for _, s := range ts.m.Sessions {
			out = append(out, found{"kind": "session", "session_id": s.ID, "label": s.Label})
		}
	case "window":
		for _, s := range ts.m.Sessions {
			if !matchSess(s) {
				continue
			}
			for idx, win := range s.Windows {
				out = append(out, found{
					"kind": "window", "session_id": s.ID,
					"window_id": win.ID(),
					"label":     win.Label(), "ordinal": idx + 1,
				})
			}
		}
	case "block":
		for _, s := range ts.m.Sessions {
			if !matchSess(s) {
				continue
			}
			for idx, win := range s.Windows {
				wid := win.ID()
				if scopedWin != "" && wid != scopedWin && !strings.EqualFold(win.Label(), scopedWin) && strconv.Itoa(idx+1) != scopedWin {
					continue
				}
				for _, blk := range win.Blocks {
					out = append(out, found{
						"kind": "block", "session_id": s.ID, "window_id": wid,
						"block_id": blk.ID, "label": blk.Label,
						"where": fmt.Sprintf("window %d", idx+1),
					})
				}
			}
		}
	case "client":
		for _, cl := range ts.clients {
			if scopedSess != "" && !cl.Attached(scopedSess) {
				continue
			}
			lbl, _ := cl.Info()["label"].(string)
			out = append(out, found{"kind": "client", "client_id": cl.ID, "label": lbl})
		}
	}
	return out
}

// matchTargets keeps the targets q names, trying in turn an exact id, a
// label in any case, a window ordinal and the tail of an id; the first that
// matches any wins.
func matchTargets(all []found, q string) []found {
	qCanon := fullID(q)
	var matches []found
	for _, it := range all {
		k := it["kind"].(string)
		id, _ := it[k+"_id"].(string)
		if id == q || id == qCanon {
			matches = append(matches, it)
		}
	}
	if len(matches) == 0 {
		for _, it := range all {
			if lbl, _ := it["label"].(string); strings.EqualFold(lbl, q) {
				matches = append(matches, it)
			}
		}
	}
	if len(matches) == 0 {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			for _, it := range all {
				if it["kind"] == "window" && it["ordinal"] == n {
					matches = append(matches, it)
				}
			}
		}
	}
	// 4 to 32 hex digits, dashes ignored.
	if len(matches) == 0 {
		end := strings.ToLower(strings.ReplaceAll(q, "-", ""))
		if len(end) >= 4 && len(end) <= 32 && IsHexStr(end) {
			for _, it := range all {
				k := it["kind"].(string)
				id, _ := it[k+"_id"].(string)
				if _, after, ok := strings.Cut(id, ":"); ok {
					if u, err := uuid.Parse(after); err == nil {
						if strings.HasSuffix(strings.ReplaceAll(u.String(), "-", ""), end) {
							matches = append(matches, it)
						}
					}
				}
			}
		}
	}
	return matches
}

func sessionItems(ss []ModelSession) []found {
	out := make([]found, len(ss))
	for i, s := range ss {
		out[i] = found{"kind": "session", "session_id": s.ID, "label": s.Label}
	}
	return out
}

// emptyWindow is the window an empty query means: that of the caller's
// block, or the active window of the one session searched.
func (ts targetSearch) emptyWindow(searched []ModelSession, ctxObj P) (wid string, cands []found, reason string) {
	if bid := ctxObj.Str("block_id"); bid != "" && len(searched) == 1 {
		if s, w, _ := ts.m.Block(fullID(bid)); s != nil && s.ID == searched[0].ID {
			return w.ID(), nil, ""
		}
	}
	switch len(searched) {
	case 0:
		return "", nil, "no sessions are available"
	case 1:
		s := searched[0]
		if len(s.Windows) == 0 {
			return "", nil, "session has no windows"
		}
		if ws, _ := ts.m.Window(s.ActiveWindow); ws != nil && ws.ID == s.ID {
			return s.ActiveWindow, nil, ""
		}
		return s.Windows[0].ID(), nil, ""
	default:
		return "", sessionItems(searched), "multiple sessions are available. Pass -s to select one"
	}
}

func (ts targetSearch) focusedBlock(wid string, scope P) (found, bool) {
	_, win := ts.m.Window(wid)
	if win == nil {
		return nil, false
	}
	for _, it := range ts.list("block", scope) {
		if it["block_id"] == win.Focus {
			return it, true
		}
	}
	return nil, false
}

func (ts targetSearch) resolveEmpty(kinds []string, scope, ctxObj P) found {
	res := found{"query": ""}
	if slices.Contains(kinds, "client") {
		scopedSess := scope.Str("session")
		ctxCID := fullID(ctxObj.Str("client_id"))
		var apps []found
		for _, cl := range ts.clients {
			if scopedSess != "" && !cl.Attached(scopedSess) {
				continue
			}
			info := cl.Info()
			lbl, _ := info["label"].(string)
			it := found{"kind": "client", "client_id": cl.ID, "label": lbl}
			if ctxCID != "" && cl.ID == ctxCID {
				res["status"], res["target"] = "resolved", it
				return res
			}
			if kind, _ := info["kind"].(string); kind == "app" {
				apps = append(apps, it)
			}
		}
		switch len(apps) {
		case 0:
			res["status"], res["reason"] = "not_found", "no app client is connected"
		case 1:
			res["status"], res["target"] = "resolved", apps[0]
		default:
			res["status"], res["candidates"], res["reason"] = "ambiguous", apps, "multiple app clients are connected"
		}
		return res
	}
	searched := ts.searched(scope)
	if slices.Contains(kinds, "block") {
		if wid := scope.Str("window"); wid != "" {
			if it, ok := ts.focusedBlock(wid, scope); ok {
				res["status"], res["target"] = "resolved", it
				return res
			}
			res["status"], res["reason"] = "not_found", "window has no blocks"
			return res
		}
		if bid := ctxObj.Str("block_id"); bid != "" {
			bid = fullID(bid)
			for _, it := range ts.list("block", scope) {
				if it["block_id"] == bid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		wid, cands, why := ts.emptyWindow(searched, ctxObj)
		if wid == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		if it, ok := ts.focusedBlock(wid, scope); ok {
			res["status"], res["target"] = "resolved", it
			return res
		}
		res["status"], res["reason"] = "not_found", "window has no blocks"
		return res
	}
	if slices.Contains(kinds, "window") {
		wid, cands, why := ts.emptyWindow(searched, ctxObj)
		if wid == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		for _, it := range ts.list("window", scope) {
			if it["window_id"] == wid {
				res["status"], res["target"] = "resolved", it
				return res
			}
		}
		res["status"], res["reason"] = "not_found", "window not found"
		return res
	}
	if slices.Contains(kinds, "session") {
		if sid := ts.contextSession(ctxObj); sid != "" {
			for _, it := range ts.list("session", nil) {
				if it["session_id"] == sid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		switch len(ts.m.Sessions) {
		case 0:
			res["status"], res["reason"] = "not_found", "no sessions are available"
		case 1:
			res["status"], res["target"] = "resolved", sessionItems(ts.m.Sessions)[0]
		default:
			res["status"], res["candidates"], res["reason"] = "ambiguous", sessionItems(ts.m.Sessions), "multiple sessions are available"
		}
		return res
	}
	res["status"] = "not_found"
	return res
}

func (ts targetSearch) resolveOne(kinds []string, scope, ctxObj P, rawQ string) found {
	q := strings.TrimSpace(rawQ)
	if q == "" {
		return ts.resolveEmpty(kinds, scope, ctxObj)
	}
	res := found{"query": rawQ}
	if fk, fid := CanonicalFullID(q); fk != "" {
		if fk == "block" && slices.Contains(kinds, "session") && !slices.Contains(kinds, "block") {
			if sid := ts.blockSession(fid); sid != "" {
				for _, it := range ts.list("session", nil) {
					if it["session_id"] == sid {
						res["status"], res["target"] = "resolved", it
						return res
					}
				}
			}
			res["status"] = "not_found"
			return res
		}
		if !slices.Contains(kinds, fk) {
			res["status"] = "not_found"
			return res
		}
		for _, it := range ts.list(fk, scope) {
			if id, _ := it[fk+"_id"].(string); id == fid {
				res["status"], res["target"] = "resolved", it
				return res
			}
		}
		res["status"] = "not_found"
		return res
	}
	var all []found
	for _, k := range kinds {
		all = append(all, ts.list(k, scope)...)
	}
	matches := matchTargets(all, q)
	switch len(matches) {
	case 0:
		res["status"] = "not_found"
	case 1:
		res["status"], res["target"] = "resolved", matches[0]
	default:
		res["status"], res["candidates"] = "ambiguous", matches
	}
	return res
}
