package api_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

func TestSchemaMatchesGenerated(t *testing.T) {
	if api.APIRevision != rex.APIRevision || api.APIMinRevision != rex.APIMinRevision {
		t.Fatalf("api revisions %d..%d != rex revisions %d..%d",
			api.APIMinRevision, api.APIRevision, rex.APIMinRevision, rex.APIRevision)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(api.HelpJSON)); sum != api.SchemaSHA256 {
		t.Fatalf("rex-help.json sha256 = %s, want %s", sum, api.SchemaSHA256)
	}
	var c struct {
		API struct {
			Events map[string]json.RawMessage `json:"events"`
		} `json:"api"`
	}
	if err := json.Unmarshal(api.TerminalCreatorJSON, &c); err != nil {
		t.Fatal(err)
	}
	listed := slices.Sorted(maps.Keys(c.API.Events))
	if !slices.Equal(listed, api.BlockEventNames) {
		t.Fatalf("terminal_creator.json lists %v, BlockEventNames = %v", listed, api.BlockEventNames)
	}
}

func TestParseEvents(t *testing.T) {
	// Top-level session_created.
	createdRaw, _ := json.Marshal(api.SessionCreated{
		Session: api.SessionInfo{SessionID: "session:1", Label: "work"},
	})
	got, err := api.ParseEvent(rex.Event{Type: "session_created", Payload: createdRaw})
	if err != nil {
		t.Fatal(err)
	}
	sc, ok := got.(*api.SessionCreated)
	if !ok || sc.Session.SessionID != "session:1" || sc.Session.Label != "work" {
		t.Fatalf("ParseEvent(session_created) = %#v", got)
	}

	// Top-level session_event wrapping a terminal block_event (title_changed).
	titlePayload, _ := json.Marshal(api.TitleChanged{Title: "vim main.go"})
	blockRaw, _ := json.Marshal(rex.BlockEvent{
		BlockID:     "block:1",
		CreatorName: rex.TerminalCreator,
		Name:        "title_changed",
		Payload:     titlePayload,
	})
	sessRaw, _ := json.Marshal(rex.SessionEvent{
		SessionID: "session:1",
		Event:     rex.Event{Type: "block_event", Payload: blockRaw},
	})
	got, err = api.ParseEvent(rex.Event{Type: "session_event", Payload: sessRaw})
	if err != nil {
		t.Fatal(err)
	}
	dse, ok := got.(*api.DecodedSessionEvent)
	if !ok || dse.SessionID != "session:1" || dse.Type != "block_event" {
		t.Fatalf("ParseEvent(session_event) = %#v", got)
	}
	be, ok := dse.Payload.(api.BlockEvent)
	if !ok || be.BlockID != "block:1" || be.Name != "title_changed" {
		t.Fatalf("block_event = %#v", dse.Payload)
	}
	tc, ok := be.Payload.(api.TitleChanged)
	if !ok || tc.Title != "vim main.go" {
		t.Fatalf("title_changed payload = %#v", be.Payload)
	}

	// Bell (empty struct) and child_exited.
	bell, err := api.ParseBlockEvent("bell", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bell.(api.Bell); !ok {
		t.Fatalf("ParseBlockEvent(bell) = %T", bell)
	}

	ce, err := api.ParseBlockEvent("child_exited", json.RawMessage(`{"exit_code":130}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotCE, ok := ce.(api.ChildExited); !ok || gotCE.ExitCode != 130 {
		t.Fatalf("ParseBlockEvent(child_exited) = %#v", ce)
	}

	// Unknown block event and unknown top-level event are preserved cleanly.
	unkBlock, err := api.ParseBlockEvent("custom_event", json.RawMessage(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if ub, ok := unkBlock.(api.UnknownBlockEvent); !ok || ub.EventName != "custom_event" || string(ub.Raw) != `{"x":1}` {
		t.Fatalf("ParseBlockEvent(custom_event) = %#v", unkBlock)
	}

	unkTop, err := api.ParseEvent(rex.Event{Type: "future_event", Payload: json.RawMessage(`{"ok":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	if ut, ok := unkTop.(*api.UnknownEvent); !ok || ut.Type != "future_event" {
		t.Fatalf("ParseEvent(future_event) = %#v", unkTop)
	}

	// Session client_connected & unknown session events.
	cc, err := api.ParseSessionEvent("client_connected", json.RawMessage(`{"client_id":"client:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if gotCC, ok := cc.(api.ClientConnected); !ok || gotCC.ClientID != "client:1" {
		t.Fatalf("ParseSessionEvent(client_connected) = %#v", cc)
	}
	unkSess, err := api.ParseSessionEvent("future_session_event", json.RawMessage(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if us, ok := unkSess.(api.UnknownSessionEvent); !ok || us.EventType != "future_session_event" {
		t.Fatalf("ParseSessionEvent(future_session_event) = %#v", unkSess)
	}

	// event_dropped top-level event.
	ed, err := api.ParseEvent(rex.Event{Type: "event_dropped", Payload: json.RawMessage(`{"event_type":"session_view_changed","size":2000000,"session_id":"session:1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if gotED, ok := ed.(*api.EventDropped); !ok || gotED.EventType != "session_view_changed" || gotED.SessionID != "session:1" {
		t.Fatalf("ParseEvent(event_dropped) = %#v", ed)
	}
}

func TestIsErrorCode(t *testing.T) {
	re := rex.NewError(rex.CodeNotFound, "missing", 404)
	if !rex.IsErrorCode(re, rex.CodeNotFound) {
		t.Fatal("expected IsErrorCode to match direct *rex.Error")
	}
	wrapped := fmt.Errorf("lookup failed: %w", re)
	if !rex.IsErrorCode(wrapped, rex.CodeNotFound) {
		t.Fatal("expected IsErrorCode to match wrapped *rex.Error")
	}
	if rex.IsErrorCode(wrapped, rex.CodeConflict) {
		t.Fatal("expected IsErrorCode to reject mismatched code")
	}
	if rex.IsErrorCode(nil, rex.CodeNotFound) {
		t.Fatal("expected IsErrorCode(nil, ...) to be false")
	}
}
