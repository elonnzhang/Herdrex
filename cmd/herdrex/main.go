// Command herdrex exposes a Herdr server as a Rex host.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/util"

	"github.com/spf13/cobra"
)

// version is set with -ldflags "-X main.version=..."; otherwise it comes
// from the module version that go install records.
var version = ""

const long = `> 

herdrex serves a Herdr server as a Rex host, so that Rex.app and the rex command line can use its workspaces as sessions, its tabs as windows and its panes as blocks.

The bridge has no accounts or passwords of its own. On a loopback address only this machine can reach it. --ts adds this machine's Tailscale addresses; --lan uses en0 by default or selects LAN addresses from its values. On a Tailscale address, tailscaled's LocalAPI identifies each caller (--tailscaled-socket names its socket; otherwise the usual Unix sockets and, on macOS, Tailscale.app's ipnport LocalAPI are discovered, and a machine running several tailscaled instances identifies a caller by the instance that owns the local Tailscale address it reached): by default only this machine's own Tailscale user may connect, and --tailnet-allow-identified admits any caller Tailscale can identify. A tagged host, or one whose tailscaled is not signed in, fails owner-only startup and needs --tailnet-allow-identified. A tailscaled that answers but cannot identify this machine fails startup too. Only when no tailscaled socket is found, and neither tailnet flag was given, does herdrex warn and let every tailnet device that can reach the machine connect. Both tailnet flags need a Tailscale address. A caller from the same 100.64.0.0/10 range on a LAN address needs --allow. A LAN address admits only this machine until --allow names the LAN networks that may connect (--allow all names every address); every other LAN caller is refused. --allow-for ends --allow after a duration and closes the connections it admitted. Loopback always may connect. A browser must name the bridge by IP address or localhost.

--add-host adds the host for the rex command line. 
Rex.app does not read those hosts: add it in Rex.app under Settings > Remote Host, with the name and address herdrex prints when it starts.`

const example = `
  # only herdrex，serve the default Herdr on 127.0.0.1:7388, you need to add host in Rex.app manually
  herdrex
  
  # serve the default Herdr on 127.0.0.1:7388 and add it to your Rex hosts
  # as "herdr"; then: rex -S herdr ls
  herdrex --add-host

  # serve a Herdr that is already running at another socket, on another port
  herdrex --herdr-socket /tmp/herdr/herdr.sock --port 7392

  # the same as --ip 100.64.0.9 --port 7388
  herdrex --listen 100.64.0.9:7388

  # serve on a Unix socket only; from another machine:
  # rex hosts add box ssh://you@box/home/you/.cache/herdrex/rex.sock
  herdrex --listen unix:///home/you/.cache/herdrex/rex.sock --daemon

  # start a new Herdr server at that socket, serve it, stop it on Ctrl+C
  herdrex --herdr-socket /tmp/herdr/x.sock --start --add-host=x

  # start a new Herdr server under /tmp, serve it, stop it and remove it on Ctrl+C
  herdrex --new --add-host=x

  # the same in the background, still running after the terminal closes
  herdrex --add-host --daemon

  # try it without touching your Herdr; Ctrl+C undoes everything
  herdrex test

  # serve it to your other devices over Tailscale and the LAN, as host "studio"
  herdrex --ts --lan --port 1234 --add-host=studio

  # the same, but only this machine and 192.168.1.0/24 may connect
  herdrex --lan --allow 192.168.1.0/24 --add-host=studio

  # let any LAN device connect for the next two hours only
  herdrex --lan --allow all --allow-for 2h`

// options are the command's flags.
type options struct {
	sock              string
	ip                string        // the address to serve on, beside the ones --lan and --ts add
	port              int           // the port of every address
	listen            string        // ip:port, the older spelling of --ip with --port
	ts                bool          // also serve on this machine's Tailscale address
	lan               []string      // LAN selectors; bare --lan selects en0
	lanIPs            []netip.Addr  // resolved local addresses passed to run and --daemon child
	allow             []string      // LAN networks that may connect, or "all"; loopback and Tailscale always may
	allowFor          time.Duration // how long allow admits callers; 0 for no limit
	tsAllowIdentified bool          // --tailnet-allow-identified: admit any caller Tailscale can identify
	tsSocket          string        // --tailscaled-socket: tailscaled LocalAPI socket path; "" discovers it
	notify            bool
	addHost           string // "" leaves the Rex hosts alone
	start             bool   // start a Herdr server at sock
	temp              bool   // --new: sock is a fresh one under /tmp, and goes with the server on exit
	cleanup           bool   // on exit, undo the host change and remove the started server's files
	daemon            bool   // run in the background
	logFile           string // where the background process logs; "" for daemonLog

	addr      netip.AddrPort    // resolved by resolveAddr before run
	autoPort  bool              // --port was not given: serve on the first free port from addr's upward
	socket    string            // --listen unix:///PATH: serve on this socket alone
	listeners []net.Listener    // sockets already bound by a subcommand; nil binds addr and the --lan, --ts ones
	files     backend.Files     // where the panes' files are, for uploads and downloads; nil for this machine
	sshHost   string            // --remote: [USER@]HOST[:PORT], for the registry record
	backend   registry.Backend  // "" / "herdr" for legacy Herdr, "hc" for herdr-core
	tailnet   *util.TailnetGate // Tailscale identity for tailnet listeners; nil when tailscaled is not used
}

// Defaults of herdrex test.
const (
	testSocket = "/tmp/herdr/herdr-for-rex.sock"
	testHost   = "herdr-in-Rex"
)

const testLong = `test starts a Herdr server of its own, serves it as a Rex host and adds that host to your Rex hosts, so that you can try Herdr in Rex.app or with rex -S ` + testHost + ` without touching your Herdr. It runs in the foreground.

Rex.app does not read these hosts: add the host in Rex.app under 
Settings > Remote Host, as herdrex prints when it starts.

To watch the same Herdr in its own TUI while test runs, in another terminal:

  HERDR_SOCKET_PATH=` + testSocket + ` herdr

Run it only while test runs: without a server there, herdr starts one that uses your own Herdr config and that test does not stop. Ctrl+C in test stops the server, which ends that TUI too.

Ctrl+C removes the Rex host (or gives back the endpoints of one it changed), stops the Herdr server and removes its socket, config and state. 
A host added in Rex.app stays; remove it there.

It is herdrex --start --add-host with these defaults and that cleanup.`

func main() {
	cmd := command()
	cmd.SetArgs(normalizeLANArgs(os.Args[1:]))
	if err := cmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func command() *cobra.Command {
	cmd := hostCommand("herdr", "herdrex")
	cmd.Short = "Serve Herdr, herdr-core (hc) or tmux as a Rex host"
	cmd.Version = buildVersion()
	for _, name := range hostNames {
		cmd.AddCommand(hostCommand(name, name))
	}
	cmd.AddCommand(updateCommand())
	cmd.AddCommand(lsCommand())
	cmd.AddCommand(stopCommand())
	cmd.AddCommand(restartCommand())
	cmd.AddCommand(rexCommand())
	cmd.AddCommand(viewCommand())
	return cmd
}

// background starts herdrex in the background with o's flags and returns
// once it serves.
func background(o options) error {
	file := o.logFile
	if file == "" {
		name := strconv.Itoa(int(o.addr.Port()))
		if o.autoPort { // the child picks the port; this keeps two of them apart
			name += "-" + strconv.Itoa(os.Getpid())
		}
		if o.socket != "" {
			name = fmt.Sprintf("unix-%x", sha256.Sum256([]byte(o.socket)))[:len("unix-")+8]
		}
		var err error
		if file, err = daemonLog(name); err != nil {
			return err
		}
	}
	return daemonize(file, o.lanIPs)
}

// resolveAddr turns --listen, or --ip with --port, into the address to serve
// on. The two spellings do not mix: --listen already holds both parts.
func resolveAddr(cmd *cobra.Command, o options) (netip.AddrPort, error) {
	if o.listen != "" {
		if cmd.Flags().Changed("ip") || cmd.Flags().Changed("port") {
			return netip.AddrPort{}, fmt.Errorf("--listen holds the ip and the port; use it alone, or use --ip and --port")
		}
		addr, err := netip.ParseAddrPort(o.listen)
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("--listen: %w", err)
		}
		return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), nil
	}
	ip, err := netip.ParseAddr(o.ip)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("--ip: %w", err)
	}
	if o.port < 1 || o.port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("--port %d: want 1 to 65535", o.port)
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(o.port)), nil
}

func resolveNetworkOptions(cmd *cobra.Command, o *options) error {
	sock, ok, err := unixListen(o.listen)
	if err != nil {
		return err
	}
	if ok { // the socket's mode is its access control; the TCP options have nothing to apply to
		for _, name := range []string{"ip", "port", "ts", "lan", "allow", "allow-for", "tailnet-allow-identified", "tailscaled-socket"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--listen %s serves only that socket; --%s needs a TCP address", o.listen, name)
			}
		}
		o.socket = sock
		return nil
	}
	addr, err := resolveAddr(cmd, *o)
	if err != nil {
		return err
	}
	o.addr = addr
	o.autoPort = !cmd.Flags().Changed("port") && o.listen == ""
	changedLAN := cmd.Flags().Changed("lan")
	if selection, ok := os.LookupEnv(daemonLANSelectionEnv); ok {
		os.Unsetenv(daemonLANSelectionEnv)
		if os.Getenv(readyEnv) != "" && changedLAN {
			o.lanIPs, err = util.ParseLANSelection(selection)
			return err
		}
	}
	if !changedLAN {
		return nil
	}
	o.lanIPs, err = util.SelectLAN(o.lan)
	return err
}

// unixListen reads --listen unix:///PATH. ok is false for any other value,
// which is a TCP address.
func unixListen(listen string) (path string, ok bool, err error) {
	if !strings.HasPrefix(listen, "unix:") {
		return "", false, nil
	}
	u, err := url.Parse(listen)
	if err != nil {
		return "", true, fmt.Errorf("--listen: %w", err)
	}
	if u.Host != "" || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(u.Path) {
		return "", true, fmt.Errorf("--listen %s: want unix:///ABSOLUTE/PATH", listen)
	}
	return filepath.Clean(u.Path), true, nil
}

// unixURL is the address of the socket at path, as Rex writes it.
func unixURL(path string) string { return (&url.URL{Scheme: "unix", Path: path}).String() }

func normalizeLANArgs(args []string) []string {
	if len(args) >= 2 && args[0] == "rex" && args[1] == "hc" {
		args = rewriteRexHCArgs(args)
	}
	return rewriteLAN(args)
}

// rewriteRexHCArgs normalizes single-dash -all and -all=<v> to --all / --all=<v>
// for `herdrex rex hc ls` before "--", while leaving other subcommands and flag
// value tokens untouched.
func rewriteRexHCArgs(args []string) []string {
	out := slices.Clone(args)
	subcmd := ""
	for i := 2; i < len(out); i++ {
		arg := out[i]
		if arg == "--" {
			break
		}
		if rexHCFlagTakesValue(arg) {
			i++
			continue
		}
		if arg != "-" && strings.HasPrefix(arg, "-") {
			continue
		}
		subcmd = arg
		break
	}
	if subcmd != "ls" {
		return out
	}
	for i := 2; i < len(out); i++ {
		arg := out[i]
		if arg == "--" {
			break
		}
		if rexHCFlagTakesValue(arg) {
			i++
			continue
		}
		if arg == "-all" || strings.HasPrefix(arg, "-all=") {
			out[i] = "-" + arg
		}
	}
	return out
}

func rexHCFlagTakesValue(arg string) bool {
	return arg == "--pid" || arg == "--label" || arg == "--client-label"
}

// rewriteLAN gives every --lan its value as --lan=VALUE: the selector that
// follows it, or util.LANBare for a bare --lan.
func rewriteLAN(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return append(out, args[i:]...)
		}
		if args[i] != "--lan" {
			out = append(out, args[i])
			continue
		}
		if i+1 < len(args) && util.LANSelector(args[i+1]) {
			out = append(out, "--lan="+args[i+1])
			i++
			continue
		}
		out = append(out, "--lan="+util.LANBare)
	}
	return out
}

func unexpectedLANArg(args []string) (string, bool) {
	for _, arg := range args {
		if !util.LANSelector(arg) {
			return arg, false
		}
	}
	return args[len(args)-1], true
}

// buildVersion is version, or the module version go install records.
func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}

// primaryListenerURL picks the primary URL advertised in server.status. When
// --allow-for is set, LAN admission expires after that duration, so keep the
// non-expiring base listener (urls[0]) as primary instead of a temporary LAN
// address.
func primaryListenerURL(urls []string, publicURL string, allowFor time.Duration) string {
	if allowFor > 0 && len(urls) > 0 {
		return urls[0]
	}
	return publicURL
}

// listenerStatuses describes the bound listeners for server.status, primary first.
func listenerStatuses(listeners []net.Listener, urls []string, primary, tailnetAdmission string) []map[string]any {
	out := make([]map[string]any, 0, len(urls))
	makeEntry := func(i int, isPrimary bool) map[string]any {
		u := urls[i]
		transport := "tcp"
		admission := "anonymous"
		endpoint := strings.TrimPrefix(u, "http://")
		if strings.HasPrefix(u, "unix:") {
			transport = "unix"
			endpoint = u
		} else if ap, ok := urlAddr(u); ok && util.Tailscale(ap.Addr()) && tailnetAdmission != "" {
			transport = "tailscale"
			admission = tailnetAdmission
		}
		entry := map[string]any{
			"endpoint":  endpoint,
			"transport": transport,
			"admission": admission,
		}
		if i < len(listeners) && listeners[i] != nil {
			entry["addresses"] = []string{listeners[i].Addr().String()}
		}
		if isPrimary {
			entry["primary"] = true
		}
		return entry
	}
	primaryIdx := 0
	for i, u := range urls {
		if u == primary {
			primaryIdx = i
			break
		}
	}
	if len(urls) > 0 {
		out = append(out, makeEntry(primaryIdx, true))
		for i := range urls {
			if i != primaryIdx {
				out = append(out, makeEntry(i, false))
			}
		}
	}
	return out
}

// rexListeners is listenerStatuses as server.status reports them.
func rexListeners(statuses []map[string]any) []backend.Listener {
	var out []backend.Listener
	raw, _ := json.Marshal(statuses)
	_ = json.Unmarshal(raw, &out)
	return out
}

// firstPublic picks the URL to hand out: the first one that is not loopback
// and that allowed admits, so that other devices can reach it and this
// machine, connecting to its own address from that address, is let in; the
// loopback one when there is no such URL, as without --allow.
func firstPublic(urls []string, allowed util.AllowList) string {
	for _, u := range urls {
		ap, err := netip.ParseAddrPort(strings.TrimPrefix(u, "http://"))
		if err == nil && !ap.Addr().IsLoopback() && allowed.Contains(ap.Addr()) {
			return u
		}
	}
	for _, u := range urls {
		if ap, err := netip.ParseAddrPort(strings.TrimPrefix(u, "http://")); err == nil && ap.Addr().IsLoopback() {
			return u
		}
	}
	return urls[0]
}

// allowedUntil says, for a log line, when allowed stops admitting callers.
func allowedUntil(allowed util.AllowList) string {
	if until := allowed.Until(); !until.IsZero() {
		return " until " + until.Format("15:04:05")
	}
	return ""
}

// showQRCodes prints one address and its code for every address served,
// loopback included, then says when the LAN codes refuse every device.
func showQRCodes(urls []string, allowed util.AllowList) {
	closed, loopback := 0, ""
	util.ShowQRCodes(urls, styleURL)
	for _, url := range urls {
		ap, err := netip.ParseAddrPort(strings.TrimPrefix(url, "http://"))
		if err != nil {
			continue
		}
		if ap.Addr().IsLoopback() {
			loopback = url
		} else if !util.Tailscale(ap.Addr()) && allowed.Empty() {
			closed++
		}
	}
	if closed > 0 && loopback != "" {
		log.Printf("herdrex: this machine can use %s; devices that scan a LAN code are refused until %s names their network", styleURL(loopback), styleWarn("--allow"))
	}
}

// serve runs the server on every listener until one fails or they all stop.
func serve(srv *http.Server, listeners []net.Listener) error {
	errc := make(chan error, len(listeners))
	for _, ln := range listeners {
		go func(ln net.Listener) { errc <- srv.Serve(ln) }(ln)
	}
	var first error
	for range listeners {
		if err := <-errc; err != nil && err != http.ErrServerClosed && first == nil {
			first = err
			srv.Close()
		}
	}
	return first
}

// appHint tells how to add the bridge in Rex.app, which does not read the
// hosts that rex hosts add keeps.
func appHint(name, url string) {
	if name == "" {
		name = defaultHost
	}
	log.Printf("to use it in Rex.app: Settings > Remote Host, add a host named %s at %s", styleCmd(name), styleURL(url))
}

// sshHint tells how another machine reaches the bridge on the Unix socket at
// path: rex forwards ssh://USER@HOST/PATH straight to that socket over SSH,
// running nothing on this machine.
func sshHint(name, path string) {
	if name == "" {
		name = defaultHost
	}
	log.Printf("from another machine: %s (or Rex.app: Settings > Remote Host); HOST may be your SSH alias for this machine", styleCmd("rex hosts add "+name+" "+sshEndpoint(path)))
}

// sshEndpoint is the ssh:// address of the socket at path on this machine,
// as this user.
func sshEndpoint(path string) string {
	u := &url.URL{Scheme: "ssh", Host: "HOST", Path: path}
	if host, err := os.Hostname(); err == nil && host != "" {
		u.Host = host
	}
	if me, err := user.Current(); err == nil && me.Username != "" {
		u.User = url.User(me.Username)
	}
	return u.String()
}
