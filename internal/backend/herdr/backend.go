// Package herdr serves a Herdr server as a Rex host. Backend embeds
// backend.Common and overrides what Herdr can answer.
package herdr

import (
	"context"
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

	// stale is when Herdr last reported a change, measured since epoch
	// like snapshotIndex.asked.
	epoch time.Time
	stale atomic.Int64

	// watching is set while Watch holds an event subscription, so that the
	// snapshot follows Herdr within one refresh and reads can use it.
	watching atomic.Bool

	track *backend.Tracker // what Rex was told: revisions, processes, the last model

	mu              sync.Mutex
	snap            *snapshotIndex
	reusable        *backend.Model               // last applied model, invalidated by bridge-local changes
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
	pending         map[string]pendingBinding    // created bindings not yet resolved by a snapshot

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
		pending:         map[string]pendingBinding{},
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

// Refresh reads Herdr state and emits Rex events for anything that changed.
// Calls are serialized so that two refreshes never diff against the same
// old snapshot or apply snapshots out of order.
func (b *Backend) Refresh(ctx context.Context) error {
	return b.refreshAfter(ctx, b.since())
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
	prev := b.indexed()
	if prev != nil && prev.asked > t {
		return nil
	}
	asked := b.since()
	snap, err := b.H.Snapshot(ctx)
	if err != nil {
		return err
	}
	b.registerIDs(snap)
	b.bindRexIDs(snap)
	b.readForegrounds(ctx, prev, snap)
	trees := b.trees(ctx, snap)
	index := b.indexSnapshot(snap, trees, prev)
	index.asked = asked
	b.mu.Lock()
	b.snap = index
	b.pruneFloats(snap)
	b.reconcileZoomLocked(snap)
	events := b.applyLocked(index)
	b.mu.Unlock()
	if prev == nil || !samePanes(prev, index) {
		select {
		case b.paneSet <- struct{}{}:
		default:
		}
	}
	b.resolvePending(snap, asked)
	if prev == nil {
		return nil
	}
	events.Send(b.Srv)
	b.sendStatusChanges(prev, snap)
	b.forgetClosed(prev, index)
	return nil
}

// applyLocked advances the model and the revisions together. The caller holds b.mu.
func (b *Backend) applyLocked(index *snapshotIndex) backend.Events {
	// Floats and dual zoom are bridge state outside the native snapshot.
	// Never reuse a model into or out of that state.
	plain := b.plainLocked()
	if !plain {
		b.reusable = nil
	} else if b.reusable != nil && index.sameOrder {
		if len(index.updates) == 0 {
			return nil
		}
		updates := make([]backend.ModelSession, len(index.updates))
		for i, ws := range index.updates {
			updates[i] = b.sessionLocked(index, ws, index.roots)
		}
		if m, events := b.track.ApplyUpdates(b.reusable, updates, b.exitedLocked); m != nil {
			b.reusable = m
			return events
		}
	}
	m := b.modelLocked(index, b.reusable)
	events := b.track.Apply(m, b.exitedLocked)
	if plain {
		b.reusable = m
	}
	return events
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
func (b *Backend) forgetClosed(old, cur *snapshotIndex) {
	tabs := make(map[string]bool, len(cur.Tabs))
	for _, t := range cur.Tabs {
		tabs[t.ID] = true
	}
	workspaces := map[string]bool{}
	for _, w := range cur.Workspaces {
		workspaces[w.ID] = true
	}
	var closedBlocks []string
	var closedPanes []string
	var closedWS []string
	b.mu.Lock()
	for _, p := range old.Panes {
		if cur.byPane[p.ID] != nil {
			continue
		}
		block := b.IDs.Rex("block", p.ID)
		closedBlocks = append(closedBlocks, block)
		closedPanes = append(closedPanes, p.ID)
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
	for _, w := range old.Workspaces {
		if !workspaces[w.ID] {
			closedWS = append(closedWS, w.ID)
		}
	}
	maps.DeleteFunc(b.drags, func(k dragKey, _ *drag) bool { return cur.byPane[k.pane] == nil })
	maps.DeleteFunc(b.layoutCache, func(tab string, _ tree) bool { return !tabs[tab] })
	b.mu.Unlock()
	for _, p := range closedPanes {
		b.IDs.Unbind("block", p)
	}
	for _, w := range closedWS {
		b.IDs.Unbind("session", w)
	}
	for _, block := range closedBlocks {
		b.ForgetBlock(block)
	}
}

// bump gives a workspace a new view revision and tells clients. Used after
// changes that the snapshot does not show, such as owners, floats and split
// ratios.
func (b *Backend) bump(wid string) int {
	b.mu.Lock()
	b.reusable = nil
	m := b.cachedModelLocked(wid)
	rev, events := b.track.Bump(m, b.IDs.Rex("session", wid))
	b.mu.Unlock()
	events.Send(b.Srv)
	return int(rev)
}

// cachedModelLocked builds just the requested workspace using the last
// snapshot and cached split trees. The caller holds b.mu.
func (b *Backend) cachedModelLocked(wid string) *backend.Model {
	if b.snap == nil {
		return backend.NewModel(nil)
	}
	ws := b.snap.byID[wid]
	if ws == nil {
		return backend.NewModel(nil)
	}
	trees := map[string]*jsonapi.LayoutNode{}
	for _, tab := range ws.tabs {
		trees[tab.ID] = b.layoutCache[tab.ID].root
	}
	return backend.NewModel([]backend.ModelSession{b.sessionLocked(b.snap, ws, trees)})
}

func (b *Backend) plainLocked() bool {
	return len(b.floats)+len(b.tiledZoom)+len(b.floatZoom)+len(b.zoomedFromFloat) == 0
}

// freshModel is the Rex model of a snapshot read now, with the split trees
// that changed since they were last read.
func (b *Backend) freshModel(ctx context.Context) (*backend.Model, error) {
	s, err := b.fresh(ctx)
	if err != nil {
		return nil, err
	}
	trees := b.trees(ctx, s)
	prev := b.indexed()
	index := b.indexSnapshot(s, trees, prev)
	b.mu.Lock()
	defer b.mu.Unlock()
	// A concurrent refresh may have replaced the model we compared with.
	if prev == b.snap && b.plainLocked() {
		return b.modelLocked(index, b.reusable), nil
	}
	return b.modelLocked(index, nil), nil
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
		var next time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-b.kick:
			}
			// Let adjacent events (including pane_exited) arrive together.
			// Pay the longer wait only when a burst spans several reads.
			select {
			case <-ctx.Done():
				return
			case <-time.After(max(time.Millisecond, time.Until(next))):
			}
			next = time.Now().Add(watchInterval)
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
	// Watch and WatchStatus run concurrently. An older report must not
	// overwrite a newer timestamp that a refresh has yet to cover.
	now := int64(b.since())
	for old := b.stale.Load(); old < now; old = b.stale.Load() {
		if b.stale.CompareAndSwap(old, now) {
			break
		}
	}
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
func samePanes(a, b *snapshotIndex) bool {
	if len(a.Panes) != len(b.Panes) {
		return false
	}
	for _, p := range b.Panes {
		if a.byPane[p.ID] == nil {
			return false
		}
	}
	return true
}

// watchInterval bounds the rate of event-driven refreshes in a burst.
const watchInterval = 8 * time.Millisecond

func (b *Backend) snapshot() *jsonapi.Snapshot {
	if s := b.indexed(); s != nil {
		return s.Snapshot
	}
	return nil
}

func (b *Backend) indexed() *snapshotIndex {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snap
}

// currentIndex is the snapshot that session.view and session.list read. While
// Watch is subscribed it is the last refresh's, which Herdr's events keep up
// to date and which matches the revisions clients were told; a session.snapshot
// costs Herdr about 2 ms at 120 panes. Without the subscription it refreshes
// first, so the snapshot and the tracker stay in step.
func (b *Backend) currentIndex(ctx context.Context) (*snapshotIndex, error) {
	if s := b.indexed(); s != nil && b.watching.Load() {
		return s, nil
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, err
	}
	return b.indexed(), nil
}

// currentWorkspace is a best-effort read for operations that may need to
// change the active tab.
func (b *Backend) currentWorkspace(ctx context.Context, wid string) *jsonapi.Workspace {
	s, err := b.currentIndex(ctx)
	if err != nil || s.byID[wid] == nil {
		return nil
	}
	return &s.byID[wid].ws
}
