package herdr

import (
	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
)

// Fine-grained session events, worked out by comparing two snapshots of one
// workspace. The order follows the real Rex server: block_created, then the
// window and label events and block_closed, then session_view_changed. Blocks
// of a closed window are the exception: their block_closed comes after
// session_view_changed, unless their program exited,
// which closes the block first and then its window. A new block is followed
// by its first process_changed and, when a client created it, by
// block_owner_changed, as on the real server.

type sessionDiff struct {
	pre, post []backend.SessionEventPayload // events before and after session_view_changed
}

func (b *Backend) closedEvent(p jsonapi.Pane, reason string) backend.BlockClosed {
	return backend.BlockClosed{
		BlockID:     b.IDs.Rex("block", p.ID),
		CreatorName: rex.TerminalCreator,
		Flavor:      rex.ShellFlavor,
		Reason:      reason,
	}
}

func (b *Backend) diff(old, cur *jsonapi.Snapshot, wid string) sessionDiff {
	var d sessionDiff
	if old == nil || cur == nil {
		return d
	}
	oldPanes, curPanes := panesIn(old, wid), panesIn(cur, wid)
	for _, p := range cur.Panes {
		if p.WorkspaceID != wid {
			continue
		}
		if _, ok := oldPanes[p.ID]; !ok {
			d.pre = append(d.pre, b.created(p)...)
		}
	}
	oldTabs, curTabs := tabsIn(old, wid), tabsIn(cur, wid)
	for _, t := range cur.Tabs {
		if t.WorkspaceID != wid {
			continue
		}
		w := b.IDs.Rex("window", t.ID)
		if o, ok := oldTabs[t.ID]; !ok {
			d.pre = append(d.pre, backend.WindowCreated{WindowID: w, Label: t.Label})
		} else if o.Label != t.Label {
			d.pre = append(d.pre, backend.WindowLabelChanged{WindowID: w, Label: t.Label})
		}
	}
	for id := range oldTabs {
		if _, ok := curTabs[id]; !ok {
			d.pre = append(d.pre, backend.WindowClosed{WindowID: b.IDs.Rex("window", id)})
		}
	}
	ow, cw := workspace(old, wid), workspace(cur, wid)
	if ow != nil && cw != nil {
		if ow.ActiveTabID != cw.ActiveTabID && cw.ActiveTabID != "" {
			d.pre = append(d.pre, backend.ActiveWindowChanged{WindowID: b.IDs.Rex("window", cw.ActiveTabID)})
		}
		if ow.Label != cw.Label {
			d.pre = append(d.pre, backend.SessionLabelChanged{Label: cw.Label})
		}
	}
	var exited []backend.SessionEventPayload
	for _, p := range old.Panes {
		if p.WorkspaceID != wid {
			continue
		}
		if _, ok := curPanes[p.ID]; ok {
			continue
		}
		if b.takeExited(p.ID) { // the program ended: its block closes before its window
			exited = append(exited, b.closedEvent(p, "exit"))
		} else if _, open := curTabs[p.TabID]; open {
			d.pre = append(d.pre, b.closedEvent(p, "request"))
		} else {
			d.post = append(d.post, b.closedEvent(p, "request"))
		}
	}
	d.pre = append(exited, d.pre...)
	return d
}

// created is the events for a new pane: block_created, process_changed with
// generation 1 and no foreground yet. Common reports the creator's ownership
// once the call that created it has settled.
func (b *Backend) created(p jsonapi.Pane) []backend.SessionEventPayload {
	block := b.IDs.Rex("block", p.ID)
	out := []backend.SessionEventPayload{backend.BlockCreated{
		BlockID:     block,
		CreatorName: rex.TerminalCreator,
		Flavor:      rex.ShellFlavor,
		Label:       paneLabel(p),
	}}
	b.mu.Lock()
	gen := b.procs[block].gen
	if gen == 0 {
		gen = 1
		b.procs[block] = proc{gen: gen}
	}
	b.mu.Unlock()
	if gen == 1 {
		out = append(out, backend.BlockEventOf(block, backend.ProcessChanged{Generation: 1}))
	}
	return out
}

// panesIn maps each pane of the workspace to its tab.
func panesIn(s *jsonapi.Snapshot, wid string) map[string]string {
	out := map[string]string{}
	for _, p := range s.Panes {
		if p.WorkspaceID == wid {
			out[p.ID] = p.TabID
		}
	}
	return out
}

func tabsIn(s *jsonapi.Snapshot, wid string) map[string]jsonapi.Tab {
	out := map[string]jsonapi.Tab{}
	for _, t := range s.Tabs {
		if t.WorkspaceID == wid {
			out[t.ID] = t
		}
	}
	return out
}

func workspace(s *jsonapi.Snapshot, wid string) *jsonapi.Workspace {
	for i := range s.Workspaces {
		if s.Workspaces[i].ID == wid {
			return &s.Workspaces[i]
		}
	}
	return nil
}

// sessionEvent sends one session event to clients attached to the session,
// or for a block_event to those that want block events.
func (b *Backend) sessionEvent(wid string, e backend.SessionEventPayload) {
	backend.SendSessionEvent(b.Srv, b.IDs.Rex("session", wid), e)
}
