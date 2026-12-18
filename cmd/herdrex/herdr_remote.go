package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/elonnzhang/herdrex/pkg/herdr"
	"github.com/elonnzhang/herdrex/pkg/herdr/cli"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/util"
)

// sshOptionsArgs are herdrex herdr ssh's options: the flags it shares with
// herdrex, where sock, start and temp (--herdr-socket, --start, --new) apply
// to the remote host, and the SSH destination.
type sshOptionsArgs struct {
	options
	sshTarget
}

// parseSSHArgs parses the arguments of herdrex herdr ssh.
func parseSSHArgs(args []string) (sshOptionsArgs, error) {
	h := &herdrOptions{}
	t, err := parseHostSSH(h, args)
	return sshOptionsArgs{h.options, t}, err
}

// runSSH serves the Herdr on o's destination.
func runSSH(ctx context.Context, o sshOptionsArgs) error {
	return serveHost(ctx, &herdrOptions{o.options}, &o.sshTarget)
}

// remoteHerdrDirs are where the remote Herdr scripts look for herdr.
var remoteHerdrDirs = remoteDirs

// remoteHerdrScript returns a sh script that runs `herdr status --json` with
// dirs added to PATH. Its first argument, if not empty, is the API socket to
// ask about; Herdr's other ways of choosing a socket are then unset.
func remoteHerdrScript(dirs []string) string {
	return remoteHerdrPrelude(dirs) +
		`if [ -n "$1" ]; then unset HERDR_CONFIG_PATH HERDR_CLIENT_SOCKET_PATH HERDR_SESSION; HERDR_SOCKET_PATH=$1; export HERDR_SOCKET_PATH; fi; ` +
		`exec herdr status --json`
}

// remoteHerdrPrelude puts dirs on the end of PATH and stops with status 127
// and a message when herdr is still not found.
func remoteHerdrPrelude(dirs []string) string {
	list := strings.Join(dirs, ":")
	return `PATH="$PATH:` + list + `"; ` +
		`command -v herdr >/dev/null 2>&1 || { echo "herdr not found on PATH or in ` + list + `" >&2; exit 127; }; `
}

// remoteStatus runs herdr status --json on the host over ssh, about the API
// socket sock, or the one Herdr finds when sock is empty. stderr gets what the
// remote command and ssh print.
func remoteStatus(ctx context.Context, sshPath string, base []string, host, sock string, stderr io.Writer) (*cli.Status, error) {
	args := append(append([]string{}, base...), "-T", host, util.RemoteCommand(remoteHerdrScript(remoteHerdrDirs), sock))
	cmd := exec.CommandContext(ctx, sshPath, args...)
	// No stdin: ssh would otherwise read the terminal, and startRemoteHerdr
	// runs this every 300ms while the user may be typing.
	cmd.Stderr = stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read Herdr status on %s: %w", host, err)
	}
	var status cli.Status
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, fmt.Errorf("decode Herdr status on %s: %w", host, err)
	}
	return &status, nil
}

// openRemoteHerdr reaches the Herdr on r: it starts one for --start and
// --new, finds the remote API socket, and serves it and its paired terminal
// socket at a local socket. It returns that socket, the remote API socket and
// the tunnel.
func openRemoteHerdr(ctx context.Context, r *remote, o *options, undo *undoStack) (string, string, *util.Tunnel, error) {
	sshPath, base, host := r.ssh, r.base, r.host
	socket := o.sock // asked about by every command run on the remote host
	if o.start || o.temp {
		if o.temp {
			var err error
			if socket, err = newTempSocket(); err != nil {
				return "", "", nil, err
			}
		}
		srv, err := startRemoteHerdr(ctx, sshPath, base, host, socket)
		if err != nil {
			return "", "", nil, err
		}
		undo.add(func(context.Context) error { srv.stop(); return nil })
	}
	status, err := remoteStatus(ctx, sshPath, base, host, socket, os.Stderr)
	if err != nil {
		return "", "", nil, err
	}
	remoteSocket := status.Server.Socket
	if !status.Server.Running || remoteSocket == "" || !filepath.IsAbs(remoteSocket) {
		return "", "", nil, fmt.Errorf("Herdr is not running on %s or did not report an absolute socket path", host)
	}
	remoteClientSocket := herdr.ClientSocket(remoteSocket)
	if strings.Contains(remoteSocket, ":") || strings.Contains(remoteClientSocket, ":") {
		return "", "", nil, fmt.Errorf("remote socket paths containing ':' cannot be forwarded by OpenSSH")
	}

	socketDir, releaseSocketDir, err := util.LockDir("herdrex-", host+"\x00"+remoteSocket, "herdr.sock", "herdr-client.sock")
	if errors.Is(err, util.ErrLocked) {
		return "", "", nil, fmt.Errorf("an SSH bridge for %s is already running", host)
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("local SSH socket directory: %w", err)
	}
	localSocket := filepath.Join(socketDir, "herdr.sock")
	localClientSocket := herdr.ClientSocket(localSocket)
	undo.add(func(context.Context) error {
		os.Remove(localClientSocket)
		os.Remove(localSocket)
		releaseSocketDir()
		return nil
	})
	tr, err := reachHerdr(ctx, sshPath, base, host, status, socket, localSocket)
	if err != nil {
		return "", "", nil, err
	}
	undo.add(func(context.Context) error { tr.Stop(); return nil })
	log.Printf("herdrex ssh: %s reached through SSH (%s)", host, tr.Mode())
	return localSocket, remoteSocket, tr, nil
}

// reachHerdr serves the remote Herdr's two sockets at localSocket and its
// client socket, by the fastest transport that works. Unix socket forwarding
// is the fast path. Some SSH relays accept -L but refuse every forwarded
// connection, so each transport is probed. Otherwise every connection goes
// over one SSH session with a small Perl mux, and without Perl through Herdr's
// own stdio bridges, one SSH session per connection. socket is the remote API
// socket the user chose, if any, which the stdio bridges need to be told.
func reachHerdr(ctx context.Context, sshPath string, base []string, host string, status *cli.Status, socket, localSocket string) (*util.Tunnel, error) {
	remoteSocket := status.Server.Socket
	sockets := []util.Endpoint{
		{Local: localSocket, Remote: remoteSocket},
		{Local: herdr.ClientSocket(localSocket), Remote: herdr.ClientSocket(remoteSocket)},
	}
	steps := []struct {
		name  string
		start func() (*util.Tunnel, error)
	}{
		{"socket forwarding", func() (*util.Tunnel, error) { return util.Forward(ctx, sshPath, base, host, sockets) }},
		{"one-session mux", func() (*util.Tunnel, error) { return util.Mux(ctx, sshPath, base, host, sockets) }},
	}
	for _, step := range steps {
		tr, err := step.start()
		if err == nil {
			if err = probeSocket(ctx, localSocket); err == nil {
				return tr, nil
			}
			tr.Stop()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Printf("herdrex ssh: %s to %s failed (%v)", step.name, host, err)
	}

	bridge := func(sub string) string {
		cmd := ""
		if socket != "" {
			cmd = "env HERDR_SOCKET_PATH=" + util.ShellQuote(socket) + " "
		}
		cmd += util.ShellQuote(cmp.Or(status.Client.Binary, "herdr"))
		if status.Server.Session != "" {
			cmd += " --session " + util.ShellQuote(status.Server.Session)
		}
		return cmd + " " + sub
	}
	tr, err := util.Stdio(ctx, sshPath, base, host, []util.Endpoint{
		{Local: sockets[0].Local, Remote: bridge("remote-api-bridge")},
		{Local: sockets[1].Local, Remote: bridge("remote-client-bridge")},
	})
	if err != nil {
		return nil, fmt.Errorf("start SSH stdio bridge to %s: %w", host, err)
	}
	if err := probeSocket(ctx, localSocket); err != nil {
		tr.Stop()
		return nil, fmt.Errorf("reach Herdr on %s over SSH: %w", host, err)
	}
	return tr, nil
}

// probeSocket checks that a forwarded API socket really reaches Herdr: some
// SSH relays accept -L but refuse every direct-streamlocal channel.
func probeSocket(ctx context.Context, sock string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := (&jsonapi.Client{Socket: sock}).Ping(ctx)
	return err
}
