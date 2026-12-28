package main

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/hc"
	rexproto "github.com/elonnzhang/herdrex/pkg/rex"
	rexcli "github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/util"
)

func TestHCPortStorePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hc-ports.json")
	s1 := loadHCPortStore(path)
	p1, err := s1.assign("gpu-node", 7389, nil)
	if err != nil || p1 != 7401 {
		t.Fatalf("assign gpu-node = (%d, %v), want 7401", p1, err)
	}
	p2, err := s1.assign("vps", 7389, nil)
	if err != nil || p2 != 7402 {
		t.Fatalf("assign vps = (%d, %v), want 7402", p2, err)
	}

	// Reload from disk in reverse order: persisted ports must not drift!
	s2 := loadHCPortStore(path)
	if got, err := s2.assign("vps", 7389, nil); err != nil || got != 7402 {
		t.Fatalf("reloaded vps = (%d, %v), want 7402", got, err)
	}
	if got, err := s2.assign("gpu-node", 7389, nil); err != nil || got != 7401 {
		t.Fatalf("reloaded gpu-node = (%d, %v), want 7401", got, err)
	}

	// Transient conflict on gpu-node's persisted port 7401 must pick a fallback
	// port without overwriting 7401 in hc-ports.json.
	pFallback, err := s2.pick("gpu-node", 7389, map[uint16]bool{7401: true})
	if err != nil || pFallback == 7401 {
		t.Fatalf("fallback pick = (%d, %v), want != 7401", pFallback, err)
	}
	s2.commit("gpu-node", pFallback)
	s3 := loadHCPortStore(path)
	if got, err := s3.pick("gpu-node", 7389, nil); err != nil || got != 7401 {
		t.Fatalf("persisted port overwritten by transient conflict: got (%d, %v), want 7401", got, err)
	}
}

// TestHCPortStoreKeepsOffDefaultPorts: a new machine's port is never one of
// the herdr, hc or tmux defaults (7388 to 7390) or the range they fall back
// to (7395 to 7400), whatever port the supervisor itself fell back to; a port
// persisted by an older herdrex that does not clash still holds.
func TestHCPortStoreKeepsOffDefaultPorts(t *testing.T) {
	s := loadHCPortStore(filepath.Join(t.TempDir(), "hc-ports.json"))
	for _, base := range []uint16{7388, 7389, 7390, 7395, 7399, 7400} {
		p, err := s.pick("m", base, nil)
		if err != nil {
			t.Fatal(err)
		}
		if p >= 7388 && p <= fallbackLast {
			t.Errorf("pick with base %d = %d, inside the reserved 7388..%d", base, p, fallbackLast)
		}
	}
	if p, err := s.pick("m", 1024, nil); err != nil || p == 1024 || (p >= 7388 && p <= fallbackLast) {
		t.Errorf("pick with base 1024 = (%d, %v)", p, err)
	}

	s.ports["legacy"] = 7390
	if p, err := s.pick("legacy", 7389, nil); err != nil || p != 7390 {
		t.Errorf("legacy persisted port = (%d, %v), want 7390 kept", p, err)
	}
	if p, err := s.pick("legacy", 7390, nil); err != nil || p == 7390 {
		t.Errorf("legacy port equal to the supervisor's = (%d, %v), want a new one", p, err)
	}
}

// TestMultiHostBasePortFollowsFallback: when --port was not given and the
// supervisor fell back from addr's port, machines are placed around the port
// it listens on, so none of them is handed that port.
func TestMultiHostBasePortFollowsFallback(t *testing.T) {
	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(hc.Machine{Name: "gpu", Connected: true})
	fs.AddTerminal(hc.Terminal{Address: "gpu/t1", Host: "gpu", Name: "trainer", CWD: "/srv/train"})
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fallback := uint16(ln.Addr().(*net.TCPAddr).Port)
	ln.Close() // free, so only basePort keeps the machine off it

	ctx := t.Context()
	cl := hc.NewSocketClient(fs.Socket())
	defer cl.Close()
	served := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), fallback)
	sup := newMultiHostSupervisor(hcOptions{addr: netip.MustParseAddrPort("127.0.0.1:7389")}, cl, fs.CoreID(), []netip.AddrPort{served}, util.AllowList{})
	sup.store = loadHCPortStore(filepath.Join(t.TempDir(), "hc-ports.json"))
	sup.store.ports["gpu"] = fallback // left by an earlier run: equal to the base, so not kept
	sup.sync(ctx)
	defer sup.closeAll()
	urls := sup.allURLs()
	if len(urls) != 1 {
		t.Fatalf("allURLs = %v, want 1", urls)
	}
	if strings.HasSuffix(urls[0], ":"+strconv.Itoa(int(fallback))) {
		t.Fatalf("machine served on the supervisor's own port %d: %s", fallback, urls[0])
	}
}

func TestSiblingUnixSocket(t *testing.T) {
	got := siblingUnixSocket("/tmp/herdrex/hc.sock", "gpu-node")
	if got != "/tmp/herdrex/hc-gpu-node.sock" {
		t.Fatalf("siblingUnixSocket = %q", got)
	}
	a := siblingUnixSocket("/tmp/herdrex/hc.sock", "a.b")
	b := siblingUnixSocket("/tmp/herdrex/hc.sock", "a_b")
	if a == b {
		t.Fatalf("expected sanitized machine names with punctuation to be distinct: %q == %q", a, b)
	}
}

func TestPrintBridgesHCTemporaryMarker(t *testing.T) {
	var buf bytes.Buffer
	err := printBridges(&buf, []registry.Record{{
		PID:         1234,
		StartedAt:   time.Now(),
		URLs:        []string{"http://127.0.0.1:7390"},
		Backend:     "hc",
		HerdrSocket: "/tmp/herdrex-hc-1234/hc.sock",
		Temporary:   true,
	}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "hc:/tmp/herdrex-hc-1234/hc.sock (new)") {
		t.Fatalf("expected (new) suffix for temporary hc bridge, got:\n%s", buf.String())
	}
}

func TestHCCommandFlagsAndValidation(t *testing.T) {
	cmd := command()
	cmd.SetArgs(normalizeLANArgs([]string{"hc", "--log", "/tmp/a.log"}))
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--log needs --daemon") {
		t.Fatalf("expected --log needs --daemon error, got %v", err)
	}

	cmd2 := command()
	cmd2.SetArgs(normalizeLANArgs([]string{"hc", "--listen", "unix:///tmp/hc.sock", "--port", "7399"}))
	if err := cmd2.Execute(); err == nil || !strings.Contains(err.Error(), "needs a TCP address") {
		t.Fatalf("expected unix/--port conflict error, got %v", err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"hc", "--new", "--hc-socket", "/tmp/a.sock"}, "--hc-socket"},
		{[]string{"hc", "--new", "--hc-session", "dev"}, "--hc-session"},
		{[]string{"hc", "--new", "--connect"}, "--connect"},
		{[]string{"hc", "test", "--add-host="}, "--add-host must name a host"},
	} {
		c := command()
		c.SetArgs(normalizeLANArgs(tc.args))
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("args %v: got err=%v, want substring %q", tc.args, err, tc.want)
		}
	}

	helpCmd := command()
	helpCmd.SetArgs([]string{"hc", "test", "--help"})
	if err := helpCmd.Execute(); err != nil {
		t.Fatalf("hc test --help: %v", err)
	}
}

func TestRunHCAndMultiHostOffline(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)

	fs, err := hc.NewFakeServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fs.AddMachine(hc.Machine{Name: "gpu", Connected: true})
	fs.AddMachine(hc.Machine{Name: "tempbox", Connected: true, Temporary: true})
	fs.AddTerminal(hc.Terminal{Name: "localsh", CWD: "/tmp/localproj"})
	fs.AddTerminal(hc.Terminal{Address: "gpu/t1", Host: "gpu", Name: "trainer", CWD: "/srv/train"})
	fs.AddTerminal(hc.Terminal{Address: "tempbox/t1", Host: "tempbox", CWD: "/tmp/sb"})

	// Use short unix socket path in /tmp to avoid macOS 104-byte sun_path limit.
	sockDir, err := os.MkdirTemp("/tmp", "hrx-hc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	primarySock := filepath.Join(sockDir, "hc.sock")
	gpuSock := siblingUnixSocket(primarySock, "gpu")
	tempSock := siblingUnixSocket(primarySock, "tempbox")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	o := hcOptions{
		socket:    primarySock,
		notify:    true,
		hcSocket:  fs.Socket(),
		multiHost: true,
	}
	done := make(chan error, 1)
	go func() { done <- runHC(ctx, o) }()

	// Wait for both primary (local) and gpu sibling Unix sockets to come up.
	if !hc.DrainUntil(5*time.Second, func() bool {
		_, e1 := os.Stat(primarySock)
		_, e2 := os.Stat(gpuSock)
		return e1 == nil && e2 == nil
	}) {
		t.Fatalf("timed out waiting for primary (%s) and gpu (%s) sockets", primarySock, gpuSock)
	}
	if _, err := os.Stat(tempSock); err == nil {
		t.Fatal("temporary machine should not spawn a Rex host socket")
	}

	cLocal, err := rexcli.Dial(ctx, unixURL(primarySock), &rexcli.Options{Kind: "cli", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer cLocal.Close()
	cGPU, err := rexcli.Dial(ctx, unixURL(gpuSock), &rexcli.Options{Kind: "cli", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer cGPU.Close()

	var stLocal, stGPU struct {
		HostID string `json:"host_id"`
	}
	if err := cLocal.Call(ctx, "server.status", nil, &stLocal); err != nil {
		t.Fatal(err)
	}
	if err := cGPU.Call(ctx, "server.status", nil, &stGPU); err != nil {
		t.Fatal(err)
	}
	if stLocal.HostID == "" || stGPU.HostID == "" || stLocal.HostID == stGPU.HostID {
		t.Fatalf("expected distinct HostIDs for local (%q) and gpu (%q)", stLocal.HostID, stGPU.HostID)
	}

	var lsLocal, lsGPU struct {
		Sessions []struct {
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := cLocal.Call(ctx, "session.list", nil, &lsLocal); err != nil {
		t.Fatal(err)
	}
	if err := cGPU.Call(ctx, "session.list", nil, &lsGPU); err != nil {
		t.Fatal(err)
	}
	if len(lsLocal.Sessions) != 1 || lsLocal.Sessions[0].Label != "localproj" {
		t.Fatalf("local host sessions = %+v, want [localproj]", lsLocal.Sessions)
	}
	if len(lsGPU.Sessions) != 1 || lsGPU.Sessions[0].Label != "train" {
		t.Fatalf("gpu host sessions = %+v, want [train]", lsGPU.Sessions)
	}

	// A remote machine's host makes no viewers; the local host still does.
	var creatorsGPU, creatorsLocal struct {
		Creators []struct {
			Name string `json:"name"`
		} `json:"creators"`
	}
	if err := cGPU.Call(ctx, "block_creator.list", nil, &creatorsGPU); err != nil {
		t.Fatal(err)
	}
	if len(creatorsGPU.Creators) != 1 || creatorsGPU.Creators[0].Name != rexproto.TerminalCreator {
		t.Fatalf("gpu creators = %+v, want only %s", creatorsGPU.Creators, rexproto.TerminalCreator)
	}
	if err := cLocal.Call(ctx, "block_creator.list", nil, &creatorsLocal); err != nil {
		t.Fatal(err)
	}
	var localNames []string
	for _, c := range creatorsLocal.Creators {
		localNames = append(localNames, c.Name)
	}
	if !slices.Contains(localNames, rexproto.ViewerCreator) {
		t.Fatalf("local creators = %v, want %s", localNames, rexproto.ViewerCreator)
	}

	// Verify multiHostSupervisor TCP listener lifecycle via sup.sync + session.list.
	supAddr := netip.MustParseAddrPort("127.0.0.1:17388")
	supClient := hc.NewSocketClient(fs.Socket())
	defer supClient.Close()
	sup := newMultiHostSupervisor(hcOptions{
		addr: supAddr,
	}, supClient, fs.CoreID(), []netip.AddrPort{supAddr}, util.AllowList{})
	sup.sync(ctx)
	supURLs := sup.allURLs()
	if len(supURLs) != 1 {
		sup.closeAll()
		t.Fatalf("multiHostSupervisor allURLs = %v, want 1 URL for gpu", supURLs)
	}
	cSupGPU, err := rexcli.Dial(ctx, supURLs[0], &rexcli.Options{Kind: "cli", Name: "sup-gpu-test"})
	if err != nil {
		sup.closeAll()
		t.Fatalf("dial supervisor gpu URL %s: %v", supURLs[0], err)
	}
	var lsSupGPU struct {
		Sessions []struct {
			Label string `json:"label"`
		} `json:"sessions"`
	}
	if err := cSupGPU.Call(ctx, "session.list", nil, &lsSupGPU); err != nil {
		_ = cSupGPU.Close()
		sup.closeAll()
		t.Fatalf("supervisor gpu session.list: %v", err)
	}
	_ = cSupGPU.Close()
	if len(lsSupGPU.Sessions) != 1 || lsSupGPU.Sessions[0].Label != "train" {
		sup.closeAll()
		t.Fatalf("supervisor gpu sessions = %+v, want [train]", lsSupGPU.Sessions)
	}
	sup.closeAll()

	// Verify mutually exclusive --hc-socket flag combinations are rejected.
	for _, tc := range [][]string{
		{"--hc-socket", "/tmp/a.sock", "--hc-session", "dev"},
		{"--hc-socket", "/tmp/a.sock", "--connect"},
	} {
		cmd := hostCommand("hc", "hc")
		cmd.SetArgs(tc)
		if err := cmd.Execute(); err == nil {
			t.Fatalf("expected error for conflicting flags %v, got nil", tc)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHC returned error on cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runHC did not shut down cleanly")
	}
}
