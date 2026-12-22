package server

import "github.com/elonnzhang/herdrex/pkg/rex/api"

// EventSender sends session events: a Server to every client attached to the
// session, or a Client to itself.
type EventSender interface {
	SessionEvent(sid, typ string, payload any)
}

// SendSessionEvent sends ev to the clients of session sid.
func SendSessionEvent(to EventSender, sid string, ev api.SessionEventPayload) {
	to.SessionEvent(sid, ev.SessionEventType(), ev)
}

// SendBlockEvent sends the terminal block event p of block to the clients
// of session sid.
func SendBlockEvent(to EventSender, sid, block string, p api.BlockEventPayload) {
	SendSessionEvent(to, sid, api.BlockEventOf(block, p))
}

// EmitSessionCreated tells clients attached to every session of session
// sid, labeled label.
func EmitSessionCreated(s *Server, sid, label string) {
	s.Emit("session_created", sid, api.SessionCreated{Session: api.SessionInfo{SessionID: sid, Label: label}})
}

// EmitSessionDestroyed tells the clients of session sid that it ended.
func EmitSessionDestroyed(s *Server, sid string) {
	s.Emit("session_destroyed", sid, api.SessionDestroyed{SessionID: sid})
}

// EmitSessionMoved tells clients attached to every session that session sid
// moved to just before session before, or to the end when before is empty.
func EmitSessionMoved(s *Server, sid, before string) {
	s.Emit("session_moved", sid, api.SessionMoved{SessionID: sid, BeforeSessionID: before})
}
