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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeTailscaled struct {
	statusJSON string
	whois      map[string]string
	whoisCalls atomic.Int32
}

func fakeLocalAPIHandler(t *testing.T, f *fakeTailscaled, token string) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" {
			if _, pass, ok := r.BasicAuth(); !ok || pass != token {
				http.Error(w, "auth required", http.StatusUnauthorized)
				return
			}
		}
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
	})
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
	srv := &http.Server{Handler: fakeLocalAPIHandler(t, f, "")}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// startFakeTailscaleApp serves a fake Tailscale.app LocalAPI on a loopback
// TCP port, requiring token as Basic-auth password, and returns the path of
// the ipnport symlink pointing at the port.
func startFakeTailscaleApp(t *testing.T, f *fakeTailscaled, token string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	dir := t.TempDir()
	ipnport := filepath.Join(dir, "ipnport")
	if err := os.Symlink(port, ipnport); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sameuserproof-ro-"+port), []byte(token+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: fakeLocalAPIHandler(t, f, token)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ipnport
}

// stubTailscaledDiscovery replaces the machine's discovery inputs for one
// test, so a real tailscaled or Tailscale.app on the test host is not found.
func stubTailscaledDiscovery(t *testing.T, sockets []string, ipnport string) {
	t.Helper()
	oldSockets, oldIPNPort := tailscaledSockets, tailscaleAppIPNPort
	tailscaledSockets, tailscaleAppIPNPort = sockets, ipnport
	t.Cleanup(func() { tailscaledSockets, tailscaleAppIPNPort = oldSockets, oldIPNPort })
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
	stubTailscaledDiscovery(t, []string{filepath.Join(t.TempDir(), "missing.socket"), stale, socket}, filepath.Join(t.TempDir(), "ipnport"))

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
	stubTailscaledDiscovery(t, []string{filepath.Join(t.TempDir(), "missing.socket")}, filepath.Join(t.TempDir(), "ipnport"))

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
	oldIPNPort := tailscaleAppIPNPort
	t.Cleanup(func() { tailscaleAppIPNPort = oldIPNPort })
	tailscaleAppIPNPort = filepath.Join(t.TempDir(), "ipnport")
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

// Tailscale.app on macOS serves its LocalAPI on loopback TCP, found through
// the ipnport symlink, and authenticates with the sameuserproof token.
func TestTailnetGateTailscaleAppLocalAPI(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100,"TailscaleIPs":["100.66.66.88"]}}`,
		whois: map[string]string{
			"100.122.109.110:1234": `{"Node":{"Name":"macbook.tail.ts.net.","ComputedName":"macbook"},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	ipnport := startFakeTailscaleApp(t, f, "ro-token")
	stubTailscaledDiscovery(t, nil, ipnport)
	g, err := NewTailnetGate(t.Context(), "", false)
	if err != nil {
		t.Fatalf("NewTailnetGate: %v", err)
	}
	rec := httptest.NewRecorder()
	var p map[string]any
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p = g.Principal(r)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, tailnetRequest("100.66.66.88", "100.122.109.110:1234"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("response = %d (%s); want 204", rec.Code, rec.Body)
	}
	if p["node"] != "macbook" || p["login_name"] != "alice@example.com" {
		t.Fatalf("principal = %#v", p)
	}
}

// The read-only token wins when both are present; the full token is the
// fallback when only it is readable; and a wrong token is unusable, not
// admitted.
func TestTailnetGateTailscaleAppTokens(t *testing.T) {
	f := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100}}`,
		whois: map[string]string{
			"100.64.0.2:1234": `{"Node":{"ComputedName":"peer"},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	t.Run("read-only token preferred", func(t *testing.T) {
		f := &fakeTailscaled{statusJSON: `{"Self":{"UserID":100}}`}
		ipnport := startFakeTailscaleApp(t, f, "ro-token")
		port, err := os.Readlink(ipnport)
		if err != nil {
			t.Fatal(err)
		}
		// The full token differs; picking it instead of the read-only one
		// would fail auth.
		if err := os.WriteFile(filepath.Join(filepath.Dir(ipnport), "sameuserproof-"+port), []byte("full-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stubTailscaledDiscovery(t, nil, ipnport)
		if _, err := NewTailnetGate(t.Context(), "", false); err != nil {
			t.Fatalf("NewTailnetGate: %v", err)
		}
	})
	t.Run("full token fallback", func(t *testing.T) {
		ipnport := startFakeTailscaleApp(t, f, "full-token")
		port, err := os.Readlink(ipnport)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(ipnport), "sameuserproof-"+port), []byte("full-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(filepath.Dir(ipnport), "sameuserproof-ro-"+port)); err != nil {
			t.Fatal(err)
		}
		stubTailscaledDiscovery(t, nil, ipnport)
		g, err := NewTailnetGate(t.Context(), "", false)
		if err != nil {
			t.Fatalf("NewTailnetGate: %v", err)
		}
		rec := httptest.NewRecorder()
		g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(rec, tailnetRequest("100.64.0.1", "100.64.0.2:1234"))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("response = %d; want 204", rec.Code)
		}
	})
	t.Run("wrong token unavailable", func(t *testing.T) {
		ipnport := startFakeTailscaleApp(t, f, "right-token")
		port, err := os.Readlink(ipnport)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(ipnport), "sameuserproof-ro-"+port), []byte("wrong-token\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stubTailscaledDiscovery(t, nil, ipnport)
		_, err = NewTailnetGate(t.Context(), "", false)
		var unavailable *TailscaledUnavailableError
		if !errors.As(err, &unavailable) {
			t.Fatalf("err = %v; want TailscaledUnavailableError", err)
		}
	})
}

// A machine can run two tailscaled instances, such as Homebrew's tailscaled
// and Tailscale.app, each in its own tailnet. A caller is identified by the
// instance that owns the local address it reached; owner mode compares
// against that instance's own user.
func TestTailnetGateMultipleInstancesLocalRouting(t *testing.T) {
	a := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100,"TailscaleIPs":["100.64.0.1"]}}`,
		whois: map[string]string{
			"100.64.0.2:1234": `{"Node":{"ComputedName":"a-peer"},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	b := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":200,"TailscaleIPs":["100.64.1.1"]}}`,
		whois: map[string]string{
			"100.64.1.2:1234": `{"Node":{"ComputedName":"b-peer"},"UserProfile":{"ID":200,"LoginName":"bob@example.com"}}`,
			"100.64.1.3:1234": `{"Node":{"ComputedName":"a-user-on-b"},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	socketA := startFakeTailscaled(t, a)
	ipnportB := startFakeTailscaleApp(t, b, "ro-token")
	stubTailscaledDiscovery(t, []string{socketA}, ipnportB)
	g, err := NewTailnetGate(t.Context(), "", false)
	if err != nil {
		t.Fatalf("NewTailnetGate: %v", err)
	}
	serve := func(local, remote string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		var p map[string]any
		g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p = g.Principal(r)
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(rec, tailnetRequest(local, remote))
		return rec.Code, p
	}

	code, p := serve("100.64.0.1", "100.64.0.2:1234")
	if code != http.StatusNoContent || p["node"] != "a-peer" {
		t.Fatalf("first tailnet: response = %d, principal = %#v; want 204 a-peer", code, p)
	}
	if b.whoisCalls.Load() != 0 {
		t.Fatalf("second instance whois calls = %d; want 0 for a request to the first instance's address", b.whoisCalls.Load())
	}

	code, p = serve("100.64.1.1", "100.64.1.2:1234")
	if code != http.StatusNoContent || p["node"] != "b-peer" {
		t.Fatalf("second tailnet: response = %d, principal = %#v; want 204 b-peer", code, p)
	}
	if a.whoisCalls.Load() != 1 {
		t.Fatalf("first instance whois calls = %d; want 1 (only the first request)", a.whoisCalls.Load())
	}

	// Alice is the owner of the first instance, not of the second.
	code, _ = serve("100.64.1.1", "100.64.1.3:1234")
	if code != http.StatusForbidden {
		t.Fatalf("other tailnet's owner: response = %d; want 403", code)
	}
}

// When no instance claims the local address (a status without addresses),
// every instance is asked in order and the first that knows the caller wins.
func TestTailnetGateMultipleInstancesFallback(t *testing.T) {
	a := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100}}`,
		whois:      map[string]string{},
	}
	b := &fakeTailscaled{
		statusJSON: `{"Self":{"UserID":100}}`,
		whois: map[string]string{
			"100.64.0.2:1234": `{"Node":{"ComputedName":"peer"},"UserProfile":{"ID":100,"LoginName":"alice@example.com"}}`,
		},
	}
	socketA := startFakeTailscaled(t, a)
	socketB := startFakeTailscaled(t, b)
	stubTailscaledDiscovery(t, []string{socketA, socketB}, filepath.Join(t.TempDir(), "ipnport"))
	g, err := NewTailnetGate(t.Context(), "", false)
	if err != nil {
		t.Fatalf("NewTailnetGate: %v", err)
	}
	rec := httptest.NewRecorder()
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, tailnetRequest("100.64.9.1", "100.64.0.2:1234"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("response = %d; want 204", rec.Code)
	}
	if a.whoisCalls.Load() != 1 || b.whoisCalls.Load() != 1 {
		t.Fatalf("whois calls a=%d b=%d; want one each", a.whoisCalls.Load(), b.whoisCalls.Load())
	}

	rec = httptest.NewRecorder()
	g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler ran when no instance knew the caller")
	})).ServeHTTP(rec, tailnetRequest("100.64.9.1", "100.64.0.9:1234"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown caller response = %d; want 403", rec.Code)
	}
}

// A failure to read the ipnport port file is unavailable, not not-found:
// Tailscale.app's presence means the machine has a tailscaled.
func TestTailnetGateTailscaleAppBadIPNPort(t *testing.T) {
	dir := t.TempDir()
	ipnport := filepath.Join(dir, "ipnport")
	if err := os.Symlink("not-a-port", ipnport); err != nil {
		t.Fatal(err)
	}
	stubTailscaledDiscovery(t, nil, ipnport)
	_, err := NewTailnetGate(t.Context(), "", false)
	var unavailable *TailscaledUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v; want TailscaledUnavailableError", err)
	}
	if !strings.Contains(err.Error(), "not-a-port") {
		t.Fatalf("err = %q; want the bad port", err)
	}
}
