package tmux

import (
	"context"
	"errors"
	"strings"
)

// ServerInfo describes a running tmux server.
type ServerInfo struct {
	PID        int
	SocketPath string
	Version    string
	// Host is the host name of tmux's machine, which tmux gives a pane as
	// its title until a program sets one.
	Host string
	// SessionOrder is the raw value of the server option @rex_session_order.
	SessionOrder string
}

// Session is a tmux session. The Rex fields are user options herdrex keeps.
type Session struct {
	ID            string // $0
	Name          string
	Created       int64
	Attached      int
	RexLabel      string // @rex_session_label
	RexSyncedName string // @rex_synced_name: the name RexLabel was set for
	RexSessionID  string // @rex_session_id
}

// Window is a tmux window.
type Window struct {
	ID        string // @0
	SessionID string // $0
	Index     int
	Name      string
	Active    bool
	Width     int
	Height    int
	Zoomed    bool
	Layout    string
	RexWinKey string // @rex_win_key
}

// Pane is a tmux pane.
type Pane struct {
	ID             string // %0
	SessionID      string
	WindowID       string
	Index          int
	Active         bool
	Width          int
	Height         int
	Left           int
	Top            int
	Title          string
	CurrentPath    string
	CurrentCommand string
	StartCommand   string
	PID            int
	Dead           bool
	DeadStatus     *int
	DeadSignal     string
	AlternateOn    bool
	BracketPaste   bool
	MouseAny       bool
	MouseSGR       bool
	MouseButton    bool
	MouseAll       bool
	InMode         bool
	RexLabel       string // @rex_label
	RexBlockID     string // @rex_block_id
	FloatParent    string // @rex_float_parent
	FloatLayer     string // @rex_float_layer
	FloatBounds    string // @rex_float_bounds
	FloatMinimized bool   // @rex_float_min
	FloatZ         int    // @rex_float_z
	TTY            string // pane_tty, the terminal device, such as /dev/ttys003
}

// Snapshot is every session, window and pane of a server, and the host
// name of its machine (#{host}).
type Snapshot struct {
	Sessions     []Session
	Windows      []Window
	Panes        []Pane
	Host         string
	SessionOrder []string
}

// PaneCapture is what a viewer needs to paint a pane before live output.
type PaneCapture struct {
	Width, Height int
	CursorX       int
	CursorY       int
	CursorVisible bool
	AlternateOn   bool
	SavedCursorX  int
	SavedCursorY  int
	BracketPaste  bool
	MouseAny      bool
	MouseSGR      bool
	MouseButton   bool
	MouseAll      bool
	History       [][]byte // rows above the screen, oldest first
	NormalVisible [][]byte // the normal screen
	AltVisible    [][]byte // the alternate screen, when AlternateOn
}

// SpawnParams describes a new session, window or pane.
type SpawnParams struct {
	SessionName string
	SessionID   string
	WindowID    string
	TargetPane  string
	WindowName  string
	CWD         string
	Env         map[string]string
	Argv        []string
	Line        string
	Horizontal  bool
	Before      bool
	Percent     int
	Detached    bool
	Width       int
	Height      int
}

// SpawnResult names what was created.
type SpawnResult struct {
	SessionID string
	WindowID  string
	PaneID    string
	CWD       string
}

// SessionStreamConn is a control mode connection attached to one session. It
// gives the output of that session's panes and runs commands on the way.
type SessionStreamConn interface {
	// SubscribeAndCapture captures the pane and, from that instant on, calls
	// onOutput with every byte the pane writes, and onResize, unless nil,
	// with each size tmux gives it. They come in the order tmux reports
	// them, so output written at a new size follows that size. The returned
	// func ends the subscription.
	SubscribeAndCapture(ctx context.Context, paneID string, onOutput func([]byte), onResize func(cols, rows int)) (PaneCapture, func(), error)
	SendBytes(ctx context.Context, paneID string, data []byte) error
	Paste(ctx context.Context, paneID string, data []byte) error
	ResizeWindow(ctx context.Context, windowID string, cols, rows uint16) error
	Done() <-chan struct{}
	Close() error
}

// Client is a client attached to the tmux server.
type Client struct {
	Control  bool   // a control-mode client, such as herdrex's own
	Activity int64  // when a key was last pressed in it, or its terminal got the focus, in Unix seconds
	Focused  bool   // its terminal has the focus; always true where tmux does not report focus
	Session  string // the session it shows, such as $1
	Window   string // that session's current window, such as @2
}

// Driver is what the bridge needs of tmux.
type Driver interface {
	Ping(ctx context.Context) (ServerInfo, error)
	Snapshot(ctx context.Context) (Snapshot, error)
	// PaneProcesses lists every pane with only its ID, SessionID, PID,
	// CurrentCommand, CurrentPath, TTY and Dead set, in one tmux command.
	PaneProcesses(ctx context.Context) ([]Pane, error)
	NewSession(ctx context.Context, p SpawnParams) (SpawnResult, error)
	KillSession(ctx context.Context, sessionID string) error
	RenameSession(ctx context.Context, sessionID, newName string) error
	// SetOption sets a user option; scope is "server", "session", "window" or
	// "pane". An empty val unsets it. target is ignored when scope is "server".
	SetOption(ctx context.Context, scope, target, key, val string) error
	// UnsetEnvironment removes keys from a session's environment, so panes
	// created in the session later do not inherit them.
	UnsetEnvironment(ctx context.Context, sessionID string, keys ...string) error
	NewWindow(ctx context.Context, p SpawnParams) (SpawnResult, error)
	KillWindow(ctx context.Context, windowID string) error
	RenameWindow(ctx context.Context, windowID, label string) error
	SelectWindow(ctx context.Context, sessionID, windowID string) error
	MoveWindow(ctx context.Context, srcSessionID, windowID, dstSessionID, beforeWindowID string, focus bool) error
	ResizeWindow(ctx context.Context, windowID string, cols, rows uint16) error
	// WindowOption is the window's own value of an option, such as
	// window-size; "" when the window does not set it.
	WindowOption(ctx context.Context, windowID, key string) (string, error)
	// Clients lists the clients attached to the server.
	Clients(ctx context.Context) ([]Client, error)
	SplitWindow(ctx context.Context, p SpawnParams) (SpawnResult, error)
	KillPane(ctx context.Context, paneID string) error
	SelectPane(ctx context.Context, paneID string, keepZoom bool) error
	SwapPane(ctx context.Context, srcPaneID, dstPaneID string) error
	JoinPane(ctx context.Context, srcPaneID, dstPaneID string, horizontal, before bool, percent int) error
	BreakPane(ctx context.Context, srcPaneID string) (windowID string, err error)
	// ResizePane dir is "x", "y" (absolute) or "L", "R", "U", "D" (relative).
	ResizePane(ctx context.Context, paneID, dir string, amount int) error
	SetZoom(ctx context.Context, windowID, paneID string, wantZoom bool) error
	SendBytes(ctx context.Context, paneID string, data []byte) error
	Paste(ctx context.Context, paneID string, data []byte) error
	FormatPane(ctx context.Context, paneID string, escapeANSI, keepSpaces, unwrap bool, scrollbackLines int) (string, error)
	ClearHistory(ctx context.Context, paneID string) error
	OpenSessionStream(ctx context.Context, sessionID string) (SessionStreamConn, error)
	// Foregrounds reads the foreground process of each of the terminals,
	// such as panes' TTYs, by device path.
	Foregrounds(ctx context.Context, ttys []string) (map[string]Foreground, error)
	WatchTopology(ctx context.Context, sessionID string, onEvent func()) error
	Close() error
}

// ErrNotFound is what drivers return for a session, window or pane that is
// not there.
var ErrNotFound = errors.New("tmux: not found")

// IsNotFound reports a missing session, window or pane.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) {
		return true
	}
	m := strings.ToLower(err.Error())
	for _, s := range []string{"can't find session", "can't find window", "can't find pane", "session not found", "window not found", "pane not found", "no such"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}
