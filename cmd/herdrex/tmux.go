package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/elonnzhang/herdrex/internal/backend"
	tmuxbackend "github.com/elonnzhang/herdrex/internal/backend/tmux"
	"github.com/elonnzhang/herdrex/internal/registry"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/tmux"
	"github.com/spf13/pflag"
)

const (
	defaultTmuxHost = "tmux"
	testTmuxHost    = "tmux-in-Rex"
)

const tmuxLong = `tmux serves a tmux server as a Rex host: its sessions are Rex sessions, its windows are windows and its panes are blocks. Rex's floating layers have no tmux counterpart, so each one is a pane of a window of its own that records the window it floats over; they show as windows to anyone who attaches to the server with tmux itself.

Without options it serves the tmux this process runs in ($TMUX), else tmux's default socket. --tmux-socket (-S) and --tmux-name (-L) name another one. --start starts a server there and stops it on exit; --new starts one of its own under /tmp, and stops it and removes its files on exit.`

const tmuxExample = `
  # serve the tmux server you are in (or the default one) on 127.0.0.1:7390
  herdrex tmux --add-host

  # serve a named tmux server (tmux -L work)
  herdrex tmux --tmux-name work --add-host=work

  # start an isolated tmux server under /tmp, serve it, stop it on Ctrl+C
  herdrex tmux --new --add-host=x

  # try it without touching your tmux; Ctrl+C undoes everything
  herdrex tmux test`

type tmuxOptions struct {
	options
	tmuxSocket string
	tmuxName   string
	driver     tmux.Driver // tests give a fake server; nil drives tmux itself
}

func (o *tmuxOptions) opts() *options { return &o.options }

func (o *tmuxOptions) info() hostInfo {
	return hostInfo{
		name:        "tmux",
		title:       "a tmux server",
		defaultHost: defaultTmuxHost,
		port:        7390,
		socketFlag:  "tmux-socket",
		backend:     registry.BackendTmux,
		long:        tmuxLong,
		example:     tmuxExample,
		testLong: `test starts a tmux server of its own under /tmp, serves it as a Rex host and adds that host to your Rex hosts, so you can try the tmux backend in Rex.app or with rex -S ` + testTmuxHost + ` without touching your own tmux.

Ctrl+C removes the Rex host (or restores an existing one), stops the isolated tmux server and removes its files.`,
		remoteLong: "With --remote it serves HOST's default tmux server; SOCKET (--tmux-socket, -S) or --tmux-name (-L) names another one there. --start starts a server there and stops it on exit; --new starts one of its own there and stops it on exit. Every tmux command, and the control-mode client of each attached session, runs over the shared SSH connection.",
		remoteExample: `

  # serve the tmux server named work on another machine, here on 127.0.0.1:17390
  herdrex tmux --remote ssh://you@box --tmux-name work

  # serve the tmux server at a socket there
  herdrex tmux --remote ssh://box/tmp/tmux-501/default

  # start a tmux server of its own there, serve it, stop it on Ctrl+C
  herdrex tmux --remote ssh://box --new`,
	}
}

func (o *tmuxOptions) addFlags(f *pflag.FlagSet) {
	f.StringVarP(&o.tmuxSocket, "tmux-socket", "S", "", "socket path of the tmux server (tmux -S); default: the tmux this process runs in ($TMUX), else tmux's\ndefault socket; with --remote, on that host, where the default is tmux's default socket")
	f.StringVarP(&o.tmuxName, "tmux-name", "L", "", "socket name of the tmux server (tmux -L); with --remote, on that host")
	f.BoolVar(&o.start, "start", false, "start a tmux server at --tmux-socket or --tmux-name, and stop it on exit")
	f.BoolVar(&o.temp, "new", false, "start a tmux server of its own (tmux -L herdrex-test-XXXX), serve it, and stop it on exit")
}

func (o *tmuxOptions) testFlags(*pflag.FlagSet) { o.temp = true }

func (o *tmuxOptions) check(f *pflag.FlagSet, _ bool) error {
	switch {
	case f.Changed("tmux-socket") && f.Changed("tmux-name"):
		return fmt.Errorf("--tmux-socket and --tmux-name name the same thing; give one")
	case o.temp && (o.start || f.Changed("tmux-socket") || f.Changed("tmux-name")):
		return fmt.Errorf("--new picks the socket itself and cannot be used with --start, --tmux-socket or --tmux-name")
	case o.start && !f.Changed("tmux-socket") && !f.Changed("tmux-name"):
		return fmt.Errorf("--start needs --tmux-socket or --tmux-name to say where to start the server")
	}
	return nil
}

// runTmux serves o's tmux server on this machine.
func runTmux(ctx context.Context, o tmuxOptions) error { return serveHost(ctx, &o, nil) }

func (o *tmuxOptions) open(ctx context.Context, r *remote, undo *undoStack) (*opened, error) {
	drv := o.driver
	target := tmux.ResolveTarget(o.tmuxSocket, o.tmuxName)
	where := ""
	if r != nil {
		target = tmux.Target{SocketPath: o.tmuxSocket, SocketName: o.tmuxName, Via: r.via()}
		where = " on " + r.id()
	}
	if drv == nil {
		if err := tmux.CheckVersion(ctx, target); err != nil {
			return nil, fmt.Errorf("tmux%s: %w", where, err)
		}
		switch {
		case o.temp:
			srv, err := tmux.StartIsolatedServer(ctx, target.Via...)
			if err != nil {
				return nil, fmt.Errorf("start isolated tmux%s: %w", where, err)
			}
			undo.add(srv.Stop)
			target = srv.Target
			log.Printf("started isolated tmux%s", where)
		case o.start:
			srv, err := tmux.StartServerAt(ctx, target)
			if err != nil {
				return nil, err
			}
			undo.add(srv.Stop)
		}
		drv = tmux.NewCLIDriver(target)
	}
	undo.add(func(context.Context) error { return drv.Close() })
	info, err := drv.Ping(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot reach tmux (%s%s): %w (start tmux first, or pass --new or --start)", target.Label(), where, err)
	}
	serverID := cmp.Or(info.SocketPath, target.Label())
	attach := "tmux -u " + shellWords(target.BaseArgs()[1:]) + " attach"
	if info.SocketPath != "" {
		attach = "tmux -u -S " + shellWord(info.SocketPath) + " attach"
	}
	op := &opened{where: "the tmux server at " + serverID, attach: attach}
	if r != nil {
		op.where += " on " + r.id()
		op.attach = r.attachCommand("exec " + attach)
		serverID = r.id() + ":" + serverID
	}

	b := tmuxbackend.New(drv, serverID)
	b.Notify = o.notify
	if r != nil {
		b.Files, b.Hostname, b.RemotePATH = r.files(), r.hostname(ctx), r.remotePATH(ctx)
		b.SetHome("")
		if home, err := b.Files.HomeDir(ctx); err == nil {
			b.SetHome(home)
		}
	}
	undo.add(func(context.Context) error { b.Close(); return nil })
	if err := backend.Register(rexsvr.New(), b); err != nil {
		return nil, err
	}
	if err := b.Refresh(ctx); err != nil {
		return nil, fmt.Errorf("cannot read tmux (%s): %w", serverID, err)
	}
	op.handler = b.Srv
	op.setListeners = func(l []backend.Listener) { b.Listeners = l }
	op.setPrincipal = func(f func(*http.Request) map[string]any) { b.Srv.PrincipalFunc = f }
	op.watch = func(ctx context.Context) {
		go b.Watch(ctx)
		go b.Poll(ctx, 5*time.Second)
		go b.WatchForegrounds(ctx)
	}
	op.label = serverID
	return op, nil
}
