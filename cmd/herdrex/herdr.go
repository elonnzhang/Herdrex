package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
		backend:     registry.BackendHerdr,
		long:        long,
		example:     example,
		testLong:    testLong,
		sshLong:     "By default it serves the Herdr server that herdr finds on the remote host. --herdr-socket PATH serves the one at that remote socket. --start --herdr-socket PATH starts a new server there, with its config and state in PATH's name with .d for its extension, and --new starts one under /tmp; both stop the server and remove its files on exit, and refuse to touch your own Herdr.",
		sshExample:  "\n  herdrex herdr ssh --herdr-socket /tmp/x.sock HOST\n  herdrex herdr ssh --start --herdr-socket /tmp/x.sock HOST\n  herdrex herdr ssh --new HOST",
	}
}

func (h *herdrOptions) addFlags(f *pflag.FlagSet, remote bool) {
	if remote {
		f.StringVar(&h.sock, "herdr-socket", "", "API socket path on the remote host; if omitted, the one herdr finds there")
	} else {
		f.StringVar(&h.sock, "herdr-socket", herdr.SocketPath(""), "Herdr API socket path; found as herdr finds it: $HERDR_SOCKET_PATH,\n$HERDR_SESSION, then the default session")
	}
	f.BoolVar(&h.start, "start", false, "start a new Herdr server at --herdr-socket (on the remote host with ssh), with its config and state beside it\n(x.sock: x.d), and stop it on exit")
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
	}
	if err := checkStartFlags(h.start, h.temp, given); err != nil {
		return err
	}
	if remote && h.sock != "" && (!path.IsAbs(h.sock) || strings.Contains(h.sock, ":")) {
		return fmt.Errorf("--herdr-socket %q must be an absolute path on the remote host, without ':'", h.sock)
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
		op.where = fmt.Sprintf("the Herdr server at %s on %s, forwarded to %s", remoteSock, r.host, sock)
		op.attach = r.attachCommand("HERDR_SOCKET_PATH=" + shellWord(remoteSock) + " exec herdr")
		op.lost = tr.Done()
		op.lostErr = func() error {
			return fmt.Errorf("SSH connection to %s ended: %v", r.host, cmp.Or(tr.Err(), errors.New("ssh exited")))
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
	op.watch = func(ctx context.Context) {
		go b.Watch(ctx)
		go b.WatchStatus(ctx)
		go b.Poll(ctx, 5*time.Second) // safety net if an event is missed
	}
	op.label = o.sock
	return op, nil
}
