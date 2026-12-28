package common

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

var deviceIDPattern = regexp.MustCompile(`^nodekey:[0-9a-f]{64}$`)

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ServerPairingAdmit refuses device admission as the real server does: it
// checks forwarded_for, the session and block, and device_id in that order,
// then answers not_supported because this backend has no other server to
// admit a device.
func (c *Common) ServerPairingAdmit(ctx context.Context, caller *server.Client, p *api.ServerPairingAdmitParams) (*api.ServerPairingAdmitResult, error) {
	ff := server.ForwardedFor(ctx)
	if ff != "" && !strings.HasPrefix(ff, "client:") {
		return nil, badRequest(fmt.Sprintf("forwarded_for: client ID must start with \"client:\": %q", ff))
	}
	sid, bid := deref(p.SessionID), deref(p.BlockID)
	if caller != nil && sid != "" && !caller.Attached(sid) {
		return nil, rex.NewError(rex.CodeConflict, "stream is not attached to session "+sid, 409)
	}
	if (sid == "") != (bid == "") {
		return nil, badRequest("set session_id and block_id together, or neither")
	}
	if sid != "" {
		view, err := c.Self.SessionView(ctx, caller, &api.SessionViewParams{SessionID: sid})
		if err != nil {
			if rex.IsErrorCode(err, rex.CodeSessionNotFound) {
				return nil, rex.NewError(rex.CodeSessionNotFound, "session "+sid+" not found", 404)
			}
			return nil, err
		}
		found := false
		for _, w := range view.Windows {
			for _, l := range w.Layers {
				for _, b := range l.Blocks {
					if deref(b.BlockID) == bid {
						found = true
					}
				}
			}
		}
		if !found {
			return nil, rex.NewError(rex.CodeNotFound, "block not found: "+bid, 404)
		}
		return nil, rex.NewError(rex.CodeNotSupported, "the block runs on this server, so there is no other server to admit the device. Open the block's data streams on this connection", 501)
	}
	if ff == "" {
		return nil, badRequest("without a block, the request must say which client the device is, in forwarded_for. To reach the server that runs a block, set session_id and block_id")
	}
	if p.DeviceID == "" {
		return nil, badRequest("device_id is required")
	}
	if !deviceIDPattern.MatchString(p.DeviceID) {
		return nil, badRequest(`device_id is not a device ID. A device ID is "nodekey:" followed by 64 hex digits, as the pairing status shows it`)
	}
	return nil, notSupported("server.pairing.admit")
}
