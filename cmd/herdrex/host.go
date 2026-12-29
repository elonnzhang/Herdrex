package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/programstatus"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// hostNames are the backends herdrex serves, each named by the first
// argument: herdrex herdr, herdrex hc, herdrex tmux. herdrex alone is herdr.
var hostNames = []string{"herdr", "hc", "tmux"}

// A host is one backend as its flags configure it: how to reach its server,
// on this machine or, with --remote, on another one. serveHost does the
// rest, which is the same for every backend.
type host interface {
	opts() *options
	info() hostInfo
	// addFlags adds the backend's own flags.
	addFlags(f *pflag.FlagSet)
	// testFlags sets up herdrex NAME test: a server of its own, and its flags.
	testFlags(f *pflag.FlagSet)
	// check checks the backend's own flags once they are parsed; remote says
	// --remote was given.
	check(f *pflag.FlagSet, remote bool) error
	// open reaches the server, through r unless it is nil, then registers the
	// backend and reads its state. What has to be undone on exit goes on undo.
	open(ctx context.Context, r *remote, undo *undoStack) (*opened, error)
}

// newHost returns the backend that the first argument names.
func newHost(name string) host {
	switch name {
	case "hc":
		return &hcOptions{}
	case "tmux":
		return &tmuxOptions{}
	}
	return &herdrOptions{}
}

type hostInfo struct {
	name          string // the first argument
	title         string // the server it serves, for help, such as "a Herdr server"
	defaultHost   string // the Rex host that a bare --add-host adds
	port          int    // the port it serves on by default; with --remote, plus sshPortOffset
	socketFlag    string // the flag of the server's socket, which a --remote URL's path sets
	backend       registry.Backend
	long          string
	example       string
	testLong      string
	remoteLong    string // what --remote does for this backend
	remoteExample string
}

// opened is a backend that serves Rex.
type opened struct {
	handler      http.Handler
	setListeners func([]backend.Listener) // what server.status reports
	setPrincipal func(func(*http.Request) map[string]any)
	watch        func(ctx context.Context) // follows the server while serving; returns at once
	label        string                    // the server, for the log and herdrex ls
	where        string                    // where the server runs, for the log
	attach       string                    // the command line that opens the server in its own client, here
	// lost is closed when the way to the server has gone, such as an SSH
	// tunnel; lostErr then says why. nil when that cannot happen.
	lost    <-chan struct{}
	lostErr func() error
	// extra serves more than the primary listeners, as hc --multi-host does,
	// and returns their URLs and how to stop them, once ctx has ended.
	extra func(ctx context.Context, addrs []netip.AddrPort, allowed util.AllowList) (urls []string, stop func())
}

// undoStack holds what serveHost undoes on exit, last first.
type undoStack []func(context.Context) error

func (u *undoStack) add(f func(context.Context) error) { *u = append(*u, f) }

func (u undoStack) run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var err error
	for _, f := range slices.Backward(u) {
		err = errors.Join(err, f(ctx))
	}
	return err
}

// logPrefix starts the log lines of h: herdrex, herdrex hc, herdrex tmux.
func logPrefix(h host) string {
	if name := h.info().name; name != "herdr" {
		return "herdrex " + name
	}
	return "herdrex"
}

// runHost serves a host once its flags are read; tests replace it.
var runHost = serveHost

// newTailnetGate creates the gate that identifies tailnet callers; tests
// replace it.
var newTailnetGate = util.NewTailnetGate

// newStatusReporter creates the foreground OSC 7501 reporter; tests replace it.
var newStatusReporter = func(title string) *programstatus.Reporter {
	return programstatus.NewReporter(title)
}

// hostCommand is herdrex NAME, with its test subcommand.
func hostCommand(name, use string) *cobra.Command {
	h := newHost(name)
	o, in := h.opts(), h.info()
	var remoteURL string
	var sshOptions []string
	cmd := &cobra.Command{
		Use:          use,
		Short:        "Serve " + in.title + " as a Rex host",
		Long:         in.long + "\n\n" + remoteLong(in),
		Example:      in.example + in.remoteExample,
		Args:         noArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			t, err := remoteTarget(cmd.Flags(), h, remoteURL, sshOptions)
			if err != nil {
				return err
			}
			if err := h.check(cmd.Flags(), t != nil); err != nil {
				return err
			}
			if o.logFile != "" && !o.daemon {
				return fmt.Errorf("--log needs --daemon")
			}
			if err := resolveNetworkOptions(cmd, o); err != nil {
				return err
			}
			if o.daemon && os.Getenv(readyEnv) == "" {
				return background(*o)
			}
			return runHost(cmd.Context(), h, t)
		},
	}
	f := cmd.Flags()
	h.addFlags(f)
	netFlags(f, o, in.defaultHost, "", in.port)
	f.Lookup("port").Usage += fmt.Sprintf("; with --remote, %d, or the first free one from %d through %d", in.port+sshPortOffset, fallbackFirst+sshPortOffset, fallbackLast+sshPortOffset)
	f.StringVar(&remoteURL, "remote", "", "serve the backend on another machine, reached over SSH: "+remoteUsage+"; SOCKET is --"+in.socketFlag+" there")
	f.StringArrayVar(&sshOptions, "ssh-option", nil, "an ssh option for --remote, KEY=VALUE as ssh -o takes it, such as ProxyJump=jump; repeat for more")
	f.BoolVar(&o.daemon, "daemon", false, "run in the background, in a session of its own, until killed; kill PID stops it\nas Ctrl+C would")
	f.StringVar(&o.logFile, "log", "", "log file of --daemon (default <user cache dir>/herdrex/herdrex-PORT.log)")
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return cmp.Or(oldSSHForm(cmd, cmd.Flags().Args()), err)
	})
	cmd.AddCommand(hostTestCommand(name))
	return cmd
}

// remoteLong is what herdrex NAME's help says about --remote.
func remoteLong(in hostInfo) string {
	return "--remote " + remoteUsage + " serves " + in.title + " on HOST instead, reached over SSH and served here on 127.0.0.1, and on the addresses --ts and --lan add. HOST may be a Host of your SSH config, which also sets everything else about the connection; --ssh-option KEY=VALUE adds what it does not, as ssh -o would. PORT is HOST's SSH port, and SOCKET the same as --" + in.socketFlag + " there. Uploads and downloads go to HOST's files.\n\n" + in.remoteLong
}

// hostTestCommand is herdrex NAME test: a server of its own, served and added
// to the Rex hosts until Ctrl+C, which undoes it all.
func hostTestCommand(name string) *cobra.Command {
	h := newHost(name)
	o, in := h.opts(), h.info()
	o.cleanup = true
	testHost := in.name + "-in-Rex"
	cmd := &cobra.Command{
		Use:          "test",
		Short:        "Try " + in.name + " in Rex: start a server of its own, serve it, add it to Rex hosts; Ctrl+C undoes it all",
		Long:         in.testLong,
		Example:      "  herdrex " + in.name + " test\n  rex -S " + testHost + " ls   # in another terminal",
		Args:         noArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.addHost == "" {
				return fmt.Errorf("--add-host must name a host")
			}
			if err := resolveNetworkOptions(cmd, o); err != nil {
				return err
			}
			return serveHost(cmd.Context(), h, nil)
		},
	}
	f := cmd.Flags()
	h.testFlags(f)
	netFlags(f, o, in.defaultHost, testHost, in.port)
	return cmd
}

// Each backend serves on a port of its own by default (hostInfo.port), and
// with --remote on that plus sshPortOffset, so that a local and a remote bridge of
// every backend can run at once. When that port is taken, herdrex tries
// fallbackFirst through fallbackLast, plus sshPortOffset with --remote.
const (
	sshPortOffset = 10000
	fallbackFirst = 7395
	fallbackLast  = 7400
)

// candidatePorts are the ports listen tries, in order: --port alone, or
// without it the default and then the fallbacks.
func candidatePorts(o *options, remote bool) []uint16 {
	ports := []uint16{uint16(o.port)}
	if !o.autoPort {
		return ports
	}
	offset := 0
	if remote {
		offset = sshPortOffset
	}
	for p := fallbackFirst + offset; p <= fallbackLast+offset; p++ {
		if p != o.port {
			ports = append(ports, uint16(p))
		}
	}
	return ports
}

// netFlags adds the flags of how herdrex serves Rex, which every backend
// shares. testHost, when not empty, is the host that herdrex NAME test adds;
// port is the default --port.
func netFlags(f *pflag.FlagSet, o *options, defaultHost, testHost string, port int) {
	f.StringVar(&o.ip, "ip", "127.0.0.1", "address to serve Rex on: a loopback address, a Tailscale address, or a LAN\naddress with --lan")
	f.IntVar(&o.port, "port", port, fmt.Sprintf("port to serve Rex on, for every address; if omitted, %d, or the first free one from %d through %d", port, fallbackFirst, fallbackLast))
	f.StringVar(&o.listen, "listen", "", "ip:port to serve Rex on, instead of --ip and --port; or unix:///PATH to serve on that Unix socket\nalone (mode 0600), which another machine reaches as ssh://USER@HOST/PATH")
	f.BoolVar(&o.ts, "ts", false, "also serve on this machine's Tailscale IPv4 addresses, on --port, admitting only this machine's\nTailscale user; fails if tailscaled is installed but cannot be used")
	f.BoolVar(&o.tsAllowIdentified, "tailnet-allow-identified", false, "with --ts, admit any caller Tailscale can identify, not only this machine's Tailscale user; a tagged host has no owner and needs this")
	f.StringVar(&o.tsSocket, "tailscaled-socket", "", "tailscaled LocalAPI socket path for --ts identities; default: discover the usual Unix sockets and,\non macOS, Tailscale.app's ipnport LocalAPI")
	f.StringArrayVar(&o.lan, "lan", nil, "also serve on LAN addresses; bare --lan uses en0, values select by prefix (192, 172, 10), ipv6, IP or CIDR; repeat to add addresses")
	f.StringSliceVar(&o.allow, "allow", nil, "LAN addresses that may use the bridge, as networks in CIDR form, bare addresses or\n\"all\" for every address, comma-separated or repeated. Loopback always may connect; tailnet callers\nare admitted by --ts, not by --allow; without --allow no LAN device may connect; \"all\" admits every address")
	f.DurationVar(&o.allowFor, "allow-for", 0, "how long --allow admits LAN callers after start, such as 30m or 2h; after that only loopback and\ntailnet callers admitted by --ts may connect. 0 means no limit")
	f.BoolVar(&o.notify, "notify", true, "send a desktop notification when an agent needs attention or finishes")
	if testHost != "" {
		f.StringVar(&o.addHost, "add-host", testHost, "name of the Rex host to add for this run")
		return
	}
	f.StringVar(&o.addHost, "add-host", "", "add the bridge to your Rex hosts (rex hosts add) as "+defaultHost+", or as NAME with --add-host=NAME;\nthe list syncs to every device that follows your Rex home")
	f.Lookup("add-host").NoOptDefVal = defaultHost
}

// tailnetGate returns the gate that identifies callers on the Tailscale
// addresses of addrs, or nil when there are none. A machine without a
// tailscaled socket serves its tailnet unidentified, as before. Anything
// else, from a socket that does not answer to a host that is tagged or not
// signed in, fails startup: falling back then would lift admission for the
// whole life of the server.
func tailnetGate(ctx context.Context, prefix string, addrs []netip.AddrPort, o *options) (*util.TailnetGate, error) {
	onTailnet := slices.ContainsFunc(addrs, func(ap netip.AddrPort) bool { return util.Tailscale(ap.Addr()) })
	if !onTailnet {
		switch {
		case o.tsSocket != "":
			return nil, fmt.Errorf("%s: --tailscaled-socket needs a Tailscale address; pass --ts, and check that Tailscale is running", prefix)
		case o.tsAllowIdentified:
			return nil, fmt.Errorf("%s: --tailnet-allow-identified needs a Tailscale address; pass --ts, and check that Tailscale is running", prefix)
		}
		return nil, nil
	}
	g, err := newTailnetGate(ctx, o.tsSocket, o.tsAllowIdentified)
	if err == nil {
		return g, nil
	}
	var missing *util.TailscaledNotFoundError
	if !errors.As(err, &missing) || o.tsSocket != "" || o.tsAllowIdentified {
		return nil, fmt.Errorf("%s: %w", prefix, err)
	}
	log.Printf("%s: %s", prefix, styleWarn("no tailscaled to identify Tailscale callers: "+err.Error()+"; every tailnet device that can reach this machine may connect"))
	return nil, nil
}

// serveHost serves h as a Rex host until Ctrl+C or SIGTERM, on t's
// destination when t is not nil. What it set up on the way, a server and a
// Rex host change, it undoes when it returns, the host change only with
// cleanup.
func serveHost(parent context.Context, h host, t *sshTarget) (err error) {
	o, in, prefix := h.opts(), h.info(), logPrefix(h)
	ready := daemonReady()
	if ready != nil {
		defer ready.Close()
	}
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	var status *programstatus.Reporter
	if ready == nil && !o.daemon && os.Getenv(daemonLogEnv) == "" {
		status = newStatusReporter(prefix)
		status.Report(programstatus.StateWorking, "starting")
		defer func() {
			status.Finish(err, sigCtx.Err() != nil)
		}()
	}

	allowed, err := util.ParseAllow(o.allow)
	if err != nil {
		return err
	}
	if o.allowFor < 0 || (o.allowFor > 0 && allowed.Empty()) {
		return fmt.Errorf("--allow-for needs a positive duration and --allow to apply to")
	}
	allowed.ExpireAfter(o.allowFor)
	if o.addHost != "" { // before anything starts that would need undoing
		if _, err := rexBin(); err != nil {
			return fmt.Errorf("--add-host: %w", err)
		}
	}

	listeners, urls, addrs, err := listen(o, t)
	if err != nil {
		return err
	}
	defer func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}()

	var gate *util.TailnetGate
	if gate, err = tailnetGate(sigCtx, prefix, addrs, o); err != nil {
		return err
	}
	if gate != nil {
		o.tailnet = gate
	}
	tailnetAdmission := ""
	if gate != nil {
		tailnetAdmission = gate.Admission()
	}

	var undo undoStack
	defer func() { err = errors.Join(err, undo.run()) }()

	var r *remote
	if t != nil {
		if r, err = openRemote(t.host, t.dest, t.sshArgs); err != nil {
			return err
		}
		undo.add(r.close)
		o.sshHost = t.name
	}
	op, err := h.open(sigCtx, r, &undo)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()
	if op.lost != nil {
		go func() {
			select {
			case <-op.lost:
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	url := firstPublic(urls, allowed)
	op.setListeners(rexListeners(listenerStatuses(listeners, urls, primaryListenerURL(urls, url, o.allowFor), tailnetAdmission)))
	if gate != nil && op.setPrincipal != nil {
		op.setPrincipal(gate.Principal)
	}
	if o.addHost != "" {
		c, err := addHost(ctx, o.addHost, url)
		if err != nil {
			return fmt.Errorf("rex hosts: %w", err)
		}
		if o.cleanup {
			undo.add(c.undo)
		}
	}
	op.watch(ctx)
	allURLs := slices.Clone(urls)
	if op.extra != nil {
		more, stopExtra := op.extra(ctx, addrs, allowed)
		allURLs = append(allURLs, more...)
		defer func() { cancel(); stopExtra() }()
	}

	handler := allowed.Middleware(op.handler)
	if gate != nil {
		handler = gate.Middleware(handler)
	}
	srv := &http.Server{Handler: handler, ConnContext: allowed.ConnContext}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	names := tailscaleNames(ctx, urls)
	logListening(prefix, urls, names, in.name+": "+op.label)
	status.Report(programstatus.StateWorking, "listening on "+cmp.Or(names[url], url))
	if op.where != "" {
		log.Printf("%s: the backend is %s", prefix, op.where)
	}
	if op.attach != "" {
		log.Printf("%s: to use it natively, run: %s", prefix, styleCmd(op.attach))
	}
	logAdmission(prefix, addrs, allowed, tailnetAdmission)
	if until := allowed.Until(); !until.IsZero() {
		timer := time.AfterFunc(time.Until(until), func() {
			n := allowed.CloseAllowed()
			log.Printf("%s: %s; closed %d LAN connections, and LAN callers are refused from now on; loopback and Tailscale still may connect", prefix, styleWarn("--allow has expired"), n)
		})
		defer timer.Stop()
	}
	hint := o.addHost
	if hint == "" {
		hint = in.defaultHost
	}
	if o.socket != "" {
		sshHint(hint, o.socket)
	} else {
		appHint(hint, cmp.Or(names[url], url))
		showQRCodes(urls, allowed)
	}
	if o.cleanup {
		log.Printf("try %s; Ctrl+C undoes it all, except a host added in Rex.app", styleCmd("rex -S "+o.addHost+" ls"))
	}
	reg := *o
	reg.backend, reg.sock = in.backend, op.label
	if unregister, err := register(reg, allURLs, url, allowed.Until()); err != nil {
		log.Printf("%s: not listed by herdrex ls: %v", prefix, err)
	} else {
		defer unregister()
	}
	if ready != nil {
		_, _ = ready.WriteString(readyMsg)
		_ = ready.Close()
	}
	if err := serve(srv, listeners); err != nil {
		return err
	}
	if op.lost != nil && sigCtx.Err() == nil {
		select {
		case <-op.lost:
			return op.lostErr()
		default:
		}
	}
	return nil
}

// listen binds what o serves on: with t, 127.0.0.1 and the --ts and --lan
// addresses; else --listen's Unix socket, or --ip with the --ts and --lan
// addresses. Without --port it takes the first of candidatePorts where they
// are all free; with --port, that port. A subcommand may have bound them
// already, in o.listeners.
func listen(o *options, t *sshTarget) (listeners []net.Listener, urls []string, addrs []netip.AddrPort, err error) {
	switch {
	case len(o.listeners) > 0:
		listeners = o.listeners
	case t != nil:
		if listeners, err = util.ListenPorts(netip.MustParseAddr("127.0.0.1"), candidatePorts(o, true), o.lanIPs, o.ts); err != nil {
			return nil, nil, nil, err
		}
	case o.socket != "":
		ln, err := util.ListenUnix(o.socket)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("--listen: %w", err)
		}
		return []net.Listener{ln}, []string{unixURL(o.socket)}, nil, nil
	case o.autoPort:
		if listeners, err = util.ListenPorts(o.addr.Addr(), candidatePorts(o, false), o.lanIPs, o.ts); err != nil {
			return nil, nil, nil, err
		}
	default:
		if addrs, err = util.ListenSelected(o.addr, o.lanIPs, o.ts); err != nil {
			return nil, nil, nil, err
		}
		listeners, urls, err = util.ListenAll(addrs)
		return listeners, urls, addrs, err
	}
	for _, ln := range listeners {
		urls = append(urls, "http://"+ln.Addr().String())
		if ap, err := netip.ParseAddrPort(ln.Addr().String()); err == nil {
			addrs = append(addrs, ap)
		}
	}
	return listeners, urls, addrs, nil
}

// urlAddr is the address of an http:// URL that names one.
func urlAddr(u string) (netip.AddrPort, bool) {
	ap, err := netip.ParseAddrPort(strings.TrimPrefix(u, "http://"))
	return ap, err == nil
}

// tailscaleNames maps each Tailscale URL of urls to the same URL by the
// MagicDNS name Tailscale gives its address, when it gives one.
func tailscaleNames(ctx context.Context, urls []string) map[string]string {
	var mu sync.Mutex
	var wg sync.WaitGroup
	names := map[string]string{}
	for _, u := range urls {
		ap, ok := urlAddr(u)
		if !ok || !util.Tailscale(ap.Addr()) {
			continue
		}
		wg.Go(func() {
			if name := util.TailscaleName(ctx, ap.Addr()); name != "" {
				mu.Lock()
				names[u] = "http://" + net.JoinHostPort(name, strconv.Itoa(int(ap.Port())))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return names
}

// logListening logs each of urls, a Tailscale one by its name, with note
// under it.
func logListening(prefix string, urls []string, names map[string]string, note string) {
	for _, u := range urls {
		shown, detail := u, note
		if name, ok := names[u]; ok {
			ap, _ := urlAddr(u)
			shown, detail = name, ap.Addr().String()+"; "+note
		}
		logIndented(prefix+" listening on "+styleURL(shown), styleNote("("+detail+")"))
	}
}

// logAdmission says, for the addresses that are not loopback, who may use
// them, once for all the addresses it says the same of.
func logAdmission(prefix string, addrs []netip.AddrPort, allowed util.AllowList, tailnetAdmission string) {
	var tailnet, lan []string
	for _, a := range addrs {
		switch {
		case a.Addr().IsLoopback():
		case util.Tailscale(a.Addr()):
			tailnet = append(tailnet, a.Addr().String())
		default:
			lan = append(lan, a.Addr().String())
		}
	}
	if len(tailnet) > 0 {
		on := strings.Join(tailnet, ", ")
		switch tailnetAdmission {
		case "tailscale_owner":
			log.Printf("%s: on %s only this machine's Tailscale user may connect; every other tailnet caller is refused", prefix, on)
		case "tailscale_identified":
			log.Printf("%s: on %s every tailnet caller Tailscale can identify may connect", prefix, on)
		default:
			log.Printf("%s: %s on %s; every tailnet device that can reach %s can use every pane", prefix, styleWarn("no authentication"), on, them(tailnet))
		}
	}
	if len(lan) == 0 {
		return
	}
	on := strings.Join(lan, ", ")
	switch {
	case !allowed.Empty() && allowed.String() == util.AllowAll:
		log.Printf("%s: %s on %s; --allow all admits every device that can reach %s%s", prefix, styleWarn("no authentication"), on, them(lan), allowedUntil(allowed))
	case !allowed.Empty():
		log.Printf("%s: on %s only %s may connect from the LAN%s; every other LAN caller is refused", prefix, on, styleWarn(allowed.String()), allowedUntil(allowed))
	default:
		log.Printf("%s: serving %s, but %s", prefix, on, styleWarn("without --allow no device on the LAN may use "+them(lan)))
	}
}

// them is the pronoun for addrs: it, or them.
func them(addrs []string) string {
	if len(addrs) == 1 {
		return "it"
	}
	return "them"
}

// oldSSHForm is the error for herdrex NAME ssh HOST, which --remote replaced,
// or nil when args do not start with ssh.
func oldSSHForm(cmd *cobra.Command, args []string) error {
	if len(args) == 0 || args[0] != "ssh" {
		return nil
	}
	return fmt.Errorf("%s ssh HOST is now %s --remote ssh://HOST, with SSH options as --ssh-option KEY=VALUE; see --help", cmd.CommandPath(), cmd.CommandPath())
}

func noArgs(cmd *cobra.Command, args []string) error {
	if err := oldSSHForm(cmd, args); err != nil {
		return err
	}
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
}
