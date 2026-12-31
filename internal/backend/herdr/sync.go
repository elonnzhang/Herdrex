package herdr

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
)

// What Refresh reads and sends besides the Tracker's events: each pane's
// foreground process, which the snapshot lacks, its agent status, and the
// terminal events Herdr forwards.

// registerIDs gives every object in the snapshot its deterministic Rex id,
// so ids in events resolve back to Herdr and a metadata token can never take
// another object's id, and records each block's workspace. Binding the ids
// objects report in their metadata tokens is a separate step (bindRexIDs)
// that only ordered refreshes take.
func (b *Backend) registerIDs(s *jsonapi.Snapshot) {
	for _, w := range s.Workspaces {
		b.IDs.Rex("session", w.ID)
	}
	for _, t := range s.Tabs {
		b.IDs.Rex("window", t.ID)
	}
	for _, p := range s.Panes {
		b.IDs.Rex("block", p.ID)
	}
	b.mu.Lock()
	for _, p := range s.Panes {
		b.blockWS[b.IDs.Rex("block", p.ID)] = p.WorkspaceID
	}
	b.mu.Unlock()
}

// readForegrounds reads, for each pane of cur whose title or directory
// changed since old, its foreground process, which the refresh then
// reports. Herdr's snapshot has no process.
func (b *Backend) readForegrounds(ctx context.Context, old *snapshotIndex, cur *jsonapi.Snapshot) {
	if old == nil {
		return
	}
	for _, p := range cur.Panes {
		// A viewer shows its file as its title; it has no foreground process
		// for Rex to follow.
		if b.viewerSocket(p) != "" {
			continue
		}
		if o := old.byPane[p.ID]; o != nil && (o.TerminalTitle != p.TerminalTitle || pwdOf(*o) != pwdOf(p)) {
			b.readForeground(ctx, p.ID)
		}
	}
}

// sendStatusChanges sends what the agent status of each pane in both
// snapshots changed to: its program_status, and a desktop notification when
// the agent comes to need attention. The Tracker leaves status out, since
// tmux hears each report as it comes. Herdr does not say which process set
// a status, so its owner is the pane's foreground process.
func (b *Backend) sendStatusChanges(old *snapshotIndex, cur *jsonapi.Snapshot) {
	for _, p := range cur.Panes {
		// A viewer reports no agent: its program is not one, and it has no
		// status or notification for Rex to pass on.
		if b.viewerSocket(p) != "" {
			continue
		}
		o := old.byPane[p.ID]
		if o == nil || o.AgentStatus == p.AgentStatus {
			continue
		}
		sid, block := b.IDs.Rex("session", p.WorkspaceID), b.IDs.Rex("block", p.ID)
		if rec := b.statusRecord(p); rec != nil {
			backend.SendBlockEvent(b.Srv, sid, block, backend.ProgramStatusChanged{ID: "", Record: *rec, Reason: "report"})
		} else if detected(o.AgentStatus) {
			backend.SendBlockEvent(b.Srv, sid, block, backend.ProgramStatusRemoved{IDs: []string{""}, Reason: "foreground"})
		}
		if what := backend.StatusAttention(p.AgentStatus); b.Notify && what != "" {
			backend.SendBlockEvent(b.Srv, sid, block, backend.DesktopNotification{Title: agentName(p) + " " + what, Body: paneContext(cur, p)})
		}
	}
}

func pwdOf(p jsonapi.Pane) string {
	if p.ForegroundCWD != "" {
		return p.ForegroundCWD
	}
	return p.CWD
}

var hostname, _ = os.Hostname()

// pwdURL writes a directory the way OSC 7 reports it and Rex passes it on:
// file://<host><path>.
func (b *Backend) pwdURL(dir string) string {
	return (&url.URL{Scheme: "file", Host: cmp.Or(b.Hostname, hostname), Path: dir}).String()
}

// status is a pane's agent status and when the bridge first saw it.
type status struct {
	state string
	at    time.Time
}

// detected reports whether Herdr detected an agent; "unknown" means none.
func detected(state string) bool {
	switch state {
	case "idle", "working", "blocked", "done":
		return true
	}
	return false
}

// statusRecord is the program_status root record for Herdr's agent status,
// or nil when Herdr detected no agent. Herdr gives no time for a status, so
// updated_at is when the bridge first saw it, the same in every event and
// program_status result: the Rex schema requires it, and Rex.app keys what
// it has shown and notified on it.
func (b *Backend) statusRecord(p jsonapi.Pane) *backend.TerminalProgramStatusResultRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !detected(p.AgentStatus) {
		delete(b.statuses, p.ID)
		return nil
	}
	s, ok := b.statuses[p.ID]
	if !ok || s.state != p.AgentStatus {
		s = status{state: p.AgentStatus, at: time.Now()}
		b.statuses[p.ID] = s
	}
	rec := &backend.TerminalProgramStatusResultRecord{State: s.state, UpdatedAt: s.at.Local().Format(time.RFC3339Nano)}
	if app := agentApps[p.Agent]; app != "" {
		rec.App, rec.EffectiveApp = &app, &app
	}
	if fg := b.fgs[b.IDs.Rex("block", p.ID)]; fg != nil && fg.PID > 0 {
		rec.Owner = &backend.TerminalProgramStatusResultRecordOwner{PID: fg.PID, Name: fg.Name}
	}
	return rec
}

// agentApps maps Herdr's agent ids (src/detect/manifests in Herdr 0.9.5) to
// the app the agent reports itself as with OSC 7501, which Rex shows. Only
// agents whose report is known are here; the others get no app.
var agentApps = map[string]string{
	"claude": "claude-code",
	"pi":     "pi",
}

func agentName(p jsonapi.Pane) string {
	for _, n := range []string{p.DisplayAgent, p.Agent} {
		if n != "" {
			return n
		}
	}
	return "agent"
}

// paneContext says where a pane is, as Herdr's toasts do: the workspace, and
// the tab when the workspace has more than one.
func paneContext(s *jsonapi.Snapshot, p jsonapi.Pane) string {
	var ws, tab string
	tabs := 0
	for _, w := range s.Workspaces {
		if w.ID == p.WorkspaceID {
			ws = w.Label
		}
	}
	for _, t := range s.Tabs {
		if t.WorkspaceID == p.WorkspaceID {
			tabs++
			if t.ID == p.TabID {
				tab = t.Label
			}
		}
	}
	if tabs > 1 && tab != "" {
		return ws + " · " + tab
	}
	return ws
}

// readForeground reads the pane's foreground process into fgs, and its
// ancestors into ancestors, and returns both, with the pid of the pane's
// shell, or false when Herdr did not say.
func (b *Backend) readForeground(ctx context.Context, pane string) (*backend.Child, []backend.Process, int, bool) {
	res, shell, err := processInfo(ctx, b, pane)
	if err != nil {
		return nil, nil, 0, false
	}
	block := b.IDs.Rex("block", pane)
	b.mu.Lock()
	b.reusable = nil
	b.fgs[block], b.ancestors[block] = res.Foreground, res.Ancestors
	b.mu.Unlock()
	return res.Foreground, res.Ancestors, shell, true
}

// processChanged reads the pane's foreground process and sends
// process_changed when it is not the one last reported for the block. It
// returns the pid of the pane's shell, or 0 when Herdr did not say.
func (b *Backend) processChanged(ctx context.Context, sid, block, pane string) int {
	fg, ancestors, shell, ok := b.readForeground(ctx, pane)
	if ok {
		b.track.ProcessChanged(sid, block, fg, ancestors).Send(b.Srv)
	}
	return shell
}

// BlockSessionID returns the session of a block in the last snapshot.
func (b *Backend) BlockSessionID(blockID string) string {
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return ""
	}
	sid, _ := b.paneSession(pane)
	return sid
}

// paneSession is the Rex session of a Herdr pane, from the last snapshot.
func (b *Backend) paneSession(pane string) (string, bool) {
	if s := b.indexed(); s != nil {
		if p := s.byPane[pane]; p != nil {
			return b.IDs.Rex("session", p.WorkspaceID), true
		}
	}
	return "", false
}

// paneBell sends bell for a BEL that Herdr forwarded from the pane.
func (b *Backend) paneBell(pane string) {
	if sid, ok := b.paneSession(pane); ok {
		backend.SendBlockEvent(b.Srv, sid, b.IDs.Rex("block", pane), backend.Bell{})
	}
}

// maxClipboardText is the largest text clipboard_written carries; larger
// copies report only their size, as the Rex schema allows.
const maxClipboardText = 64 << 10

// paneClipboard hands an OSC 52 copy to Common, which keeps it for
// clipboard_read and sends clipboard_written. Herdr passes the data
// base64-encoded, as the sequence carries it.
func (b *Backend) paneClipboard(pane, data string) {
	if sid, ok := b.paneSession(pane); ok {
		b.ClipboardWritten(sid, b.IDs.Rex("block", pane), data)
	}
}

// theme is the last set_theme of a block, or nil.
func (b *Backend) theme(block string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.themes[block]
}

// paneExited sends child_exited when Herdr reports that a pane's program
// ended, and marks the pane so its block_closed comes first, as on the real
// server. Herdr reports no exit status, so the code is 0.
func (b *Backend) paneExited(data json.RawMessage) {
	var d struct {
		PaneID string `json:"pane_id"`
	}
	if json.Unmarshal(data, &d) != nil || d.PaneID == "" {
		return
	}
	sid, ok := b.paneSession(d.PaneID)
	if !ok {
		return
	}
	b.mu.Lock()
	b.exited[d.PaneID] = true
	b.mu.Unlock()
	backend.SendBlockEvent(b.Srv, sid, b.IDs.Rex("block", d.PaneID), backend.ChildExited{ExitCode: 0})
}
