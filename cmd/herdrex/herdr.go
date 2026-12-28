package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/elonnzhang/herdrex/internal/backend"
	herdrbackend "github.com/elonnzhang/herdrex/internal/backend/herdr"
	"github.com/elonnzhang/herdrex/internal/registry"
	"github.com/elonnzhang/herdrex/pkg/herdr"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// herdrOptions serve a Herdr server: herdrex, herdrex herdr. Its own flags,
// --herdr-socket, --start and --new, are options' sock, start and temp.
type herdrOptions struct {
	options
}

func (h *herdrOptions) opts() *options { return &h.options }

func (h *herdrOptions) info() hostInfo {
	return hostInfo{
		name:        "herdr",
		title:       "a Herdr server",
		defaultHost: defaultHost,
		port:        7388,
		socketFlag:  "herdr-socket",
		backend:     registry.BackendHerdr,
		long:        long,
		example:     example,
		testLong:    testLong,
		remoteLong:  "With --remote it serves the Herdr server that herdr finds on HOST, or the one at SOCKET there. --start with a SOCKET starts a new server there, with its config and state in SOCKET's name with .d for its extension, and --new starts one under /tmp there; both stop the server and remove its files on exit, and refuse to touch your own Herdr.",
		remoteExample: `

  # serve the Herdr on another machine, here on 127.0.0.1:17388
  herdrex --remote ssh://you@box

  # the same through a jump host, with box's sshd on port 2222
  herdrex --remote ssh://you@box:2222 --ssh-option ProxyJump=jump

  # serve the Herdr at a socket there; start a new one there and stop it on Ctrl+C
  herdrex --remote ssh://box/tmp/x.sock
  herdrex --remote ssh://box/tmp/x.sock --start
  herdrex --remote ssh://box --new`,
	}
}

func (h *herdrOptions) addFlags(f *pflag.FlagSet) {
	f.StringVar(&h.sock, "herdr-socket", herdr.SocketPath(""), "Herdr API socket path; found as herdr finds it: $HERDR_SOCKET_PATH,\n$HERDR_SESSION, then the default session; with --remote, on that host, found as herdr finds it there")
	f.BoolVar(&h.start, "start", false, "start a new Herdr server at --herdr-socket (on the --remote host with --remote), with its config and state beside it\n(x.sock: x.d), and stop it on exit")
	f.BoolVar(&h.temp, "new", false, "start a new Herdr server at a socket of its own under /tmp (/tmp/herdrex-XXXX/herdr.sock), serve it,\nand stop it and remove its files on exit")
}

func (h *herdrOptions) testFlags(f *pflag.FlagSet) {
	h.start = true
	f.StringVar(&h.sock, "herdr-socket", testSocket, "socket path of the Herdr server to start")
}

func (h *herdrOptions) check(f *pflag.FlagSet, remote bool) error {
	given := ""
	if f.Changed("herdr-socket") {
		given = h.sock
	} else if remote {
		h.sock = "" // this machine's default says nothing about the remote one
	}
	if err := checkStartFlags(h.start, h.temp, given); err != nil {
		return err
	}
	if remote && h.sock != "" && (!path.IsAbs(h.sock) || strings.Contains(h.sock, ":")) {
		return fmt.Errorf("the Herdr socket %q must be an absolute path on the remote host, without ':'", h.sock)
	}
	return nil
}

func (h *herdrOptions) open(ctx context.Context, r *remote, undo *undoStack) (*opened, error) {
	o := &h.options
	op := &opened{}
	files := o.files
	if r != nil {
		sock, remoteSock, tr, err := openRemoteHerdr(ctx, r, o, undo)
		if err != nil {
			return nil, err
		}
		o.sock, files = sock, r.files()
		op.where = fmt.Sprintf("the Herdr server at %s on %s, forwarded to %s", remoteSock, r.id(), sock)
		op.attach = r.attachCommand("HERDR_SOCKET_PATH=" + shellWord(remoteSock) + " exec herdr")
		op.lost = tr.Done()
		op.lostErr = func() error {
			return fmt.Errorf("SSH connection to %s ended: %v", r.id(), cmp.Or(tr.Err(), errors.New("ssh exited")))
		}
	} else {
		if o.temp { // here, not before --daemon's parent: the child picks its own socket
			sock, err := newTempSocket()
			if err != nil {
				return nil, err
			}
			o.sock, o.start = sock, true
		}
		if o.start {
			srv, err := startHerdr(ctx, o.sock)
			if err != nil {
				return nil, err
			}
			undo.add(func(ctx context.Context) error { return srv.stop(ctx, o.cleanup || o.temp) })
		}
	}
	b := herdrbackend.New(o.sock)
	b.Notify = o.notify
	b.Files = files
	if r != nil {
		b.Hostname = r.hostname(ctx)
		b.RemotePATH = r.remotePATH(ctx)
	}
	if err := backend.Register(rexsvr.New(), b); err != nil {
		return nil, err
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, fmt.Errorf("cannot reach Herdr at %s: %w", o.sock, err)
	}
	if r == nil {
		op.where = "the Herdr server at " + o.sock
		op.attach = "HERDR_SOCKET_PATH=" + shellWord(o.sock) + " herdr"
	}
	op.handler = b.Handler()
	op.setListeners = func(l []backend.Listener) { b.Listeners = l }
	op.setPrincipal = func(f func(*http.Request) map[string]any) { b.Srv.PrincipalFunc = f }
	op.watch = func(ctx context.Context) {
		go b.Watch(ctx)
		go b.WatchStatus(ctx)
		go b.Poll(ctx, 5*time.Second) // safety net if an event is missed
		go b.WatchForegrounds(ctx)
	}
	op.label = o.sock
	return op, nil
}
