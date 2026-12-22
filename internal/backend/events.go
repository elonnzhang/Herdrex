package backend

import (
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Event payload types and helpers re-exported from pkg/rex/api and pkg/rex/server.
type (
	SessionEventPayload = api.SessionEventPayload
	BlockEventPayload   = api.BlockEventPayload
	EventSender         = server.EventSender

	SessionViewChanged  = api.SessionViewChanged
	BlockCreated        = api.BlockCreated
	BlockClosed         = api.BlockClosed
	BlockEvent          = api.BlockEvent
	BlockOwnerChanged   = api.BlockOwnerChanged
	WindowCreated       = api.WindowCreated
	WindowLabelChanged  = api.WindowLabelChanged
	WindowClosed        = api.WindowClosed
	ActiveWindowChanged = api.ActiveWindowChanged
	SessionLabelChanged = api.SessionLabelChanged
	SessionCreated      = api.SessionCreated
	SessionDestroyed    = api.SessionDestroyed
	SessionMoved        = api.SessionMoved
)

// BlockEventNames lists the names of the terminal block events.
var BlockEventNames = api.BlockEventNames

// SendSessionEvent sends ev to the clients of session sid.
func SendSessionEvent(to EventSender, sid string, ev SessionEventPayload) {
	server.SendSessionEvent(to, sid, ev)
}

// SendBlockEvent sends the terminal block event p of block to the clients
// of session sid.
func SendBlockEvent(to EventSender, sid, block string, p BlockEventPayload) {
	server.SendBlockEvent(to, sid, block, p)
}

// BlockEventOf is the block_event session event for p, a terminal block
// event of block.
func BlockEventOf(block string, p BlockEventPayload) BlockEvent {
	return api.BlockEventOf(block, p)
}

// EmitSessionCreated tells clients attached to every session of session
// sid, labeled label.
func EmitSessionCreated(s *server.Server, sid, label string) {
	server.EmitSessionCreated(s, sid, label)
}

// EmitSessionDestroyed tells the clients of session sid that it ended.
func EmitSessionDestroyed(s *server.Server, sid string) {
	server.EmitSessionDestroyed(s, sid)
}

// EmitSessionMoved tells clients attached to every session that session sid
// moved to just before session before, or to the end when before is empty.
func EmitSessionMoved(s *server.Server, sid, before string) {
	server.EmitSessionMoved(s, sid, before)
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
