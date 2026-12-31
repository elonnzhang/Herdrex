package backend

import (
	"maps"
	"net/netip"
	"strings"
)

var (
	tailscaleCGNAT = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6    = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// RexEnv holds the Rex terminal environment variables injected into panes
// created through a bridge.
type RexEnv struct {
	Server    string // REX_SERVER (empty when unreachable from the pane's host)
	SessionID string // REX_SESSION
	BlockID   string // REX_BLOCK
}

// LocalRexServer picks the URL a process on this machine should use in
// REX_SERVER to reach this bridge, or "" when no listener is configured.
//
// It prefers a Unix socket or TCP loopback listener over Tailscale/LAN
// listeners so local terminals keep working even if network addresses change
// or a temporary --allow-for window expires.
func LocalRexServer(listeners []Listener) string {
	for _, l := range listeners {
		if u := listenerURL(l); u != "" && l.Transport == "unix" {
			return u
		}
	}
	for _, l := range listeners {
		if ap, ok := tcpAddrPort(l); ok && ap.Addr().IsLoopback() {
			return "http://" + ap.String()
		}
	}
	for _, l := range listeners {
		if Val(l.Primary) {
			if u := listenerURL(l); u != "" {
				return u
			}
		}
	}
	for _, l := range listeners {
		if u := listenerURL(l); u != "" {
			return u
		}
	}
	return ""
}

// RemoteRexServer picks a non-loopback URL that a process on another host
// (such as --remote or a remote hc machine) can use in REX_SERVER, or "" when
// the bridge only listens locally (loopback or Unix socket).
//
// It prefers an admitted non-loopback primary listener (such as --ts or --lan
// with --allow), then any Tailscale listener (100.64.0.0/10 or
// fd7a:115c:a1e0::/48, which is always admitted even when --allow-for keeps
// primary on loopback).
func RemoteRexServer(listeners []Listener) string {
	for _, l := range listeners {
		if !Val(l.Primary) {
			continue
		}
		if ap, ok := tcpAddrPort(l); ok && !ap.Addr().IsLoopback() && !ap.Addr().IsUnspecified() && !ap.Addr().IsLinkLocalUnicast() {
			return "http://" + ap.String()
		}
	}
	for _, l := range listeners {
		if ap, ok := tcpAddrPort(l); ok && (tailscaleCGNAT.Contains(ap.Addr()) || tailscaleV6.Contains(ap.Addr())) {
			return "http://" + ap.String()
		}
	}
	return ""
}

func tcpAddrPort(l Listener) (netip.AddrPort, bool) {
	if l.Transport != "tcp" && l.Transport != "tailscale" {
		return netip.AddrPort{}, false
	}
	ep := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(l.Endpoint), "http://"), "https://")
	ap, err := netip.ParseAddrPort(ep)
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

func listenerURL(l Listener) string {
	ep := strings.TrimSpace(l.Endpoint)
	if ep == "" {
		return ""
	}
	if l.Transport == "unix" || strings.HasPrefix(ep, "unix:") {
		if strings.HasPrefix(ep, "unix:") {
			return ep
		}
		return "unix://" + ep
	}
	if strings.Contains(ep, "://") {
		return ep
	}
	return "http://" + ep
}

// InjectRexEnv returns a copy of env with Rex terminal variables added
// (REX_SERVER, REX_SESSION, REX_BLOCK), preserving any values the caller
// already set explicitly. TERM_PROGRAM is left alone: each backend publishes
// its own.
func InjectRexEnv(env map[string]string, re RexEnv) map[string]string {
	out := make(map[string]string, len(env)+3)
	maps.Copy(out, env)
	put := func(k, v string) {
		if v == "" {
			return
		}
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	put("REX_SERVER", re.Server)
	put("REX_SESSION", re.SessionID)
	put("REX_BLOCK", re.BlockID)
	return out
}

// InjectRexEnvAny is InjectRexEnv for backends whose spawn RPC takes
// map[string]any env maps (such as Herdr).
func InjectRexEnvAny(env map[string]any, re RexEnv) map[string]any {
	out := make(map[string]any, len(env)+3)
	maps.Copy(out, env)
	put := func(k, v string) {
		if v == "" {
			return
		}
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	put("REX_SERVER", re.Server)
	put("REX_SESSION", re.SessionID)
	put("REX_BLOCK", re.BlockID)
	return out
}
