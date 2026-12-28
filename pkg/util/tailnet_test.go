package util

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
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
	// A tagged device has no user of its own: the owner profile names the
	// owning user, but it must not be written as the device's user_id. The
	// display and login fields still follow the documented fallbacks.
	if p["display"] != "bob@example.com" || p["login_name"] != "bob@example.com" || p["node"] != "phone" {
		t.Fatalf("principal = %#v", p)
	}
	if _, ok := p["user_id"]; ok {
		t.Fatalf("tagged device principal has user_id %v; want none", p["user_id"])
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

// Discovery tries the next usual socket when a stale one is left behind, such
// as a file that exists but does not answer LocalAPI.
func TestTailnetGateDiscoverySkipsUnusableSocket(t *testing.T) {
	f := &fakeTailscaled{statusJSON: `{"Self":{"UserID":100}}`}
	socket := startFakeTailscaled(t, f)
	stale := filepath.Join(t.TempDir(), "stale.socket")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := tailscaledSockets
	t.Cleanup(func() { tailscaledSockets = old })
	tailscaledSockets = []string{filepath.Join(t.TempDir(), "missing.socket"), stale, socket}

	g, err := NewTailnetGate(t.Context(), "", false)
	if err != nil {
		t.Fatalf("NewTailnetGate: %v", err)
	}
	if g.Admission() != "tailscale_owner" {
		t.Fatalf("admission = %q; want tailscale_owner", g.Admission())
	}
}

// A machine with no tailscaled socket at all is not found, which lets the
// caller fall back to unidentified admission; an explicit socket that does
// not answer is unavailable, which must not fall back.
func TestTailnetGateNotFound(t *testing.T) {
	old := tailscaledSockets
	t.Cleanup(func() { tailscaledSockets = old })
	tailscaledSockets = []string{filepath.Join(t.TempDir(), "missing.socket")}

	_, err := NewTailnetGate(t.Context(), "", false)
	var notFound *TailscaledNotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("discovered: err = %v; want TailscaledNotFoundError", err)
	}
	if want := "tailscaled LocalAPI: no socket found; pass --tailscaled-socket"; err.Error() != want {
		t.Fatalf("err = %q; want %q", err, want)
	}

	explicit := filepath.Join(t.TempDir(), "explicit.sock")
	_, err = NewTailnetGate(t.Context(), explicit, false)
	var unavailable *TailscaledUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("explicit: err = %v; want TailscaledUnavailableError", err)
	}
	if errors.As(err, &notFound) {
		t.Fatal("an explicit socket that does not answer reads as not found")
	}
}

// A candidate socket whose path cannot be examined for a reason other than
// "missing" (permission denied, a symlink loop, a path through a file) is
// unavailable, not not-found: reporting not-found would let the caller serve
// the tailnet unidentified.
func TestTailnetGateDiscoveryStatErrors(t *testing.T) {
	old := tailscaledSockets
	t.Cleanup(func() { tailscaledSockets = old })
	assertUnavailable := func(t *testing.T, path string) {
		t.Helper()
		tailscaledSockets = []string{path}
		_, err := NewTailnetGate(t.Context(), "", false)
		var unavailable *TailscaledUnavailableError
		if !errors.As(err, &unavailable) {
			t.Fatalf("err = %v; want TailscaledUnavailableError", err)
		}
		var notFound *TailscaledNotFoundError
		if errors.As(err, &notFound) {
			t.Fatalf("err = %v reads as TailscaledNotFoundError", err)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatalf("err = %q; want the candidate path %s", err, path)
		}
	}

	t.Run("permission denied", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory permissions need a Unix-like system")
		}
		if u, err := user.Current(); err == nil && u.Uid == "0" {
			t.Skip("root can search a directory with no permissions")
		}
		denied := filepath.Join(t.TempDir(), "denied")
		if err := os.Mkdir(denied, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(denied, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(denied, 0o700) })
		assertUnavailable(t, filepath.Join(denied, "tailscaled.sock"))
	})

	t.Run("symlink loop", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink loops need a Unix-like system")
		}
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.sock"), filepath.Join(dir, "b.sock")
		if err := os.Symlink(b, a); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(a, b); err != nil {
			t.Fatal(err)
		}
		assertUnavailable(t, a)
	})

	t.Run("not a directory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a path through a file needs a Unix-like system")
		}
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		assertUnavailable(t, filepath.Join(file, "tailscaled.sock"))
	})
}

// tailscaled that answers but is not signed in has no owner: owner-only
// admission would refuse every caller, so startup fails instead.
func TestTailnetGateUnsignedHost(t *testing.T) {
	f := &fakeTailscaled{statusJSON: `{"Self":{"UserID":0,"Tags":null}}`}
	socket := startFakeTailscaled(t, f)
	_, err := NewTailnetGate(t.Context(), socket, false)
	var unsigned *TailscaledSignedOutError
	if !errors.As(err, &unsigned) {
		t.Fatalf("err = %v; want TailscaledSignedOutError", err)
	}
	want := "tailscaled at " + socket + " is not signed in; owner-only admission admits nobody; sign in to Tailscale, or pass --tailnet-allow-identified"
	if err.Error() != want {
		t.Fatalf("err = %q; want %q", err, want)
	}

	g, err := NewTailnetGate(t.Context(), socket, true)
	if err != nil {
		t.Fatalf("allow identified: %v", err)
	}
	if g.Admission() != "tailscale_identified" {
		t.Fatalf("admission = %q; want tailscale_identified", g.Admission())
	}
}

// whois must name a caller by a stable identity: a non-zero Tailscale user
// ID, or the node's stable ID (StableID, or the legacy numeric ID). A login
// name alone, including the "tagged-devices" placeholder, and a node name
// alone are not identities.
func TestTailnetGateWhoisNeedsIdentity(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":0,"Tags":["tag:ci"]}}`,
		whois: map[string]string{
			"100.64.0.7:1234":  `{}`,
			"100.64.0.8:1234":  `{"Node":{"Name":"runner.tail.ts.net."}}`,
			"100.64.0.9:1234":  `{"Node":{"ComputedName":"ci-1","Tags":["tag:ci"]},"UserProfile":{"LoginName":"tagged-devices"}}`,
			"100.64.0.10:1234": `{"UserProfile":{"LoginName":"tagged-devices"}}`,
			"100.64.0.11:1234": `{"UserProfile":{"ID":0,"LoginName":"alice@example.com"}}`,
			"100.64.0.12:1234": `{"Node":{"Name":"runner.tail.ts.net.","StableID":"nrunner"},"UserProfile":{"LoginName":"tagged-devices"}}`,
			"100.64.0.13:1234": `{"Node":{"ComputedName":"ci-1","Tags":["tag:ci"],"StableID":"nCI1"},"UserProfile":{"LoginName":"tagged-devices"}}`,
			"100.64.0.14:1234": `{"Node":{"ComputedName":"ci-2","Tags":["tag:ci"],"ID":9007199254740993}}`,
		},
	}
	socket := startFakeTailscaled(t, f)
	g, err := NewTailnetGate(t.Context(), socket, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, remote := range []string{
		"100.64.0.7:1234",
		"100.64.0.8:1234",
		"100.64.0.9:1234",
		"100.64.0.10:1234",
		"100.64.0.11:1234",
	} {
		t.Run("refused "+remote, func(t *testing.T) {
			rec := httptest.NewRecorder()
			g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("handler ran for a whois answer with no stable identity")
			})).ServeHTTP(rec, tailnetRequest("100.64.0.1", remote))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("response = %d; want 403", rec.Code)
			}
		})
	}

	for _, tc := range []struct {
		name, remote, display, node, nodeID string
	}{
		{"stable node id", "100.64.0.12:1234", "runner.tail.ts.net", "runner.tail.ts.net", "nrunner"},
		{"tagged device", "100.64.0.13:1234", "ci-1", "ci-1", "nCI1"},
		{"legacy numeric node id", "100.64.0.14:1234", "ci-2", "ci-2", "9007199254740993"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			var p map[string]any
			g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p = g.Principal(r)
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(rec, tailnetRequest("100.64.0.1", tc.remote))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("response = %d (%s); want 204", rec.Code, rec.Body)
			}
			if p["display"] != tc.display || p["node"] != tc.node || p["node_id"] != tc.nodeID {
				t.Fatalf("principal = %#v; want display %q, node %q, node_id %q", p, tc.display, tc.node, tc.nodeID)
			}
			if p["login_name"] != "" {
				t.Fatalf("login_name = %v; want empty for a tagged device", p["login_name"])
			}
			if _, ok := p["user_id"]; ok {
				t.Fatalf("principal has user_id %v; want none without a user", p["user_id"])
			}
		})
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
