package tmux

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// target.resolve and target.complete find sessions, windows, blocks and
// clients by id, label, ordinal or the tail of an id. Both work on maps, as
// Rex's results hold only what a query matched, and are converted at the end.

func (b *Backend) TargetResolve(ctx context.Context, c *server.Client, p *backend.TargetResolveParams) (*backend.TargetResolveResult, error) {
	var in backend.P
	if err := backend.Convert(p, &in); err != nil {
		return nil, err
	}
	out, err := hResolve(ctx, b, c, in)
	if err != nil {
		return nil, err
	}
	var res backend.TargetResolveResult
	if err := backend.Convert(out, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (b *Backend) TargetComplete(ctx context.Context, c *server.Client, p *backend.TargetCompleteParams) (*backend.TargetCompleteResult, error) {
	var in backend.P
	if err := backend.Convert(p, &in); err != nil {
		return nil, err
	}
	out, err := hComplete(ctx, b, c, in)
	if err != nil {
		return nil, err
	}
	var res backend.TargetCompleteResult
	if err := backend.Convert(out, &res); err != nil {
		return nil, err
	}
	if res.Completions == nil {
		res.Completions = []backend.Completion{}
	}
	return &res, nil
}

// target.resolve & target.complete over World.

type found = map[string]any

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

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

func shortID6(id string) string {
	h := strings.ReplaceAll(id, "-", "")
	if len(h) < 6 {
		return h
	}
	return strings.ToLower(h[len(h)-6:])
}

func validateTargetScope(p backend.P, kinds []string) (backend.P, error) {
	rawScope, present := p["scope"]
	hasScope := present && rawScope != nil
	var sc backend.P
	if hasScope {
		m, ok := rawScope.(map[string]any)
		if !ok {
			return nil, rex.NewError("bad_request", "scope must be an object", 400)
		}
		sc = backend.P(m)
	}
	if hasScope && slices.Contains(kinds, "session") {
		return nil, rex.NewError("bad_request", "session target requests do not accept a scope", 400)
	}
	if sc.Str("window") != "" && (len(kinds) != 1 || kinds[0] != "block") {
		k := kinds[0]
		if k == "block" && len(kinds) > 1 {
			k = kinds[1]
		}
		return nil, rex.NewError("bad_request", k+" target requests do not accept a window scope", 400)
	}
	for _, key := range []string{"session", "window"} {
		if hasControlRune(sc.Str(key)) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("scope.%s: target %q contains a control character", key, sc.Str(key)), 400)
		}
	}
	return sc, nil
}

func hResolve(ctx context.Context, b *Backend, c *server.Client, p backend.P) (any, error) {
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
	scope, err := validateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	ctxObj := p.Obj("context")
	effScope, scopeStatus, scopeReason, scopeCands := b.resolveTargetScope(w, kinds, scope, ctxObj)
	results := make([]found, len(queries))
	if scopeStatus != "" {
		for i, q := range queries {
			r := found{"query": q, "status": scopeStatus, "reason": scopeReason}
			if scopeCands != nil {
				r["candidates"] = scopeCands
			}
			results[i] = r
		}
		return map[string]any{"results": results}, nil
	}
	for i, q := range queries {
		results[i] = b.resolveOne(w, kinds, effScope, ctxObj, q)
	}
	return map[string]any{"results": results}, nil
}

func hComplete(ctx context.Context, b *Backend, c *server.Client, p backend.P) (any, error) {
	kinds, err := parseTargetKinds(p["kinds"])
	if err != nil {
		return nil, err
	}
	rawPrefix := p.Str("prefix")
	if hasControlRune(rawPrefix) {
		return nil, rex.NewError("bad_request", fmt.Sprintf("target %q contains a control character", rawPrefix), 400)
	}
	scope, err := validateTargetScope(p, kinds)
	if err != nil {
		return nil, err
	}
	prefix := strings.ToLower(strings.TrimSpace(rawPrefix))
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	effScope, scopeStatus, _, _ := b.resolveTargetScope(w, kinds, scope, p.Obj("context"))
	out := []found{}
	if scopeStatus != "" {
		return map[string]any{"completions": out}, nil
	}
	wantIDs := prefix == "" || isHexStr(prefix)
	for _, k := range kinds {
		var labels, ords, shorts []found
		items := b.listTargets(w, k, effScope)
		for _, it := range items {
			if lbl, _ := it["label"].(string); lbl != "" && strings.HasPrefix(strings.ToLower(lbl), prefix) {
				labels = append(labels, found{"value": lbl, "form": "label", "target": it})
			}
			if n, ok := it["ordinal"].(int); ok && strings.HasPrefix(strconv.Itoa(n), prefix) {
				ords = append(ords, found{"value": strconv.Itoa(n), "form": "ordinal", "target": it})
			}
			if id, _ := it[k+"_id"].(string); wantIDs && id != "" {
				if sh := shortID6(id); strings.HasPrefix(sh, prefix) {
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
	return map[string]any{"completions": out}, nil
}

func parseTargetKinds(v any) ([]string, error) {
	raw, _ := v.([]any)
	if len(raw) == 0 {
		return nil, rex.NewError("bad_request", "target requests require at least one kind", 400)
	}
	out := make([]string, 0, len(raw))
	for i, k := range raw {
		s, _ := k.(string)
		switch s {
		case "session", "window", "block", "client":
		default:
			return nil, rex.NewError("bad_request", "target requests support sessions, windows, blocks, and clients only", 400)
		}
		if slices.Contains(out, s) {
			return nil, rex.NewError("bad_request", fmt.Sprintf("kinds[%d] duplicates %q", i, s), 400)
		}
		out = append(out, s)
	}
	if slices.Contains(out, "client") && len(out) > 1 {
		return nil, rex.NewError("bad_request", "client targets cannot be resolved together with sessions, windows, or blocks", 400)
	}
	return out, nil
}

func canonicalFullID(q string) (kind, canonical string) {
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

func (b *Backend) resolveTargetScope(w *World, kinds []string, scope, ctxObj backend.P) (backend.P, string, string, []found) {
	eff := backend.P{}
	sessQ := strings.TrimSpace(scope.Str("session"))
	if sessQ != "" {
		// Allow block_id (case-insensitive UUID) in scope.session just like rex server.
		if fk, fid := canonicalFullID(sessQ); fk == "block" {
			if addr, ok := b.IDs.Native(fid); ok && w.ByAddr[addr] != nil {
				sessQ = b.IDs.Rex("session", w.SessOf[addr])
			} else {
				return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
			}
		} else if strings.HasPrefix(strings.ToLower(sessQ), "block:") {
			return nil, "not_found", fmt.Sprintf("session scope: block %q not found", sessQ), nil
		}
		matches := b.matchTargets(b.listTargets(w, "session", nil), sessQ)
		switch len(matches) {
		case 0:
			return nil, "not_found", fmt.Sprintf("session scope: session %q not found", sessQ), nil
		case 1:
			eff["session"] = matches[0]["session_id"].(string)
		default:
			return nil, "ambiguous", fmt.Sprintf("session scope: session %q is ambiguous", sessQ), matches
		}
	} else if !slices.Contains(kinds, "session") {
		if ctxSID := b.contextSessionID(w, ctxObj); ctxSID != "" {
			eff["session"] = ctxSID
		}
	}
	if winQ := strings.TrimSpace(scope.Str("window")); winQ != "" {
		matches := b.matchTargets(b.listTargets(w, "window", eff), winQ)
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

func (b *Backend) contextSessionID(w *World, ctxObj backend.P) string {
	if ctxObj == nil {
		return ""
	}
	if bid := ctxObj.Str("block_id"); bid != "" {
		if _, fid := canonicalFullID(bid); fid != "" {
			bid = fid
		}
		if addr, ok := b.IDs.Native(bid); ok && w.ByAddr[addr] != nil {
			return b.IDs.Rex("session", w.SessOf[addr])
		}
	}
	if sid := ctxObj.Str("session_id"); sid != "" {
		if _, fid := canonicalFullID(sid); fid != "" {
			sid = fid
		}
		if sk, ok := b.IDs.Native(sid); ok && w.BySess[sk] != nil {
			return sid
		}
	}
	return ""
}

func (b *Backend) searchedSessions(w *World, scope backend.P) []*ResolvedSession {
	if sid := scope.Str("session"); sid != "" {
		if sk, ok := b.IDs.Native(sid); ok {
			if s := w.BySess[sk]; s != nil {
				return []*ResolvedSession{s}
			}
		}
		return nil
	}
	return w.Sessions
}

func (b *Backend) listTargets(w *World, kind string, scope backend.P) []found {
	var out []found
	scopedSess := scope.Str("session")
	scopedWin := scope.Str("window")
	matchSess := func(s *ResolvedSession) bool {
		if scopedSess == "" {
			return true
		}
		sid := b.IDs.Rex("session", s.Key)
		return sid == scopedSess || strings.EqualFold(s.Label, scopedSess)
	}
	switch kind {
	case "session":
		for _, s := range w.Sessions {
			out = append(out, found{"kind": "session", "session_id": b.IDs.Rex("session", s.Key), "label": s.Label})
		}
	case "window":
		for _, s := range w.Sessions {
			if !matchSess(s) {
				continue
			}
			sid := b.IDs.Rex("session", s.Key)
			for idx, win := range s.Windows {
				out = append(out, found{
					"kind": "window", "session_id": sid,
					"window_id": b.IDs.Rex("window", win.Key),
					"label":     win.Label, "ordinal": idx + 1,
				})
			}
		}
	case "block":
		for _, s := range w.Sessions {
			if !matchSess(s) {
				continue
			}
			sid := b.IDs.Rex("session", s.Key)
			for idx, win := range s.Windows {
				wid := b.IDs.Rex("window", win.Key)
				if scopedWin != "" && wid != scopedWin && !strings.EqualFold(win.Label, scopedWin) && strconv.Itoa(idx+1) != scopedWin {
					continue
				}
				for _, blk := range win.Blocks {
					out = append(out, found{
						"kind": "block", "session_id": sid, "window_id": wid,
						"block_id": b.IDs.Rex("block", blk.Addr), "label": blk.Label,
						"where": fmt.Sprintf("window %d", idx+1),
					})
				}
			}
		}
	case "client":
		for _, cl := range b.Srv.Clients() {
			if scopedSess != "" && !cl.Attached(scopedSess) {
				continue
			}
			info := cl.Info()
			lbl, _ := info["label"].(string)
			out = append(out, found{"kind": "client", "client_id": cl.ID, "label": lbl})
		}
	}
	return out
}

func (b *Backend) matchTargets(all []found, q string) []found {
	// 1. Exact ID match (case-insensitive for canonical <kind>:<uuid> IDs).
	qCanon := q
	if _, fid := canonicalFullID(q); fid != "" {
		qCanon = fid
	}
	var matches []found
	for _, it := range all {
		k := it["kind"].(string)
		id, _ := it[k+"_id"].(string)
		if id == q || id == qCanon {
			matches = append(matches, it)
		}
	}
	// 2. Case-insensitive label match.
	if len(matches) == 0 {
		for _, it := range all {
			if lbl, _ := it["label"].(string); strings.EqualFold(lbl, q) {
				matches = append(matches, it)
			}
		}
	}
	// 3. 1-based window ordinal.
	if len(matches) == 0 {
		if n, err := strconv.Atoi(q); err == nil && n > 0 {
			for _, it := range all {
				if it["kind"] == "window" && it["ordinal"] == n {
					matches = append(matches, it)
				}
			}
		}
	}
	// 4. UUID suffix match (4..32 hex digits, dashes ignored).
	if len(matches) == 0 {
		end := strings.ToLower(strings.ReplaceAll(q, "-", ""))
		if len(end) >= 4 && len(end) <= 32 && isHexStr(end) {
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

func (b *Backend) sessionItems(ss []*ResolvedSession) []found {
	out := make([]found, len(ss))
	for i, s := range ss {
		out[i] = found{"kind": "session", "session_id": b.IDs.Rex("session", s.Key), "label": s.Label}
	}
	return out
}

func (b *Backend) emptyWindow(w *World, searched []*ResolvedSession, ctxObj backend.P) (wk string, cands []found, reason string) {
	if bid := ctxObj.Str("block_id"); bid != "" && len(searched) == 1 {
		if _, fid := canonicalFullID(bid); fid != "" {
			bid = fid
		}
		if addr, ok := b.IDs.Native(bid); ok && w.ByAddr[addr] != nil && w.SessOf[addr] == searched[0].Key {
			return w.WinOf[addr], nil, ""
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
		b.mu.Lock()
		ak := b.active[s.Key]
		b.mu.Unlock()
		if ak == "" || w.ByWin[ak] == nil || w.ByWin[ak].SessionKey != s.Key {
			ak = s.Windows[0].Key
		}
		return ak, nil, ""
	default:
		return "", b.sessionItems(searched), "multiple sessions are available. Pass -s to select one"
	}
}

func (b *Backend) focusedBlockTarget(w *World, wk string, scope backend.P) (found, bool) {
	win := w.ByWin[wk]
	if win == nil {
		return nil, false
	}
	b.mu.Lock()
	addr := ""
	if ws := b.wins[wk]; ws != nil {
		addr = ws.Focused
	}
	b.mu.Unlock()
	if addr == "" || w.ByAddr[addr] == nil || w.WinOf[addr] != wk {
		addr = win.Primary
	}
	targetID := b.IDs.Rex("block", addr)
	for _, it := range b.listTargets(w, "block", scope) {
		if it["block_id"] == targetID {
			return it, true
		}
	}
	return nil, false
}

func (b *Backend) resolveEmpty(w *World, kinds []string, scope, ctxObj backend.P) found {
	res := found{"query": ""}
	if slices.Contains(kinds, "client") {
		scopedSess := scope.Str("session")
		ctxCID := ctxObj.Str("client_id")
		if _, fid := canonicalFullID(ctxCID); fid != "" {
			ctxCID = fid
		}
		var apps []found
		for _, cl := range b.Srv.Clients() {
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
	searched := b.searchedSessions(w, scope)
	if slices.Contains(kinds, "block") {
		if wid := scope.Str("window"); wid != "" {
			if wk, ok := b.IDs.Native(wid); ok && w.ByWin[wk] != nil {
				if it, ok := b.focusedBlockTarget(w, wk, scope); ok {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
			res["status"], res["reason"] = "not_found", "window has no blocks"
			return res
		}
		if bid := ctxObj.Str("block_id"); bid != "" {
			if _, fid := canonicalFullID(bid); fid != "" {
				bid = fid
			}
			for _, it := range b.listTargets(w, "block", scope) {
				if it["block_id"] == bid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		wk, cands, why := b.emptyWindow(w, searched, ctxObj)
		if wk == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		if it, ok := b.focusedBlockTarget(w, wk, scope); ok {
			res["status"], res["target"] = "resolved", it
			return res
		}
		res["status"], res["reason"] = "not_found", "window has no blocks"
		return res
	}
	if slices.Contains(kinds, "window") {
		wk, cands, why := b.emptyWindow(w, searched, ctxObj)
		if wk == "" {
			if len(cands) > 0 {
				res["status"], res["candidates"], res["reason"] = "ambiguous", cands, why
			} else {
				res["status"], res["reason"] = "not_found", why
			}
			return res
		}
		wid := b.IDs.Rex("window", wk)
		for _, it := range b.listTargets(w, "window", scope) {
			if it["window_id"] == wid {
				res["status"], res["target"] = "resolved", it
				return res
			}
		}
		res["status"], res["reason"] = "not_found", "window not found"
		return res
	}
	if slices.Contains(kinds, "session") {
		if sid := b.contextSessionID(w, ctxObj); sid != "" {
			for _, it := range b.listTargets(w, "session", nil) {
				if it["session_id"] == sid {
					res["status"], res["target"] = "resolved", it
					return res
				}
			}
		}
		switch len(w.Sessions) {
		case 0:
			res["status"], res["reason"] = "not_found", "no sessions are available"
		case 1:
			res["status"], res["target"] = "resolved", b.sessionItems(w.Sessions)[0]
		default:
			res["status"], res["candidates"], res["reason"] = "ambiguous", b.sessionItems(w.Sessions), "multiple sessions are available"
		}
		return res
	}
	res["status"] = "not_found"
	return res
}

func (b *Backend) resolveOne(w *World, kinds []string, scope, ctxObj backend.P, rawQ string) found {
	q := strings.TrimSpace(rawQ)
	if q == "" {
		return b.resolveEmpty(w, kinds, scope, ctxObj)
	}
	res := found{"query": rawQ}
	if fk, fid := canonicalFullID(q); fk != "" {
		if fk == "block" && slices.Contains(kinds, "session") && !slices.Contains(kinds, "block") {
			if addr, ok := b.IDs.Native(fid); ok && w.ByAddr[addr] != nil {
				sid := b.IDs.Rex("session", w.SessOf[addr])
				for _, it := range b.listTargets(w, "session", nil) {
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
		for _, it := range b.listTargets(w, fk, scope) {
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
		all = append(all, b.listTargets(w, k, scope)...)
	}
	matches := b.matchTargets(all, q)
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
