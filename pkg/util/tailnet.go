package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// TailscaledSocket picks the tailscaled LocalAPI socket: explicit when set,
// otherwise the first usual path that exists.
func TailscaledSocket(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	for _, p := range tailscaledSockets {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", &TailscaledUnavailableError{Err: errors.New("no socket found; pass --tailscaled-socket")}
}

type tailscaleStatus struct {
	Self struct {
		UserID uint64   `json:"UserID"`
		Tags   []string `json:"Tags"`
	} `json:"Self"`
}

type tailscaleWhois struct {
	Node struct {
		Name         string   `json:"Name"`
		ComputedName string   `json:"ComputedName"`
		Tags         []string `json:"Tags"`
		User         uint64   `json:"User"`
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
// usual path when empty). In owner mode only this machine's Tailscale user is
// admitted; allowIdentified admits any caller Tailscale can identify.
func NewTailnetGate(ctx context.Context, socket string, allowIdentified bool) (*TailnetGate, error) {
	path, err := TailscaledSocket(socket)
	if err != nil {
		return nil, err
	}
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
	g.selfUserID = st.Self.UserID
	if len(st.Self.Tags) > 0 && !allowIdentified {
		return nil, &TaggedHostError{Tags: st.Self.Tags}
	}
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
		"user_id":     strconv.FormatUint(id.UserID, 10),
		"login_name":  id.LoginName,
		"node":        id.Node,
		"path":        []string{"tailnet"},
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
	uid := body.UserProfile.ID
	if uid == 0 {
		uid = body.Node.User
	}
	return tailnetIdentity{
		UserID:      uid,
		LoginName:   body.UserProfile.LoginName,
		DisplayName: body.UserProfile.DisplayName,
		Node:        node,
		Tags:        body.Node.Tags,
	}, nil
}
