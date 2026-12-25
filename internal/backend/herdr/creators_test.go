package herdr

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/api"
)

// block_creator.list names every block event and method the backend serves,
// and no other. Block events are the generated payload types of
// internal/backend, which keeps them to terminal_creator.json.
func TestCreatorEvents(t *testing.T) {
	_, conn := newRecordHerdr(t, nil).connect(t)
	var r struct {
		Creators []struct {
			API struct {
				Events  map[string]any `json:"events"`
				Methods map[string]any `json:"methods"`
			} `json:"api"`
		} `json:"creators"`
	}
	if err := conn.Call(t.Context(), "block_creator.list", nil, &r); err != nil {
		t.Fatal(err)
	}
	// The terminal, then the viewer; this test is about the terminal's.
	if len(r.Creators) != 2 {
		t.Fatalf("%d creators, want the terminal and the viewer", len(r.Creators))
	}
	listed := slices.Sorted(maps.Keys(r.Creators[0].API.Events))
	if !slices.Equal(listed, api.BlockEventNames) {
		t.Errorf("block_creator.list events %v, payload types %v", listed, api.BlockEventNames)
	}
	listedMethods := slices.Sorted(maps.Keys(r.Creators[0].API.Methods))
	var wantMethods []string
	for _, m := range api.Methods {
		if m.BlockMethod && m.Creator == rex.TerminalCreator {
			wantMethods = append(wantMethods, strings.TrimPrefix(m.Rex, rex.TerminalCreator+"."))
		}
	}
	slices.Sort(wantMethods)
	if !slices.Equal(listedMethods, wantMethods) {
		t.Errorf("block_creator.list methods %v, block methods %v", listedMethods, wantMethods)
	}
}

// session.describe_block answers with the terminal creator's API.
func TestDescribeBlockHasTheCreatorAPI(t *testing.T) {
	f := newFakeHerdr(t)
	f.edit(func(s *fakeState) {
		s.addWorkspace("w1", "main")
		s.addTab("w1", "w1:t1", "w1:p1")
	})
	b := registered(f.api)
	if err := b.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := rexTestClient(t, b)
	var r struct {
		Block struct {
			BlockID string `json:"block_id"`
		} `json:"block"`
		API struct {
			Methods map[string]any `json:"methods"`
		} `json:"api"`
	}
	bid := b.IDs.Rex("block", "w1:p1")
	if err := c.Call(t.Context(), "session.describe_block", map[string]any{"session_id": b.IDs.Rex("session", "w1"), "block_id": bid}, &r); err != nil {
		t.Fatal(err)
	}
	if r.Block.BlockID != bid || len(r.API.Methods) == 0 {
		t.Fatalf("describe_block = %+v", r)
	}
}
