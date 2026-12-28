package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcbackend "github.com/elonnzhang/herdrex/internal/backend/hc"
	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/util"
	"github.com/spf13/pflag"
)

const (
	defaultHCHost = "hc"
	testHCHost    = "hc-in-Rex"
)

const hcLong = `hc serves a herdr-core (hc) daemon as a Rex host, mapping hc's terminals,
launch folders, labels and parent-child trees into Rex sessions, windows and
blocks.

By default, one Rex host aggregates this machine and every non-temporary remote
machine from ` + "`hc machine ls`" + ` (remote sessions appear as @machine/session).
Pass --multi-host to serve this machine on the primary address and give each
non-temporary remote machine its own Rex host listener on a persisted port or
sibling Unix socket.`

const hcExample = `
  # serve local and remote hc terminals on one Rex host at 127.0.0.1:7389
  herdrex hc --add-host

  # serve over Tailscale (one QR code reaches local and remote hc machines)
  herdrex hc --ts --add-host=hc

  # serve each non-temporary hc machine as its own Rex host
  herdrex hc --multi-host --add-host=hc

  # connect via hc connect subprocess (e.g. to auto-wake a stopped core)
  herdrex hc --connect --hc-session default`

type hcOptions struct {
	options
	hcSocket  string
	hcSession string
	connect   bool
	multiHost bool
}

func (o *hcOptions) opts() *options { return &o.options }

func (o *hcOptions) info() hostInfo {
	return hostInfo{
		name:        "hc",
		title:       "herdr-core (hc)",
		defaultHost: defaultHCHost,
		port:        7389,
		socketFlag:  "hc-socket",
		backend:     registry.BackendHC,
		long:        hcLong,
		example:     hcExample,
		testLong: `test starts an isolated herdr-core (hc) server under /tmp, serves it as a Rex host and adds that host to your Rex hosts, so you can try the hc backend in Rex.app or with rex -S ` + testHCHost + ` without touching your own hc or Herdr.

Ctrl+C removes the Rex host (or restores an existing one), stops the isolated hc server and removes its files.`,
		remoteLong: "With --remote it talks to herdr-core on HOST through hc connect over the shared SSH connection: by default the session hc picks there, or --hc-session NAME, or SOCKET (--hc-socket). --new, --connect and --multi-host cannot be used with --remote.",
		remoteExample: `

  # serve the hc session work on another machine, here on 127.0.0.1:17389
  herdrex hc --remote ssh://you@box --hc-session work`,
	}
}

func (o *hcOptions) addFlags(f *pflag.FlagSet) {
	f.StringVar(&o.hcSocket, "hc-socket", "", "herdr-core Unix socket path (default: $HC_SOCKET, then $XDG_STATE_HOME/herdr-core/<session>/<session>.sock);\nwith --remote, on that host (default: the one hc connect finds there)")
	f.StringVar(&o.hcSession, "hc-session", "", "herdr-core session name (default: $HC_SESSION, then \"default\"); with --remote, on that host\n(default: the one hc connect picks there)")
	f.BoolVar(&o.connect, "connect", false, "connect via 'hc connect' stdin/stdout instead of dialing the Unix socket directly")
	f.BoolVar(&o.temp, "new", false, "start an isolated herdr-core server under /tmp (/tmp/herdrex-hc-XXXX/hc.sock), serve it, and stop and remove it on exit")
	f.BoolVar(&o.multiHost, "multi-host", false, "serve local hc on the primary address and each non-temporary remote machine on its own persisted port or sibling Unix socket")
}

func (o *hcOptions) testFlags(*pflag.FlagSet) { o.temp = true }

func (o *hcOptions) check(f *pflag.FlagSet, remote bool) error {
	switch {
	case remote && (o.temp || o.connect || o.multiHost):
		return fmt.Errorf("--new, --connect and --multi-host cannot be used with --remote")
	case o.temp && f.Changed("hc-socket"):
		return fmt.Errorf("--new picks the socket itself and cannot be used with --hc-socket")
	case o.temp && f.Changed("hc-session"):
		return fmt.Errorf("--new picks its own session and cannot be used with --hc-session")
	case o.temp && o.connect:
		return fmt.Errorf("--new cannot be used with --connect")
	case f.Changed("hc-socket") && f.Changed("hc-session"):
		return fmt.Errorf("--hc-socket cannot be used with --hc-session")
	case f.Changed("hc-socket") && o.connect:
		return fmt.Errorf("--hc-socket cannot be used with --connect")
	}
	return nil
}

type tempHCServer struct {
	dir      string
	sock     string
	stateDir string
	cfgDir   string
	env      []string
}

func startTempHC(ctx context.Context) (*tempHCServer, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	dir := "/tmp/herdrex-hc-" + hex.EncodeToString(b[:])
	cfgDir := filepath.Join(dir, "config")
	stateDir := filepath.Join(dir, "state")
	runDir := filepath.Join(dir, "run")
	sock := filepath.Join(dir, "hc.sock")
	for _, d := range []string{dir, cfgDir, stateDir, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "HC_TERMINAL_ID="),
			strings.HasPrefix(kv, "HC_TERMINAL_SOCKET="),
			strings.HasPrefix(kv, "HC_SOCKET="),
			strings.HasPrefix(kv, "HC_SESSION="),
			strings.HasPrefix(kv, "HC_LAUNCHD_DIRECT="),
			strings.HasPrefix(kv, "HERDR_ENV="),
			strings.HasPrefix(kv, "HERDR_PANE_ID="),
			strings.HasPrefix(kv, "HERDREX_DAEMON_LOG="),
			strings.HasPrefix(kv, "REX_"),
			strings.HasPrefix(kv, "XDG_CONFIG_HOME="),
			strings.HasPrefix(kv, "XDG_STATE_HOME="),
			strings.HasPrefix(kv, "XDG_RUNTIME_DIR="):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HC_LAUNCHD_DIRECT=1",
		"HC_SESSION=test",
		"HC_SOCKET="+sock,
		"XDG_CONFIG_HOME="+cfgDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_RUNTIME_DIR="+runDir,
	)

	c := exec.CommandContext(ctx, "hc", "server", "start")
	c.Env = env
	c.WaitDelay = time.Second
	setProcessGroup(c)
	if out, err := c.CombinedOutput(); err != nil {
		if !(errors.Is(err, exec.ErrWaitDelay) && c.ProcessState != nil && c.ProcessState.ExitCode() == 0) {
			stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			sc := exec.CommandContext(stopCtx, "hc", "server", "stop")
			sc.Env = env
			_, _ = sc.CombinedOutput()
			cancel()
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("start isolated hc: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return &tempHCServer{
		dir:      dir,
		sock:     sock,
		stateDir: stateDir,
		cfgDir:   cfgDir,
		env:      env,
	}, nil
}

func (s *tempHCServer) stop() {
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(stopCtx, "hc", "server", "stop")
	c.Env = s.env
	if out, err := c.CombinedOutput(); err != nil {
		log.Printf("herdrex hc: stop isolated hc: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.RemoveAll(s.dir); err != nil {
		log.Printf("herdrex hc: remove %s: %v", s.dir, err)
	}
}

// runHC serves o's herdr-core on this machine.
func runHC(ctx context.Context, o hcOptions) error { return serveHost(ctx, &o, nil) }

// hcWhere describes a herdr-core server, at socket or else in session (the
// default one when both are empty), and gives the hc command line that picks
// one of its terminals and attaches to it. stateDir is an isolated server's
// state directory, which hc needs too.
func hcWhere(socket, session, stateDir string) (where, attach string) {
	var env []string
	switch {
	case socket != "":
		where = "herdr-core at " + socket
		env = append(env, "HC_SOCKET="+shellWord(socket))
	case session != "":
		where = "herdr-core session " + session
		env = append(env, "HC_SESSION="+shellWord(session))
	default:
		where = "herdr-core's default session"
	}
	if stateDir != "" {
		env = append(env, "XDG_STATE_HOME="+shellWord(stateDir))
	}
	return where, strings.Join(append(env, "hc"), " ")
}

// hcConnectScript runs hc connect on a remote host: $1 is the session, $2
// the socket, each used when not empty.
const hcConnectScript = `if [ -n "$2" ]; then HC_SOCKET=$2; export HC_SOCKET; fi; exec hc connect ${1:+--session "$1"}`

func (o *hcOptions) open(ctx context.Context, r *remote, undo *undoStack) (*opened, error) {
	stateDir := ""
	if o.temp {
		srv, err := startTempHC(ctx)
		if err != nil {
			return nil, err
		}
		undo.add(func(context.Context) error { srv.stop(); return nil })
		o.hcSocket, stateDir = srv.sock, srv.stateDir
		log.Printf("started isolated herdr-core at %s", srv.sock)
	}

	var dialer hc.Dialer
	targetLabel := o.hcSocket
	var where, attach string
	switch {
	case r != nil:
		session, socket := o.hcSession, o.hcSocket
		dialer = hc.ExecDialer(func() *exec.Cmd { return r.command(nil, hcConnectScript, session, socket) })
		targetLabel = r.id() + ":" + cmp.Or(socket, "connect:"+cmp.Or(session, "default"))
		where, attach = hcWhere(socket, session, "")
		where += " on " + r.id()
		attach = r.attachCommand(attach)
	case o.connect:
		dialer = hc.CommandDialer("hc", o.hcSession)
		targetLabel = "connect:" + cmp.Or(o.hcSession, os.Getenv("HC_SESSION"), "default")
		where, attach = hcWhere("", o.hcSession, "")
	default:
		if targetLabel == "" {
			targetLabel = hc.SocketPath(o.hcSession)
		}
		dialer = hc.UnixDialer(targetLabel)
		where, attach = hcWhere(targetLabel, "", stateDir)
	}

	client := hc.NewClient(dialer)
	undo.add(func(context.Context) error { return client.Close() })
	hello, err := client.Ping(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot reach herdr-core (%s): %w", targetLabel, err)
	}
	coreID := cmp.Or(hello.Core.ID, targetLabel)

	scope := ""
	if o.multiHost {
		scope = "local"
	}
	b := hcbackend.New(client, coreID, scope)
	b.Notify = o.notify
	if r != nil {
		b.Files, b.Hostname, b.RemotePATH = r.files(), r.hostname(ctx), r.remotePATH(ctx)
		b.SetHome("")
		if home, err := b.Files.HomeDir(ctx); err == nil {
			b.SetHome(home)
		}
	}
	undo.add(func(context.Context) error { b.Close(); return nil })
	if err := backend.Register(rexsvr.New(), b); err != nil {
		return nil, err
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, fmt.Errorf("cannot read herdr-core state (%s): %w", targetLabel, err)
	}
	op := &opened{
		handler:      b.Srv,
		setListeners: func(l []backend.Listener) { b.Listeners = l },
		setPrincipal: func(f func(*http.Request) map[string]any) { b.Srv.PrincipalFunc = f },
		watch: func(ctx context.Context) {
			go b.Watch(ctx)
			go b.Poll(ctx, 5*time.Second)
		},
		label:  targetLabel,
		where:  where,
		attach: attach,
	}
	if o.multiHost {
		op.extra = func(ctx context.Context, addrs []netip.AddrPort, allowed util.AllowList) ([]string, func()) {
			sup := newMultiHostSupervisor(*o, client, coreID, addrs, allowed)
			sup.sync(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				sup.loop(ctx)
			}()
			return sup.allURLs(), func() {
				<-done
				sup.closeAll()
			}
		}
	}
	return op, nil
}

// hcPortStore persists machine -> port assignments under
// $XDG_STATE_HOME/herdrex/hc-ports.json so Rex.app Remote Hosts keep stable
// ports across restarts in --multi-host mode.
type hcPortStore struct {
	path  string
	mu    sync.Mutex
	ports map[string]uint16
}

func hcPortStorePath() string {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			state = filepath.Join(home, ".local", "state")
		}
	}
	return filepath.Join(state, "herdrex", "hc-ports.json")
}

func loadHCPortStore(path string) *hcPortStore {
	s := &hcPortStore{path: path, ports: map[string]uint16{}}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &s.ports)
	}
	return s
}

func (s *hcPortStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s.ports, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".hc-ports-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

func (s *hcPortStore) pick(machine string, basePort uint16, taken map[uint16]bool) (uint16, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.ports[machine]; ok && p > 0 && p != basePort && !taken[p] {
		return p, nil
	}
	// A new port keeps off Herdrex's default ports (herdr 7388, hc, tmux 7390)
	// and the range they fall back to, which other hosts on this machine use.
	reserved := map[uint16]bool{basePort: true}
	for p := 7388; p <= fallbackLast; p++ {
		reserved[uint16(p)] = true
	}
	for m, p := range s.ports {
		if m != machine && p > 0 {
			reserved[p] = true
		}
	}
	for p := range taken {
		reserved[p] = true
	}
	for p := int(basePort) + 1; p <= 65535; p++ {
		if !reserved[uint16(p)] {
			return uint16(p), nil
		}
	}
	for p := 1024; p < int(basePort); p++ {
		if !reserved[uint16(p)] {
			return uint16(p), nil
		}
	}
	return 0, fmt.Errorf("no free port available for hc machine %q", machine)
}

func (s *hcPortStore) commit(machine string, port uint16) {
	if port == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Preserve an existing persisted port if this boot only fell back due to a
	// transient EADDRINUSE conflict.
	if s.ports[machine] != 0 {
		return
	}
	s.ports[machine] = port
	_ = s.saveLocked()
}

func (s *hcPortStore) assign(machine string, basePort uint16, taken map[uint16]bool) (uint16, error) {
	p, err := s.pick(machine, basePort, taken)
	if err != nil {
		return 0, err
	}
	s.commit(machine, p)
	return p, nil
}

func siblingUnixSocket(baseSocket, machine string) string {
	ext := filepath.Ext(baseSocket)
	stem := strings.TrimSuffix(baseSocket, ext)
	needsHash := false
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		needsHash = true
		return '_'
	}, machine)
	if needsHash {
		sum := sha256.Sum256([]byte(machine))
		safe += "-" + hex.EncodeToString(sum[:])[:6]
	}
	if ext == "" {
		ext = ".sock"
	}
	return stem + "-" + safe + ext
}

type machineHost struct {
	machine    string
	port       uint16
	urls       []string
	bridge     *hcbackend.Backend
	srv        *http.Server
	listeners  []net.Listener
	cancel     context.CancelFunc
	hostChange *hostChange
}

type multiHostSupervisor struct {
	o       hcOptions
	client  *hc.Client
	coreID  string
	addrs   []netip.AddrPort
	allowed util.AllowList
	store   *hcPortStore

	mu     sync.Mutex
	closed bool
	hosts  map[string]*machineHost
}

func newMultiHostSupervisor(o hcOptions, client *hc.Client, coreID string, addrs []netip.AddrPort, allowed util.AllowList) *multiHostSupervisor {
	return &multiHostSupervisor{
		o:       o,
		client:  client,
		coreID:  coreID,
		addrs:   addrs,
		allowed: allowed,
		store:   loadHCPortStore(hcPortStorePath()),
		hosts:   map[string]*machineHost{},
	}
}

func (m *multiHostSupervisor) allURLs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.hosts))
	for name := range m.hosts {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []string
	for _, name := range names {
		out = append(out, m.hosts[name].urls...)
	}
	return out
}

func (m *multiHostSupervisor) loop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.sync(ctx)
		}
	}
}

func (m *multiHostSupervisor) sync(ctx context.Context) {
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	machines, err := m.client.Machines(qctx)
	cancel()
	if err != nil {
		return
	}
	want := map[string]bool{}
	for _, mc := range machines {
		if mc.Name == "" || mc.Temporary {
			continue
		}
		want[mc.Name] = true
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	var toStop []*machineHost
	for name, mh := range m.hosts {
		if !want[name] {
			toStop = append(toStop, mh)
			delete(m.hosts, name)
		}
	}
	var toStart []string
	for name := range want {
		if m.hosts[name] == nil {
			toStart = append(toStart, name)
		}
	}
	slices.Sort(toStart)
	m.mu.Unlock()

	for _, mh := range toStop {
		m.stopOne(mh, true)
	}
	for _, name := range toStart {
		if err := m.startOne(ctx, name); err != nil {
			log.Printf("herdrex hc multi-host %s: %v", name, err)
		}
	}
}

func (m *multiHostSupervisor) startOne(ctx context.Context, name string) error {
	mctx, cancel := context.WithCancel(ctx)
	b := hcbackend.New(m.client, m.coreID, name)
	b.Notify = m.o.notify
	if err := backend.Register(rexsvr.New(), b); err != nil {
		cancel()
		b.Close()
		return err
	}
	if err := b.Refresh(mctx); err != nil {
		cancel()
		b.Close()
		return err
	}

	var listeners []net.Listener
	var urls []string
	var assignedPort uint16
	if m.o.socket != "" {
		sockPath := siblingUnixSocket(m.o.socket, name)
		ln, err := util.ListenUnix(sockPath)
		if err != nil {
			cancel()
			b.Close()
			return err
		}
		listeners, urls = []net.Listener{ln}, []string{unixURL(sockPath)}
	} else {
		m.mu.Lock()
		taken := map[uint16]bool{}
		for _, mh := range m.hosts {
			if mh.port > 0 {
				taken[mh.port] = true
			}
		}
		m.mu.Unlock()

		// The port the supervisor serves on, after any fallback from addr's.
		basePort := m.o.addr.Port()
		if len(m.addrs) > 0 {
			basePort = m.addrs[0].Port()
		}
		var err error
		for attempt := range 16 {
			p, perr := m.store.pick(name, basePort, taken)
			if perr != nil {
				cancel()
				b.Close()
				return perr
			}
			mAddrs := make([]netip.AddrPort, len(m.addrs))
			for i, ap := range m.addrs {
				mAddrs[i] = netip.AddrPortFrom(ap.Addr(), p)
			}
			listeners, urls, err = util.ListenAll(mAddrs)
			if err == nil {
				assignedPort = p
				m.store.commit(name, p)
				break
			}
			taken[p] = true
			if attempt == 15 {
				cancel()
				b.Close()
				return err
			}
		}
	}

	pubURL := firstPublic(urls, m.allowed)
	tailnetAdmission := ""
	if m.o.tailnet != nil {
		tailnetAdmission = m.o.tailnet.Admission()
		b.Srv.PrincipalFunc = m.o.tailnet.Principal
	}
	b.Listeners = rexListeners(listenerStatuses(listeners, urls, primaryListenerURL(urls, pubURL, m.o.allowFor), tailnetAdmission))
	handler := m.allowed.Middleware(b.Srv)
	if m.o.tailnet != nil {
		handler = m.o.tailnet.Middleware(handler)
	}
	srv := &http.Server{Handler: handler, ConnContext: m.allowed.ConnContext}
	go b.Watch(mctx)
	go b.Poll(mctx, 5*time.Second)
	for _, ln := range listeners {
		go func(ln net.Listener) { _ = srv.Serve(ln) }(ln)
	}

	hostLabel := defaultHCHost + "-" + name
	var hcChange *hostChange
	if m.o.addHost != "" {
		hostLabel = m.o.addHost + "-" + name
		if ch, err := addHost(mctx, hostLabel, pubURL); err != nil {
			log.Printf("herdrex hc multi-host %s: rex hosts: %v", name, err)
		} else {
			hcChange = &ch
		}
	}
	logListening("herdrex hc ["+name+"]", urls, tailscaleNames(mctx, urls), "host: "+hostLabel)

	mh := &machineHost{
		machine:    name,
		port:       assignedPort,
		urls:       urls,
		bridge:     b,
		srv:        srv,
		listeners:  listeners,
		cancel:     cancel,
		hostChange: hcChange,
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.stopOne(mh, m.o.cleanup)
		return nil
	}
	m.hosts[name] = mh
	m.mu.Unlock()
	return nil
}

func (m *multiHostSupervisor) stopOne(mh *machineHost, undoHost bool) {
	mh.cancel()
	_ = mh.srv.Close()
	for _, ln := range mh.listeners {
		_ = ln.Close()
	}
	mh.bridge.Close()
	if undoHost && mh.hostChange != nil {
		uCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mh.hostChange.undo(uCtx); err != nil {
			log.Printf("herdrex hc multi-host %s: rex hosts undo: %v", mh.machine, err)
		}
	}
}

func (m *multiHostSupervisor) closeAll() {
	m.mu.Lock()
	m.closed = true
	all := make([]*machineHost, 0, len(m.hosts))
	for _, mh := range m.hosts {
		all = append(all, mh)
	}
	m.hosts = map[string]*machineHost{}
	m.mu.Unlock()
	for _, mh := range all {
		m.stopOne(mh, m.o.cleanup)
	}
}
