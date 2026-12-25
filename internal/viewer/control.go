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

// A request is one line the bridge sends on a viewer's control socket: either
// an open request (Method empty, carrying Items and Index) or a viewer method
// call (Method set, carrying optional Args).
type request struct {
	Items  []Item          `json:"items,omitempty"`
	Index  int             `json:"index,omitempty"`
	Method string          `json:"method,omitempty"`
	Args   json.RawMessage `json:"args,omitempty"`
}

// A reply answers a request: empty when the viewer took the items or ran the
// method without output.
type reply struct {
	Declined  bool            `json:"declined,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
}

// ErrRefused is the error of items a viewer cannot show; its message says
// why.
type ErrRefused struct{ Reason string }

func (e *ErrRefused) Error() string { return e.Reason }

func sendControl(ctx context.Context, sock string, req request) (reply, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return reply{}, fmt.Errorf("the viewer is not answering: %w", err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return reply{}, err
	}
	var r reply
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&r); err != nil {
		return reply{}, fmt.Errorf("the viewer did not answer: %w", err)
	}
	return r, nil
}

func replyError(r reply) error {
	if r.Error == "" {
		return nil
	}
	switch r.ErrorCode {
	case "bad_request":
		return &ErrBadRequest{Reason: r.Error}
	case "conflict":
		return &ErrConflict{Reason: r.Error}
	default:
		return &ErrRefused{Reason: r.Error}
	}
}

// Send asks the viewer at the control socket sock to show items from
// index. It reports whether the viewer declined them, and fails with
// *ErrRefused when it cannot show them.
func Send(ctx context.Context, sock string, items []Item, index int) (declined bool, err error) {
	r, err := sendControl(ctx, sock, request{Items: items, Index: index})
	if err != nil {
		return false, err
	}
	if err := replyError(r); err != nil {
		return false, err
	}
	return r.Declined, nil
}

// Call invokes a viewer action method on the viewer at control socket sock.
// It returns the raw JSON result (empty when the method returns {}), or
// *ErrBadRequest, *ErrConflict, *ErrRefused, or a transport error.
func Call(ctx context.Context, sock, method string, args any) (json.RawMessage, error) {
	var raw json.RawMessage
	if args != nil {
		var err error
		raw, err = json.Marshal(args)
		if err != nil {
			return nil, err
		}
	}
	r, err := sendControl(ctx, sock, request{Method: method, Args: raw})
	if err != nil {
		return nil, err
	}
	if err := replyError(r); err != nil {
		return nil, err
	}
	return r.Result, nil
}

// DropDir is where the bridge keeps the content dropped on the viewer whose
// control socket is sock. The viewer removes it when it closes.
func DropDir(sock string) string { return sock + ".d" }

// maxSocketPath is the longest Unix socket path every system takes: macOS
// allows 103 bytes.
const maxSocketPath = 103

// Listen answers open requests on the control socket at path until stop
// closes and removes it.
func Listen(path string, open func(items []Item, index int) (declined bool, err error)) (stop func(), err error) {
	return ListenControl(path, open, nil)
}

// ListenControl answers open and action requests on the control socket at
// path until stop closes and removes it. If call returns a non-nil afterReply
// function, ListenControl invokes it after writing the reply to the socket.
func ListenControl(
	path string,
	open func(items []Item, index int) (declined bool, err error),
	call func(method string, args json.RawMessage) (res any, afterReply func(), err error),
) (stop func(), err error) {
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
					json.NewEncoder(conn).Encode(reply{Error: "the request is not JSON", ErrorCode: "bad_request"})
					return
				}
				var r reply
				var afterReply func()
				if req.Method != "" {
					if call == nil {
						r.Error = "viewer actions are not supported"
						r.ErrorCode = "conflict"
					} else if res, after, err := call(req.Method, req.Args); err != nil {
						r.Error = err.Error()
						switch err.(type) {
						case *ErrBadRequest:
							r.ErrorCode = "bad_request"
						case *ErrConflict:
							r.ErrorCode = "conflict"
						default:
							r.ErrorCode = "refused"
						}
					} else {
						afterReply = after
						if res != nil {
							if b, err := json.Marshal(res); err == nil {
								r.Result = b
							}
						}
					}
				} else if declined, err := open(req.Items, req.Index); err != nil {
					r.Error = err.Error()
					r.ErrorCode = "refused"
				} else {
					r.Declined = declined
				}
				json.NewEncoder(conn).Encode(r)
				if afterReply != nil {
					afterReply()
				}
			}()
		}
	}()
	return stop, nil
}
