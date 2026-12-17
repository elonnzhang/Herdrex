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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/elonnzhang/herdrex/internal/hcbridge"
	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/util"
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
  # serve local and remote hc terminals on one Rex host at 127.0.0.1:7388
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

func hcCommand() *cobra.Command {
	var o hcOptions
	cmd := &cobra.Command{
		Use:          "hc",
		Short:        "Serve herdr-core (hc) terminals and machines as Rex hosts",
		Long:         hcLong,
		Example:      hcExample,
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && cmd.Flags().Changed("lan") {
				arg, isSelector := unexpectedLANArg(args)
				if isSelector {
					return fmt.Errorf("unexpected LAN selector %q; give each one its own --lan, such as --lan=%s", arg, arg)
				}
				return fmt.Errorf("unexpected argument %q; give a host name as --add-host=NAME", arg)
			}
			if len(args) > 0 {
				return fmt.Errorf("unexpected argument %q; give a host name as --add-host=NAME", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.temp {
				switch {
				case cmd.Flags().Changed("hc-socket"):
					return fmt.Errorf("--new picks the socket itself and cannot be used with --hc-socket")
				case cmd.Flags().Changed("hc-session"):
					return fmt.Errorf("--new picks its own session and cannot be used with --hc-session")
				case o.connect:
					return fmt.Errorf("--new cannot be used with --connect")
				}
			} else if cmd.Flags().Changed("hc-socket") {
				if cmd.Flags().Changed("hc-session") {
					return fmt.Errorf("--hc-socket cannot be used with --hc-session")
				}
				if o.connect {
					return fmt.Errorf("--hc-socket cannot be used with --connect")
				}
			}
			if o.logFile != "" && !o.daemon {
				return fmt.Errorf("--log needs --daemon")
			}
			if err := resolveNetworkOptions(cmd, &o.options); err != nil {
				return err
			}
			if o.daemon && os.Getenv(readyEnv) == "" {
				return background(o.options)
			}
			return runHC(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.hcSocket, "hc-socket", "", "herdr-core Unix socket path (default: $HC_SOCKET, then $XDG_STATE_HOME/herdr-core/<session>/<session>.sock)")
	f.StringVar(&o.hcSession, "hc-session", "", "herdr-core session name (default: $HC_SESSION, then \"default\")")
	f.BoolVar(&o.connect, "connect", false, "connect via 'hc connect' stdin/stdout instead of dialing the Unix socket directly")
	f.BoolVar(&o.temp, "new", false, "start an isolated herdr-core server under /tmp (/tmp/herdrex-hc-XXXX/hc.sock), serve it, and stop and remove it on exit")
	f.BoolVar(&o.multiHost, "multi-host", false, "serve local hc on the primary address and each non-temporary remote machine on its own persisted port or sibling Unix socket")
	f.StringVar(&o.ip, "ip", "127.0.0.1", "address to serve Rex on: a loopback address, a Tailscale address, or a LAN\naddress with --lan")
	f.IntVar(&o.port, "port", 7388, "port to serve Rex on, for every address")
	f.StringVar(&o.listen, "listen", "", "ip:port to serve Rex on, instead of --ip and --port; or unix:///PATH to serve on that Unix socket alone (mode 0600)")
	f.BoolVar(&o.ts, "ts", false, "also serve on this machine's Tailscale address, on --port")
	f.StringArrayVar(&o.lan, "lan", nil, "also serve on LAN addresses; bare --lan uses en0, values select by prefix (192, 172, 10), ipv6, IP or CIDR; repeat to add addresses")
	f.StringSliceVar(&o.allow, "allow", nil, "LAN addresses that may use the bridge, as networks in CIDR form, bare addresses or \"all\"")
	f.DurationVar(&o.allowFor, "allow-for", 0, "how long --allow admits LAN callers after start, such as 30m or 2h; 0 means no limit")
	f.BoolVar(&o.notify, "notify", true, "send a desktop notification when an agent needs attention or finishes")
	f.StringVar(&o.addHost, "add-host", "", "add the bridge to your Rex hosts (rex hosts add) as "+defaultHCHost+", or as NAME with --add-host=NAME")
	f.Lookup("add-host").NoOptDefVal = defaultHCHost
	f.BoolVar(&o.daemon, "daemon", false, "run in the background, in a session of its own, until killed")
	f.StringVar(&o.logFile, "log", "", "log file of --daemon (default <user cache dir>/herdrex/herdrex-PORT.log)")
	cmd.AddCommand(hcTestCommand())
	return cmd
}

func hcTestCommand() *cobra.Command {
	o := hcOptions{
		options: options{
			temp:    true,
			cleanup: true,
		},
	}
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Try herdr-core in Rex: start an isolated hc, serve it, add it to Rex hosts; Ctrl+C undoes it all",
		Long: `test starts an isolated herdr-core (hc) server under /tmp, serves it as a Rex host and adds that host to your Rex hosts, so you can try the hc backend in Rex.app or with rex -S ` + testHCHost + ` without touching your own hc or Herdr.

Ctrl+C removes the Rex host (or restores an existing one), stops the isolated hc server and removes its files.`,
		Example:      "  herdrex hc test\n  herdrex hc test --port 7390\n  rex -S " + testHCHost + " ls   # in another terminal",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && cmd.Flags().Changed("lan") {
				arg, isSelector := unexpectedLANArg(args)
				if isSelector {
					return fmt.Errorf("unexpected LAN selector %q; give each one its own --lan, such as --lan=%s", arg, arg)
				}
				return fmt.Errorf("unexpected argument %q", arg)
			}
			return cobra.NoArgs(cmd, args)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.addHost == "" {
				return fmt.Errorf("--add-host must name a host")
			}
			if err := resolveNetworkOptions(cmd, &o.options); err != nil {
				return err
			}
			return runHC(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.ip, "ip", "127.0.0.1", "address to serve Rex on: a loopback address, a Tailscale address, or a LAN\naddress with --lan")
	f.IntVar(&o.port, "port", 7388, "port to serve Rex on, for every address")
	f.StringVar(&o.listen, "listen", "", "ip:port to serve Rex on, instead of --ip and --port; or unix:///PATH to serve on that Unix socket alone (mode 0600)")
	f.BoolVar(&o.ts, "ts", false, "also serve on this machine's Tailscale address, on --port")
	f.StringArrayVar(&o.lan, "lan", nil, "also serve on LAN addresses; bare --lan uses en0, values select by prefix (192, 172, 10), ipv6, IP or CIDR; repeat to add addresses")
	f.StringSliceVar(&o.allow, "allow", nil, "LAN addresses that may use the bridge, as networks in CIDR form, bare addresses or \"all\"")
	f.DurationVar(&o.allowFor, "allow-for", 0, "how long --allow admits LAN callers after start, such as 30m or 2h; 0 means no limit")
	f.BoolVar(&o.notify, "notify", true, "send a desktop notification when an agent needs attention or finishes")
	f.StringVar(&o.addHost, "add-host", testHCHost, "name of the Rex host to add for this run")
	return cmd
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
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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

func runHC(ctx context.Context, o hcOptions) (err error) {
	var addrs []netip.AddrPort
	if o.socket == "" {
		if addrs, err = util.ListenSelected(o.addr, o.lanIPs, o.ts); err != nil {
			return err
		}
	}
	allowed, err := util.ParseAllow(o.allow)
	if err != nil {
		return err
	}
	if o.allowFor < 0 || (o.allowFor > 0 && allowed.Empty()) {
		return fmt.Errorf("--allow-for needs a positive duration and --allow to apply to")
	}
	allowed.ExpireAfter(o.allowFor)
	if o.addHost != "" {
		if _, err := rexBin(); err != nil {
			return fmt.Errorf("--add-host: %w", err)
		}
	}
	ready := daemonReady()
	if ready != nil {
		defer ready.Close()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if o.temp {
		srv, err := startTempHC(ctx)
		if err != nil {
			return err
		}
		defer srv.stop()
		o.hcSocket = srv.sock
		log.Printf("started isolated herdr-core at %s; try `HC_SOCKET=%s XDG_STATE_HOME=%s hc ls` in another terminal", srv.sock, srv.sock, srv.stateDir)
	}

	var dialer hc.Dialer
	targetLabel := o.hcSocket
	if o.connect {
		dialer = hc.CommandDialer("hc", o.hcSession)
		sess := cmp.Or(o.hcSession, os.Getenv("HC_SESSION"), "default")
		targetLabel = "connect:" + sess
	} else {
		if targetLabel == "" {
			targetLabel = hc.SocketPath(o.hcSession)
		}
		dialer = hc.UnixDialer(targetLabel)
	}

	client := hc.NewClient(dialer)
	defer client.Close()

	hello, err := client.Ping(ctx)
	if err != nil {
		return fmt.Errorf("cannot reach herdr-core (%s): %w", targetLabel, err)
	}
	coreID := hello.Core.ID
	if coreID == "" {
		coreID = targetLabel
	}

	scope := ""
	if o.multiHost {
		scope = "local"
	}
	b := hcbridge.New(client, coreID, scope)
	b.Notify = o.notify
	defer b.Close()
	if err := b.Refresh(ctx); err != nil {
		return fmt.Errorf("cannot read herdr-core state (%s): %w", targetLabel, err)
	}

	var listeners []net.Listener
	var urls []string
	if o.socket != "" {
		ln, err := util.ListenUnix(o.socket)
		if err != nil {
			return fmt.Errorf("--listen: %w", err)
		}
		listeners, urls = []net.Listener{ln}, []string{unixURL(o.socket)}
	} else {
		listeners, urls, err = util.ListenAll(addrs)
		if err != nil {
			return err
		}
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	pubURL := firstPublic(urls, allowed)
	b.Listeners = listenerStatuses(listeners, urls, primaryListenerURL(urls, pubURL, o.allowFor))
	if o.addHost != "" {
		hcChange, err := addHost(ctx, o.addHost, pubURL)
		if err != nil {
			return fmt.Errorf("rex hosts: %w", err)
		}
		if o.cleanup {
			defer func() {
				uCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := hcChange.undo(uCtx); err != nil {
					log.Printf("rex hosts: %v", err)
				}
			}()
		}
	}

	go b.Watch(ctx)
	go b.Poll(ctx, 5*time.Second)

	var sup *multiHostSupervisor
	var supDone chan struct{}
	if o.multiHost {
		sup = newMultiHostSupervisor(o, client, coreID, addrs, allowed)
		sup.sync(ctx)
		supDone = make(chan struct{})
		go func() {
			defer close(supDone)
			sup.loop(ctx)
		}()
		defer func() {
			stop()
			<-supDone
			sup.closeAll()
		}()
	}

	srv := &http.Server{Handler: allowed.Middleware(b.Handler()), ConnContext: allowed.ConnContext}
	go func() { <-ctx.Done(); _ = srv.Close() }()

	for _, u := range urls {
		log.Printf("herdrex hc listening on %s (hc: %s, multi-host: %v)", u, targetLabel, o.multiHost)
	}
	for _, a := range addrs {
		if a.Addr().IsLoopback() {
			continue
		}
		switch {
		case util.Tailscale(a.Addr()):
			log.Printf("herdrex hc: no authentication on %s; every tailnet device that can reach it can use every pane", a.Addr())
		case !allowed.Empty() && allowed.String() == util.AllowAll:
			log.Printf("herdrex hc: no authentication on %s; --allow all admits every device that can reach it%s", a.Addr(), allowedUntil(allowed))
		case !allowed.Empty():
			log.Printf("herdrex hc: on %s only %s may connect from the LAN%s; every other LAN caller is refused", a.Addr(), allowed, allowedUntil(allowed))
		default:
			log.Printf("herdrex hc: %s is served, but without --allow no device on the LAN may use it", a.Addr())
		}
	}
	if until := allowed.Until(); !until.IsZero() {
		timer := time.AfterFunc(time.Until(until), func() {
			n := allowed.CloseAllowed()
			log.Printf("herdrex hc: --allow expired; closed %d LAN connections", n)
		})
		defer timer.Stop()
	}
	hintName := cmp.Or(o.addHost, defaultHCHost)
	if o.socket != "" {
		sshHint(hintName, o.socket)
	} else {
		appHint(hintName, pubURL)
		showQRCodes(urls, allowed)
	}

	allURLs := slices.Clone(urls)
	if sup != nil {
		allURLs = append(allURLs, sup.allURLs()...)
	}
	regOpts := o.options
	regOpts.backend = registry.BackendHC
	regOpts.sock = targetLabel
	if unregister, err := register(regOpts, allURLs, pubURL); err != nil {
		log.Printf("herdrex hc: not listed by herdrex ls: %v", err)
	} else {
		defer unregister()
	}
	if ready != nil {
		_, _ = ready.WriteString(readyMsg)
		_ = ready.Close()
	}
	return serve(srv, listeners)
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
	reserved := map[uint16]bool{basePort: true}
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
	bridge     *hcbridge.Bridge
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
	b := hcbridge.New(m.client, m.coreID, name)
	b.Notify = m.o.notify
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

		var err error
		for attempt := range 16 {
			p, perr := m.store.pick(name, m.o.addr.Port(), taken)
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
	b.Listeners = listenerStatuses(listeners, urls, primaryListenerURL(urls, pubURL, m.o.allowFor))
	srv := &http.Server{Handler: m.allowed.Middleware(b.Handler()), ConnContext: m.allowed.ConnContext}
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
	for _, u := range urls {
		log.Printf("herdrex hc [%s] listening on %s (host: %s)", name, u, hostLabel)
	}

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
