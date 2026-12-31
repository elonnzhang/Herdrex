package tmux

import (
	"cmp"
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// Version is reported as server.version rex_version.
const Version = "herdrex-tmux/0.1"

const watchSettle = 8 * time.Millisecond

// Backend serves a tmux server as a Rex host. It embeds backend.Common and
// overrides what tmux can answer; register it with backend.Register before
// calling Refresh, Watch or Poll.
type Backend struct {
	backend.Common
	// Viewers serves viewer blocks: tmux panes running herdrex view.
	backend.Viewers

	D          tmuxctl.Driver
	IDs        *backend.IDs
	Notify     bool               // raise a desktop notification when an agent needs attention
	Listeners  []backend.Listener // listener descriptions reported by server.status
	Files      backend.Files      // where the panes' files are; nil for this machine
	Hostname   string             // the machine tmux runs on, for pwd; "" for this one
	RemotePATH string             // remote $PATH for path_prepend under --remote
	// ForegroundEvery is how often WatchForegrounds asks tmux what the
	// attached panes run, and ForegroundFullEvery how often it reads them
	// all with ps; 0 is once a second and every 5 seconds.
	ForegroundEvery     time.Duration
	ForegroundFullEvery time.Duration
	// Procs reads the path and ancestors of a foreground process on this
	// machine, once per process.
	Procs backend.Procs

	home    string
	git     *backend.GitCache
	creator backend.Creator

	refreshMu sync.Mutex
	// transferMu keeps a refresh from reading the server while
	// SessionTransferWindow has moved some of a window's tmux windows only.
	transferMu sync.RWMutex
	kick       chan struct{}
	epoch      time.Time
	asked      time.Duration
	stale      atomic.Int64
	watching   atomic.Bool

	mu           sync.Mutex
	closed       bool
	world        *World
	track        *backend.Tracker
	wins         map[string]*windowState
	active       map[string]string // tmux session id -> active window key
	creatingSess map[string]int    // in-flight session.create reservations
	wantSessOrd  []string          // user-requested session order (session.move)
	themes       map[string]map[string]any
	statuses     map[string]statusState
	foregrounds  map[string]tmuxctl.Foreground // pane id -> its foreground process, as ps last read it
	psFailed     bool                          // the last ps failed, and said so in the log
	sizes        map[string]backend.Size       // block id -> size Common last applied
	zoomSizes    map[string]backend.Size       // tmux window id -> zoomed pane's last applied size
	pending      map[string]*pendingResize     // tmux window id -> a size it is about to get
	pendingIDs   map[string]pendingBinding     // created bindings not yet resolved by a snapshot
	rexWant      map[string][2]int             // tmux window id -> the size Rex wants for it
	rexUsed      map[string]time.Time          // tmux window id -> when Rex last used it
	natives      map[string]nativeUse          // tmux window id -> how native clients use it, while one is on it
	nativeSess   map[string]bool               // tmux session id -> a native client is attached to it
	holds        map[string]sizeHold           // tmux window id -> Rex holds it at its size over native clients

	resizeMu sync.Mutex // one window resize for Rex at a time; taken before arbMu
	arbMu    sync.Mutex // one arbitrate at a time; taken before mu

	hubMu     sync.Mutex // taken before mu when both are needed
	hubClosed bool
	hubs      map[string]*sessionHub // tmux session id -> control connection
	hubTurns  map[string]chan struct{}
	monitors  map[string]*paneMonitor
}

var (
	_ backend.Backend      = (*Backend)(nil)
	_ backend.Sizer        = (*Backend)(nil)
	_ backend.OwnerWatcher = (*Backend)(nil)
)

// New returns a Backend for the tmux server that d drives. serverID names
// the server, such as the path of its socket; it fixes the Rex host id.
func New(d tmuxctl.Driver, serverID string) *Backend {
	home, _ := os.UserHomeDir()
	ids := backend.NewIDs("tmux/" + cmp.Or(serverID, "default"))
	b := &Backend{
		D:            d,
		IDs:          ids,
		Notify:       true,
		home:         home,
		git:          backend.NewGitCache(),
		creator:      backend.TerminalCreator(ids.HostID),
		kick:         make(chan struct{}, 1),
		epoch:        time.Now(),
		wins:         map[string]*windowState{},
		active:       map[string]string{},
		creatingSess: map[string]int{},
		themes:       map[string]map[string]any{},
		statuses:     map[string]statusState{},
		foregrounds:  map[string]tmuxctl.Foreground{},
		sizes:        map[string]backend.Size{},
		zoomSizes:    map[string]backend.Size{},
		pending:      map[string]*pendingResize{},
		pendingIDs:   map[string]pendingBinding{},
		rexWant:      map[string][2]int{},
		rexUsed:      map[string]time.Time{},
		natives:      map[string]nativeUse{},
		nativeSess:   map[string]bool{},
		holds:        map[string]sizeHold{},
		hubs:         map[string]*sessionHub{},
		hubTurns:     map[string]chan struct{}{},
		monitors:     map[string]*paneMonitor{},
	}
	b.track = backend.NewTracker(b.Owner, backend.TrackerOptions{})
	b.InitViewers(b)
	b.Version, b.HostID = Version, ids.HostID
	return b
}

// SetHome sets the home directory used for ~ display and default CWD (may be
// cleared to "" under --remote before probing the remote host's home).
func (b *Backend) SetHome(home string) {
	b.mu.Lock()
	b.home = home
	b.mu.Unlock()
}

func (b *Backend) homeDir() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.home
}

// BlockFiles is where a pane's files are: Files, or this machine.
func (b *Backend) BlockFiles(context.Context, backend.BlockTarget) (backend.Files, error) {
	if b.Files == nil {
		return backend.LocalFiles{}, nil
	}
	return b.Files, nil
}

// Close releases the control connections. It waits for a resize under
// way, so that none gives a window window-size manual again after it.
func (b *Backend) Close() {
	b.resizeMu.Lock()
	b.arbMu.Lock()
	b.mu.Lock()
	b.closed = true
	for _, p := range b.pending {
		p.timer.Stop()
	}
	clear(b.pending)
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	b.releaseHolds(ctx)
	cancel()
	b.arbMu.Unlock()
	b.resizeMu.Unlock()
	b.closeAllHubs()
}

func (b *Backend) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func (b *Backend) since() time.Duration { return time.Since(b.epoch) }

// sessionEvent sends ev to the clients of session sid, once the backend is
// registered on a server.
func (b *Backend) sessionEvent(sid string, ev backend.SessionEventPayload) {
	if b.Srv != nil {
		backend.SendSessionEvent(b.Srv, sid, ev)
	}
}

func (b *Backend) blockEvent(sid, block string, p backend.BlockEventPayload) {
	b.sessionEvent(sid, backend.BlockEventOf(block, p))
}

// BlockSessionID returns the session of a block in the last snapshot.
func (b *Backend) BlockSessionID(blockID string) string {
	addr, err := b.tmuxID(blockID, "block")
	if err != nil {
		return ""
	}
	return b.sessionIDForAddr(addr)
}

func (b *Backend) sessionIDForAddr(addr string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.world == nil {
		return ""
	}
	sk := b.world.SessOf[addr]
	if sk == "" {
		return ""
	}
	return b.IDs.Rex("session", sk)
}

// Refresh reads the tmux server, converts it to the Rex model, and sends the
// events that its changes make.
func (b *Backend) Refresh(ctx context.Context) error { return b.refreshAfter(ctx, -1) }

func (b *Backend) refreshAfter(ctx context.Context, t time.Duration) error {
	b.transferMu.RLock()
	defer b.transferMu.RUnlock()
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	if b.asked > t && t >= 0 {
		return nil
	}
	asked := b.since()
	snap, err := b.D.Snapshot(ctx)
	if err != nil {
		return err
	}
	for _, s := range snap.Sessions {
		if s.RexSessionID != "" {
			b.IDs.Bind("session", s.ID, s.RexSessionID)
		}
	}
	for _, p := range snap.Panes {
		if p.RexBlockID != "" {
			b.IDs.Bind("block", p.ID, p.RexBlockID)
		}
	}
	// tmux titles a pane with the host name until a program sets a title;
	// Rex has no title then.
	for i := range snap.Panes {
		if snap.Host != "" && snap.Panes[i].Title == snap.Host {
			snap.Panes[i].Title = ""
		}
	}
	world := Resolve(snap, cmp.Or(b.Hostname, localHostname))
	b.setKinds(world)
	b.asked = asked

	// Persist any orphan float that auto-docked into its former parent's key so
	// its window identity stays stable even if tmux later reassigns window IDs.
	for _, s := range world.Sessions {
		for _, win := range s.Windows {
			// The float keeps what makes it one until its window has the
			// key: a float without either would lose the window it was.
			if win.AutoDockedPane != "" && b.D.SetOption(ctx, "window", win.TmuxID, "@rex_win_key", win.Key) == nil {
				_ = b.clearFloat(ctx, win.AutoDockedPane)
			}
		}
	}

	b.mu.Lock()
	prev := b.world
	if len(snap.SessionOrder) > 0 {
		b.wantSessOrd = slices.Clone(snap.SessionOrder)
	}
	b.reconcileLocked(world)
	b.applyOrderingLocked(world)
	b.world = world
	// tmux keeps no exit status for a pane it has closed.
	events := b.track.Apply(b.modelLocked(), func(string) (*backend.ChildExited, bool) { return &backend.ChildExited{}, true })
	b.mu.Unlock()
	events.Send(b.Srv)
	b.resolvePending(snap, asked)
	b.forgetClosed(prev, world)
	return nil
}

// pendingBinding is a Rex id bound for a session or pane created since the
// last snapshot, kept until a snapshot requested after the bind shows whether
// the object survived. An object that vanishes before that snapshot never
// appears in a previous snapshot, so forgetClosed cannot unbind it.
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
	b.pendingIDs[kind+"\x00"+native] = pendingBinding{kind: kind, native: native, rexID: rexID, at: b.since()}
	b.mu.Unlock()
}

// resolvePending unbinds sessions and panes bound before asked that a
// snapshot requested at asked no longer holds, and forgets the ones it does
// hold.
func (b *Backend) resolvePending(snap tmuxctl.Snapshot, asked time.Duration) {
	b.mu.Lock()
	var due []pendingBinding
	for key, p := range b.pendingIDs {
		if p.at < asked {
			due = append(due, p)
			delete(b.pendingIDs, key)
		}
	}
	b.mu.Unlock()
	if len(due) == 0 {
		return
	}
	sessions := make(map[string]bool, len(snap.Sessions))
	for _, s := range snap.Sessions {
		sessions[s.ID] = true
	}
	panes := make(map[string]bool, len(snap.Panes))
	for _, p := range snap.Panes {
		panes[p.ID] = true
	}
	for _, p := range due {
		if (p.kind == "session" && sessions[p.native]) || (p.kind == "block" && panes[p.native]) {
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
			delete(b.statuses, p.native)
			delete(b.foregrounds, p.native)
			b.mu.Unlock()
			b.ForgetBlock(block)
		}
	}
}

// reconcileLocked brings the per-window state and the active windows in line
// with the new world.
func (b *Backend) reconcileLocked(w *World) {
	for key := range b.wins {
		if w.ByWin[key] == nil {
			delete(b.wins, key)
		}
	}
	for _, s := range w.Sessions {
		activeValid := false
		for _, win := range s.Windows {
			ws := b.wins[win.Key]
			if ws == nil {
				ws = &windowState{}
				b.wins[win.Key] = ws
			}
			ws.reconcile(win)
			if win.Key == b.active[s.Key] {
				activeValid = true
			}
			if win.Tmux.Active {
				b.active[s.Key] = win.Key
				activeValid = true
			}
		}
		if !activeValid && len(s.Windows) > 0 {
			b.active[s.Key] = s.Windows[0].Key
		}
	}
	for sk := range b.active {
		if w.BySess[sk] == nil {
			delete(b.active, sk)
		}
	}
	// What Rex keeps of tmux windows that are gone: a hold on one would
	// have watchClients ask tmux for it four times a second.
	for win := range b.holds {
		if w.ByTmuxWin[win] == nil {
			delete(b.holds, win)
		}
	}
	for win := range b.rexWant {
		if w.ByTmuxWin[win] == nil {
			delete(b.rexWant, win)
		}
	}
	for win := range b.rexUsed {
		if w.ByTmuxWin[win] == nil {
			delete(b.rexUsed, win)
		}
	}
	for win, p := range b.pending {
		if w.ByTmuxWin[win] == nil {
			p.timer.Stop()
			delete(b.pending, win)
		}
	}
	for win := range b.zoomSizes {
		if rw := w.ByTmuxWin[win]; rw == nil || !rw.Zoomed {
			delete(b.zoomSizes, win)
		}
	}
}

// applyOrderingLocked respects user-reordered sessions (session.move) while
// appending new ones deterministically.
func (b *Backend) applyOrderingLocked(w *World) {
	sortSessionsByOrder(w.Sessions, b.wantSessOrd)
}

func (b *Backend) stateLocked(key string) *windowState {
	ws := b.wins[key]
	if ws == nil {
		ws = &windowState{}
		b.wins[key] = ws
	}
	return ws
}

// bump gives the session a new revision after a change that tmux does not
// show, and tells the clients.
func (b *Backend) bump(sk string) int64 {
	b.mu.Lock()
	rev, events := b.track.Bump(b.viewModelLocked(sk), b.IDs.Rex("session", sk))
	b.mu.Unlock()
	events.Send(b.Srv)
	return rev
}

// settle refreshes after a change this backend made and returns the revision
// of the session, bumped when the refresh saw no change in it.
func (b *Backend) settle(ctx context.Context, sk string) int64 {
	done := b.since()
	sid := b.IDs.Rex("session", sk)
	before, floor := b.track.Rev(sid), b.track.NextRev()
	if err := b.refreshAfter(ctx, done); err != nil {
		log.Printf("tmux refresh: %v", err)
	}
	if !b.track.Alive(sid) {
		return max(before, floor)
	}
	if r := b.track.Rev(sid); r != before {
		return r
	}
	return b.bump(sk)
}

func (b *Backend) rev(sk string) int64 { return b.track.Rev(b.IDs.Rex("session", sk)) }

func (b *Backend) snapshot() *World {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.world
}

func (b *Backend) current(ctx context.Context) (*World, error) {
	if w := b.snapshot(); w != nil && b.watching.Load() {
		return w, nil
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, err
	}
	return b.snapshot(), nil
}

// Poll refreshes periodically as a safety net alongside Watch.
func (b *Backend) Poll(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if err := b.Refresh(cctx); err != nil && ctx.Err() == nil {
				log.Printf("tmux poll: %v", err)
			}
			cancel()
		}
	}
}

// Watch follows tmux's control mode notifications and refreshes on them.
func (b *Backend) Watch(ctx context.Context) {
	go b.watchClients(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-b.kick:
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(watchSettle):
			}
			select {
			case <-b.kick:
			default:
			}
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if err := b.refreshAfter(cctx, time.Duration(b.stale.Load())); err != nil && ctx.Err() == nil {
				log.Printf("tmux watch refresh: %v", err)
			}
			cancel()
		}
	}()

	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		sid := b.anySession()
		if sid == "" {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = b.Refresh(cctx)
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := b.Refresh(cctx)
		cancel()
		if err == nil {
			b.watching.Store(true)
		}
		started := time.Now()
		err = b.D.WatchTopology(ctx, sid, b.requestRefresh)
		b.watching.Store(false)
		if ctx.Err() != nil {
			return
		}
		ran := time.Since(started) >= 2*time.Second
		if ran {
			backoff = 200 * time.Millisecond
		}
		if err != nil {
			log.Printf("tmux watch: %v", err)
		}
		// A watch that ran a while comes back at once; one that ended at
		// once, as when tmux takes the attach but drops the client, waits,
		// so that it never starts a tmux after another without a pause.
		if err == nil && ran {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			rerr := b.Refresh(cctx)
			cancel()
			if rerr == nil && b.anySession() != "" {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 5*time.Second)
	}
}

// anySession returns a tmux session that a watcher can attach to.
func (b *Backend) anySession() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.world != nil && len(b.world.Sessions) > 0 {
		return b.world.Sessions[0].Key
	}
	return ""
}

func (b *Backend) requestRefresh() {
	b.stale.Store(int64(b.since()))
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

func (b *Backend) theme(block string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.themes[block]
}

// tmuxError translates a tmux driver error into a Rex error.
func tmuxError(err error) error {
	if err == nil {
		return nil
	}
	var re *rex.Error
	if errors.As(err, &re) {
		return err
	}
	if tmuxctl.IsNotFound(err) {
		return rex.NewError(rex.CodeNotFound, err.Error(), 404)
	}
	return rex.NewError(rex.CodeConflict, err.Error(), 400)
}

func badRequest(msg string) error { return rex.NewError(rex.CodeBadRequest, msg, 400) }

func notSupported(msg string) error { return rex.NewError(rex.CodeNotSupported, msg, 400) }

// Lookups.

// tmuxID returns the tmux id behind a Rex id of a kind.
func (b *Backend) tmuxID(rexID, kind string) (string, error) {
	if n, ok := b.IDs.Native(rexID); ok && b.IDs.Rex(kind, n) == rexID {
		return n, nil
	}
	code := rex.CodeNotFound
	if kind == "session" {
		code = rex.CodeSessionNotFound
	}
	return "", rex.NewError(code, "unknown "+kind+" "+rexID, 404)
}

// session resolves a Rex session id to the live session.
func (b *Backend) session(ctx context.Context, sid string) (string, *World, *ResolvedSession, error) {
	sk, err := b.tmuxID(sid, "session")
	if err != nil {
		return "", nil, nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", nil, nil, tmuxError(err)
	}
	if w == nil || w.BySess[sk] == nil {
		if err := b.Refresh(ctx); err != nil {
			return "", nil, nil, tmuxError(err)
		}
		w = b.snapshot()
	}
	if w == nil || w.BySess[sk] == nil {
		return "", nil, nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return sk, w, w.BySess[sk], nil
}

// checkBlockInSession resolves a block to its pane, and checks that it is in
// the session when sid is not empty.
func (b *Backend) checkBlockInSession(ctx context.Context, sid, blockID string) (string, *World, error) {
	addr, err := b.tmuxID(blockID, "block")
	if err != nil {
		return "", nil, err
	}
	sk := ""
	if sid != "" {
		if sk, err = b.tmuxID(sid, "session"); err != nil {
			return "", nil, err
		}
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", nil, tmuxError(err)
	}
	if w == nil || w.ByAddr[addr] == nil || (sk != "" && (w.BySess[sk] == nil || w.SessOf[addr] != sk)) {
		if err := b.Refresh(ctx); err != nil {
			return "", nil, tmuxError(err)
		}
		w = b.snapshot()
	}
	if sk != "" && (w == nil || w.BySess[sk] == nil) {
		return "", nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	if w == nil || w.ByAddr[addr] == nil {
		return "", nil, rex.NewError(rex.CodeNotFound, "block not found", 404)
	}
	if sk != "" && w.SessOf[addr] != sk {
		return "", nil, rex.NewError(rex.CodeNotFound, "block is not in the session", 404)
	}
	return addr, w, nil
}

// freshBlock reads the tmux server and returns the live block at addr.
func (b *Backend) freshBlock(ctx context.Context, addr string) (*ResolvedBlock, error) {
	if err := b.Refresh(ctx); err != nil {
		return nil, tmuxError(err)
	}
	if w := b.snapshot(); w != nil {
		if blk := w.ByAddr[addr]; blk != nil {
			return blk, nil
		}
	}
	return nil, rex.NewError(rex.CodeNotFound, "block not found", 404)
}

// Sizes.

// BlockSize reports the size of a pane.
func (b *Backend) BlockSize(ctx context.Context, t backend.BlockTarget) (backend.Size, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return backend.Size{}, err
	}
	if blk := w.ByAddr[addr]; blk != nil {
		if changed, _ := b.flushResize(ctx, blk.TmuxWindow); changed {
			w = b.snapshot()
		}
	}
	s := b.cellSize(t.BlockID)
	s.Cols, s.Rows = defaultCols, defaultRows
	if blk := w.ByAddr[addr]; blk != nil && blk.Pane.Width > 0 && blk.Pane.Height > 0 {
		s.Cols, s.Rows = uint16(blk.Pane.Width), uint16(blk.Pane.Height)
	}
	return s, nil
}

// Rex asks for the size of each block of a window on its own. Were each
// applied at once, a window of three panes would be resized three times,
// twice to sizes no block asked for, and its programs would redraw at each.
// So a window that needs a new size gets it once its blocks have stopped
// asking for resizeSettle, or resizeMax after the first asked.
const (
	resizeSettle = 20 * time.Millisecond
	resizeMax    = 60 * time.Millisecond
)

type pendingResize struct {
	addr  string // a pane of the window
	first time.Time
	timer *time.Timer
}

// ApplyBlockSize gives the pane's tmux window the size at which the panes
// have the sizes that Common was last asked to apply, with a cell for every
// separator. Floating panes have a window of their own and take the size as
// it is. A window that must change size gets it a moment later, with its
// other blocks' sizes; the change is then announced as tmux makes it.
func (b *Backend) ApplyBlockSize(ctx context.Context, t backend.BlockTarget, s backend.Size) (bool, error) {
	if s.Cols < 1 || s.Rows < 1 {
		return false, badRequest("a size needs columns and rows")
	}
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return false, err
	}
	blk, win := w.ByAddr[addr], w.ByWin[w.WinOf[addr]]
	if blk == nil || win == nil {
		return false, rex.NewError(rex.CodeNotFound, "block not found", 404)
	}
	b.mu.Lock()
	prev, had := b.sizes[t.BlockID]
	if !blk.Float && win.Zoomed && addr == win.Primary {
		b.zoomSizes[win.TmuxID] = s
		saved := prev
		saved.CellWidthPx, saved.CellHeightPx = s.CellWidthPx, s.CellHeightPx
		b.sizes[t.BlockID] = saved
	} else {
		b.sizes[t.BlockID] = s
	}
	b.mu.Unlock()
	cellsChanged := !had || prev.CellWidthPx != s.CellWidthPx || prev.CellHeightPx != s.CellHeightPx
	if ws, ok := b.rexSizeFor(w, addr); ok && (ws.cols != ws.curCols || ws.rows != ws.curRows) {
		b.queueResize(ws.target, addr)
		return false, nil
	}
	_, err = b.resizeFor(ctx, addr)
	return cellsChanged, err
}

// A rexSize is the size the tmux window of a pane needs for Rex.
type rexSize struct {
	target           string // the tmux window
	cols, rows       int
	curCols, curRows int
}

// rexSizeFor works out the size the pane's tmux window needs for the
// sizes its blocks last asked for.
func (b *Backend) rexSizeFor(w *World, addr string) (rexSize, bool) {
	if w == nil {
		return rexSize{}, false
	}
	blk, win := w.ByAddr[addr], w.ByWin[w.WinOf[addr]]
	if blk == nil || win == nil {
		return rexSize{}, false
	}
	var ws rexSize
	b.mu.Lock()
	if blk.Float {
		s, ok := b.sizes[b.IDs.Rex("block", addr)]
		b.mu.Unlock()
		if !ok {
			return rexSize{}, false
		}
		ws = rexSize{blk.TmuxWindow, int(s.Cols), int(s.Rows), blk.Pane.Width, blk.Pane.Height}
	} else if win.Zoomed {
		s, ok := b.zoomSizes[win.TmuxID]
		b.mu.Unlock()
		if !ok {
			return rexSize{}, false
		}
		ws = rexSize{win.TmuxID, int(s.Cols), int(s.Rows), win.Tmux.Width, win.Tmux.Height}
	} else {
		desired := map[string]backend.Size{}
		for _, tb := range win.tiledBlocks() {
			if d, ok := b.sizes[b.IDs.Rex("block", tb.Addr)]; ok {
				desired[tb.Addr] = d
			}
		}
		b.mu.Unlock()
		cols, rows, ok := targetWindowSize(cmp.Or(win.FullLayout, win.Layout), desired)
		if !ok {
			return rexSize{}, false
		}
		ws = rexSize{win.TmuxID, cols, rows, win.Tmux.Width, win.Tmux.Height}
	}
	if ws.cols < 1 || ws.rows < 1 || ws.cols > 65535 || ws.rows > 65535 {
		return rexSize{}, false
	}
	return ws, true
}

// queueResize gives the tmux window its size for Rex soon, with the sizes
// its blocks have asked for by then.
func (b *Backend) queueResize(target, addr string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if p := b.pending[target]; p != nil {
		p.addr = addr
		p.timer.Reset(max(min(resizeSettle, resizeMax-time.Since(p.first)), 0))
		return
	}
	p := &pendingResize{addr: addr, first: time.Now()}
	p.timer = time.AfterFunc(resizeSettle, func() {
		b.mu.Lock()
		mine := b.pending[target] == p
		if mine {
			delete(b.pending, target)
		}
		b.mu.Unlock()
		if mine {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := b.resizeFor(ctx, p.addr); err != nil {
				log.Printf("tmux resize %s: %v", target, err)
			}
		}
	})
	b.pending[target] = p
}

// flushResize gives the tmux window now the size it is about to get, and
// reports whether it changed.
func (b *Backend) flushResize(ctx context.Context, target string) (bool, error) {
	b.mu.Lock()
	p := b.pending[target]
	if p != nil {
		p.timer.Stop()
		delete(b.pending, target)
	}
	b.mu.Unlock()
	if p == nil {
		return false, nil
	}
	return b.resizeFor(ctx, p.addr)
}

// resizeFor gives the pane's tmux window the size its blocks asked for, and
// reports whether it changed. With a native client on the window, the side
// used last decides.
func (b *Backend) resizeFor(ctx context.Context, addr string) (bool, error) {
	b.resizeMu.Lock()
	defer b.resizeMu.Unlock()
	if b.isClosed() {
		return false, nil
	}
	w := b.snapshot()
	ws, ok := b.rexSizeFor(w, addr)
	if !ok {
		return false, nil
	}
	b.mu.Lock()
	prevWant, hadWant := b.rexWant[ws.target]
	b.rexWant[ws.target] = [2]int{ws.cols, ws.rows}
	if !hadWant || prevWant != [2]int{ws.cols, ws.rows} {
		// Only a new size counts as using the window: Rex asks again for
		// the size it wants after a native client takes the window.
		b.rexUsed[ws.target] = time.Now()
	}
	_, shared := b.natives[ws.target]
	hold, held := b.holds[ws.target]
	// tmux ignores the control client's size for a session a native
	// client is attached to, whatever window that client shows.
	sessNative := b.nativeSess[w.SessOf[addr]]
	b.mu.Unlock()
	if ws.cols == ws.curCols && ws.rows == ws.curRows {
		return false, nil
	}
	switch {
	case shared:
		b.arbitrate(ctx, ws.target)
		_ = b.Refresh(ctx)
	case b.hubFor(w.SessOf[addr]) != nil && ((held && hold.manual) || sessNative):
		// refresh-client -C would not apply: a new size for the hold, not
		// the window's own size and then Rex's, which its programs would
		// redraw at twice.
		if err := b.holdWindow(ctx, ws.target, [2]int{ws.cols, ws.rows}, false, true); err != nil {
			return false, err
		}
		_ = b.Refresh(ctx)
	case b.hubFor(w.SessOf[addr]) != nil:
		released := b.releaseWindowHold(ctx, ws.target)
		resized := b.resizeHubWindow(ctx, w.SessOf[addr], ws.target, ws.cols, ws.rows)
		if released || resized {
			_ = b.Refresh(ctx)
		}
		if cur := b.snapshot(); cur != nil {
			if now, ok := b.rexSizeFor(cur, addr); ok && (now.curCols != ws.cols || now.curRows != ws.rows) {
				if err := b.holdWindow(ctx, ws.target, [2]int{ws.cols, ws.rows}, false, true); err != nil {
					return false, err
				}
				_ = b.Refresh(ctx)
			}
		}
	default:
		if err := b.holdWindow(ctx, ws.target, [2]int{ws.cols, ws.rows}, true, false); err != nil {
			return false, err
		}
		_ = b.Refresh(ctx)
	}
	now, ok := b.rexSizeFor(b.snapshot(), addr)
	return ok && (now.curCols != ws.curCols || now.curRows != ws.curRows), nil
}

// OwnersChanged gives the session a new revision when a block's owner
// changes, since views report blocks[].owner.
func (b *Backend) OwnersChanged(sessionID string) {
	if sk, err := b.tmuxID(sessionID, "session"); err == nil {
		b.bump(sk)
	}
}

// Phase 1 calls.

func (b *Backend) ServerStatus(ctx context.Context, _ *server.Client) (*backend.ServerStatusResult, error) {
	if _, err := b.current(ctx); err != nil {
		return nil, tmuxError(err)
	}
	n := b.track.Sessions()
	rev, minRev := int64(rex.APIRevision), int64(rex.APIMinRevision)
	return &backend.ServerStatusResult{
		PID:            int64(os.Getpid()),
		InstanceID:     b.InstanceID(),
		HostID:         backend.Ptr(b.IDs.HostID),
		StartedAt:      b.epoch.UTC().Format(time.RFC3339),
		SessionCount:   int64(n),
		Tailscale:      &backend.Tailscale{State: "disabled"},
		APIRevision:    &rev,
		APIMinRevision: &minRev,
		Config:         backend.ServerStatusResultConfig{Generation: b.ConfigGeneration()},
		Listeners:      b.Listeners,
	}, nil
}

func (b *Backend) sessions(ctx context.Context) ([]backend.SessionInfo, error) {
	w, err := b.current(ctx)
	if err != nil {
		return nil, tmuxError(err)
	}
	out := make([]backend.SessionInfo, 0, len(w.Sessions))
	for _, s := range w.Sessions {
		out = append(out, backend.SessionInfo{SessionID: b.IDs.Rex("session", s.Key), Label: s.Label})
	}
	return out, nil
}

func (b *Backend) SessionList(ctx context.Context, _ *server.Client) (*backend.SessionListResult, error) {
	ss, err := b.sessions(ctx)
	if err != nil {
		return nil, err
	}
	return &backend.SessionListResult{Sessions: ss}, nil
}

func (b *Backend) view(ctx context.Context, sid string) (*backend.View, error) {
	sk, _, _, err := b.session(ctx, sid)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	m := b.viewModelLocked(sk)
	b.mu.Unlock()
	v, ok := b.track.View(m, sid)
	if !ok {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return &v, nil
}

func (b *Backend) SessionView(ctx context.Context, _ *server.Client, p *backend.SessionViewParams) (*backend.SessionViewResult, error) {
	return b.view(ctx, p.SessionID)
}

// attach attaches c to the sessions that are still there.
func (b *Backend) attach(ctx context.Context, c *server.Client, ids []string) ([]backend.AttachedSession, error) {
	out := []backend.AttachedSession{}
	seen := map[string]bool{}
	for _, sid := range ids {
		if seen[sid] {
			continue
		}
		seen[sid] = true
		v, err := b.view(ctx, sid)
		var re *rex.Error
		if errors.As(err, &re) && re.Code == rex.CodeSessionNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		b.Srv.Attach(c, sid)
		out = append(out, backend.AttachedSession{
			Session: backend.SessionInfo{SessionID: sid, Label: backend.Val(v.Label)},
			View:    *v,
		})
	}
	return out, nil
}

func (b *Backend) SessionAttach(ctx context.Context, c *server.Client, p *backend.SessionAttachParams) (*backend.SessionAttachResult, error) {
	if _, err := b.tmuxID(p.SessionID, "session"); err != nil {
		return nil, err
	}
	r, err := b.attach(ctx, c, []string{p.SessionID})
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+p.SessionID, 404)
	}
	return &backend.SessionAttachResult{ClientID: c.ID, View: r[0].View}, nil
}

// Terminal input.

func (b *Backend) writeTerminalInput(ctx context.Context, addr string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	b.usedByRex(ctx, b.tmuxWindowOf(addr))
	ran, err := b.withHub(b.sessionOfAddr(addr), func(h *sessionHub) error { return h.conn.SendBytes(ctx, addr, data) })
	if ran && !tmuxctl.IsNotSent(err) {
		return tmuxError(err) // input that may have reached the pane never goes twice
	}
	return tmuxError(b.D.SendBytes(ctx, addr, data))
}

func (b *Backend) sessionOfAddr(addr string) string {
	if w := b.snapshot(); w != nil {
		return w.SessOf[addr]
	}
	return ""
}

func (b *Backend) writeTerminalPaste(ctx context.Context, addr, text string) error {
	// Paste drops NULs, which set-buffer cannot hold, so a paste of NULs
	// alone has nothing to send.
	safe := strings.ReplaceAll(termcodec.SanitizePasteText(text), "\x00", "")
	if safe == "" {
		return nil
	}
	b.usedByRex(ctx, b.tmuxWindowOf(addr))
	ran, err := b.withHub(b.sessionOfAddr(addr), func(h *sessionHub) error { return h.conn.Paste(ctx, addr, []byte(safe)) })
	if ran && !tmuxctl.IsNotSent(err) {
		return tmuxError(err)
	}
	return tmuxError(b.D.Paste(ctx, addr, []byte(safe)))
}

func (b *Backend) TerminalWrite(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.TerminalWriteParams) (*backend.TerminalWriteResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if inner, ok := termcodec.UnwrapBracketedPaste(p.Data); ok {
		// Common pastes uploaded paths this way; whether the pane gets the
		// markers depends on what its program asked for.
		if err := b.writeTerminalPaste(ctx, addr, inner); err != nil {
			return nil, err
		}
		return &backend.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
	}
	if err := b.writeTerminalInput(ctx, addr, []byte(p.Data)); err != nil {
		return nil, err
	}
	return &backend.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (b *Backend) BlockEvent(ctx context.Context, _ *server.Client, p *backend.BlockEventParams) error {
	addr, _, err := b.checkBlockInSession(ctx, p.SessionID, p.BlockID)
	if err != nil {
		return err
	}
	if p.Event.Type == "paste" {
		ev, err := termcodec.ParsePasteEvent(p.Event.Payload)
		if err != nil {
			return err
		}
		return b.writeTerminalPaste(ctx, addr, ev.Text)
	}
	var mode termcodec.MouseMode
	if p.Event.Type == "mouse" || p.Event.Type == "wheel" {
		mode = b.paneMouseMode(addr)
	}
	seq, err := termcodec.EncodeBlockEvent(p.Event, mode, false)
	if err != nil || len(seq) == 0 {
		return err
	}
	return b.writeTerminalInput(ctx, addr, seq)
}

func (b *Backend) ClientKey(ctx context.Context, _ *server.Client, p *backend.ClientKeyParams) (*backend.ClientKeyResult, error) {
	var addr string
	if p.BlockID != nil && *p.BlockID != "" {
		a, _, err := b.checkBlockInSession(ctx, p.SessionID, *p.BlockID)
		if err != nil {
			return nil, err
		}
		addr = a
	} else {
		a, err := b.focusedAddr(ctx, p.SessionID, "")
		if err != nil {
			return nil, err
		}
		if a == "" {
			return &backend.ClientKeyResult{}, nil
		}
		addr = a
	}
	for _, chord := range p.Prefix {
		if err := b.writeTerminalInput(ctx, addr, termcodec.EncodeKeyChord(chord)); err != nil {
			return &backend.ClientKeyResult{}, err
		}
	}
	if err := b.writeTerminalInput(ctx, addr, termcodec.EncodeKey(termcodec.KeyEventFromAPI(p.Key))); err != nil {
		return &backend.ClientKeyResult{}, err
	}
	return &backend.ClientKeyResult{}, nil
}

// focusedAddr is the focused pane of a window, or of the session's active one.
func (b *Backend) focusedAddr(ctx context.Context, sid, wid string) (string, error) {
	sk, w, s, err := b.session(ctx, sid)
	if err != nil {
		return "", err
	}
	var wk string
	if wid != "" {
		if wk, err = b.tmuxID(wid, "window"); err != nil {
			return "", err
		}
	} else {
		b.mu.Lock()
		wk = b.active[sk]
		b.mu.Unlock()
		if wk == "" && len(s.Windows) > 0 {
			wk = s.Windows[0].Key
		}
	}
	win := w.ByWin[wk]
	if win == nil || win.SessionKey != sk {
		if wid != "" {
			return "", rex.NewError(rex.CodeNotFound, "window is not in the session", 404)
		}
		return "", rex.NewError(rex.CodeConflict, "session has no active window", 409)
	}
	b.mu.Lock()
	var focused string
	if ws := b.wins[wk]; ws != nil {
		focused = ws.Focused
	}
	b.mu.Unlock()
	if focused != "" && w.ByAddr[focused] != nil && w.WinOf[focused] == wk {
		return focused, nil
	}
	return win.Primary, nil
}
