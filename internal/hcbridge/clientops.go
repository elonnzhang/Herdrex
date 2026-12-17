package hcbridge

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	defaultPerformTimeout = 10 * time.Second
	maxPerformTimeout     = 30 * time.Second
	maxPerformQueue       = 16
)

type performReply struct {
	hasResult bool
	result    any
	err       *rex.Error
}

type pendingPerform struct {
	targetID string
	ch       chan performReply
}

func (b *Bridge) configGeneration() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.configGen <= 0 {
		return 1
	}
	return b.configGen
}

func (b *Bridge) failPerformFor(clientID string) {
	b.performMu.Lock()
	var doomed []*pendingPerform
	for id, call := range b.performCalls {
		if call.targetID == clientID {
			delete(b.performCalls, id)
			doomed = append(doomed, call)
		}
	}
	delete(b.performQueues, clientID)
	b.performMu.Unlock()
	for _, call := range doomed {
		select {
		case call.ch <- performReply{err: rex.NewError(rex.CodeClientUnavailable, "target client disconnected", 409)}:
		default:
		}
	}
}

func (b *Bridge) findClient(id string) *rexsvr.Client {
	for _, o := range b.srv.Clients() {
		if o.ID == id {
			return o
		}
	}
	return nil
}

func parseNonNegIntArg(args P, key string) (int, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	f, ok := raw.(float64)
	if !ok || f != float64(int(f)) || f < 0 {
		return 0, true, rex.NewError(rex.CodeBadRequest, key+" must be a non-negative integer", 400)
	}
	return int(f), true, nil
}

func hSessionHelp(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || w.BySess[sk] == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return b.srv.Help(), nil
}

func hClientInspect(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	id := p.str("client_id")
	if id == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "client_id is required", 400)
	}
	target := b.findClient(id)
	if target == nil {
		return nil, rex.NewError(rex.CodeNotFound, "client not found: "+id, 404)
	}
	res := map[string]any{"client": target.Describe("")}
	if acts := target.Actions(); len(acts) > 0 {
		res["actions"] = acts
	}
	return res, nil
}

func hClientPerform(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	targetID := p.str("client_id")
	action := p.str("action")
	if targetID == "" || action == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "client_id and action are required", 400)
	}
	if len(action) > 256 {
		return nil, rex.NewError(rex.CodeBadRequest, "action must be at most 256 bytes", 400)
	}
	timeout := defaultPerformTimeout
	if ms, ok, err := parseNonNegIntArg(p, "timeout_ms"); err != nil {
		return nil, err
	} else if ok && ms > 0 {
		timeout = min(time.Duration(ms)*time.Millisecond, maxPerformTimeout)
	}
	var args map[string]any
	if raw, ok := p["args"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "args must be an object", 400)
		}
		args = m
	}
	target := b.findClient(targetID)
	if target == nil {
		return nil, rex.NewError(rex.CodeNotFound, "client not found: "+targetID, 404)
	}
	if target.HasDeclaredActions() {
		acts := target.Actions()
		found := false
		for _, a := range acts {
			if name, _ := a["name"].(string); name == action {
				found = true
				break
			}
		}
		if !found {
			return nil, rex.NewError(rex.CodeNotSupported, "client does not support action "+action, 400)
		}
	}

	// Cap concurrent queued perform calls per target client.
	b.performMu.Lock()
	if b.findClient(targetID) == nil {
		b.performMu.Unlock()
		return nil, rex.NewError(rex.CodeClientUnavailable, "target client disconnected", 409)
	}
	q := b.performQueues[targetID]
	if q == nil {
		q = make(chan struct{}, maxPerformQueue)
		b.performQueues[targetID] = q
	}
	select {
	case q <- struct{}{}:
	default:
		b.performMu.Unlock()
		return nil, rex.NewError(rex.CodeClientUnavailable, "target client perform queue is full", 409)
	}
	b.performMu.Unlock()
	defer func() { <-q }()

	callID := "call:" + uuid.NewString()
	ch := make(chan performReply, 1)
	b.performMu.Lock()
	liveTarget := b.findClient(targetID)
	if liveTarget == nil {
		b.performMu.Unlock()
		return nil, rex.NewError(rex.CodeClientUnavailable, "target client disconnected", 409)
	}
	target = liveTarget
	b.performCalls[callID] = &pendingPerform{targetID: targetID, ch: ch}
	b.performMu.Unlock()
	defer func() {
		b.performMu.Lock()
		delete(b.performCalls, callID)
		b.performMu.Unlock()
	}()

	origin := p.str("origin")
	if origin == "" {
		origin = "api"
	}
	reqPayload := map[string]any{
		"call_id":   callID,
		"action":    action,
		"origin":    origin,
		"requester": c.Describe(""),
	}
	if args != nil {
		reqPayload["args"] = args
	}
	if sid := p.str("session_id"); sid != "" {
		reqPayload["session_id"] = sid
	}
	if bid := p.str("block_id"); bid != "" {
		reqPayload["block_id"] = bid
	}
	target.SendEvent("client_perform_requested", reqPayload)

	emitOutcome := func(outcome string, errObj *rex.Error) {
		ev := map[string]any{
			"client_id": targetID,
			"action":    action,
			"requester": c.Describe(""),
			"outcome":   outcome,
		}
		if errObj != nil {
			ev["error"] = map[string]any{"code": errObj.Code, "message": errObj.Message}
		}
		b.srv.Emit("client_performed", ev)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case rep := <-ch:
		if rep.err != nil {
			outcome := "failed"
			if rep.err.Code == rex.CodeRefused {
				outcome = "refused"
			}
			emitOutcome(outcome, rep.err)
			return nil, rep.err
		}
		emitOutcome("performed", nil)
		out := map[string]any{"performed_by": targetID}
		if rep.hasResult && rep.result != nil {
			out["result"] = rep.result
		}
		return out, nil
	case <-timer.C:
		errObj := rex.NewError(rex.CodeTimeout, "client did not reply to action "+action+" in time", 504)
		emitOutcome("timeout", errObj)
		return nil, errObj
	case <-ctx.Done():
		errObj := rex.NewError(rex.CodeTimeout, ctx.Err().Error(), 504)
		emitOutcome("timeout", errObj)
		return nil, errObj
	}
}

func hClientReply(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	callID := p.str("call_id")
	if callID == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "call_id is required", 400)
	}
	resVal, hasRes := p["result"]
	rawErr, hasErr := p["error"]
	var errObj *rex.Error
	if hasErr && rawErr != nil {
		if hasRes && resVal != nil {
			return nil, rex.NewError(rex.CodeBadRequest, "set result or error, not both", 400)
		}
		em, ok := rawErr.(map[string]any)
		if !ok {
			return nil, rex.NewError(rex.CodeBadRequest, "error must be an object", 400)
		}
		code, _ := em["code"].(string)
		msg, _ := em["message"].(string)
		if code == "" || msg == "" {
			return nil, rex.NewError(rex.CodeBadRequest, "error requires code and message", 400)
		}
		if len(msg) > 4096 {
			msg = msg[:4093] + "..."
		}
		status := 400
		switch code {
		case rex.CodeRefused:
			status = 403
		case rex.CodeNotFound:
			status = 404
		case rex.CodeConflict, rex.CodeClientUnavailable:
			status = 409
		case rex.CodeTimeout:
			status = 504
		case rex.CodeInternal:
			status = 500
		}
		errObj = rex.NewError(code, msg, status)
	}
	b.performMu.Lock()
	call := b.performCalls[callID]
	if call != nil && call.targetID != c.ID {
		b.performMu.Unlock()
		return nil, rex.NewError(rex.CodeRefused, "client.reply must come from the target client", 403)
	}
	if call != nil {
		delete(b.performCalls, callID)
	}
	b.performMu.Unlock()
	if call == nil {
		return nil, rex.NewError(rex.CodeNotFound, "unknown or expired call_id "+callID, 404)
	}
	select {
	case call.ch <- performReply{hasResult: hasRes, result: resVal, err: errObj}:
	default:
	}
	return map[string]any{}, nil
}

func hClientAction(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	action := p.str("action")
	if action == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "action is required", 400)
	}
	if p.str("origin") == "script" {
		return nil, rex.NewError(rex.CodeBadRequest, `origin "script" is reserved`, 400)
	}
	if p.str("server") != "" {
		return nil, rex.NewError(rex.CodeNotSupported, "cross-server Lua actions are not supported by Herdrex", 400)
	}
	if strings.HasPrefix(action, rex.TerminalCreator+".") {
		sid := p.str("session_id")
		if sid == "" {
			return nil, rex.NewError(rex.CodeBadRequest, "session_id is required for a block action", 400)
		}
		if _, err := b.hcID(sid, "session"); err != nil {
			return nil, err
		}
		blockID := p.str("block_id")
		if blockID == "" {
			blk, _, err := b.blockOrFocused(ctx, P{"session_id": sid})
			if err != nil {
				return nil, err
			}
			blockID = b.IDs.Rex("block", blk.Addr)
		}
		method := strings.TrimPrefix(action, rex.TerminalCreator+".")
		var args map[string]any
		if raw, ok := p["args"]; ok && raw != nil {
			m, ok := raw.(map[string]any)
			if !ok {
				return nil, rex.NewError(rex.CodeBadRequest, "args must be an object", 400)
			}
			args = m
		}
		if (method == "clear" || method == "reset") && len(args) > 0 {
			return nil, rex.NewError(rex.CodeBadRequest, "block action "+action+" takes no arguments", 400)
		}
		res, err := hBlockMethod(ctx, b, c, P{
			"session_id": sid,
			"block_id":   blockID,
			"method":     method,
			"args":       args,
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"client_actions": []any{}}
		if res != nil {
			out["result"] = res
		}
		return out, nil
	}
	return nil, rex.NewError(rex.CodeNotFound, "unknown action "+action, 404)
}

func hClientSetScript(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	raw, ok := p["scripts"]
	if !ok {
		return nil, rex.NewError(rex.CodeBadRequest, "scripts is required", 400)
	}
	scripts, ok := raw.([]any)
	if !ok {
		return nil, rex.NewError(rex.CodeBadRequest, "scripts must be an array", 400)
	}
	if len(scripts) == 0 {
		return map[string]any{"bindings": []any{}, "diagnostics": []any{}}, nil
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdrex does not run client Lua scripts", 400)
}

func hConfigReload(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	b.mu.Lock()
	b.configGen++
	gen := b.configGen
	b.mu.Unlock()
	b.srv.Emit("keymap_changed", map[string]any{"generation": gen, "hash": ""})
	return map[string]any{"generation": gen, "diagnostics": []any{}}, nil
}

// Explicit error handlers for methods restricted by herdr-core or standalone
// Rex server features not applicable to Herdrex.

func hNewBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return nil, err
	}
	if w == nil || w.BySess[sk] == nil {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	flavor := p.str("flavor")
	if flavor == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "flavor is required", 400)
	}
	if flavor == rex.ShellFlavor || strings.HasPrefix(flavor, "com.superlogical.") {
		return nil, rex.NewError(rex.CodeNotSupported, "herdr-core cannot create detached blocks outside a window", 400)
	}
	return nil, rex.NewError(rex.CodeNotFound, "no creator provides flavor "+flavor, 404)
}

func hDetachBlock(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	if _, err := b.hcID(sid, "session"); err != nil {
		return nil, err
	}
	bid := p.str("block_id")
	if bid == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "block_id is required", 400)
	}
	if _, err := b.verifyBlockInSession(ctx, sid, bid); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "herdr-core cannot detach a block from its window", 400)
}

func hHostsPut(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.obj("host") == nil {
		return nil, rex.NewError(rex.CodeBadRequest, "host is required", 400)
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdrex does not manage remote hosts", 400)
}

func hHostsRemove(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if p.str("id") == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "id is required", 400)
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdrex does not manage remote hosts", 400)
}

func hServerStop(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
	if ifIdle, _ := p["if_idle"].(bool); ifIdle {
		b.mu.Lock()
		sessions := len(b.sigs)
		b.mu.Unlock()
		if sessions > 0 || len(b.srv.Clients()) > 1 {
			return nil, rex.NewError(rex.CodeConflict, "server is in use", 409)
		}
	}
	return nil, rex.NewError(rex.CodeNotSupported, "stop herdrex locally with 'herdrex stop'", 400)
}

func notSupported(msg string) handler {
	return func(ctx context.Context, b *Bridge, c *rexsvr.Client, p P) (any, error) {
		return nil, rex.NewError(rex.CodeNotSupported, msg, 400)
	}
}
