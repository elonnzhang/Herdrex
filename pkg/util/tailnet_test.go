package util

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeTailscaled struct {
	statusJSON string
	whois      map[string]string
	whoisCalls atomic.Int32
}

func startFakeTailscaled(t *testing.T, f *fakeTailscaled) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hxts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "tailscaled.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/localapi/v0/status":
			if r.URL.Query().Get("peers") != "false" {
				t.Errorf("status query = %q; want peers=false", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, f.statusJSON)
		case "/localapi/v0/whois":
			f.whoisCalls.Add(1)
			if r.URL.Query().Get("proto") != "tcp" {
				t.Errorf("whois proto = %q", r.URL.Query().Get("proto"))
			}
			body, ok := f.whois[r.URL.Query().Get("addr")]
			if !ok {
				http.Error(w, "no such peer", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, body)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

func tailnetRequest(local, remote string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://tailnet.test/", nil)
	r.RemoteAddr = remote
	ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(local), Port: 7389})
	return r.WithContext(ctx)
}

func TestTailnetGateOwnerAdmission(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100,"Tags":null}}`,
		whois: map[string]string{
			"100.64.0.2:1234": `{"Node":{"Name":"laptop.tail.ts.net.","ComputedName":"laptop","Tags":null},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
			"100.64.0.3:1234": `{"Node":{"Name":"phone.tail.ts.net.","ComputedName":"phone"},"UserProfile":{"ID":200,"LoginName":"bob@example.com"}}`,
			"100.64.0.4:1234": `{"Node":{"Name":"ci.tail.ts.net.","ComputedName":"ci","Tags":["tag:ci"]},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	socket := startFakeTailscaled(t, f)
	g, err := NewTailnetGate(t.Context(), socket, false)
	if err != nil {
		t.Fatal(err)
	}
	if g.Admission() != "tailscale_owner" {
		t.Fatalf("admission = %q; want tailscale_owner", g.Admission())
	}

	owned := tailnetRequest("100.64.0.1", "100.64.0.2:1234")
	rec := httptest.NewRecorder()
	var p map[string]any
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p = g.Principal(r)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, owned)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("owner response = %d (%s); want 204", rec.Code, rec.Body)
	}
	want := map[string]any{
		"kind":        "tailscale",
		"transport":   "tailscale",
		"display":     "alice@example.com",
		"remote_addr": "100.64.0.2:1234",
		"user_id":     "100",
		"login_name":  "alice@example.com",
		"node":        "laptop",
		"path":        []string{"tailnet"},
	}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("principal = %#v; want %#v", p, want)
	}
	if g.Principal(httptest.NewRequest(http.MethodGet, "/", nil)) != nil {
		t.Fatal("principal without middleware = non-nil; want nil")
	}

	for _, tc := range []struct{ name, remote string }{
		{"other user", "100.64.0.3:1234"},
		{"tagged device", "100.64.0.4:1234"},
		{"whois fails", "100.64.0.9:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tailnetRequest("100.64.0.1", tc.remote)
			rec := httptest.NewRecorder()
			g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("handler ran for a refused connection")
			})).ServeHTTP(rec, r)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("response = %d; want 403", rec.Code)
			}
		})
	}

	// A request on a non-Tailscale local address is not looked at.
	before := f.whoisCalls.Load()
	lan := tailnetRequest("192.168.1.5", "192.168.1.20:1234")
	rec = httptest.NewRecorder()
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.Principal(r) != nil {
			t.Error("LAN request got a Tailscale principal")
		}
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, lan)
	if rec.Code != http.StatusNoContent || f.whoisCalls.Load() != before {
		t.Fatalf("LAN request = %d, whois calls %d; want 204 and no whois", rec.Code, f.whoisCalls.Load()-before)
	}
}

func TestTailnetGateIdentifiedAdmission(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100}}`,
		whois: map[string]string{
			"100.64.0.3:1234": `{"Node":{"Name":"phone.tail.ts.net.","ComputedName":"phone","Tags":["tag:mobile"]},"UserProfile":{"ID":200,"LoginName":"bob@example.com"}}`,
		},
	}
	socket := startFakeTailscaled(t, f)
	g, err := NewTailnetGate(t.Context(), socket, true)
	if err != nil {
		t.Fatal(err)
	}
	if g.Admission() != "tailscale_identified" {
		t.Fatalf("admission = %q; want tailscale_identified", g.Admission())
	}
	rec := httptest.NewRecorder()
	var p map[string]any
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p = g.Principal(r)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, tailnetRequest("100.64.0.1", "100.64.0.3:1234"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("response = %d; want 204", rec.Code)
	}
	if p["display"] != "bob@example.com" || p["user_id"] != "200" || p["node"] != "phone" {
		t.Fatalf("principal = %#v", p)
	}
	if !reflect.DeepEqual(p["tags"], []string{"tag:mobile"}) {
		t.Fatalf("tags = %#v; want [tag:mobile]", p["tags"])
	}
}

func TestTailnetGateTaggedHostNeedsFlag(t *testing.T) {
	f := &fakeTailscaled{statusJSON: `{"Self":{"UserID":100,"Tags":["tag:office"]}}`}
	socket := startFakeTailscaled(t, f)
	_, err := NewTailnetGate(t.Context(), socket, false)
	var tagged *TaggedHostError
	if !errors.As(err, &tagged) {
		t.Fatalf("err = %v; want TaggedHostError", err)
	}
	want := "this host is tagged (tag:office); owner-only admission admits nobody; pass --tailnet-allow-identified"
	if err.Error() != want {
		t.Fatalf("err = %q; want %q", err, want)
	}
	g, err := NewTailnetGate(t.Context(), socket, true)
	if err != nil {
		t.Fatal(err)
	}
	if g.Admission() != "tailscale_identified" {
		t.Fatalf("admission = %q; want tailscale_identified", g.Admission())
	}
}

func TestTailnetGateUnavailable(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "missing.sock")
	_, err := NewTailnetGate(t.Context(), socket, false)
	var unavailable *TailscaledUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v; want TailscaledUnavailableError", err)
	}
	if !strings.Contains(err.Error(), socket) {
		t.Fatalf("err = %q; want the socket path", err)
	}
}

func TestTailnetGateIPv6Remote(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100}}`,
		whois: map[string]string{
			"[fd7a:115c:a1e0::2]:1234": `{"Node":{"Name":"v6.tail.ts.net."},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	socket := startFakeTailscaled(t, f)
	g, err := NewTailnetGate(t.Context(), socket, false)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, tailnetRequest("100.64.0.1", "[fd7a:115c:a1e0::2]:1234"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("response = %d; want 204", rec.Code)
	}
}
