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
	"net/url"
	"os"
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
		UserID uint64   `json:"UserID"`
		Tags   []string `json:"Tags"`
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

// TailnetGate admits and identifies connections that arrive on a Tailscale
// address of this machine, asking tailscaled's LocalAPI who is calling.
type TailnetGate struct {
	client          *http.Client
	selfUserID      uint64
	allowIdentified bool
	admission       string
}

// NewTailnetGate connects to tailscaled's LocalAPI at socket (discovering the
// usual path, trying each that exists, when empty). In owner mode only this
// machine's Tailscale user is admitted; allowIdentified admits any caller
// Tailscale can identify.
func NewTailnetGate(ctx context.Context, socket string, allowIdentified bool) (*TailnetGate, error) {
	if socket != "" {
		return connectTailscaled(ctx, socket, allowIdentified)
	}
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
		g, err := connectTailscaled(ctx, path, allowIdentified)
		if err == nil {
			return g, nil
		}
		// An upgrade leaves stale socket files behind: try the next usual
		// path. A host that answers with an unsigned or tagged identity is
		// the machine's verdict, not an unusable socket.
		var unavailable *TailscaledUnavailableError
		if !errors.As(err, &unavailable) {
			return nil, err
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return nil, &TailscaledNotFoundError{}
	}
	return nil, &TailscaledUnavailableError{Err: fmt.Errorf("no LocalAPI answered among %d sockets: %w", len(failures), errors.Join(failures...))}
}

// connectTailscaled asks the LocalAPI at path who this machine is.
func connectTailscaled(ctx context.Context, path string, allowIdentified bool) (*TailnetGate, error) {
	g := &TailnetGate{
		allowIdentified: allowIdentified,
		admission:       "tailscale_owner",
		client: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", path)
			}},
		},
	}
	if allowIdentified {
		g.admission = "tailscale_identified"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status?peers=false", nil)
	if err != nil {
		return nil, &TailscaledUnavailableError{Socket: path, Err: err}
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, &TailscaledUnavailableError{Socket: path, Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &TailscaledUnavailableError{Socket: path, Err: fmt.Errorf("status: %s: %s", resp.Status, strings.TrimSpace(string(body)))}
	}
	var st tailscaleStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, &TailscaledUnavailableError{Socket: path, Err: fmt.Errorf("status: %w", err)}
	}
	if len(st.Self.Tags) > 0 && !allowIdentified {
		return nil, &TaggedHostError{Tags: st.Self.Tags}
	}
	if st.Self.UserID == 0 && len(st.Self.Tags) == 0 && !allowIdentified {
		return nil, &TailscaledSignedOutError{Socket: path}
	}
	g.selfUserID = st.Self.UserID
	return g, nil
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
		id, err := g.whois(r.Context(), r.RemoteAddr)
		if err != nil {
			log.Printf("herdrex: refused %s: tailscaled could not identify it: %v", r.RemoteAddr, err)
			http.Error(w, "forbidden: Tailscale could not identify this connection", http.StatusForbidden)
			return
		}
		if !g.allowIdentified && !g.isOwner(id) {
			log.Printf("herdrex: refused %s: Tailscale user %d is not this machine's user", r.RemoteAddr, id.UserID)
			http.Error(w, "forbidden: this Tailscale user may not connect", http.StatusForbidden)
			return
		}
		p := g.principal(r.RemoteAddr, id)
		ctx := context.WithValue(r.Context(), tailnetPrincipalKey{}, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (g *TailnetGate) isOwner(id tailnetIdentity) bool {
	// A tagged device has no owner, so it is never the machine's own user.
	return len(id.Tags) == 0 && id.UserID != 0 && id.UserID == g.selfUserID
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

func (g *TailnetGate) whois(ctx context.Context, remote string) (tailnetIdentity, error) {
	q := url.Values{}
	q.Set("proto", "tcp")
	q.Set("addr", remote)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/whois?"+q.Encode(), nil)
	if err != nil {
		return tailnetIdentity{}, err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return tailnetIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tailnetIdentity{}, fmt.Errorf("whois %s: %s", remote, resp.Status)
	}
	var body tailscaleWhois
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return tailnetIdentity{}, fmt.Errorf("whois %s: %w", remote, err)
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
		return tailnetIdentity{}, fmt.Errorf("whois %s: tailscaled named no user and no stable node ID", remote)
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
