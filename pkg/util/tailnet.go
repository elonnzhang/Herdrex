package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// tailscaledSockets are the usual LocalAPI socket paths, Linux and macOS
// first, then the places Tailscale packages it.
var tailscaledSockets = []string{
	"/var/run/tailscaled.socket",
	"/var/run/tailscale/tailscaled.sock",
	"/run/tailscale/tailscaled.sock",
	"/tmp/tailscale/tailscaled.sock",
	"/srv/tailscaled.sock",
	"/perm/tailscaled/tailscaled.sock",
	"/var/packages/Tailscale/etc/tailscaled.sock",
	"/var/packages/Tailscale/var/tailscaled.sock",
}

// tailscaleAppIPNPort is where Tailscale.app on macOS keeps its LocalAPI port:
// a symlink whose target is the port number. Its LocalAPI listens on loopback
// TCP and authenticates with the token in sameuserproof-<port> or the
// read-only sameuserproof-ro-<port> next to it.
var tailscaleAppIPNPort = "/Library/Tailscale/ipnport"

// TaggedHostError says the machine is a tagged Tailscale device. A tagged
// device has no owner, so owner-only admission would admit nobody.
type TaggedHostError struct{ Tags []string }

func (e *TaggedHostError) Error() string {
	return fmt.Sprintf("this host is tagged (%s); owner-only admission admits nobody; pass --tailnet-allow-identified", strings.Join(e.Tags, ", "))
}

// TailscaledUnavailableError says tailscaled's LocalAPI could not be reached.
type TailscaledUnavailableError struct {
	Socket string
	Err    error
}

func (e *TailscaledUnavailableError) Error() string {
	if e.Socket == "" {
		return fmt.Sprintf("tailscaled LocalAPI: %v", e.Err)
	}
	return fmt.Sprintf("tailscaled LocalAPI at %s: %v", e.Socket, e.Err)
}

func (e *TailscaledUnavailableError) Unwrap() error { return e.Err }

// TailscaledNotFoundError says no tailscaled LocalAPI socket was found: the
// machine does not run tailscaled, or keeps its socket where discovery does
// not look. Only this error lets callers serve the tailnet unidentified.
type TailscaledNotFoundError struct{}

func (*TailscaledNotFoundError) Error() string {
	return "tailscaled LocalAPI: no socket found; pass --tailscaled-socket"
}

// TailscaledSignedOutError says tailscaled answers but is not signed in, so
// the machine has no Tailscale user and owner-only admission would refuse
// every caller.
type TailscaledSignedOutError struct{ Socket string }

func (e *TailscaledSignedOutError) Error() string {
	return fmt.Sprintf("tailscaled at %s is not signed in; owner-only admission admits nobody; sign in to Tailscale, or pass --tailnet-allow-identified", e.Socket)
}

type tailscaleStatus struct {
	Self struct {
		UserID       uint64   `json:"UserID"`
		Tags         []string `json:"Tags"`
		TailscaleIPs []string `json:"TailscaleIPs"`
	} `json:"Self"`
}

// tailscaleNodeID is a Tailscale node ID as whois writes it: StableID is a
// string, while the legacy ID is a number. Both become the decimal or literal
// string, keeping large numeric IDs exact.
type tailscaleNodeID string

func (id *tailscaleNodeID) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*id = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*id = tailscaleNodeID(strings.TrimSpace(s))
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*id = tailscaleNodeID(n.String())
	return nil
}

// taggedDevicesLogin is the placeholder Tailscale writes in LoginName for a
// tagged device, which has no user of its own. It is not a login name.
const taggedDevicesLogin = "tagged-devices"

type tailscaleWhois struct {
	Node struct {
		ID           tailscaleNodeID `json:"ID"`
		StableID     tailscaleNodeID `json:"StableID"`
		Name         string          `json:"Name"`
		ComputedName string          `json:"ComputedName"`
		Tags         []string        `json:"Tags"`
		User         uint64          `json:"User"`
	} `json:"Node"`
	UserProfile struct {
		ID          uint64 `json:"ID"`
		LoginName   string `json:"LoginName"`
		DisplayName string `json:"DisplayName"`
	} `json:"UserProfile"`
}

// tailnetIdentity is what tailscaled says about one connecting address.
type tailnetIdentity struct {
	UserID      uint64
	LoginName   string
	DisplayName string
	Node        string
	NodeID      string // stable node ID (StableID, or the legacy numeric ID)
	Tags        []string
}

// tailscaledEndpoint says how to reach one tailscaled LocalAPI: a Unix socket,
// or Tailscale.app's loopback TCP port with its sameuserproof token.
type tailscaledEndpoint struct {
	addr    string // socket path or loopback address, for errors
	baseURL string
	token   string // Basic-auth password; empty for a Unix socket
	dial    func(ctx context.Context) (net.Conn, error)
}

func unixTailscaledEndpoint(path string) tailscaledEndpoint {
	return tailscaledEndpoint{
		addr:    path,
		baseURL: "http://local-tailscaled.sock",
		dial: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}
}

func tcpTailscaledEndpoint(port, token string) tailscaledEndpoint {
	addr := net.JoinHostPort("127.0.0.1", port)
	return tailscaledEndpoint{
		addr:    addr,
		baseURL: "http://" + addr,
		token:   token,
		dial: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}
}

// tailscaleAppTailscaled finds Tailscale.app's LocalAPI from its ipnport
// symlink. found is false when the machine has no Tailscale.app.
func tailscaleAppTailscaled() (ep tailscaledEndpoint, found bool, err error) {
	port, err := os.Readlink(tailscaleAppIPNPort)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return tailscaledEndpoint{}, false, nil
		}
		return tailscaledEndpoint{}, false, err
	}
	port = strings.TrimSpace(port)
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return tailscaledEndpoint{}, false, fmt.Errorf("%s: invalid port %q", tailscaleAppIPNPort, port)
	}
	token, err := tailscaleAppToken(filepath.Dir(tailscaleAppIPNPort), port)
	if err != nil {
		return tailscaledEndpoint{}, false, err
	}
	return tcpTailscaledEndpoint(port, token), true, nil
}

// tailscaleAppToken reads the token Tailscale.app requires on its LocalAPI.
// The calls herdrex makes only read, so the read-only token is preferred; the
// full token is the fallback when only it is readable.
func tailscaleAppToken(dir, port string) (string, error) {
	var lastErr error
	for _, name := range []string{"sameuserproof-ro-" + port, "sameuserproof-" + port} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			lastErr = err
			continue
		}
		if tok := strings.TrimSpace(string(b)); tok != "" {
			return tok, nil
		}
		lastErr = fmt.Errorf("%s is empty", name)
	}
	if lastErr == nil {
		lastErr = fs.ErrNotExist
	}
	return "", lastErr
}

// tailscaledInstance is one tailscaled LocalAPI of this machine that answered.
// A machine can run several: for example the open-source tailscaled from
// Homebrew next to Tailscale.app on macOS, each in its own tailnet.
type tailscaledInstance struct {
	addr       string
	client     *http.Client
	baseURL    string
	token      string
	selfUserID uint64
	selfIPs    map[netip.Addr]struct{}
}

func (inst *tailscaledInstance) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if inst.token != "" {
		req.SetBasicAuth("", inst.token)
	}
	return inst.client.Do(req)
}

// TailnetGate admits and identifies connections that arrive on a Tailscale
// address of this machine, asking tailscaled's LocalAPI who is calling.
type TailnetGate struct {
	instances       []*tailscaledInstance
	allowIdentified bool
	admission       string
}

// NewTailnetGate connects to the tailscaled LocalAPIs of this machine: the
// socket when one is given, or every LocalAPI discovered otherwise (the usual
// Unix sockets and, on macOS, Tailscale.app's ipnport LocalAPI). In owner mode
// only this machine's Tailscale user is admitted; allowIdentified admits any
// caller Tailscale can identify.
func NewTailnetGate(ctx context.Context, socket string, allowIdentified bool) (*TailnetGate, error) {
	admission := "tailscale_owner"
	if allowIdentified {
		admission = "tailscale_identified"
	}
	if socket != "" {
		inst, err := connectTailscaled(ctx, unixTailscaledEndpoint(socket), allowIdentified)
		if err != nil {
			return nil, err
		}
		return &TailnetGate{instances: []*tailscaledInstance{inst}, allowIdentified: allowIdentified, admission: admission}, nil
	}
	var endpoints []tailscaledEndpoint
	var failures []error
	for _, path := range tailscaledSockets {
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			// A socket we cannot look at might be this machine's tailscaled.
			// Reporting not-found would let the caller serve the tailnet
			// unidentified for the life of the process.
			return nil, &TailscaledUnavailableError{Socket: path, Err: err}
		}
		endpoints = append(endpoints, unixTailscaledEndpoint(path))
	}
	app, found, err := tailscaleAppTailscaled()
	if err != nil {
		// Tailscale.app is installed (its ipnport file is there) but cannot be
		// used: unavailable, not not-found, for the same reason.
		failures = append(failures, &TailscaledUnavailableError{Socket: tailscaleAppIPNPort, Err: err})
	} else if found {
		endpoints = append(endpoints, app)
	}
	var instances []*tailscaledInstance
	for _, ep := range endpoints {
		inst, err := connectTailscaled(ctx, ep, allowIdentified)
		if err == nil {
			instances = append(instances, inst)
			continue
		}
		// An upgrade leaves stale socket files behind: skip a candidate that
		// does not answer when another does. A host that answers with an
		// unsigned or tagged identity is the machine's verdict, not an
		// unusable socket.
		var unavailable *TailscaledUnavailableError
		if !errors.As(err, &unavailable) {
			return nil, err
		}
		failures = append(failures, err)
	}
	if len(instances) == 0 {
		if len(failures) == 0 {
			return nil, &TailscaledNotFoundError{}
		}
		return nil, &TailscaledUnavailableError{Err: fmt.Errorf("no LocalAPI answered among %d endpoints: %w", len(failures), errors.Join(failures...))}
	}
	return &TailnetGate{instances: instances, allowIdentified: allowIdentified, admission: admission}, nil
}

// connectTailscaled asks the LocalAPI at ep who this machine is.
func connectTailscaled(ctx context.Context, ep tailscaledEndpoint, allowIdentified bool) (*tailscaledInstance, error) {
	inst := &tailscaledInstance{
		addr:    ep.addr,
		baseURL: ep.baseURL,
		token:   ep.token,
		client: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return ep.dial(ctx)
			}},
		},
	}
	resp, err := inst.get(ctx, "/localapi/v0/status?peers=false")
	if err != nil {
		return nil, &TailscaledUnavailableError{Socket: ep.addr, Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &TailscaledUnavailableError{Socket: ep.addr, Err: fmt.Errorf("status: %s: %s", resp.Status, strings.TrimSpace(string(body)))}
	}
	var st tailscaleStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, &TailscaledUnavailableError{Socket: ep.addr, Err: fmt.Errorf("status: %w", err)}
	}
	if len(st.Self.Tags) > 0 && !allowIdentified {
		return nil, &TaggedHostError{Tags: st.Self.Tags}
	}
	if st.Self.UserID == 0 && len(st.Self.Tags) == 0 && !allowIdentified {
		return nil, &TailscaledSignedOutError{Socket: ep.addr}
	}
	inst.selfUserID = st.Self.UserID
	for _, s := range st.Self.TailscaleIPs {
		if ip, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
			if inst.selfIPs == nil {
				inst.selfIPs = map[netip.Addr]struct{}{}
			}
			inst.selfIPs[ip.Unmap()] = struct{}{}
		}
	}
	return inst, nil
}

// Admission is the listener admission server.status reports.
func (g *TailnetGate) Admission() string { return g.admission }

type tailnetPrincipalKey struct{}

// Principal is the principal a request that the middleware admitted carries.
// It is nil for requests that did not come in on a Tailscale address.
func (g *TailnetGate) Principal(r *http.Request) map[string]any {
	p, _ := r.Context().Value(tailnetPrincipalKey{}).(map[string]any)
	return p
}

// Middleware identifies and admits requests that arrive on this machine's
// Tailscale addresses, and refuses those Tailscale callers it cannot admit.
// Other requests pass through untouched.
func (g *TailnetGate) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !onTailscale(r) {
			next.ServeHTTP(w, r)
			return
		}
		id, inst, err := g.identify(r)
		if err != nil {
			log.Printf("herdrex: refused %s: tailscaled could not identify it: %v", r.RemoteAddr, err)
			http.Error(w, "forbidden: Tailscale could not identify this connection", http.StatusForbidden)
			return
		}
		if !g.allowIdentified && !isOwner(inst, id) {
			log.Printf("herdrex: refused %s: Tailscale user %d is not this machine's user", r.RemoteAddr, id.UserID)
			http.Error(w, "forbidden: this Tailscale user may not connect", http.StatusForbidden)
			return
		}
		p := g.principal(r.RemoteAddr, id)
		ctx := context.WithValue(r.Context(), tailnetPrincipalKey{}, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// identify asks the tailscaled instances who is calling. A request that
// reached a Tailscale address belongs to the instance that owns that local
// address; when no instance claims it (a status that names no addresses),
// every instance is asked in order and the first that knows the caller wins.
func (g *TailnetGate) identify(r *http.Request) (tailnetIdentity, *tailscaledInstance, error) {
	candidates := g.instances
	if local, ok := requestLocalAddr(r); ok {
		var matching []*tailscaledInstance
		for _, inst := range g.instances {
			if _, ok := inst.selfIPs[local]; ok {
				matching = append(matching, inst)
			}
		}
		if len(matching) > 0 {
			candidates = matching
		}
	}
	if len(candidates) == 0 {
		return tailnetIdentity{}, nil, errors.New("no tailscaled LocalAPI")
	}
	var errs []error
	for _, inst := range candidates {
		id, err := inst.whois(r.Context(), r.RemoteAddr)
		if err == nil {
			return id, inst, nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 1 {
		return tailnetIdentity{}, nil, errs[0]
	}
	return tailnetIdentity{}, nil, errors.Join(errs...)
}

func requestLocalAddr(r *http.Request) (netip.Addr, bool) {
	a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return netip.Addr{}, false
	}
	ip, err := clientAddr(a.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ip, true
}

func isOwner(inst *tailscaledInstance, id tailnetIdentity) bool {
	// A tagged device has no owner, so it is never the machine's own user.
	return len(id.Tags) == 0 && id.UserID != 0 && id.UserID == inst.selfUserID
}

func (g *TailnetGate) principal(remote string, id tailnetIdentity) map[string]any {
	display := id.LoginName
	if display == "" {
		display = id.Node
	}
	if display == "" {
		display = "tailscale"
	}
	p := map[string]any{
		"kind":        "tailscale",
		"transport":   "tailscale",
		"display":     display,
		"remote_addr": remote,
		"login_name":  id.LoginName,
		"node":        id.Node,
		"path":        []string{"tailnet"},
	}
	// A tagged device has no user of its own: whois may name the owning
	// user's profile, but writing its ID would read as the device's own
	// user. Tagged devices are identified by their node instead.
	if id.UserID != 0 && len(id.Tags) == 0 {
		p["user_id"] = strconv.FormatUint(id.UserID, 10)
	}
	if id.NodeID != "" {
		p["node_id"] = id.NodeID
	}
	if len(id.Tags) > 0 {
		p["tags"] = id.Tags
	}
	return p
}

func (inst *tailscaledInstance) whois(ctx context.Context, remote string) (tailnetIdentity, error) {
	q := url.Values{}
	q.Set("proto", "tcp")
	q.Set("addr", remote)
	resp, err := inst.get(ctx, "/localapi/v0/whois?"+q.Encode())
	if err != nil {
		return tailnetIdentity{}, fmt.Errorf("whois %s via %s: %w", remote, inst.addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tailnetIdentity{}, fmt.Errorf("whois %s via %s: %s", remote, inst.addr, resp.Status)
	}
	var body tailscaleWhois
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return tailnetIdentity{}, fmt.Errorf("whois %s via %s: %w", remote, inst.addr, err)
	}
	node := body.Node.ComputedName
	if node == "" {
		node = strings.TrimSuffix(body.Node.Name, ".")
	}
	nodeID := string(body.Node.StableID)
	if nodeID == "" || nodeID == "0" {
		nodeID = string(body.Node.ID)
	}
	if nodeID == "0" {
		nodeID = ""
	}
	loginName := body.UserProfile.LoginName
	if loginName == taggedDevicesLogin {
		loginName = ""
	}
	uid := body.UserProfile.ID
	if uid == 0 {
		uid = body.Node.User
	}
	if uid == 0 && nodeID == "" {
		// An answer that names no user and no stable node must not be
		// admitted: a login name can be shared or renamed, and the
		// "tagged-devices" placeholder names no one.
		return tailnetIdentity{}, fmt.Errorf("whois %s via %s: tailscaled named no user and no stable node ID", remote, inst.addr)
	}
	return tailnetIdentity{
		UserID:      uid,
		LoginName:   loginName,
		DisplayName: body.UserProfile.DisplayName,
		Node:        node,
		NodeID:      nodeID,
		Tags:        body.Node.Tags,
	}, nil
}
