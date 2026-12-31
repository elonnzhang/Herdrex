package backend

import (
	"strings"
	"testing"
)

func TestIDsBindAndUnbind(t *testing.T) {
	ids := NewIDs("/tmp/a/herdr.sock")

	sid := ids.NewRex("session")
	bid := ids.NewRex("block")
	if !ValidRexID("session", sid) {
		t.Fatalf("NewRex(session) = %q, invalid", sid)
	}
	if !ValidRexID("block", bid) {
		t.Fatalf("NewRex(block) = %q, invalid", bid)
	}
	if ValidRexID("block", sid) || ValidRexID("block", "block:not-a-uuid") || ValidRexID("block", "") {
		t.Fatal("ValidRexID accepted invalid id")
	}
	// uuid.Parse accepts other spellings of the same UUID; ids must be the
	// canonical lowercase hyphenated form NewRex writes.
	raw := strings.TrimPrefix(bid, "block:")
	for _, spelled := range []string{"block:{" + raw + "}", "block:urn:uuid:" + raw, "block:" + strings.ToUpper(raw), "block:" + strings.ReplaceAll(raw, "-", "")} {
		if ValidRexID("block", spelled) {
			t.Errorf("ValidRexID accepted non-canonical %q", spelled)
		}
	}

	if !ids.Bind("session", "w1", sid) {
		t.Fatal("Bind(session, w1) failed")
	}
	if !ids.Bind("block", "p1", bid) {
		t.Fatal("Bind(block, p1) failed")
	}
	if got := ids.Rex("session", "w1"); got != sid {
		t.Fatalf("Rex(session, w1) = %q, want %q", got, sid)
	}
	if got := ids.Rex("block", "p1"); got != bid {
		t.Fatalf("Rex(block, p1) = %q, want %q", got, bid)
	}
	if native, ok := ids.Native(bid); !ok || native != "p1" {
		t.Fatalf("Native(%q) = (%q, %v), want (p1, true)", bid, native, ok)
	}
	if got, ok := ids.Bound("block", "p1"); !ok || got != bid {
		t.Fatalf("Bound(block, p1) = (%q, %v), want (%q, true)", got, ok, bid)
	}

	// Idempotent rebind succeeds.
	if !ids.Bind("block", "p1", bid) {
		t.Fatal("idempotent Bind failed")
	}
	// Refuses to hijack an existing binding for another native object.
	if ids.Bind("block", "p2", bid) {
		t.Fatal("Bind hijacked an already bound Rex id")
	}
	// Refuses invalid ids.
	if ids.Bind("block", "p2", "block:bad") || ids.Bind("block", "", ids.NewRex("block")) {
		t.Fatal("Bind accepted invalid input")
	}

	// Unbind restores deterministic SHA1 fallback and frees the id.
	ids.Unbind("block", "p1")
	if _, ok := ids.Bound("block", "p1"); ok {
		t.Fatal("Bound still true after Unbind")
	}
	if _, ok := ids.Native(bid); ok {
		t.Fatal("Native still resolved unbound id")
	}
	fallback := ids.Rex("block", "p1")
	if fallback == bid || !strings.HasPrefix(fallback, "block:") {
		t.Fatalf("fallback Rex(block, p1) = %q, want deterministic block id != %q", fallback, bid)
	}
}

func TestLocalRexServer(t *testing.T) {
	if got := LocalRexServer(nil); got != "" {
		t.Fatalf("LocalRexServer(nil) = %q, want empty", got)
	}
	// Prefers unix socket.
	unix := []Listener{{Endpoint: "unix:///tmp/herdrex.sock", Transport: "unix", Primary: Ptr(true)}}
	if got := LocalRexServer(unix); got != "unix:///tmp/herdrex.sock" {
		t.Fatalf("unix = %q", got)
	}
	// Prefers loopback over primary Tailscale/LAN listener.
	mixed := []Listener{
		{Endpoint: "100.64.1.2:7388", Transport: "tcp", Primary: Ptr(true)},
		{Endpoint: "192.168.1.5:7388", Transport: "tcp"},
		{Endpoint: "127.0.0.1:7388", Transport: "tcp"},
	}
	if got := LocalRexServer(mixed); got != "http://127.0.0.1:7388" {
		t.Fatalf("mixed = %q, want http://127.0.0.1:7388", got)
	}
	// Supports IPv6 loopback.
	v6 := []Listener{{Endpoint: "[::1]:7390", Transport: "tcp"}}
	if got := LocalRexServer(v6); got != "http://[::1]:7390" {
		t.Fatalf("v6 = %q, want http://[::1]:7390", got)
	}
	// Falls back to primary when no loopback/unix listener is present.
	tsOnly := []Listener{
		{Endpoint: "192.168.1.5:7388", Transport: "tcp"},
		{Endpoint: "100.64.1.2:7388", Transport: "tcp", Primary: Ptr(true)},
	}
	if got := LocalRexServer(tsOnly); got != "http://100.64.1.2:7388" {
		t.Fatalf("tsOnly = %q, want http://100.64.1.2:7388", got)
	}
}

func TestRemoteRexServer(t *testing.T) {
	// Loopback or unix only -> unreachable from another host.
	if got := RemoteRexServer([]Listener{{Endpoint: "127.0.0.1:7388", Transport: "tcp", Primary: Ptr(true)}}); got != "" {
		t.Fatalf("loopback = %q, want empty", got)
	}
	if got := RemoteRexServer([]Listener{{Endpoint: "unix:///tmp/herdrex.sock", Transport: "unix", Primary: Ptr(true)}}); got != "" {
		t.Fatalf("unix = %q, want empty", got)
	}
	// Non-admitted LAN (loopback stayed primary, no Tailscale) -> empty.
	unadmittedLAN := []Listener{
		{Endpoint: "127.0.0.1:7388", Transport: "tcp", Primary: Ptr(true)},
		{Endpoint: "192.168.1.5:7388", Transport: "tcp"},
	}
	if got := RemoteRexServer(unadmittedLAN); got != "" {
		t.Fatalf("unadmittedLAN = %q, want empty", got)
	}
	// Link-local IPv6 primary is not routable from another host -> empty.
	if got := RemoteRexServer([]Listener{{Endpoint: "[fe80::1]:7388", Transport: "tcp", Primary: Ptr(true)}}); got != "" {
		t.Fatalf("link-local = %q, want empty", got)
	}
	// Admitted primary LAN or Tailscale -> returned.
	admittedLAN := []Listener{
		{Endpoint: "192.168.1.5:7388", Transport: "tcp", Primary: Ptr(true)},
		{Endpoint: "127.0.0.1:7388", Transport: "tcp"},
	}
	if got := RemoteRexServer(admittedLAN); got != "http://192.168.1.5:7388" {
		t.Fatalf("admittedLAN = %q", got)
	}
	// Tailscale listener is always reachable even when --allow-for keeps primary on loopback.
	tsWithLoopbackPrimary := []Listener{
		{Endpoint: "127.0.0.1:7388", Transport: "tcp", Primary: Ptr(true)},
		{Endpoint: "100.64.1.2:7388", Transport: "tcp"},
	}
	if got := RemoteRexServer(tsWithLoopbackPrimary); got != "http://100.64.1.2:7388" {
		t.Fatalf("tsWithLoopbackPrimary = %q", got)
	}
	// Tailscale IPv6 listeners are reachable the same way.
	tsV6 := []Listener{
		{Endpoint: "127.0.0.1:7388", Transport: "tcp", Primary: Ptr(true)},
		{Endpoint: "[fd7a:115c:a1e0::1234]:7388", Transport: "tcp"},
	}
	if got := RemoteRexServer(tsV6); got != "http://[fd7a:115c:a1e0::1234]:7388" {
		t.Fatalf("tsV6 = %q", got)
	}
	// Real --ts listeners are reported with transport tailscale.
	tsTransport := []Listener{{Endpoint: "100.64.1.2:7388", Transport: "tailscale", Primary: Ptr(true)}}
	if got := RemoteRexServer(tsTransport); got != "http://100.64.1.2:7388" {
		t.Fatalf("tsTransport = %q, want http://100.64.1.2:7388", got)
	}
	// An IPv4-mapped Tailscale address is unmapped to its plain form.
	tsMapped := []Listener{{Endpoint: "[::ffff:100.64.1.2]:7388", Transport: "tailscale", Primary: Ptr(true)}}
	if got := RemoteRexServer(tsMapped); got != "http://100.64.1.2:7388" {
		t.Fatalf("tsMapped = %q, want http://100.64.1.2:7388", got)
	}
}

func TestInjectRexEnv(t *testing.T) {
	orig := map[string]string{"FOO": "bar"}
	got := InjectRexEnv(orig, RexEnv{
		Server:    "http://127.0.0.1:7388",
		SessionID: "session:s1",
		BlockID:   "block:b1",
	})
	if got["FOO"] != "bar" ||
		got["REX_SERVER"] != "http://127.0.0.1:7388" || got["REX_SESSION"] != "session:s1" || got["REX_BLOCK"] != "block:b1" {
		t.Fatalf("InjectRexEnv = %+v", got)
	}
	// Each backend publishes its own TERM_PROGRAM; the shared env must not set it.
	if v, ok := got["TERM_PROGRAM"]; ok {
		t.Fatalf("InjectRexEnv set TERM_PROGRAM=%q, want left alone", v)
	}
	if v, ok := got["TERM_PROGRAM_VERSION"]; ok {
		t.Fatalf("InjectRexEnv set TERM_PROGRAM_VERSION=%q, want left alone", v)
	}
	if _, mutated := orig["REX_SERVER"]; mutated {
		t.Fatal("InjectRexEnv mutated caller map")
	}

	// Empty server still sets REX_SESSION / REX_BLOCK without REX_SERVER.
	noSrv := InjectRexEnv(nil, RexEnv{SessionID: "session:s1", BlockID: "block:b1"})
	if noSrv["REX_SESSION"] != "session:s1" || noSrv["REX_BLOCK"] != "block:b1" || noSrv["REX_SERVER"] != "" || len(noSrv) != 2 {
		t.Fatalf("noSrv = %+v", noSrv)
	}

	// Preserves explicit caller overrides, including TERM_PROGRAM.
	override := map[string]string{"REX_SERVER": "http://custom:1234", "TERM_PROGRAM": "custom"}
	gotOverride := InjectRexEnv(override, RexEnv{
		Server:    "http://127.0.0.1:7388",
		SessionID: "session:s1",
		BlockID:   "block:b1",
	})
	if gotOverride["REX_SERVER"] != "http://custom:1234" || gotOverride["TERM_PROGRAM"] != "custom" ||
		gotOverride["REX_SESSION"] != "session:s1" || gotOverride["REX_BLOCK"] != "block:b1" {
		t.Fatalf("override = %+v", gotOverride)
	}
	if _, ok := gotOverride["TERM_PROGRAM_VERSION"]; ok {
		t.Fatalf("override got TERM_PROGRAM_VERSION: %+v", gotOverride)
	}

	gotAny := InjectRexEnvAny(map[string]any{"FOO": "bar"}, RexEnv{
		Server:    "unix:///tmp/r.sock",
		SessionID: "session:s2",
		BlockID:   "block:b2",
	})
	if gotAny["FOO"] != "bar" ||
		gotAny["REX_SERVER"] != "unix:///tmp/r.sock" || gotAny["REX_SESSION"] != "session:s2" || gotAny["REX_BLOCK"] != "block:b2" {
		t.Fatalf("InjectRexEnvAny = %+v", gotAny)
	}
	if v, ok := gotAny["TERM_PROGRAM"]; ok {
		t.Fatalf("InjectRexEnvAny set TERM_PROGRAM=%q, want left alone", v)
	}
	if v, ok := gotAny["TERM_PROGRAM_VERSION"]; ok {
		t.Fatalf("InjectRexEnvAny set TERM_PROGRAM_VERSION=%q, want left alone", v)
	}
}

func TestIDsBindKeepsFirstBinding(t *testing.T) {
	ids := NewIDs("/tmp/a/herdr.sock")

	// A native object keeps its first bound id; a conflicting report cannot
	// redirect it to another id.
	first := ids.NewRex("session")
	second := ids.NewRex("session")
	if !ids.Bind("session", "w1", first) {
		t.Fatal("Bind(session, w1, first) failed")
	}
	if ids.Bind("session", "w1", second) {
		t.Fatal("Bind overwrote an existing binding of the same native object")
	}
	if got := ids.Rex("session", "w1"); got != first {
		t.Fatalf("Rex(session, w1) = %q, want %q", got, first)
	}
	if native, ok := ids.Native(first); !ok || native != "w1" {
		t.Fatalf("Native(first) = (%q, %v), want (w1, true)", native, ok)
	}
	if _, ok := ids.Native(second); ok {
		t.Fatal("Native(second) resolved an id that was never bound")
	}

	// Binding replaces the deterministic id Rex computed before it: the old
	// deterministic id no longer resolves to the object.
	det := ids.Rex("block", "p1")
	bound := ids.NewRex("block")
	if !ids.Bind("block", "p1", bound) {
		t.Fatal("Bind(block, p1, bound) failed")
	}
	if got := ids.Rex("block", "p1"); got != bound {
		t.Fatalf("Rex(block, p1) = %q, want %q", got, bound)
	}
	if native, ok := ids.Native(det); ok {
		t.Fatalf("Native(%q) = %q, still resolves after Bind replaced the deterministic id", det, native)
	}
	if native, ok := ids.Native(bound); !ok || native != "p1" {
		t.Fatalf("Native(bound) = (%q, %v), want (p1, true)", native, ok)
	}

	// UnbindIf removes only the expected binding.
	if ids.UnbindIf("block", "p1", ids.NewRex("block")) {
		t.Fatal("UnbindIf removed a binding for a different id")
	}
	if !ids.UnbindIf("block", "p1", bound) {
		t.Fatal("UnbindIf did not remove the expected binding")
	}
	if _, ok := ids.Bound("block", "p1"); ok {
		t.Fatal("Bound still true after UnbindIf")
	}
}
