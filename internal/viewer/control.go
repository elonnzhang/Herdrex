package viewer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"
)

// A request is one line the bridge sends on a viewer's control socket: the
// items to show from index, as viewer.open gives them.
type request struct {
	Items []Item `json:"items"`
	Index int    `json:"index"`
}

// A reply answers a request: empty when the viewer took the items.
type reply struct {
	Declined bool   `json:"declined,omitempty"`
	Error    string `json:"error,omitempty"`
}

// ErrRefused is the error of items a viewer cannot show; its message says
// why.
type ErrRefused struct{ Reason string }

func (e *ErrRefused) Error() string { return e.Reason }

// Send asks the viewer at the control socket sock to show items from
// index. It reports whether the viewer declined them, and fails with
// *ErrRefused when it cannot show them.
func Send(ctx context.Context, sock string, items []Item, index int) (declined bool, err error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return false, fmt.Errorf("the viewer is not answering: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	if err := json.NewEncoder(conn).Encode(request{Items: items, Index: index}); err != nil {
		return false, err
	}
	var r reply
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&r); err != nil {
		return false, fmt.Errorf("the viewer did not answer: %w", err)
	}
	if r.Error != "" {
		return false, &ErrRefused{Reason: r.Error}
	}
	return r.Declined, nil
}

// DropDir is where the bridge keeps the content dropped on the viewer whose
// control socket is sock. The viewer removes it when it closes.
func DropDir(sock string) string { return sock + ".d" }

// maxSocketPath is the longest Unix socket path every system takes: macOS
// allows 103 bytes.
const maxSocketPath = 103

// Listen answers requests on the control socket at path, handing each to
// open, until stop closes and removes it. open reports whether the viewer
// declined the items, or why it cannot show them.
func Listen(path string, open func(items []Item, index int) (declined bool, err error)) (stop func(), err error) {
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("the socket path %s is longer than %d bytes", path, maxSocketPath)
	}
	os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	stop = func() {
		ln.Close()
		os.Remove(path)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			go func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				var req request
				if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
					json.NewEncoder(conn).Encode(reply{Error: "the request is not JSON"})
					return
				}
				var r reply
				if declined, err := open(req.Items, req.Index); err != nil {
					r.Error = err.Error()
				} else {
					r.Declined = declined
				}
				json.NewEncoder(conn).Encode(r)
			}()
		}
	}()
	return stop, nil
}
