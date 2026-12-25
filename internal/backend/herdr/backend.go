// Package herdr serves a Herdr server as a Rex host. Backend embeds
// backend.Common and overrides what Herdr can answer.
package herdr

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
)

// Backend serves the Herdr at a socket. Register it with backend.Register
// before calling Refresh, Watch, WatchStatus or Poll.
type Backend struct {
	backend.Common
	// Viewers serves viewer blocks: Herdr panes whose shell became herdrex
	// view.
	backend.Viewers

	H   *jsonapi.Client
	IDs *backend.IDs

	// Notify sends desktop_notification when an agent needs attention or
	// finishes, as Herdr's own toasts do.
	Notify bool

	// Files is where uploads go and what list_dir and download_begin read;
	// nil is this machine (backend.LocalFiles).
	Files backend.Files
	// Hostname is the machine Herdr runs on, for pwd; "" is this one.
	Hostname string
	// RemotePATH is the remote host's $PATH for path_prepend under --remote.
	RemotePATH string

	// ForegroundEvery is how often WatchForegrounds reads the foreground
	// process of attached sessions' panes; 0 is once a second.
	ForegroundEvery time.Duration
	// ForegroundFullEvery is how often WatchForegrounds asks Herdr for the
	// processes of every attached pane, even one whose foreground process
	// group stayed as it was; 0 is every 30 seconds.
	ForegroundFullEvery time.Duration
	// ForegroundGroup is the foreground process group of the terminal of a
	// pane's shell, by the shell's pid, for a Herdr on this machine; nil is
	// util.ForegroundGroup.
	ForegroundGroup func(shellPID int) (int, error)
	// Procs reads the path and ancestors of a foreground process on this
	// machine, once per process.
	Procs backend.Procs

	// Listeners describes the endpoints serving this backend, primary first,
	// for server.status. Left empty when unknown (such as in httptest).
	Listeners []backend.Listener

	refreshMu sync.Mutex    // serializes Refresh
	kick      chan struct{} // asks Watch for a refresh
	paneSet   chan struct{} // the snapshot's panes changed: WatchStatus resubscribes

	// Times since epoch, for skipping refreshes that one already made covers.
	// asked is when the last successful refresh asked Herdr for its snapshot
	// (guarded by refreshMu); stale is when Herdr last reported a change.
	epoch time.Time
	asked time.Duration
	stale atomic.Int64

	// watching is set while Watch holds an event subscription, so that the
	// snapshot follows Herdr within one refresh and reads can use it.
	watching atomic.Bool

	track *backend.Tracker // what Rex was told: revisions, processes, the last model

	mu              sync.Mutex
	snap            *jsonapi.Snapshot
	layoutCache     map[string]tree              // Herdr tab -> its split tree, for the snapshot layout it was read for
	blockWS         map[string]string            // Rex block id -> Herdr workspace id
	sizes           map[string]term.Size         // Rex block id -> size Common last applied
	proto           uint32                       // Herdr protocol from ping, for the direct terminal protocol
	themes          map[string]map[string]any    // Rex block id -> last set_theme arguments
	fgs             map[string]*backend.Child    // Rex block id -> foreground process last read; nil is none or unknown
	ancestors       map[string][]backend.Process // Rex block id -> the ancestors of fgs's process, up to the pane's shell
	statuses        map[string]status            // Herdr pane -> agent status and when the backend first saw it
	exited          map[string]bool              // Herdr panes whose program exited, from pane_exited
	wheel           map[string]float64           // Herdr pane -> pixel scroll not yet a whole line
	drags           map[dragKey]*drag            // each client's left-button selection per pane
	scrolled        map[string]bool              // Herdr panes the wheel left scrolled back
	floats          map[string][]backend.Float   // Herdr tab -> floating layers, back to front (layers.go)
	floated         map[string]floatMark         // Herdr tab -> last float or dock, to skip Rex.app's rebalance
	tiledZoom       map[string]string            // Herdr tab -> zoomed tiled pane id
	floatZoom       map[string]string            // Herdr tab -> zoomed floating pane id
	zoomedFromFloat map[string]bool              // Herdr tab -> focus is in a floating layer while tiledZoom is active

	hubMu sync.Mutex // guards hubs and turns; taken before mu
	hubs  map[string]*hub
	turns map[string]chan struct{} // Herdr pane -> closed when its hub's start or stop ends
}

var (
	_ backend.Backend      = (*Backend)(nil)
	_ backend.Sizer        = (*Backend)(nil)
	_ backend.OwnerWatcher = (*Backend)(nil)
	_ backend.FileSource   = (*Backend)(nil)
	_ backend.FocusPlacer  = (*Backend)(nil)
)

// New serves the Herdr at socket. The socket's absolute path names the Herdr
// server, so its Rex ids survive restarts and differ from other servers'.
func New(socket string) *Backend {
	host, err := filepath.Abs(socket)
	if err != nil {
		host = socket
	}
	b := &Backend{
		H:               &jsonapi.Client{Socket: socket},
		IDs:             backend.NewIDs(host),
		Notify:          true,
		kick:            make(chan struct{}, 1),
		paneSet:         make(chan struct{}, 1),
		layoutCache:     map[string]tree{},
		blockWS:         map[string]string{},
		sizes:           map[string]term.Size{},
		hubs:            map[string]*hub{},
		turns:           map[string]chan struct{}{},
		themes:          map[string]map[string]any{},
		fgs:             map[string]*backend.Child{},
		ancestors:       map[string][]backend.Process{},
		statuses:        map[string]status{},
		exited:          map[string]bool{},
		wheel:           map[string]float64{},
		drags:           map[dragKey]*drag{},
		scrolled:        map[string]bool{},
		floats:          map[string][]backend.Float{},
		floated:         map[string]floatMark{},
		tiledZoom:       map[string]string{},
		floatZoom:       map[string]string{},
		zoomedFromFloat: map[string]bool{},
		epoch:           time.Now(),
	}
	b.track = backend.NewTracker(b.Owner, backend.TrackerOptions{BridgeOrder: true, ChangesOnly: true})
	b.Version, b.HostID = Version, b.IDs.HostID
	b.InitViewers(b)
	return b
}

// Handler serves HTTP once the backend is registered: /api/control,
// /api/data and /api/help.
func (b *Backend) Handler() http.Handler { return b.Srv }

// BlockFiles is where a block's files are: Files, or this machine.
func (b *Backend) BlockFiles(context.Context, backend.BlockTarget) (backend.Files, error) {
	if b.Files == nil {
		return backend.LocalFiles{}, nil
	}
	return b.Files, nil
}

// signatures hashes each workspace's state in the snapshot, for the model's
// Hidden: a change the view does not show, such as Herdr's own focus flags,
// still gives the session a new revision. Agent status, agent names and
// directories are left out: native Rex sends pwd_changed and no
// session_view_changed when only a directory changed.
func signatures(s *jsonapi.Snapshot) map[string]string {
	out := map[string]string{}
	for _, w := range s.Workspaces {
		part := struct {
			W jsonapi.Workspace
			T []jsonapi.Tab
			P []jsonapi.Pane
			L []jsonapi.TabLayout
		}{W: w}
		part.W.AgentStatus = ""
		for _, t := range s.Tabs {
			if t.WorkspaceID == w.ID {
				part.T = append(part.T, t)
			}
		}
		for _, p := range s.Panes {
			if p.WorkspaceID == w.ID {
				p.AgentStatus, p.Agent, p.DisplayAgent = "", "", ""
				p.CWD, p.ForegroundCWD = "", ""
				part.P = append(part.P, p)
			}
		}
		for _, l := range s.Layouts {
			if l.WorkspaceID == w.ID {
				part.L = append(part.L, l)
			}
		}
		b, _ := json.Marshal(part)
		out[w.ID] = string(b)
	}
	return out
}

// Refresh reads Herdr state and emits Rex events for anything that changed.
// Calls are serialized so that two refreshes never diff against the same
// old snapshot or apply snapshots out of order.
func (b *Backend) Refresh(ctx context.Context) error {
	return b.refreshAfter(ctx, -1)
}

// since is the time since b.epoch, on the monotonic clock.
func (b *Backend) since() time.Duration { return time.Since(b.epoch) }

// refreshAfter is Refresh for changes Herdr made before t (a b.since time).
// It does nothing when a refresh that asked Herdr after t has succeeded,
// since that snapshot holds them: a Rex-side change is followed by Herdr's
// events for it, and the refresh the change made answers those too.
func (b *Backend) refreshAfter(ctx context.Context, t time.Duration) error {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	if b.asked > t && t >= 0 {
		return nil
	}
	asked := b.since()
	snap, err := b.H.Snapshot(ctx)
	if err != nil {
		return err
	}
	b.registerIDs(snap)
	prev := b.snapshot()
	b.readForegrounds(ctx, prev, snap)
	trees := b.trees(ctx, snap)
	b.asked = asked
	b.mu.Lock()
	b.snap = snap
	b.pruneFloats(snap)
	b.reconcileZoomLocked(snap)
	events := b.track.Apply(b.modelLocked(snap, trees), b.exitedLocked)
	b.mu.Unlock()
	if prev == nil || !samePanes(prev, snap) {
		select {
		case b.paneSet <- struct{}{}:
		default:
		}
	}
	if prev == nil {
		return nil
	}
	events.Send(b.Srv)
	b.sendStatusChanges(prev, snap)
	b.forgetClosed(prev, snap)
	return nil
}

// exitedLocked is Apply's exited: the pane's program exited when Herdr said
// so with pane_exited, whose child_exited paneExited sent. b.mu must be
// held.
func (b *Backend) exitedLocked(block string) (*backend.ChildExited, bool) {
	pane, _ := b.IDs.Native(block)
	ok := b.exited[pane]
	delete(b.exited, pane)
	return nil, ok
}

// forgetClosed drops what the bridge keeps for the panes and tabs of old
// that cur no longer has.
func (b *Backend) forgetClosed(old, cur *jsonapi.Snapshot) {
	open := map[string]bool{}
	for _, p := range cur.Panes {
		open[p.ID] = true
	}
	tabs := map[string]bool{}
	for _, t := range cur.Tabs {
		tabs[t.ID] = true
	}
	var closedBlocks []string
	b.mu.Lock()
	for _, p := range old.Panes {
		if open[p.ID] {
			continue
		}
		block := b.IDs.Rex("block", p.ID)
		closedBlocks = append(closedBlocks, block)
		delete(b.fgs, block)
		delete(b.ancestors, block)
		delete(b.themes, block)
		delete(b.blockWS, block)
		delete(b.sizes, block)
		delete(b.statuses, p.ID)
		delete(b.exited, p.ID)
		delete(b.wheel, p.ID)
		delete(b.scrolled, p.ID)
	}
	maps.DeleteFunc(b.drags, func(k dragKey, _ *drag) bool { return !open[k.pane] })
	maps.DeleteFunc(b.layoutCache, func(tab string, _ tree) bool { return !tabs[tab] })
	b.mu.Unlock()
	for _, block := range closedBlocks {
		b.ForgetBlock(block)
	}
}

// bump gives a workspace a new view revision and tells clients. Used after
// changes that the snapshot does not show, such as owners, floats and split
// ratios.
func (b *Backend) bump(wid string) int {
	b.mu.Lock()
	m := b.cachedModelLocked()
	rev, events := b.track.Bump(m, b.IDs.Rex("session", wid))
	b.mu.Unlock()
	events.Send(b.Srv)
	return int(rev)
}

// cachedModelLocked is the model of the last snapshot with the split trees
// last read. b.mu must be held.
func (b *Backend) cachedModelLocked() *backend.Model {
	if b.snap == nil {
		return backend.NewModel(nil)
	}
	trees := make(map[string]*jsonapi.LayoutNode, len(b.layoutCache))
	for tab, c := range b.layoutCache {
		trees[tab] = c.root
	}
	return b.modelLocked(b.snap, trees)
}

// freshModel is the Rex model of a snapshot read now, with the split trees
// that changed since they were last read.
func (b *Backend) freshModel(ctx context.Context) (*backend.Model, error) {
	s, err := b.fresh(ctx)
	if err != nil {
		return nil, err
	}
	trees := b.trees(ctx, s)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.modelLocked(s, trees), nil
}

// Poll refreshes on an interval until ctx ends.
func (b *Backend) Poll(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.refreshLogged(ctx)
		}
	}
}

func (b *Backend) refreshLogged(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := b.Refresh(cctx); err != nil {
		log.Printf("refresh: %v", err)
	}
}

// watchTypes are the Herdr events that can change the Rex view.
var watchTypes = []string{
	"workspace.created", "workspace.updated", "workspace.renamed", "workspace.moved",
	"workspace.reordered", "workspace.closed", "workspace.focused",
	"tab.created", "tab.closed", "tab.focused", "tab.renamed", "tab.moved",
	"pane.created", "pane.closed", "pane.updated", "pane.focused", "pane.moved", "pane.exited",
	"layout.updated",
}

// Watch refreshes whenever Herdr reports a change, so Herdr-side edits reach
// Rex clients within milliseconds instead of at the next poll. Events only
// say that state is stale, so a burst of them leads to
// one refresh. When the subscription fails it resubscribes and refreshes,
// since events may have been lost.
func (b *Backend) Watch(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-b.kick:
			}
			select { // let the rest of a burst arrive
			case <-ctx.Done():
				return
			case <-time.After(watchSettle):
			}
			select {
			case <-b.kick:
			default:
			}
			// Every change reported so far; a later one kicks again.
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if err := b.refreshAfter(cctx, time.Duration(b.stale.Load())); err != nil {
				log.Printf("refresh: %v", err)
			}
			cancel()
		}
	}()
	backoff := 100 * time.Millisecond
	for ctx.Err() == nil {
		events, err := b.H.Subscribe(ctx, watchTypes)
		if err != nil {
			log.Printf("events.subscribe: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 5*time.Second)
			continue
		}
		backoff = 100 * time.Millisecond
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = b.Refresh(cctx) // catch up on anything missed while unsubscribed
		cancel()
		if err != nil {
			log.Printf("refresh: %v", err)
		} else {
			b.watching.Store(true)
		}
		var failure error
		for e, err := range events {
			if err != nil {
				failure = err
				break
			}
			if e.Name == "pane_exited" {
				b.paneExited(e.Data)
			}
			b.requestRefresh()
		}
		b.watching.Store(false)
		if ctx.Err() == nil {
			log.Printf("events.subscribe ended: %v", failure)
		}
	}
}

// requestRefresh asks Watch for a refresh; requests during a burst merge.
func (b *Backend) requestRefresh() {
	b.stale.Store(int64(b.since())) // before the kick, so that Watch reads it after
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// WatchStatus refreshes when an agent's status changes. Herdr sends no
// pane.updated for that, only pane.agent_status_changed, which must name a
// pane. One subscription carries every pane, and is reopened with the new set
// whenever panes come, go or move, as Herdr ignores a second events.subscribe
// on a connection. The refresh after each subscribe catches changes made
// while none listened.
func (b *Backend) WatchStatus(ctx context.Context) {
	backoff := 100 * time.Millisecond
	for ctx.Err() == nil {
		select { // drop the signal this subscription already covers
		case <-b.paneSet:
		default:
		}
		var subs []map[string]any
		if s := b.snapshot(); s != nil {
			for _, p := range s.Panes {
				subs = append(subs, map[string]any{"type": "pane.agent_status_changed", "pane_id": p.ID})
			}
		}
		if len(subs) == 0 {
			select {
			case <-ctx.Done():
			case <-b.paneSet:
			}
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		events, err := b.H.SubscribeTo(sctx, subs)
		if err != nil { // a pane may have gone since the snapshot
			cancel()
			log.Printf("status subscribe: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 5*time.Second)
			b.refreshLogged(ctx)
			continue
		}
		backoff = 100 * time.Millisecond
		b.requestRefresh()
		watched := make(chan struct{})
		go func() {
			defer close(watched)
			select {
			case <-b.paneSet:
				cancel()
			case <-sctx.Done():
			}
		}()
		for _, err := range events {
			if err != nil {
				if sctx.Err() == nil {
					log.Printf("status subscription ended: %v", err)
				}
				break
			}
			b.requestRefresh()
		}
		cancel()
		<-watched // the next subscription's paneSet signals are its own
	}
}

// samePanes says whether two snapshots hold the same pane IDs.
func samePanes(a, b *jsonapi.Snapshot) bool {
	if len(a.Panes) != len(b.Panes) {
		return false
	}
	ids := map[string]bool{}
	for _, p := range a.Panes {
		ids[p.ID] = true
	}
	for _, p := range b.Panes {
		if !ids[p.ID] {
			return false
		}
	}
	return true
}

// watchSettle is how long a refresh waits for the rest of an event burst.
const watchSettle = 8 * time.Millisecond

func (b *Backend) snapshot() *jsonapi.Snapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snap
}

// current is the snapshot that session.view and session.list read. While
// Watch is subscribed it is the last refresh's, which Herdr's events keep up
// to date and which matches the revisions clients were told; a session.snapshot
// costs Herdr about 2 ms at 120 panes. Without the subscription it refreshes
// first, so the snapshot and the tracker stay in step.
func (b *Backend) current(ctx context.Context) (*jsonapi.Snapshot, error) {
	if s := b.snapshot(); s != nil && b.watching.Load() {
		return s, nil
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, err
	}
	return b.snapshot(), nil
}
