package backend

import (
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// The payloads of the session events and top-level session events backends
// send. Rex's schema describes none of them, so each mirrors what native Rex
// sends, field for field, as far as the bridges know it. The block event
// payloads are generated from terminal_creator.json, in events_gen.go.

// SessionEventPayload is a session event payload, named by its event type.
// Only this package's types are session events.
type SessionEventPayload interface{ sessionEventType() string }

// BlockEventPayload is a terminal block event payload, named by its event.
// Only the types events_gen.go makes from terminal_creator.json are block
// events, so a backend cannot send one the creator does not list.
type BlockEventPayload interface{ blockEventName() string }

// EventSender sends session events: a server to the clients that get the
// session's events, or a client to itself.
type EventSender interface {
	SessionEvent(sid, typ string, payload any)
}

// SendSessionEvent sends ev to the clients of session sid.
func SendSessionEvent(to EventSender, sid string, ev SessionEventPayload) {
	to.SessionEvent(sid, ev.sessionEventType(), ev)
}

// SendBlockEvent sends the terminal block event p of block to the clients
// of session sid.
func SendBlockEvent(to EventSender, sid, block string, p BlockEventPayload) {
	SendSessionEvent(to, sid, BlockEventOf(block, p))
}

// BlockEventOf is the block_event session event for p, a terminal block
// event of block.
func BlockEventOf(block string, p BlockEventPayload) BlockEvent {
	return BlockEvent{BlockID: block, CreatorName: rex.TerminalCreator, Name: p.blockEventName(), Payload: p}
}

// EmitSessionCreated tells clients attached to every session of session
// sid, labeled label.
func EmitSessionCreated(s *server.Server, sid, label string) {
	s.Emit("session_created", sid, SessionCreated{Session: SessionInfo{SessionID: sid, Label: label}})
}

// EmitSessionDestroyed tells the clients of session sid that it ended.
func EmitSessionDestroyed(s *server.Server, sid string) {
	s.Emit("session_destroyed", sid, SessionDestroyed{SessionID: sid})
}

// EmitSessionMoved tells clients attached to every session that session sid
// moved to just before session before, or to the end when before is empty.
func EmitSessionMoved(s *server.Server, sid, before string) {
	s.Emit("session_moved", sid, SessionMoved{SessionID: sid, BeforeSessionID: before})
}

// SessionViewChanged says the session has a new view, as session.view
// returns it with this revision.
type SessionViewChanged struct {
	Revision int64 `json:"revision"`
}

// BlockCreated is sent when a block joins the session. Native Rex names the
// block's creator, flavor and label; the hc and tmux bridges send only the
// block ID.
type BlockCreated struct {
	BlockID     string `json:"block_id"`
	CreatorName string `json:"creator_name,omitempty"`
	Flavor      string `json:"flavor,omitempty"`
	Label       string `json:"label,omitempty"`
}

// BlockClosed is sent when a block leaves the session. Native Rex names the
// block's creator and flavor and why it closed (exit, request or session);
// the hc and tmux bridges send only the block ID.
type BlockClosed struct {
	BlockID     string `json:"block_id"`
	CreatorName string `json:"creator_name,omitempty"`
	Flavor      string `json:"flavor,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// BlockEvent carries a block's own event, such as title_changed, with its
// payload.
type BlockEvent struct {
	BlockID     string            `json:"block_id"`
	CreatorName string            `json:"creator_name"`
	Name        string            `json:"name"`
	Payload     BlockEventPayload `json:"payload"`
}

// BlockOwnerChanged is sent when a block's owner, whose size it follows,
// changes. Owner is left out when the block has none, and previous when it
// had none.
type BlockOwnerChanged struct {
	BlockID  string `json:"block_id"`
	Owner    string `json:"owner,omitempty"`
	Previous string `json:"previous,omitempty"`
	Reason   string `json:"reason"`
}

// WindowCreated is sent when a window opens, with its label, which may be
// empty.
type WindowCreated struct {
	WindowID string `json:"window_id"`
	Label    string `json:"label"`
}

// WindowLabelChanged is sent when a window's label changes.
type WindowLabelChanged struct {
	WindowID string `json:"window_id"`
	Label    string `json:"label"`
}

// WindowClosed is sent when a window closes.
type WindowClosed struct {
	WindowID string `json:"window_id"`
}

// ActiveWindowChanged is sent when the session shows another window, or
// with no window ID when its last window left.
type ActiveWindowChanged struct {
	WindowID string `json:"window_id,omitempty"`
}

// SessionLabelChanged is sent when the session's label changes.
type SessionLabelChanged struct {
	Label string `json:"label"`
}

func (SessionViewChanged) sessionEventType() string  { return "session_view_changed" }
func (BlockCreated) sessionEventType() string        { return "block_created" }
func (BlockClosed) sessionEventType() string         { return "block_closed" }
func (BlockEvent) sessionEventType() string          { return "block_event" }
func (BlockOwnerChanged) sessionEventType() string   { return "block_owner_changed" }
func (WindowCreated) sessionEventType() string       { return "window_created" }
func (WindowLabelChanged) sessionEventType() string  { return "window_label_changed" }
func (WindowClosed) sessionEventType() string        { return "window_closed" }
func (ActiveWindowChanged) sessionEventType() string { return "active_window_changed" }
func (SessionLabelChanged) sessionEventType() string { return "session_label_changed" }

// SessionCreated is the top-level event for a new session, sent to clients
// attached to every session.
type SessionCreated struct {
	Session SessionInfo `json:"session"`
}

// SessionDestroyed is the top-level event for a session that ended, sent to
// clients attached to it or to every session.
type SessionDestroyed struct {
	SessionID string `json:"session_id"`
}

// SessionMoved is the top-level event for a session that moved in the
// session order, to just before another or, with no before_session_id, to
// the end.
type SessionMoved struct {
	SessionID       string `json:"session_id"`
	BeforeSessionID string `json:"before_session_id,omitempty"`
}

// SizeChangedOf is the size_changed payload for size s. As in Rex, a size a
// client asked for has an empty owner object, even for a block nobody owns,
// and any other size a null one.
func SizeChangedOf(s Size, asked bool) SizeChanged {
	p := SizeChanged{Columns: int64(s.Cols), Rows: int64(s.Rows), CellWidthPx: int64(s.CellWidthPx), CellHeightPx: int64(s.CellHeightPx)}
	if asked {
		p.Owner = json.RawMessage("{}")
	}
	return p
}

// StatusAttention is what a desktop notification says of an agent whose
// program status became s, or "" when s is not worth a notification.
func StatusAttention(s string) string {
	switch s {
	case "blocked":
		return "needs attention"
	case "done":
		return "finished"
	}
	return ""
}
