package hcbridge

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/elonnzhang/herdrex/internal/model"
	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

//go:embed rex-help.json
var rexHelp []byte

// Version is reported as server.version rex_version.
const Version = "herdrex-hc/0.1"

const watchSettle = 8 * time.Millisecond

// Bridge exposes a herdr-core (hc) instance (or one scoped machine in
// --multi-host mode) as a Rex server.
type Bridge struct {
	HC           *hc.Client
	IDs          *model.IDs
	ScopeMachine string // "" unified, "local", or specific remote machine name
	Notify       bool
	PersistDoc   bool             // best-effort save/load layout overlay via hc doc.get/doc.set ("herdrex")
	Listeners    []map[string]any // listener descriptions reported by server.status

	srv  *rexsvr.Server
	home string
	git  *gitCache

	refreshMu sync.Mutex
	kick      chan struct{}
	epoch     time.Time
	asked     time.Duration
	stale     atomic.Int64
	watching  atomic.Bool

	docMu sync.Mutex // taken before mu when both needed

	mu             sync.Mutex
	closed         bool
	world          *World
	sigs           map[string]string        // sessionKey -> view signature
	revs           map[string]int           // sessionKey -> Rex view revision
	wins           map[string]*windowState  // windowKey -> sticky BSP + floats + focus
	active         map[string]string        // sessionKey -> active windowKey
	emittedActive  map[string]string        // sessionKey -> last emitted active windowKey
	clientSess     map[string]string        // clientID -> last focused sessionKey
	creatingSess   map[string]int           // in-flight session.create reservations
	addrBorn       map[string]time.Duration // "winKey\x00addr" -> spawn timestamp (for refresh race guard)
	winBorn        map[string]time.Duration // windowKey -> spawn timestamp
	sessBorn       map[string]time.Duration // sessionKey -> spawn timestamp
	customLabels   map[string]string        // sessionKey -> persisted custom label
	wantSessOrd    []string                 // user-requested session ordering (session.move)
	emittedSessOrd []string                 // last emitted session ordering (emitSessionMoves)
	winOrd         map[string][]string      // sessionKey -> custom window ordering
	owners         map[string]string        // block_id -> client_id
	desired        map[string][]desiredSize
	themes         map[string]map[string]any // block_id -> last set_theme
	procs          map[string]procState      // block_id -> last process_changed
	statuses       map[string]statusState    // addr -> last OSC 7501 status
	configGen      int                       // server.config_reload generation counter
	docVer         uint64
	docGen         uint64
	docDirty       bool
	docTimer       *time.Timer

	hubMu     sync.Mutex // taken before mu when both needed
	hubClosed bool
	hubs      map[string]*termHub
	hubTurns  map[string]chan struct{}

	upMu    sync.Mutex
	uploads map[string]*uploadBatch

	performMu     sync.Mutex
	performCalls  map[string]*pendingPerform
	performQueues map[string]chan struct{}

	nextRev  int
	instance string
}

// New constructs a Bridge serving hcClient. coreID (from hc.Hello) and
// scopeMachine combine to form a deterministic HostID so Rex.app keeps
// distinct hosts apart and preserves session/window/block IDs across restarts.
func New(hcClient *hc.Client, coreID, scopeMachine string) *Bridge {
	if coreID == "" {
		coreID = "hc-default"
	}
	hostKey := "hc/" + coreID + "/" + cmp.Or(scopeMachine, "all")
	home, _ := os.UserHomeDir()
	b := &Bridge{
		HC:            hcClient,
		IDs:           model.NewIDs(hostKey),
		ScopeMachine:  scopeMachine,
		Notify:        true,
		PersistDoc:    true,
		srv:           rexsvr.New(),
		home:          home,
		git:           newGitCache(),
		kick:          make(chan struct{}, 1),
		epoch:         time.Now(),
		sigs:          map[string]string{},
		revs:          map[string]int{},
		wins:          map[string]*windowState{},
		active:        map[string]string{},
		emittedActive: map[string]string{},
		clientSess:    map[string]string{},
		creatingSess:  map[string]int{},
		addrBorn:      map[string]time.Duration{},
		winBorn:       map[string]time.Duration{},
		sessBorn:      map[string]time.Duration{},
		customLabels:  map[string]string{},
		winOrd:        map[string][]string{},
		owners:        map[string]string{},
		desired:       map[string][]desiredSize{},
		themes:        map[string]map[string]any{},
		procs:         map[string]procState{},
		statuses:      map[string]statusState{},
		configGen:     1,
		hubs:          map[string]*termHub{},
		hubTurns:      map[string]chan struct{}{},
		uploads:       map[string]*uploadBatch{},
		performCalls:  map[string]*pendingPerform{},
		performQueues: map[string]chan struct{}{},
		nextRev:       max(int(time.Now().UnixMilli()), 1),
		instance:      uuid.NewString(),
	}
	b.srv.Trace = os.Getenv("HERDREX_TRACE") != ""
	b.srv.Data = b.dataSource
	b.srv.OnDisconnect = func(c *rexsvr.Client) {
		b.forgetClient(c.ID)
		b.release(c)
		b.dropUploads(c.ID)
		b.failPerformFor(c.ID)
	}
	b.srv.OnDetach = func(c *rexsvr.Client, sid string) {
		b.releaseSession(c, sid)
		if sk, err := b.hcID(sid, "session"); err == nil {
			b.dropSessionUploads(c.ID, sk)
			b.clearClientSess(c.ID, sk)
		}
	}
	for name, h := range handlers {
		if idempotent[name] {
			b.srv.HandleIdempotent(name, since[name], b.method(h))
		} else {
			b.srv.HandleSince(name, since[name], b.method(h))
		}
	}
	if err := b.srv.SetHelp(rexHelp); err != nil {
		panic(err)
	}
	return b
}

// Handler returns the HTTP handler serving /api/control, /api/data, and /api/help.
func (b *Bridge) Handler() http.Handler { return b.srv }

// Close releases all open terminal hubs and pending timers, flushing any
// pending layout overlay changes best-effort.
func (b *Bridge) Close() {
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
	b.dropAllUploads()
}

func (b *Bridge) since() time.Duration { return time.Since(b.epoch) }

func (b *Bridge) nextRevLocked(sk string) int {
	b.nextRev++
	if cur := b.revs[sk]; cur >= b.nextRev {
		b.nextRev = cur + 1
	}
	b.revs[sk] = b.nextRev
	return b.nextRev
}

func (b *Bridge) markBornLocked(sessKey, winKey, addr string) {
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

func (b *Bridge) sessionIDForAddr(addr string) string {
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

func (b *Bridge) docName() string {
	if b.ScopeMachine == "" || b.ScopeMachine == "local" {
		return "herdrex"
	}
	return "herdrex-" + b.ScopeMachine
}

// loadLayoutDoc restores persisted layout overlay from hc's core document
// store on first refresh (best-effort; errors are ignored), preserving any
// in-memory state already created before the doc loaded.
func (b *Bridge) loadLayoutDoc(ctx context.Context) {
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
	b.mu.Unlock()
}

func (b *Bridge) scheduleDocSave() {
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

func (b *Bridge) armDocTimerLocked(d time.Duration) {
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

func (b *Bridge) snapshotLayoutDocLocked() (layoutDoc, uint64, uint64, bool) {
	if !b.docDirty {
		return layoutDoc{}, b.docVer, b.docGen, false
	}
	doc := layoutDoc{
		Windows:      make(map[string]*windowState, len(b.wins)),
		Active:       make(map[string]string, len(b.active)),
		CustomLabels: make(map[string]string, len(b.customLabels)),
	}
	for k, ws := range b.wins {
		doc.Windows[k] = ws.clone()
	}
	for k, v := range b.active {
		doc.Active[k] = v
	}
	for k, v := range b.customLabels {
		doc.CustomLabels[k] = v
	}
	return doc, b.docVer, b.docGen, true
}

func (b *Bridge) flushLayoutDoc(ctx context.Context) {
	b.docMu.Lock()
	defer b.docMu.Unlock()

	b.mu.Lock()
	doc, ver, gen, dirty := b.snapshotLayoutDocLocked()
	b.mu.Unlock()
	if !dirty {
		return
	}

	res, err := b.HC.DocSet(ctx, hc.DocSetParams{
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
		if res2, serr := b.HC.DocSet(ctx, hc.DocSetParams{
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
func (b *Bridge) Refresh(ctx context.Context) error {
	return b.refreshAfter(ctx, -1)
}

func (b *Bridge) refreshAfter(ctx context.Context, t time.Duration) error {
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
	b.mu.Lock()
	first := b.world == nil
	b.mu.Unlock()
	if first {
		b.loadLayoutDoc(ctx)
	}

	world := Resolve(list.Terminals, machines, b.ScopeMachine, b.home, b.git)
	b.asked = asked

	b.mu.Lock()
	prev := b.world
	for sk, lbl := range b.customLabels {
		if s := world.BySess[sk]; s != nil && lbl != "" {
			s.Label = lbl
			s.HasCustom = true
		}
	}
	b.applyOrderingLocked(world)
	b.reconcileLayoutsLocked(world, asked)
	sigs := b.computeSignaturesLocked(world)
	oldSigs := b.sigs
	b.world = world
	b.sigs = sigs

	var created, changed, destroyed []string
	for sk, sig := range sigs {
		if _, ok := oldSigs[sk]; !ok {
			b.nextRevLocked(sk)
			created = append(created, sk)
		} else if oldSigs[sk] != sig {
			b.nextRevLocked(sk)
			changed = append(changed, sk)
		}
	}
	for sk := range oldSigs {
		if _, ok := sigs[sk]; !ok {
			destroyed = append(destroyed, sk)
		}
	}
	b.mu.Unlock()

	b.registerIDs(world)
	if first {
		b.mu.Lock()
		b.emittedSessOrd = sessionKeys(world)
		b.seedInitialBlockStateLocked(world)
		b.mu.Unlock()
		return nil
	}

	b.emitDiffs(ctx, prev, world, created, changed, destroyed)
	b.forgetClosed(prev, world, destroyed)
	return nil
}

// applyOrderingLocked respects user-reordered sessions (session.move) and
// windows (session.move_window) while appending new ones deterministically.
func (b *Bridge) applyOrderingLocked(w *World) {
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

func (b *Bridge) reconcileLayoutsLocked(w *World, asked time.Duration) {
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
	// Prune stale window/session entries no longer live (preserving anything
	// spawned after this Refresh snapshot started).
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

func (b *Bridge) computeSignaturesLocked(w *World) map[string]string {
	out := make(map[string]string, len(w.Sessions))
	for _, s := range w.Sessions {
		v := b.buildViewLocked(w, s)
		v.Revision = 0
		raw, _ := json.Marshal(v)
		out[s.Key] = string(raw)
	}
	return out
}

func (b *Bridge) buildViewLocked(w *World, s *ResolvedSession) *rex.View {
	wins := make([]rex.Window, 0, len(s.Windows))
	for _, win := range s.Windows {
		ws := b.wins[win.Key]
		if ws == nil {
			ws = &windowState{}
			ws.reconcile(win)
			b.wins[win.Key] = ws
		}
		wins = append(wins, ws.buildRexWindow(b.IDs, win, b.owners))
	}
	var activeID *string
	if ak := b.active[s.Key]; ak != "" && w.ByWin[ak] != nil && w.ByWin[ak].SessionKey == s.Key {
		id := b.IDs.Rex("window", ak)
		activeID = &id
	} else if len(wins) > 0 {
		id := wins[0].WindowID
		activeID = &id
	}
	return &rex.View{
		Revision:       b.revs[s.Key],
		SessionID:      b.IDs.Rex("session", s.Key),
		Label:          s.Label,
		ActiveWindowID: activeID,
		Windows:        wins,
	}
}

func (b *Bridge) registerIDs(w *World) {
	for _, s := range w.Sessions {
		b.IDs.Rex("session", s.Key)
		for _, win := range s.Windows {
			b.IDs.Rex("window", win.Key)
			b.IDs.Rex("layer", win.Key)
			for _, blk := range win.Blocks {
				b.IDs.Rex("block", blk.Addr)
			}
		}
	}
}

func (b *Bridge) bump(sk string) int {
	b.mu.Lock()
	rev := b.nextRevLocked(sk)
	if b.world != nil {
		if s := b.world.BySess[sk]; s != nil {
			v := b.buildViewLocked(b.world, s)
			v.Revision = 0
			raw, _ := json.Marshal(v)
			b.sigs[sk] = string(raw)
		}
	}
	b.mu.Unlock()
	b.viewChanged(sk)
	return rev
}

func (b *Bridge) viewChanged(sk string) {
	sid := b.IDs.Rex("session", sk)
	b.mu.Lock()
	rev := b.revs[sk]
	b.mu.Unlock()
	b.srv.SessionEvent(sid, "session_view_changed", map[string]any{"revision": rev})
}

func (b *Bridge) settle(ctx context.Context, sk string) int {
	done := b.since()
	b.mu.Lock()
	before := b.revs[sk]
	floor := max(b.nextRev, 1)
	b.mu.Unlock()
	if err := b.refreshAfter(ctx, done); err != nil {
		log.Printf("hc refresh: %v", err)
	}
	b.mu.Lock()
	r := b.revs[sk]
	_, ok := b.sigs[sk]
	b.mu.Unlock()
	if !ok {
		return max(before, floor)
	}
	if r == before {
		return b.bump(sk)
	}
	return r
}

func (b *Bridge) snapshot() *World {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.world
}

func (b *Bridge) current(ctx context.Context) (*World, error) {
	if w := b.snapshot(); w != nil && b.watching.Load() {
		return w, nil
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, err
	}
	return b.snapshot(), nil
}

// Poll refreshes periodically as a safety net alongside Watch.
func (b *Bridge) Poll(ctx context.Context, every time.Duration) {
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
func (b *Bridge) Watch(ctx context.Context) {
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
		sub, err := b.HC.Subscribe(ctx, hc.SubscribeParams{})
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

func (b *Bridge) requestRefresh() {
	b.stale.Store(int64(b.since()))
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

func (b *Bridge) theme(block string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.themes[block]
}

// hcError translates an hc RPC error into a Rex error.
func hcError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*rex.Error); ok {
		return err
	}
	if hc.IsNotFound(err) {
		return rex.NewError("not_found", err.Error(), 404)
	}
	return rex.NewError("conflict", err.Error(), 400)
}
