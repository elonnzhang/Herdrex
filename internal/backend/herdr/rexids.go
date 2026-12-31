package herdr

import (
	"context"
	"log"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Metadata tokens carrying the Rex ids a workspace or pane was created with.
// Herdr keeps them for the life of the workspace or pane, so a restarted
// bridge binds the same ids the programs' REX_SESSION and REX_BLOCK name. The
// session id lives on the workspace, so it outlives every pane and cannot
// travel with a pane moved to another workspace.
const (
	tokenSession = "rex_session"
	tokenBlock   = "rex_block"
)

// reportRetryDelays are the waits before the second and third attempts to
// report a metadata token, in case Herdr is briefly busy.
var reportRetryDelays = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond}

// reportSessionID records the Rex session id on workspace as a Herdr metadata
// token.
func (b *Backend) reportSessionID(ctx context.Context, workspaceID, sessionID string) {
	b.reportToken(ctx, "workspace.report_metadata", "workspace_id", workspaceID, tokenSession, sessionID)
}

// reportBlockID records the Rex block id on pane as a Herdr metadata token.
func (b *Backend) reportBlockID(ctx context.Context, paneID, blockID string) {
	b.reportToken(ctx, "pane.report_metadata", "pane_id", paneID, tokenBlock, blockID)
}

// reportToken reports one metadata token, retrying a few times on errors
// other than a missing object, and logs when it gives up. A failed report
// must not fail the create that already succeeded.
func (b *Backend) reportToken(ctx context.Context, method, idKey, id, token, value string) {
	if id == "" || value == "" {
		return
	}
	params := map[string]any{
		idKey: id, "source": tokenSource, "tokens": map[string]any{token: value},
	}
	for attempt := 0; ; attempt++ {
		err := b.call(ctx, method, params, nil)
		if err == nil {
			return
		}
		if re, ok := err.(*rex.Error); ok && re.Code == "not_found" {
			log.Printf("herdr: %s %s=%s: %v", method, idKey, id, err)
			return
		}
		if attempt >= len(reportRetryDelays) {
			log.Printf("herdr: %s %s=%s: %v", method, idKey, id, err)
			return
		}
		select {
		case <-ctx.Done():
			log.Printf("herdr: %s %s=%s: %v", method, idKey, id, err)
			return
		case <-time.After(reportRetryDelays[attempt]):
		}
	}
}

// bindRexIDs binds the Rex ids workspaces and panes report as metadata
// tokens, so a restarted bridge keeps the ids running programs were given.
// The caller registers every object's deterministic id first (registerIDs),
// so a token can never take another object's id, and holds refreshMu so only
// ordered snapshots bind ids.
func (b *Backend) bindRexIDs(s *jsonapi.Snapshot) {
	for _, w := range s.Workspaces {
		if id := w.Tokens[tokenSession]; id != "" {
			b.IDs.Bind("session", w.ID, id)
		}
	}
	for _, p := range s.Panes {
		if id := p.Tokens[tokenBlock]; id != "" {
			b.IDs.Bind("block", p.ID, id)
		}
	}
}

// pendingBinding is a Rex id bound for an object created since the last
// committed snapshot, kept until a snapshot requested after the bind shows
// whether the object survived. An object that vanishes before that snapshot
// never appears in a previous snapshot, so forgetClosed cannot unbind it.
type pendingBinding struct {
	kind, native, rexID string
	at                  time.Duration
}

// noteBinding remembers a binding until a later snapshot resolves it.
func (b *Backend) noteBinding(kind, native, rexID string) {
	if native == "" || rexID == "" {
		return
	}
	b.mu.Lock()
	b.pending[kind+"\x00"+native] = pendingBinding{kind: kind, native: native, rexID: rexID, at: b.since()}
	b.mu.Unlock()
}

// resolvePending unbinds objects bound before asked that a snapshot requested
// at asked no longer holds, and forgets the ones it does hold.
func (b *Backend) resolvePending(s *jsonapi.Snapshot, asked time.Duration) {
	b.mu.Lock()
	var due []pendingBinding
	for key, p := range b.pending {
		if p.at < asked {
			due = append(due, p)
			delete(b.pending, key)
		}
	}
	b.mu.Unlock()
	if len(due) == 0 {
		return
	}
	workspaces := make(map[string]bool, len(s.Workspaces))
	for _, w := range s.Workspaces {
		workspaces[w.ID] = true
	}
	panes := make(map[string]bool, len(s.Panes))
	for _, p := range s.Panes {
		panes[p.ID] = true
	}
	for _, p := range due {
		if (p.kind == "session" && workspaces[p.native]) || (p.kind == "block" && panes[p.native]) {
			continue
		}
		if !b.IDs.UnbindIf(p.kind, p.native, p.rexID) {
			continue
		}
		if p.kind == "block" {
			block := p.rexID
			b.mu.Lock()
			delete(b.themes, block)
			delete(b.sizes, block)
			delete(b.blockWS, block)
			delete(b.fgs, block)
			delete(b.ancestors, block)
			b.mu.Unlock()
			b.ForgetBlock(block)
		}
	}
}
