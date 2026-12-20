package backend

import (
	"context"
	"encoding/json"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Common serves the Rex calls whose answer does not depend on the backend.
// An implementation embeds it and is used as a pointer:
//
//	type Tmux struct {
//		backend.Common
//		...
//	}
//
//	var _ backend.Backend = (*Tmux)(nil)
//
// Go has no virtual methods, so Register hands Common the implementation as
// Self: Common's stateful calls reach overrides through it, such as
// SessionView to find a session's blocks. Those calls work only on a
// registered Common.
type Common struct {
	Unsupported

	Srv     *server.Server // set by Register
	Self    Backend        // the implementation embedding Common; set by Register
	Version string         // rex_version in server.version, such as "herdrex/0.1"
	HostID  string         // the Rex host the blocks run on, for block_creator.list

	mu            sync.Mutex
	configGen     int64
	instance      string
	performCalls  map[string]*pendingPerform // call ID ->
	performQueues map[string]chan struct{}   // target client ID ->
	clientSession map[string]string          // client ID -> session it last moved focus in
	owners        map[string]string          // block ID -> owning client ID
	blockSession  map[string]string          // owned or waited-on block ID -> its session
	waiters       map[string][]string        // block ID -> clients that asked for it, oldest first
	desired       map[string][]desiredSize   // block ID -> sizes clients asked for

	blobs, clipboards *blobStore

	upMu    sync.Mutex
	uploads map[string]*uploadBatch // batch key ->
}

type binder interface {
	bind(*server.Server, Backend)
}

func (c *Common) bind(srv *server.Server, self Backend) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Srv, c.Self = srv, self
	c.configGen = 1 // the configuration was loaded once, at start
	c.performCalls = map[string]*pendingPerform{}
	c.performQueues = map[string]chan struct{}{}
	c.clientSession = map[string]string{}
	c.owners = map[string]string{}
	c.blockSession = map[string]string{}
	c.waiters = map[string][]string{}
	c.desired = map[string][]desiredSize{}
	c.blobs, c.clipboards = newBlobStores()
	c.upMu.Lock()
	c.uploads = map[string]*uploadBatch{}
	c.upMu.Unlock()
}

// ClientGone releases what a disconnected client held: its blocks, which go
// to the next waiting client, its pending client.perform calls, uploads and
// sizes. An implementation that overrides it calls it too.
func (c *Common) ClientGone(cl *server.Client) {
	c.failPerformFor(cl.ID)
	c.dropUploads(cl.ID, "")
	c.release(cl, "", "disconnect")
	c.mu.Lock()
	delete(c.clientSession, cl.ID)
	for id, list := range c.desired {
		next := slices.DeleteFunc(list, func(d desiredSize) bool { return d.client == cl.ID })
		if len(next) == 0 {
			delete(c.desired, id)
		} else {
			c.desired[id] = next
		}
	}
	c.mu.Unlock()
}

// ClientDetached releases the client's blocks and uploads in the session it
// detached from. An implementation that overrides it calls it too.
func (c *Common) ClientDetached(cl *server.Client, sessionID string) {
	c.dropUploads(cl.ID, sessionID)
	c.release(cl, sessionID, "disown")
	c.mu.Lock()
	if c.clientSession[cl.ID] == sessionID {
		delete(c.clientSession, cl.ID)
	}
	c.mu.Unlock()
}

// Owner returns the client that owns a block, or "" if none does. Views
// report it as blocks[].owner.
func (c *Common) Owner(blockID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owners[blockID]
}

// Size is a terminal's size in cells and, when known, the cell size in
// pixels.
type Size struct {
	Cols, Rows                uint16
	CellWidthPx, CellHeightPx uint32
}

// Sizer is implemented by a backend whose blocks can be resized. Common
// arbitrates which client's size a block follows and applies it through
// Sizer; a backend without it keeps its own sizes.
type Sizer interface {
	// BlockSize reports a block's current size.
	BlockSize(ctx context.Context, t BlockTarget) (Size, error)
	// ApplyBlockSize resizes a block and reports whether its size changed.
	ApplyBlockSize(ctx context.Context, t BlockTarget, s Size) (bool, error)
}

func (c *Common) ServerVersion(context.Context, *server.Client) (*ServerVersionResult, error) {
	rev, minRev := int64(rex.APIRevision), int64(rex.APIMinRevision)
	v := &ServerVersionResult{
		RexVersion:     c.Version,
		Platform:       runtime.GOOS + "_" + runtime.GOARCH,
		APIRevision:    &rev,
		APIMinRevision: &minRev,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				v.Commit = &s.Value
			case "vcs.time":
				v.BuiltAt = &s.Value
			case "vcs.modified":
				v.Dirty = s.Value == "true"
			}
		}
	}
	return v, nil
}

// ServerConfigReload has no configuration to read; it tells clients to
// fetch their keymaps again.
func (c *Common) ServerConfigReload(context.Context, *server.Client) (*ServerConfigReloadResult, error) {
	c.mu.Lock()
	c.configGen++
	gen := c.configGen
	c.mu.Unlock()
	if c.Srv != nil {
		c.Srv.Emit("keymap_changed", "", map[string]any{"generation": gen, "hash": ""})
	}
	return &ServerConfigReloadResult{Generation: gen, Diagnostics: []Diagnostic{}}, nil
}

func (c *Common) HostsList(context.Context, *server.Client) (*HostsListResult, error) {
	return &HostsListResult{Hosts: []Host{}, Diagnostics: []Diagnostic{}}, nil
}

func (c *Common) HostsPut(context.Context, *server.Client, *HostsPutParams) (*HostsPutResult, error) {
	return nil, unsupported("Herdrex does not manage remote hosts")
}

func (c *Common) HostsRemove(_ context.Context, _ *server.Client, p *HostsRemoveParams) (*HostsRemoveResult, error) {
	if p.ID == "" {
		return nil, rex.NewError(rex.CodeBadRequest, "id is required", 400)
	}
	return nil, unsupported("Herdrex does not manage remote hosts")
}

// ClientSetScript accepts no scripts: Herdrex runs no client Lua.
func (c *Common) ClientSetScript(_ context.Context, _ *server.Client, p *ClientSetScriptParams) (*ClientSetScriptResult, error) {
	if len(p.Scripts) > 0 {
		return nil, unsupported("Herdrex does not run client Lua scripts")
	}
	return &ClientSetScriptResult{Bindings: []string{}, Diagnostics: []Diagnostic{}}, nil
}

// SessionHelp answers with the help.all document for a session the
// implementation's SessionView knows.
func (c *Common) SessionHelp(ctx context.Context, cl *server.Client, p *SessionHelpParams) (*SessionHelpResult, error) {
	if _, err := c.Self.SessionView(ctx, cl, &SessionViewParams{SessionID: p.SessionID}); err != nil {
		return nil, err
	}
	doc, err := json.Marshal(c.Srv.Help())
	if err != nil {
		return nil, err
	}
	res := SessionHelpResult(doc)
	return &res, nil
}

// ClientUndoClose has nothing to undo: no backend keeps closed blocks.
func (c *Common) ClientUndoClose(context.Context, *server.Client) (*ClientUndoCloseResult, error) {
	return nil, rex.NewError(rex.CodeNotFound, "nothing to undo", 404)
}

// TerminalPorts gives Rex's answer for a terminal whose server cannot list
// listening ports.
func (c *Common) TerminalPorts(ctx context.Context, cl *server.Client, t BlockTarget) (*TerminalPortsResult, error) {
	if err := c.checkBlockExists(ctx, cl, t); err != nil {
		return nil, err
	}
	return &TerminalPortsResult{Status: "unsupported", Ports: []Port{}, Processes: []Process{}}, nil
}

func (c *Common) TerminalProgramResumeRecords(ctx context.Context, cl *server.Client, t BlockTarget) (*TerminalProgramResumeRecordsResult, error) {
	if err := c.checkBlockExists(ctx, cl, t); err != nil {
		return nil, err
	}
	return &TerminalProgramResumeRecordsResult{Records: []Record{}}, nil
}

func (c *Common) ServerApplePrivacyStatus(context.Context, *server.Client) (*ServerApplePrivacyStatusResult, error) {
	return nil, unsupported("Herdrex does not manage macOS TCC permissions")
}

func (c *Common) ServerAppleGrantFileAccess(context.Context, *server.Client, *ServerAppleGrantFileAccessParams) (*ServerAppleGrantFileAccessResult, error) {
	return nil, unsupported("Herdrex does not manage macOS file access")
}

const noPairing = "Herdrex does not support Rex pairing"

func (c *Common) ServerPairingOpen(context.Context, *server.Client, *ServerPairingOpenParams) (*ServerPairingOpenResult, error) {
	return nil, unsupported(noPairing)
}

func (c *Common) ServerPairingConfirm(context.Context, *server.Client, *ServerPairingConfirmParams) (*ServerPairingConfirmResult, error) {
	return nil, unsupported(noPairing)
}

func (c *Common) ServerPairingReject(context.Context, *server.Client, *ServerPairingRejectParams) (*ServerPairingRejectResult, error) {
	return nil, unsupported(noPairing)
}

func (c *Common) ServerPairingRemove(context.Context, *server.Client, *ServerPairingRemoveParams) (*ServerPairingRemoveResult, error) {
	return nil, unsupported(noPairing)
}

func (c *Common) ServerPairingClose(context.Context, *server.Client) (*ServerPairingCloseResult, error) {
	return nil, unsupported(noPairing)
}

const ownTailnet = "Herdrex uses the host tailnet directly (--ts)"

func (c *Common) ServerTailscaleEnable(context.Context, *server.Client, *ServerTailscaleEnableParams) (*ServerTailscaleEnableResult, error) {
	return nil, unsupported(ownTailnet)
}

func (c *Common) ServerTailscaleDisable(context.Context, *server.Client) (*ServerTailscaleDisableResult, error) {
	return nil, unsupported(ownTailnet)
}

func (c *Common) ServerTailscaleLogin(context.Context, *server.Client) (*ServerTailscaleLoginResult, error) {
	return nil, unsupported(ownTailnet)
}

func (c *Common) ServerTailscaleLogout(context.Context, *server.Client) (*ServerTailscaleLogoutResult, error) {
	return nil, unsupported(ownTailnet)
}

func (c *Common) ServerTailscaleRename(context.Context, *server.Client, *ServerTailscaleRenameParams) (*ServerTailscaleRenameResult, error) {
	return nil, unsupported(ownTailnet)
}

func unsupported(msg string) error {
	return rex.NewError(rex.CodeNotSupported, msg, 400)
}
