package hc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

// Version is reported as server.version rex_version.
const Version = "herdrex-hc/0.1"

const watchSettle = 8 * time.Millisecond

// Backend serves a herdr-core (hc) daemon as a Rex host. It embeds
// backend.Common and overrides what hc can answer; register it with
// backend.Register before calling Refresh, Watch, or Poll.
type Backend struct {
	backend.Common

	HC           *hcctl.Client
	IDs          *backend.IDs
	ScopeMachine string             // "" unified, "local" local only, or remote machine name
	Notify       bool               // raise a desktop notification when an agent needs attention
	PersistDoc   bool               // best-effort save/load layout overlay via hc doc.get/doc.set
	Listeners    []backend.Listener // listener descriptions reported by server.status
	Files        backend.Files      // where the terminals' files are; nil for this machine
	Hostname     string             // the machine hc runs on, for pwd; "" for this one
	RemotePATH   string             // remote $PATH for path_prepend under --remote
	// Procs reads the path and ancestors of a foreground process on this
	// machine, once per process.
	Procs backend.Procs
	// Viewers serves viewer blocks: hc terminals running herdrex view.
	backend.Viewers

	home    string
	git     *backend.GitCache
	creator backend.Creator

	refreshMu sync.Mutex
	kick      chan struct{}
	epoch     time.Time
	asked     time.Duration
	stale     atomic.Int64
	watching  atomic.Bool

	docMu sync.Mutex // taken before mu when both are needed

	mu           sync.Mutex
	closed       bool
	world        *World
	track        *backend.Tracker
	wins         map[string]*windowState    // windowKey -> sticky BSP + floats + focus
	active       map[string]string          // sessionKey -> active windowKey
	pendingIDs   []pendingBinding           // newly created ids awaiting a fresh terminal list
	creatingSess map[string]int             // in-flight session.create reservations
	emptySess    map[string]ResolvedSession // sessionKey -> a session whose last window moved away, kept with none
	addrBorn     map[string]time.Duration   // "winKey\x00addr" -> spawn timestamp (refresh race guard)
	winBorn      map[string]time.Duration   // windowKey -> spawn timestamp
	sessBorn     map[string]time.Duration   // sessionKey -> spawn timestamp
	customLabels map[string]string          // sessionKey -> persisted custom label
	wantSessOrd  []string                   // user-requested session ordering (session.move)
	winOrd       map[string][]string        // sessionKey -> custom window ordering
	themes       map[string]map[string]any
	statuses     map[string]statusState
	sizes        map[string]backend.Size // block id -> size Common last applied
	machinePaths map[string]string       // remote machine name -> cached $PATH
	docVer       uint64
	docGen       uint64
	docDirty     bool
	docTimer     *time.Timer

	hubMu     sync.Mutex // taken before mu when both are needed
	hubClosed bool
	hubs      map[string]*termHub
	hubTurns  map[string]chan struct{}
}

var (
	_ backend.Backend      = (*Backend)(nil)
	_ backend.Sizer        = (*Backend)(nil)
	_ backend.OwnerWatcher = (*Backend)(nil)
	_ backend.FileSource   = (*Backend)(nil)
)

// New constructs a Backend serving hcClient. coreID (from hc.Hello) and
// scopeMachine combine to form a deterministic HostID so Rex.app keeps
// distinct hosts apart and preserves session/window/block IDs across restarts.
func New(hcClient *hcctl.Client, coreID, scopeMachine string) *Backend {
	if coreID == "" {
		coreID = "hc-default"
	}
	hostKey := "hc/" + coreID + "/" + cmp.Or(scopeMachine, "all")
	ids := backend.NewIDs(hostKey)
	home, _ := os.UserHomeDir()
	b := &Backend{
		HC:           hcClient,
		IDs:          ids,
		ScopeMachine: scopeMachine,
		Notify:       true,
		PersistDoc:   true,
		home:         home,
		git:          backend.NewGitCache(),
		creator:      backend.TerminalCreator(ids.HostID),
		kick:         make(chan struct{}, 1),
		epoch:        time.Now(),
		wins:         map[string]*windowState{},
		active:       map[string]string{},
		creatingSess: map[string]int{},
		emptySess:    map[string]ResolvedSession{},
		addrBorn:     map[string]time.Duration{},
		winBorn:      map[string]time.Duration{},
		sessBorn:     map[string]time.Duration{},
		customLabels: map[string]string{},
		winOrd:       map[string][]string{},
		themes:       map[string]map[string]any{},
		statuses:     map[string]statusState{},
		sizes:        map[string]backend.Size{},
		machinePaths: map[string]string{},
		hubs:         map[string]*termHub{},
		hubTurns:     map[string]chan struct{}{},
	}
	b.InitViewers(b)
	b.track = backend.NewTracker(b.Owner, backend.TrackerOptions{})
	b.Version, b.HostID = Version, ids.HostID
	return b
}

// SetHome sets the home directory of the machine hc runs on, where new
// terminals start by default; New takes this machine's. Setting "" clears
// the local home (used under --remote before probing the remote host).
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

const defaultRemotePATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func (b *Backend) machinePath(ctx context.Context, machine string) string {
	if machine == "" {
		if b.Files != nil {
			return cmp.Or(b.RemotePATH, defaultRemotePATH)
		}
		return os.Getenv("PATH")
	}
	b.mu.Lock()
	if p, ok := b.machinePaths[machine]; ok {
		b.mu.Unlock()
		return p
	}
	b.mu.Unlock()
	ectx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// A marked line keeps a login banner or rc-file output out of $PATH.
	res, err := b.HC.Exec(ectx, hcctl.ExecParams{
		On:      machine,
		Argv:    []string{"sh", "-c", `printf '\n` + pathMarker + `%s\n' "$PATH"`},
		Timeout: 3,
	})
	if err != nil || res.TimedOut || res.Code == nil || *res.Code != 0 {
		return defaultRemotePATH // not cached: the next call asks again
	}
	pathVal := markedPath(res.Stdout)
	if pathVal == "" {
		return defaultRemotePATH
	}
	b.mu.Lock()
	b.machinePaths[machine] = pathVal
	b.mu.Unlock()
	return pathVal
}

const pathMarker = "herdrex-path:"

// markedPath is the value on the last line of out that starts with
// pathMarker, or "".
func markedPath(out []byte) string {
	val := ""
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), pathMarker); ok {
			val = strings.TrimSpace(v)
		}
	}
	return val
}

// Close releases all open terminal hubs and pending timers, flushing any
// pending layout overlay changes best-effort.
func (b *Backend) Close() {
	b.mu.Lock()
	b.closed = true
	if b.docTimer != nil {
		b.docTimer.Stop()
		b.docTimer = nil
	}
	dirty := b.docDirty && b.PersistDoc
	b.mu.Unlock()
	if dirty {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		b.flushLayoutDoc(ctx)
		cancel()
	}
	b.closeAllHubs()
	b.CloseUploads()
}

func (b *Backend) since() time.Duration { return time.Since(b.epoch) }

func (b *Backend) rev(sk string) int64 { return b.track.Rev(b.IDs.Rex("session", sk)) }

func (b *Backend) markBornLocked(sessKey, winKey, addr string) {
	now := b.since()
	if sessKey != "" {
		b.sessBorn[sessKey] = now
	}
	if winKey != "" {
		b.winBorn[winKey] = now
	}
	if winKey != "" && addr != "" {
		b.addrBorn[winKey+"\x00"+addr] = now
	}
}

// BlockSessionID returns the session of a block in the last snapshot.
func (b *Backend) BlockSessionID(blockID string) string {
	addr, err := b.hcID(blockID, "block")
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

func (b *Backend) docName() string {
	if b.ScopeMachine == "" || b.ScopeMachine == "local" {
		return "herdrex"
	}
	return "herdrex-" + b.ScopeMachine
}

// loadLayoutDoc restores persisted layout overlay from hc's core document
// store on first refresh (best-effort; errors are ignored), preserving any
// in-memory state already created before the doc loaded.
func (b *Backend) loadLayoutDoc(ctx context.Context) {
	if !b.PersistDoc {
		return
	}
	b.docMu.Lock()
	defer b.docMu.Unlock()

	res, err := b.HC.DocGet(ctx, b.docName(), "")
	if err != nil || res.Version == 0 || len(res.Value) == 0 || string(res.Value) == "null" {
		return
	}
	var doc layoutDoc
	if json.Unmarshal(res.Value, &doc) != nil {
		return
	}
	b.mu.Lock()
	b.docVer = res.Version
	for k, ws := range doc.Windows {
		if ws != nil {
			if _, exists := b.wins[k]; !exists {
				b.wins[k] = ws
			}
		}
	}
	for k, w := range doc.Active {
		if _, exists := b.active[k]; !exists {
			b.active[k] = w
		}
	}
	for k, lbl := range doc.CustomLabels {
		if _, exists := b.customLabels[k]; !exists && lbl != "" {
			b.customLabels[k] = lbl
		}
	}
	if len(b.wantSessOrd) == 0 && len(doc.WantSessOrd) > 0 {
		b.wantSessOrd = slices.Clone(doc.WantSessOrd)
	}
	for k, ord := range doc.WinOrd {
		if _, exists := b.winOrd[k]; !exists && len(ord) > 0 {
			b.winOrd[k] = slices.Clone(ord)
		}
	}
	b.mu.Unlock()
}

func (b *Backend) scheduleDocSave() {
	if !b.PersistDoc {
		return
	}
	b.mu.Lock()
	b.docDirty = true
	b.docGen++
	if !b.closed {
		b.armDocTimerLocked(400 * time.Millisecond)
	}
	b.mu.Unlock()
}

func (b *Backend) armDocTimerLocked(d time.Duration) {
	if b.docTimer == nil {
		b.docTimer = time.AfterFunc(d, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			b.flushLayoutDoc(ctx)
		})
	} else {
		b.docTimer.Reset(d)
	}
}

func (b *Backend) snapshotLayoutDocLocked() (layoutDoc, uint64, uint64, bool) {
	if !b.docDirty {
		return layoutDoc{}, b.docVer, b.docGen, false
	}
	doc := layoutDoc{
		Windows:      make(map[string]*windowState, len(b.wins)),
		Active:       make(map[string]string, len(b.active)),
		CustomLabels: make(map[string]string, len(b.customLabels)),
		WantSessOrd:  slices.Clone(b.wantSessOrd),
	}
	for k, ws := range b.wins {
		doc.Windows[k] = ws.clone()
	}
	maps.Copy(doc.Active, b.active)
	maps.Copy(doc.CustomLabels, b.customLabels)
	if len(b.winOrd) > 0 {
		doc.WinOrd = make(map[string][]string, len(b.winOrd))
		for k, ord := range b.winOrd {
			if len(ord) > 0 {
				doc.WinOrd[k] = slices.Clone(ord)
			}
		}
	}
	return doc, b.docVer, b.docGen, true
}

func (b *Backend) flushLayoutDoc(ctx context.Context) {
	b.docMu.Lock()
	defer b.docMu.Unlock()

	b.mu.Lock()
	doc, ver, gen, dirty := b.snapshotLayoutDocLocked()
	b.mu.Unlock()
	if !dirty {
		return
	}

	res, err := b.HC.DocSet(ctx, hcctl.DocSetParams{
		Name:    b.docName(),
		Version: ver,
		Value:   doc,
	})
	if err == nil {
		b.mu.Lock()
		b.docVer = res.Version
		if b.docGen == gen {
			b.docDirty = false
		}
		b.mu.Unlock()
		return
	}
	// Retry once on CAS version conflict with a fresh snapshot.
	if cur, gerr := b.HC.DocGet(ctx, b.docName(), ""); gerr == nil {
		b.mu.Lock()
		doc, _, gen, dirty = b.snapshotLayoutDocLocked()
		b.mu.Unlock()
		if !dirty {
			return
		}
		if res2, serr := b.HC.DocSet(ctx, hcctl.DocSetParams{
			Name:    b.docName(),
			Version: cur.Version,
			Value:   doc,
		}); serr == nil {
			b.mu.Lock()
			b.docVer = res2.Version
			if b.docGen == gen {
				b.docDirty = false
			}
			b.mu.Unlock()
			return
		}
	}
	// Re-arm timer on transient failure so edits are retried.
	b.mu.Lock()
	if b.docDirty && !b.closed {
		b.armDocTimerLocked(2 * time.Second)
	}
	b.mu.Unlock()
}

// Refresh fetches live terminals and machines from hc, resolves the four-level
// topology, reconciles sticky layouts, and emits fine-grained Rex events.
func (b *Backend) Refresh(ctx context.Context) error {
	return b.refreshAfter(ctx, -1)
}

func (b *Backend) refreshAfter(ctx context.Context, t time.Duration) error {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	if b.asked > t && t >= 0 {
		return nil
	}
	asked := b.since()
	list, err := b.HC.List(ctx, false)
	if err != nil {
		return err
	}
	machines := list.Machines
	if len(machines) == 0 {
		if ms, merr := b.HC.Machines(ctx); merr == nil {
			machines = ms
		}
	}
	prev := b.snapshot()
	if prev == nil {
		b.loadLayoutDoc(ctx)
	}

	localGit := b.git
	if b.Files != nil {
		localGit = nil
	}
	world := Resolve(list.Terminals, machines, b.ScopeMachine, b.homeDir(), localGit, b.viewerSocket)
	b.asked = asked
	// Every block tries its persisted ids: a block whose label is invalid or
	// conflicts with another binding does not mask a valid one later in the
	// session.
	for _, s := range world.Sessions {
		for _, win := range s.Windows {
			for _, blk := range win.Blocks {
				if bid := blk.Terminal.Labels["rex.block_id"]; bid != "" {
					b.IDs.Bind("block", blk.Addr, bid)
				}
				if id := blk.Terminal.Labels["rex.session_id"]; id != "" {
					b.IDs.Bind("session", s.Key, id)
				}
			}
		}
	}

	exits := b.exits(ctx, prev, world)
	// Read each new local process's paths and ancestors before the lock, so
	// that the model finds them read.
	for _, blk := range world.ByAddr {
		if fg := blk.Terminal.Foreground; fg != nil && b.local(blk.Terminal) && blk.Kind.Creator != rex.ViewerCreator {
			b.Procs.Fill(&backend.Child{PID: int64(fg.PID), Name: fg.Name}, int64(blk.Terminal.PID))
		}
	}

	b.mu.Lock()
	b.keepEmptyLocked(world)
	for sk, lbl := range b.customLabels {
		if s := world.BySess[sk]; s != nil && lbl != "" {
			s.Label = lbl
			s.HasCustom = true
		}
	}
	b.applyOrderingLocked(world)
	b.reconcileLayoutsLocked(world, asked)
	gone := b.resolvePendingLocked(world, asked)
	b.world = world
	events := b.track.Apply(b.modelLocked(), func(block string) (*backend.ChildExited, bool) {
		ce, ok := exits[block]
		return &ce, ok
	})
	b.mu.Unlock()
	for _, block := range gone {
		b.ForgetBlock(block)
	}
	if prev == nil {
		return nil
	}
	if b.Srv != nil {
		events.Send(b.Srv)
		b.sendStatusChanges(prev, world)
	}
	b.forgetClosed(prev, world)
	return nil
}

type pendingBinding struct {
	kind, native, id string
	at               time.Duration
}

// A terminal that exited before its first snapshot is invisible to
// forgetClosed. Only a list requested after publication can confirm its exit.
func (b *Backend) resolvePendingLocked(w *World, asked time.Duration) []string {
	var gone []string
	b.pendingIDs = slices.DeleteFunc(b.pendingIDs, func(p pendingBinding) bool {
		if p.at >= asked {
			return false
		}
		if p.kind == "session" {
			if w.BySess[p.native] == nil && (b.world == nil || b.world.BySess[p.native] == nil) {
				b.IDs.UnbindIf("session", p.native, p.id)
			}
		} else if w.ByAddr[p.native] == nil && (b.world == nil || b.world.ByAddr[p.native] == nil) && b.IDs.UnbindIf("block", p.native, p.id) {
			delete(b.themes, p.id)
			delete(b.sizes, p.id)
			delete(b.statuses, p.native)
			gone = append(gone, p.id)
		}
		return true
	})
	return gone
}

// keepEmptyLocked adds to w each session whose last window moved to another
// session, with no windows, as native Rex keeps it until session.destroy. A
// session that has terminals again needs keeping no more.
func (b *Backend) keepEmptyLocked(w *World) {
	added := false
	for sk, s := range b.emptySess {
		if w.BySess[sk] != nil {
			delete(b.emptySess, sk)
			continue
		}
		s.Windows = nil
		w.BySess[sk] = &s
		w.Sessions = append(w.Sessions, &s)
		added = true
	}
	if added {
		slices.SortStableFunc(w.Sessions, compareSessions)
	}
}

// applyOrderingLocked respects user-reordered sessions (session.move) and
// windows (session.move_window) while appending new ones deterministically.
func (b *Backend) applyOrderingLocked(w *World) {
	if len(b.wantSessOrd) > 0 && len(w.Sessions) > 1 {
		rank := make(map[string]int, len(b.wantSessOrd))
		for i, sk := range b.wantSessOrd {
			rank[sk] = i
		}
		slices.SortStableFunc(w.Sessions, func(a, b *ResolvedSession) int {
			ra, oka := rank[a.Key]
			rb, okb := rank[b.Key]
			switch {
			case oka && okb:
				return cmp.Compare(ra, rb)
			case oka:
				return -1
			case okb:
				return 1
			default:
				return 0
			}
		})
	}
	for _, s := range w.Sessions {
		if ord := b.winOrd[s.Key]; len(ord) > 0 && len(s.Windows) > 1 {
			rank := make(map[string]int, len(ord))
			for i, wk := range ord {
				rank[wk] = i
			}
			slices.SortStableFunc(s.Windows, func(a, b *ResolvedWindow) int {
				ra, oka := rank[a.Key]
				rb, okb := rank[b.Key]
				switch {
				case oka && okb:
					return cmp.Compare(ra, rb)
				case oka:
					return -1
				case okb:
					return 1
				default:
					return 0
				}
			})
		}
	}
}

func (b *Backend) reconcileLayoutsLocked(w *World, asked time.Duration) {
	for _, s := range w.Sessions {
		active := b.active[s.Key]
		activeValid := false
		for _, win := range s.Windows {
			ws := b.wins[win.Key]
			if ws == nil {
				ws = &windowState{}
				b.wins[win.Key] = ws
			}
			ws.reconcileAt(win, asked, b.addrBorn)
			if win.Key == active {
				activeValid = true
			}
		}
		if !activeValid && len(s.Windows) > 0 && b.winBorn[active] <= asked {
			b.active[s.Key] = s.Windows[0].Key
		}
	}
	for wk := range b.wins {
		if w.ByWin[wk] != nil {
			delete(b.winBorn, wk)
			continue
		}
		if b.winBorn[wk] <= asked {
			delete(b.wins, wk)
			delete(b.winBorn, wk)
		}
	}
	for sk := range b.active {
		if w.BySess[sk] != nil {
			delete(b.sessBorn, sk)
			continue
		}
		if b.sessBorn[sk] <= asked {
			delete(b.active, sk)
			delete(b.sessBorn, sk)
		}
	}
	for key, born := range b.addrBorn {
		if born <= asked {
			delete(b.addrBorn, key)
			continue
		}
		if idx := strings.LastIndexByte(key, 0); idx > 0 {
			wk, addr := key[:idx], key[idx+1:]
			if w.WinOf[addr] == wk {
				delete(b.addrBorn, key)
			}
		}
	}
}

// bump gives the session a new revision after a change that hc does not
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
		log.Printf("hc refresh: %v", err)
	}
	if !b.track.Alive(sid) {
		return max(before, floor)
	}
	if r := b.track.Rev(sid); r != before {
		return r
	}
	return b.bump(sk)
}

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
				log.Printf("hc poll: %v", err)
			}
			cancel()
		}
	}
}

// Watch subscribes to hc live fact events and coalesces bursts into Refresh calls.
func (b *Backend) Watch(ctx context.Context) {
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
				log.Printf("hc watch refresh: %v", err)
			}
			cancel()
		}
	}()

	backoff := 100 * time.Millisecond
	for ctx.Err() == nil {
		sub, err := b.HC.Subscribe(ctx, hcctl.SubscribeParams{})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("hc events.subscribe: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 5*time.Second)
			continue
		}
		backoff = 100 * time.Millisecond
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		refreshErr := b.Refresh(cctx)
		cancel()
		if refreshErr == nil {
			b.watching.Store(true)
		}
		for {
			_, err := sub.Next(ctx)
			if err != nil {
				break
			}
			b.requestRefresh()
		}
		_ = sub.Close()
		b.watching.Store(false)
	}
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

// hcError translates an hc RPC error into a Rex error.
func hcError(err error) error {
	if err == nil {
		return nil
	}
	var re *rex.Error
	if errors.As(err, &re) {
		return err
	}
	if hcctl.IsNotFound(err) {
		return rex.NewError(rex.CodeNotFound, err.Error(), 404)
	}
	return rex.NewError(rex.CodeConflict, err.Error(), 400)
}

func badRequest(msg string) error { return rex.NewError(rex.CodeBadRequest, msg, 400) }

func notSupported(msg string) error { return rex.NewError(rex.CodeNotSupported, msg, 400) }

// Lookups.

func (b *Backend) hcID(rexID, kind string) (string, error) {
	if h, ok := b.IDs.Native(rexID); ok && b.IDs.Rex(kind, h) == rexID {
		return h, nil
	}
	code := rex.CodeNotFound
	if kind == "session" {
		code = rex.CodeSessionNotFound
	}
	return "", rex.NewError(code, "unknown "+kind+" "+rexID, 404)
}

func (b *Backend) session(ctx context.Context, sid string) (string, *World, *ResolvedSession, error) {
	sk, err := b.hcID(sid, "session")
	if err != nil {
		return "", nil, nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", nil, nil, hcError(err)
	}
	if w == nil || w.BySess[sk] == nil {
		if err := b.Refresh(ctx); err != nil {
			return "", nil, nil, hcError(err)
		}
		w = b.snapshot()
	}
	if w == nil || w.BySess[sk] == nil {
		return "", nil, nil, rex.NewError(rex.CodeSessionNotFound, "unknown session "+sid, 404)
	}
	return sk, w, w.BySess[sk], nil
}

// checkBlockInSession resolves blockID to its hc address and, when sid != "",
// validates that sid names a live session and that the block belongs to it.
func (b *Backend) checkBlockInSession(ctx context.Context, sid, blockID string) (string, *World, error) {
	var sk string
	var err error
	if sid != "" {
		if sk, err = b.hcID(sid, "session"); err != nil {
			return "", nil, err
		}
	}
	addr, err := b.hcID(blockID, "block")
	if err != nil {
		return "", nil, err
	}
	w, err := b.current(ctx)
	if err != nil {
		return "", nil, hcError(err)
	}
	if w == nil || w.ByAddr[addr] == nil || (sk != "" && (w.BySess[sk] == nil || w.SessOf[addr] != sk)) {
		if err := b.Refresh(ctx); err != nil {
			return "", nil, hcError(err)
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

func (b *Backend) freshTerminal(ctx context.Context, addr string) (hcctl.Terminal, error) {
	t, err := b.HC.Get(ctx, addr)
	if err != nil {
		return hcctl.Terminal{}, hcError(err)
	}
	return t, nil
}

// Phase 1 calls.

func (b *Backend) ServerStatus(ctx context.Context, _ *server.Client) (*backend.ServerStatusResult, error) {
	if _, err := b.current(ctx); err != nil {
		return nil, hcError(err)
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
		return nil, hcError(err)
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
	if _, err := b.hcID(p.SessionID, "session"); err != nil {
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

func (b *Backend) writeTerminalInput(ctx context.Context, addr, block string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	h, _, err := b.ensureHub(ctx, addr, block, false)
	if err != nil {
		return hcError(err)
	}
	if err := h.writeInput(data); err != nil {
		return hcError(err)
	}
	return nil
}

func (b *Backend) writeTerminalPaste(ctx context.Context, addr, block, text string) error {
	if text == "" {
		return nil
	}
	h, _, err := b.ensureHub(ctx, addr, block, false)
	if err != nil {
		return hcError(err)
	}
	h.waitPrimed(ctx)
	if err := h.writeInput(termcodec.EncodePasteFor(text, h.reportsBracketedPaste())); err != nil {
		return hcError(err)
	}
	return nil
}

func (b *Backend) TerminalWrite(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.TerminalWriteParams) (*backend.TerminalWriteResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if inner, ok := termcodec.UnwrapBracketedPaste(p.Data); ok {
		// Common pastes uploaded paths wrapped in bracketed paste markers;
		// unwrap and re-encode according to the terminal's DECSET 2004 state.
		if err := b.writeTerminalPaste(ctx, addr, t.BlockID, inner); err != nil {
			return nil, err
		}
		return &backend.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
	}
	if err := b.writeTerminalInput(ctx, addr, t.BlockID, []byte(p.Data)); err != nil {
		return nil, err
	}
	return &backend.TerminalWriteResult{BytesWritten: int64(len(p.Data))}, nil
}

func (b *Backend) BlockEvent(ctx context.Context, _ *server.Client, p *backend.BlockEventParams) error {
	addr, _, err := b.checkBlockInSession(ctx, p.SessionID, p.BlockID)
	if err != nil {
		return err
	}
	if p.Event.Type == "focus" {
		ev, err := termcodec.ParseFocusEvent(p.Event.Payload)
		if err != nil {
			return err
		}
		if h := b.hub(addr); h != nil {
			_ = h.stream.Focus(ev.IsFocused())
		}
		return nil
	}
	var mode termcodec.MouseMode
	var bracketed bool
	switch p.Event.Type {
	case "paste", "mouse", "wheel":
		h, _, err := b.ensureHub(ctx, addr, p.BlockID, false)
		if err != nil {
			return hcError(err)
		}
		h.waitPrimed(ctx)
		mode = h.mouseMode()
		bracketed = h.reportsBracketedPaste()
	}
	seq, err := termcodec.EncodeBlockEvent(p.Event, mode, bracketed)
	if err != nil || len(seq) == 0 {
		return err
	}
	return b.writeTerminalInput(ctx, addr, p.BlockID, seq)
}

func (b *Backend) ClientKey(ctx context.Context, _ *server.Client, p *backend.ClientKeyParams) (*backend.ClientKeyResult, error) {
	var addr, block string
	if p.BlockID != nil && *p.BlockID != "" {
		a, _, err := b.checkBlockInSession(ctx, p.SessionID, *p.BlockID)
		if err != nil {
			return nil, err
		}
		addr, block = a, *p.BlockID
	} else {
		a, err := b.focusedAddr(ctx, p.SessionID, "")
		if err != nil {
			return nil, err
		}
		if a == "" {
			return &backend.ClientKeyResult{}, nil
		}
		addr, block = a, b.IDs.Rex("block", a)
	}
	for _, chord := range p.Prefix {
		if err := b.writeTerminalInput(ctx, addr, block, termcodec.EncodeKeyChord(chord)); err != nil {
			return &backend.ClientKeyResult{}, err
		}
	}
	if err := b.writeTerminalInput(ctx, addr, block, termcodec.EncodeKey(termcodec.KeyEventFromAPI(p.Key))); err != nil {
		return &backend.ClientKeyResult{}, err
	}
	return &backend.ClientKeyResult{}, nil
}

func (b *Backend) focusedAddr(ctx context.Context, sid, wid string) (string, error) {
	sk, w, s, err := b.session(ctx, sid)
	if err != nil {
		return "", err
	}
	var wk string
	if wid != "" {
		if wk, err = b.hcID(wid, "window"); err != nil {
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
