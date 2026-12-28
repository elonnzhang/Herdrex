package common

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

const (
	defaultPerformTimeout = 10 * time.Second
	maxPerformTimeout     = 30 * time.Second
	maxPerformQueue       = 16
)

type performReply struct {
	result json.RawMessage
	err    *rex.Error
}

type pendingPerform struct {
	targetID string
	ch       chan performReply
}

func (c *Common) findClient(id string) *server.Client {
	for _, o := range c.Srv.Clients() {
		if o.ID == id {
			return o
		}
	}
	return nil
}

// failPerformFor ends the client.perform calls waiting on a client that
// disconnected.
func (c *Common) failPerformFor(clientID string) {
	c.mu.Lock()
	var doomed []*pendingPerform
	for id, call := range c.performCalls {
		if call.targetID == clientID {
			delete(c.performCalls, id)
			doomed = append(doomed, call)
		}
	}
	delete(c.performQueues, clientID)
	c.mu.Unlock()
	for _, call := range doomed {
		select {
		case call.ch <- performReply{err: rex.NewError(rex.CodeClientUnavailable, "target client disconnected", 409)}:
		default:
		}
	}
}

func (c *Common) ClientInspect(_ context.Context, caller *server.Client, p *api.ClientInspectParams) (*api.ClientInspectResult, error) {
	if p.ClientID == "" {
		return nil, badRequest("client_id is required")
	}
	target := c.findClient(p.ClientID)
	if target == nil {
		return nil, rex.NewError(rex.CodeNotFound, "client not found: "+p.ClientID, 404)
	}
	res := &api.ClientInspectResult{}
	if err := convert(target.Describe(""), &res.Client); err != nil {
		return nil, err
	}
	if acts := target.Actions(); len(acts) > 0 {
		if caller != nil && caller.Revision() < KeysRevision {
			for _, a := range acts {
				delete(a, "keys")
			}
		}
		if err := convert(acts, &res.Actions); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (c *Common) ClientPerform(ctx context.Context, caller *server.Client, p *api.ClientPerformParams) (*api.ClientPerformResult, error) {
	targetID, action := p.ClientID, p.Action
	if targetID == "" || action == "" {
		return nil, badRequest("client_id and action are required")
	}
	if len(action) > 256 {
		return nil, badRequest("action must be at most 256 bytes")
	}
	timeout := defaultPerformTimeout
	if p.TimeoutMs != nil {
		if *p.TimeoutMs < 0 {
			return nil, badRequest("timeout_ms must be a non-negative integer")
		}
		if *p.TimeoutMs > 0 {
			timeout = min(time.Duration(*p.TimeoutMs)*time.Millisecond, maxPerformTimeout)
		}
	}
	if len(p.Args) > 0 && string(p.Args) != "null" && !isObject(p.Args) {
		return nil, badRequest("args must be an object")
	}
	target := c.findClient(targetID)
	if target == nil {
		return nil, rex.NewError(rex.CodeNotFound, "client not found: "+targetID, 404)
	}
	if target.HasDeclaredActions() && !slices.ContainsFunc(target.Actions(), func(a map[string]any) bool {
		name, _ := a["name"].(string)
		return name == action
	}) {
		return nil, unsupported("client does not support action " + action)
	}

	unavailable := rex.NewError(rex.CodeClientUnavailable, "target client disconnected", 409)
	c.mu.Lock()
	if c.findClient(targetID) == nil {
		c.mu.Unlock()
		return nil, unavailable
	}
	q := c.performQueues[targetID]
	if q == nil {
		q = make(chan struct{}, maxPerformQueue)
		c.performQueues[targetID] = q
	}
	select {
	case q <- struct{}{}:
	default:
		c.mu.Unlock()
		return nil, rex.NewError(rex.CodeClientUnavailable, "target client perform queue is full", 409)
	}
	c.mu.Unlock()
	defer func() { <-q }()

	callID := "call:" + uuid.NewString()
	ch := make(chan performReply, 1)
	c.mu.Lock()
	if target = c.findClient(targetID); target == nil {
		c.mu.Unlock()
		return nil, unavailable
	}
	c.performCalls[callID] = &pendingPerform{targetID: targetID, ch: ch}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.performCalls, callID)
		c.mu.Unlock()
	}()

	origin := "api"
	if p.Origin != nil && *p.Origin != "" {
		origin = *p.Origin
	}
	req := map[string]any{
		"call_id":   callID,
		"action":    action,
		"origin":    origin,
		"requester": caller.Describe(""),
	}
	if len(p.Args) > 0 && string(p.Args) != "null" {
		req["args"] = p.Args
	}
	if p.SessionID != nil && *p.SessionID != "" {
		req["session_id"] = *p.SessionID
	}
	if p.BlockID != nil && *p.BlockID != "" {
		req["block_id"] = *p.BlockID
	}
	target.SendEvent("client_perform_requested", req)

	outcome := func(outcome string, e *rex.Error) {
		ev := map[string]any{
			"client_id": targetID,
			"action":    action,
			"requester": caller.Describe(""),
			"outcome":   outcome,
		}
		if e != nil {
			ev["error"] = map[string]any{"code": e.Code, "message": e.Message}
		}
		c.Srv.Emit("client_performed", "", ev)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case rep := <-ch:
		if rep.err != nil {
			if rep.err.Code == rex.CodeRefused {
				outcome("refused", rep.err)
			} else {
				outcome("failed", rep.err)
			}
			return nil, rep.err
		}
		outcome("performed", nil)
		res := &api.ClientPerformResult{PerformedBy: targetID}
		if string(rep.result) != "null" {
			res.Result = rep.result
		}
		return res, nil
	case <-timer.C:
		e := rex.NewError(rex.CodeTimeout, "client did not reply to action "+action+" in time", 504)
		outcome("timeout", e)
		return nil, e
	case <-ctx.Done():
		e := rex.NewError(rex.CodeTimeout, ctx.Err().Error(), 504)
		outcome("timeout", e)
		return nil, e
	}
}

func (c *Common) ClientReply(_ context.Context, caller *server.Client, p *api.ClientReplyParams) error {
	if p.CallID == "" {
		return badRequest("call_id is required")
	}
	var e *rex.Error
	if p.Error != nil {
		if len(p.Result) > 0 && string(p.Result) != "null" {
			return badRequest("set result or error, not both")
		}
		code, msg := p.Error.Code, p.Error.Message
		if code == "" || msg == "" {
			return badRequest("error requires code and message")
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
		e = rex.NewError(code, msg, status)
	}
	c.mu.Lock()
	call := c.performCalls[p.CallID]
	if call != nil && call.targetID != caller.ID {
		c.mu.Unlock()
		return rex.NewError(rex.CodeRefused, "client.reply must come from the target client", 403)
	}
	delete(c.performCalls, p.CallID)
	c.mu.Unlock()
	if call == nil {
		return rex.NewError(rex.CodeNotFound, "unknown or expired call_id "+p.CallID, 404)
	}
	select {
	case call.ch <- performReply{result: p.Result, err: e}:
	default:
	}
	return nil
}

// ClientKeymap stores the actions a client declares, for client.inspect and
// client.perform, and lists the block actions (including default keys) unless
// the client asks for none. Herdrex has no Lua config, so there are no
// bindings.
func (c *Common) ClientKeymap(ctx context.Context, caller *server.Client, p *api.ClientKeymapParams) (*api.ClientKeymapResult, error) {
	declared := map[string]bool{}
	if p.Actions != nil {
		acts := make([]map[string]any, 0, len(p.Actions))
		for _, a := range p.Actions {
			if a.Name == "" {
				return nil, badRequest("action name is required")
			}
			declared[a.Name] = true
			var m map[string]any
			if err := convert(a, &m); err != nil {
				return nil, err
			}
			acts = append(acts, m)
		}
		caller.SetActions(acts)
	}
	c.mu.Lock()
	gen := c.configGen
	c.mu.Unlock()
	res := &api.ClientKeymapResult{
		Bindings:    []api.Binding{},
		Diagnostics: []api.Diagnostic{},
		Config:      api.Config{Generation: gen, InstanceID: c.instanceID()},
	}
	if p.ServerActions == nil || (*p.ServerActions != "configured" && *p.ServerActions != "none") {
		creators := []api.Creator{TerminalCreator(c.HostID)}
		if c.Self != nil {
			if cl, err := c.Self.BlockCreatorList(ctx, caller); err == nil && len(cl.Creators) > 0 {
				creators = cl.Creators
			}
		}
		rev := rex.APIRevision
		if caller != nil {
			rev = caller.Revision()
		}
		res.Actions = blockActions(CreatorsForRevision(creators, rev), declared)
	}
	return res, nil
}

func (c *Common) instanceID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.instance == "" {
		c.instance = uuid.NewString()
	}
	return c.instance
}

// InstanceID names this run of the server, as server.status and
// client.keymap report it.
func (c *Common) InstanceID() string { return c.instanceID() }

// ConfigGeneration counts server.config_reload calls, as server.status and
// client.keymap report it.
func (c *Common) ConfigGeneration() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.configGen
}

var parsedCreator = sync.OnceValue(func() api.Creator {
	var c api.Creator
	if err := json.Unmarshal(api.TerminalCreatorJSON, &c); err != nil {
		panic(err)
	}
	// The shell takes drops, as Rex 1.1.0-preview.4's does.
	for i := range c.Flavors {
		if c.Flavors[i].Flavor == rex.ShellFlavor {
			c.Flavors[i].Ui = []string{"terminal"}
			c.Flavors[i].Drop = []string{"file", "directory", "text/plain"}
		}
	}
	return c
})

// TerminalCreator is the block_creator.list entry for the terminal blocks
// of the Rex host hostID: the real server's, cut down to the methods and
// events Herdrex serves.
// Every result shares one parsed API, which callers must not change.
func TerminalCreator(hostID string) api.Creator {
	c := parsedCreator()
	if hostID != "" {
		c.HostID = &hostID
	}
	return c
}

var parsedViewer = sync.OnceValues(func() (api.Creator, api.API) {
	var c api.Creator
	var a api.API
	if err := json.Unmarshal(api.ViewerCreatorJSON, &c); err != nil {
		panic(err)
	}
	if err := json.Unmarshal(api.ViewerBlockAPIJSON, &a); err != nil {
		panic(err)
	}
	return c, a
})

// ViewerCreator is the block_creator.list entry for the viewer blocks of
// the Rex host hostID, as Rex 1.1.0-preview.2 gave its own.
// Every result shares one parsed API, which callers must not change.
func ViewerCreator(hostID string) api.Creator {
	c, _ := parsedViewer()
	if hostID != "" {
		c.HostID = &hostID
	}
	return c
}

// ViewerBlockAPI is the api session.describe_block gives for a viewer
// block: the viewer's own methods and the terminal methods it shares.
// It is shared, and callers must not change it.
func ViewerBlockAPI() api.API {
	_, a := parsedViewer()
	return a
}

// BlockCreatorList lists the terminal creator, the only one Herdrex has.
func (c *Common) BlockCreatorList(_ context.Context, cl *server.Client) (*api.BlockCreatorListResult, error) {
	rev := rex.APIRevision
	if cl != nil {
		rev = cl.Revision()
	}
	return &api.BlockCreatorListResult{Creators: CreatorsForRevision([]api.Creator{TerminalCreator(c.HostID)}, rev)}, nil
}

// blockActions lists the block methods of creators as server actions with
// their default keys, leaving out those the client declared itself.
func blockActions(creators []api.Creator, skip map[string]bool) []api.ClientInspectResultAction {
	opt := api.Optional
	kind := "block"
	sorted := slices.Clone(creators)
	slices.SortFunc(sorted, func(a, b api.Creator) int { return strings.Compare(a.Name, b.Name) })
	var out []api.ClientInspectResultAction
	for _, cr := range sorted {
		keysByAction := map[string][]api.ClientInspectResultActionKey{}
		for _, k := range cr.API.Keys {
			keysByAction[k.Action] = append(keysByAction[k.Action], api.ClientInspectResultActionKey{
				Key:   k.Key,
				Args:  k.Args,
				Title: opt(k.Title),
			})
		}
		for _, name := range slices.Sorted(maps.Keys(cr.API.Methods)) {
			full := cr.Name + "." + name
			if skip[full] {
				continue
			}
			m := cr.API.Methods[name]
			a := api.ClientInspectResultAction{
				Name:        full,
				Kind:        &kind,
				Description: m.Description,
				Keys:        keysByAction[name],
			}
			if m.Action != nil && api.Val(m.Action.Category) != "" {
				a.Title = opt(m.Action.Title)
				a.Category = m.Action.Category
				a.Keywords = m.Action.Keywords
				if m.Action.Description != nil && *m.Action.Description != "" {
					a.Description = m.Action.Description
				}
			} else if len(m.Actions) > 0 {
				x := m.Actions[0]
				a.Title, a.Category, a.Keywords = opt(x.Title), x.Category, x.Keywords
				if x.Description != nil && *x.Description != "" {
					a.Description = x.Description
				}
			} else if len(m.InputSchema) > 0 {
				a.Args = m.InputSchema
			}
			out = append(out, a)
		}
	}
	return out
}

// actionCreator splits a block action's creator from its method name.
func actionCreator(action string) (creator, method string, ok bool) {
	for _, c := range []string{rex.TerminalCreator, rex.ViewerCreator} {
		if m, ok := strings.CutPrefix(action, c+"."); ok && m != "" {
			return c, m, true
		}
	}
	return "", "", false
}

// ClientAction runs a block action on the given block, or on the focused
// block of the session: one of the terminal's, or of the viewer's on a
// viewer block. Herdrex runs no Lua, so there are no other server actions.
func (c *Common) ClientAction(ctx context.Context, caller *server.Client, p *api.ClientActionParams) (*api.ClientActionResult, error) {
	if p.Action == "" {
		return nil, badRequest("action is required")
	}
	if p.Origin != nil && *p.Origin == "script" {
		return nil, badRequest(`origin "script" is reserved`)
	}
	if p.Server != nil && *p.Server != "" {
		return nil, unsupported("cross-server Lua actions are not supported by Herdrex")
	}
	creator, method, ok := actionCreator(p.Action)
	if !ok {
		return nil, rex.NewError(rex.CodeNotFound, "unknown action "+p.Action, 404)
	}
	if p.SessionID == nil || *p.SessionID == "" {
		return nil, badRequest("session_id is required for a block action")
	}
	t := api.BlockTarget{SessionID: *p.SessionID}
	if p.BlockID != nil {
		t.BlockID = *p.BlockID
	}
	if t.BlockID == "" {
		at, err := c.focusIn(ctx, caller, t.SessionID)
		if err != nil {
			return nil, err
		}
		if at.BlockID == "" {
			return nil, rex.NewError(rex.CodeNotFound, "session has no focused block", 404)
		}
		t.BlockID = at.BlockID
	}
	// The block's creator must be the action's creator: a terminal action
	// does not run on a viewer and a viewer action does not run on a
	// terminal.
	blockCreator := rex.TerminalCreator
	if c.Self != nil {
		if bc, ok := c.Self.(server.BlockCreators); ok {
			got, err := bc.BlockCreator(ctx, caller, t)
			if err != nil {
				return nil, err
			}
			blockCreator = got
		}
	}
	if blockCreator != creator {
		return nil, rex.NewError(rex.CodeNotFound, "unknown action "+p.Action, 404)
	}
	args := p.Args
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if (method == "clear" || method == "reset") && string(args) != "{}" {
		var m map[string]any
		if json.Unmarshal(args, &m) == nil && len(m) > 0 {
			return nil, badRequest("block action " + p.Action + " takes no arguments")
		}
	}
	r, err := server.DispatchBlockMethod(ctx, c.Self, caller, t, method, args)
	if err != nil {
		if rex.IsErrorCode(err, rex.CodeMethodNotFound) {
			return nil, rex.NewError(rex.CodeNotFound, "unknown action "+p.Action, 404)
		}
		return nil, err
	}
	res := &api.ClientActionResult{ClientActions: []api.ClientAction{}}
	if r != nil {
		if res.Result, err = json.Marshal(r); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func isObject(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal(raw, &m) == nil && m != nil
}
