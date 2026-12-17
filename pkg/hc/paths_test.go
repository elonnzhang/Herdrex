package hc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSocketPath(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	runtimeDir := filepath.Join(dir, "runtime")
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("HC_SOCKET", "")
	t.Setenv("HC_SESSION", "")

	wantDefault := filepath.Join(stateDir, "herdr-core", "default", "default.sock")
	if got := SocketPath(""); got != wantDefault {
		t.Fatalf("SocketPath('') = %q, want %q", got, wantDefault)
	}

	// Fallback to XDG_RUNTIME_DIR when primary does not exist but runtime socket does.
	rtSock := filepath.Join(runtimeDir, "herdr-core", "default", "default.sock")
	if err := os.MkdirAll(filepath.Dir(rtSock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rtSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SocketPath(""); got != rtSock {
		t.Fatalf("SocketPath('') with runtime fallback = %q, want %q", got, rtSock)
	}

	// Primary wins once present.
	if err := os.MkdirAll(filepath.Dir(wantDefault), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wantDefault, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SocketPath(""); got != wantDefault {
		t.Fatalf("SocketPath('') with primary present = %q, want %q", got, wantDefault)
	}

	// HC_SOCKET overrides default when session is omitted.
	t.Setenv("HC_SOCKET", "/tmp/custom-hc.sock")
	if got := SocketPath(""); got != "/tmp/custom-hc.sock" {
		t.Fatalf("SocketPath('') with HC_SOCKET = %q, want /tmp/custom-hc.sock", got)
	}

	// Explicit session ignores HC_SOCKET.
	wantNamed := filepath.Join(stateDir, "herdr-core", "work", "work.sock")
	if got := SocketPath("work"); got != wantNamed {
		t.Fatalf("SocketPath('work') = %q, want %q", got, wantNamed)
	}
}
