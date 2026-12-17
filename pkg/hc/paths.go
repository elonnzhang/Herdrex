// Package hc implements a client for herdr-core (hc)'s framed JSON-RPC and
// multiplexed terminal/event stream protocol.
package hc

import (
	"os"
	"path/filepath"
)

// SocketPath returns the Unix socket path for a herdr-core session.
// When session is empty, it checks $HC_SOCKET first, then uses $HC_SESSION
// (defaulting to "default"). The primary location is
// $XDG_STATE_HOME/herdr-core/<session>/<session>.sock (defaulting to
// ~/.local/state/herdr-core/<session>/<session>.sock); if that socket does not
// exist and $XDG_RUNTIME_DIR holds one, that path is returned instead.
func SocketPath(session string) string {
	if session == "" {
		if s := os.Getenv("HC_SOCKET"); s != "" {
			return s
		}
		session = os.Getenv("HC_SESSION")
	}
	if session == "" {
		session = "default"
	}
	stateBase := os.Getenv("XDG_STATE_HOME")
	if stateBase == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			stateBase = filepath.Join(home, ".local", "state")
		}
	}
	primary := filepath.Join(stateBase, "herdr-core", session, session+".sock")
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		alt := filepath.Join(rt, "herdr-core", session, session+".sock")
		if _, err := os.Stat(alt); err == nil {
			return alt
		}
	}
	return primary
}
