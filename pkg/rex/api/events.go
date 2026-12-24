package api

import (
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex"
)

// The payloads of session events and top-level events Rex servers send.
// Rex's schema describes none of the session-level envelopes, so each mirrors
// what native Rex sends. The terminal block event payloads are generated from
// terminal_creator.json in events_gen.go.

// SessionEventPayload is a session event payload, named by its event type.
// Only this package's types implement it.
type SessionEventPayload interface {
	SessionEventType() string
	sessionEventMarker()
}

// BlockEventPayload is a terminal block event payload, named by its event.
// Only the generated types from terminal_creator.json implement it.
type BlockEventPayload interface {
	BlockEventName() string
	blockEventMarker()
}

// BlockEventOf builds the block_event session event for a terminal block event.
func BlockEventOf(block string, p BlockEventPayload) BlockEvent {
	return BlockEvent{BlockID: block, CreatorName: rex.TerminalCreator, Name: p.BlockEventName(), Payload: p}
}

// SessionViewChanged says the session has a new view, as session.view
// returns it with this revision.
type SessionViewChanged struct {
	Revision int64 `json:"revision"`
}

// BlockCreated is sent when a block joins the session. Rex 1.0.1 named only
// the block; Rex 1.1 also names its creator, flavor and label, and says
// which kinds of user interface it presents and what it accepts when items
// are dropped on it, as session.view does.
type BlockCreated struct {
	BlockID     string   `json:"block_id"`
	CreatorName string   `json:"creator_name,omitempty"`
	Flavor      string   `json:"flavor,omitempty"`
	Label       string   `json:"label,omitempty"`
	Ui          []string `json:"ui,omitempty"`
	Drop        []string `json:"drop,omitempty"`
}

// BlockClosed is sent when a block leaves the session. Rex 1.0.1 named only
// the block; Rex 1.1 also names its creator, flavor and label, and gives the
// reason it closed.
type BlockClosed struct {
	BlockID     string `json:"block_id"`
	CreatorName string `json:"creator_name,omitempty"`
	Flavor      string `json:"flavor,omitempty"`
	Label       string `json:"label,omitempty"`
	// Reason is one of the BlockClosed* reasons.
	Reason string `json:"reason,omitempty"`
}

// Why a block closed, as Rex 1.1.0-preview.2 says in block_closed.
const (
	BlockClosedExit    = "exit"    // its program ended
	BlockClosedRequest = "request" // a client closed it or its window, or its window left the session
	BlockClosedSession = "session" // its session ended
)

// BlockEvent carries a block's own event, such as title_changed, with its
// typed payload.
type BlockEvent struct {
	BlockID     string            `json:"block_id"`
	CreatorName string            `json:"creator_name"`
	Name        string            `json:"name"`
	Payload     BlockEventPayload `json:"payload"`
}

// BlockOwnerChanged is sent when a block's owner, whose size it follows,
// changes. Owner is omitted when the block has none, and previous when it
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

// ClientConnected is sent when a client attaches to a session.
type ClientConnected struct {
	ClientID    string     `json:"client_id"`
	Principal   *Principal `json:"principal,omitempty"`
	ConnectedAt string     `json:"connected_at,omitempty"`
}

// ClientDisconnected is sent when a client detaches from a session or disconnects.
type ClientDisconnected struct {
	ClientID  string     `json:"client_id"`
	Principal *Principal `json:"principal,omitempty"`
}

// UnknownSessionEvent is returned inside DecodedSessionEvent when a session
// event type is not modeled by this package.
type UnknownSessionEvent struct {
	EventType string
	Raw       json.RawMessage
}

func (SessionViewChanged) SessionEventType() string  { return "session_view_changed" }
func (BlockCreated) SessionEventType() string        { return "block_created" }
func (BlockClosed) SessionEventType() string         { return "block_closed" }
func (BlockEvent) SessionEventType() string          { return "block_event" }
func (BlockOwnerChanged) SessionEventType() string   { return "block_owner_changed" }
func (WindowCreated) SessionEventType() string       { return "window_created" }
func (WindowLabelChanged) SessionEventType() string  { return "window_label_changed" }
func (WindowClosed) SessionEventType() string        { return "window_closed" }
func (ActiveWindowChanged) SessionEventType() string { return "active_window_changed" }
func (SessionLabelChanged) SessionEventType() string { return "session_label_changed" }
func (ClientConnected) SessionEventType() string     { return "client_connected" }
func (ClientDisconnected) SessionEventType() string  { return "client_disconnected" }
func (u UnknownSessionEvent) SessionEventType() string {
	return u.EventType
}

func (SessionViewChanged) sessionEventMarker()  {}
func (BlockCreated) sessionEventMarker()        {}
func (BlockClosed) sessionEventMarker()         {}
func (BlockEvent) sessionEventMarker()          {}
func (BlockOwnerChanged) sessionEventMarker()   {}
func (WindowCreated) sessionEventMarker()       {}
func (WindowLabelChanged) sessionEventMarker()  {}
func (WindowClosed) sessionEventMarker()        {}
func (ActiveWindowChanged) sessionEventMarker() {}
func (SessionLabelChanged) sessionEventMarker() {}
func (ClientConnected) sessionEventMarker()     {}
func (ClientDisconnected) sessionEventMarker()  {}
func (UnknownSessionEvent) sessionEventMarker() {}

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

// EventDropped is sent in place of an event whose serialized payload exceeded
// the server's max_message_bytes limit, preserving sequence numbering.
type EventDropped struct {
	EventType       string `json:"event_type"`
	Size            int64  `json:"size"`
	MaxMessageBytes int64  `json:"max_message_bytes,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	BlockID         string `json:"block_id,omitempty"`
	CreatorName     string `json:"creator_name,omitempty"`
	BlockEventName  string `json:"block_event_name,omitempty"`
}

// DecodedSessionEvent is a parsed session_event envelope containing the
// session ID and the decoded session event payload.
type DecodedSessionEvent struct {
	SessionID string
	Type      string
	Payload   SessionEventPayload
}

// UnknownEvent is returned by ParseEvent when the server sends an event type
// not modeled by this package.
type UnknownEvent struct {
	Type    string
	Payload json.RawMessage
}

// UnknownBlockEvent is returned inside BlockEvent when a block event has a
// creator or event name outside terminal_creator.json.
type UnknownBlockEvent struct {
	EventName string
	Raw       json.RawMessage
}

func (u UnknownBlockEvent) BlockEventName() string { return u.EventName }
func (UnknownBlockEvent) blockEventMarker()        {}

// ParseEvent decodes a top-level Rex event into a typed struct:
// *SessionCreated, *SessionDestroyed, *SessionMoved, *DecodedSessionEvent,
// or *UnknownEvent for unrecognized top-level event types.
func ParseEvent(ev rex.Event) (any, error) {
	switch ev.Type {
	case "session_created":
		var p SessionCreated
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return nil, err
		}
		return &p, nil
	case "session_destroyed":
		var p SessionDestroyed
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return nil, err
		}
		return &p, nil
	case "session_moved":
		var p SessionMoved
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return nil, err
		}
		return &p, nil
	case "event_dropped":
		var p EventDropped
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return nil, err
		}
		return &p, nil
	case "session_event":
		var env rex.SessionEvent
		if err := json.Unmarshal(ev.Payload, &env); err != nil {
			return nil, err
		}
		inner, err := ParseSessionEvent(env.Event.Type, env.Event.Payload)
		if err != nil {
			return nil, err
		}
		return &DecodedSessionEvent{
			SessionID: env.SessionID,
			Type:      env.Event.Type,
			Payload:   inner,
		}, nil
	default:
		return &UnknownEvent{Type: ev.Type, Payload: ev.Payload}, nil
	}
}

// ParseSessionEvent decodes the inner event of a session_event message.
func ParseSessionEvent(typ string, raw json.RawMessage) (SessionEventPayload, error) {
	switch typ {
	case "session_view_changed":
		var p SessionViewChanged
		return p, json.Unmarshal(raw, &p)
	case "block_created":
		var p BlockCreated
		return p, json.Unmarshal(raw, &p)
	case "block_closed":
		var p BlockClosed
		return p, json.Unmarshal(raw, &p)
	case "block_owner_changed":
		var p BlockOwnerChanged
		return p, json.Unmarshal(raw, &p)
	case "window_created":
		var p WindowCreated
		return p, json.Unmarshal(raw, &p)
	case "window_label_changed":
		var p WindowLabelChanged
		return p, json.Unmarshal(raw, &p)
	case "window_closed":
		var p WindowClosed
		return p, json.Unmarshal(raw, &p)
	case "active_window_changed":
		var p ActiveWindowChanged
		return p, json.Unmarshal(raw, &p)
	case "session_label_changed":
		var p SessionLabelChanged
		return p, json.Unmarshal(raw, &p)
	case "client_connected":
		var p ClientConnected
		return p, json.Unmarshal(raw, &p)
	case "client_disconnected":
		var p ClientDisconnected
		return p, json.Unmarshal(raw, &p)
	case "block_event":
		var env rex.BlockEvent
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		var payload BlockEventPayload
		if env.CreatorName == "" || env.CreatorName == rex.TerminalCreator {
			var err error
			payload, err = ParseBlockEvent(env.Name, env.Payload)
			if err != nil {
				return nil, err
			}
		} else {
			payload = UnknownBlockEvent{EventName: env.Name, Raw: env.Payload}
		}
		return BlockEvent{
			BlockID:     env.BlockID,
			CreatorName: env.CreatorName,
			Name:        env.Name,
			Payload:     payload,
		}, nil
	default:
		return UnknownSessionEvent{EventType: typ, Raw: raw}, nil
	}
}
