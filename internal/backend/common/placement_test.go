package common

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/client"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// twoLayers is a backend whose session s1 has window w1 with block b1 in
// its tiled layer l1 and block b2 floating in layer l2, and whose block
// calls name neither layer nor user interface, as the backends' own do.
type twoLayers struct {
	Common
}

func (*twoLayers) SessionView(context.Context, *server.Client, *api.SessionViewParams) (*api.SessionViewResult, error) {
	str := func(s string) *string { return &s }
	return &api.View{SessionID: str("s1"), ActiveWindowID: str("w1"), Windows: []api.WindowInfo{{
		WindowID: str("w1"),
		Layers: []api.LayerInfo{
			{LayerID: str("l1"), Kind: "tiled", Blocks: []api.BlockInfo{{BlockID: str("b1")}}},
			{LayerID: str("l2"), Kind: "floating", Blocks: []api.BlockInfo{{BlockID: str("b2")}}},
		},
	}}}, nil
}

func placed(id string) api.SessionDescribeBlockResultBlockInfo {
	return api.SessionDescribeBlockResultBlockInfo{BlockID: &id, Placement: "placed", WindowID: api.Ptr("w1")}
}

func (*twoLayers) SessionListBlocks(context.Context, *server.Client, *api.SessionListBlocksParams) (*api.SessionListBlocksResult, error) {
	return &api.SessionListBlocksResult{Blocks: []api.SessionDescribeBlockResultBlockInfo{placed("b1"), placed("b2"), placed("b3")}}, nil
}

func (*twoLayers) SessionDescribeBlock(_ context.Context, _ *server.Client, p *api.SessionDescribeBlockParams) (*api.SessionDescribeBlockResult, error) {
	return &api.SessionDescribeBlockResult{Block: placed(api.Val(p.BlockID))}, nil
}

// session.list_blocks and session.describe_block name each block's layer,
// as session.view has it, and say that it presents a terminal, as Rex
// 1.1.0-preview.2 answered with "layer_id" and "ui":["terminal"]. A block
// the view does not show keeps no layer.
func TestBlockCallsNameLayerAndUI(t *testing.T) {
	srv := server.New()
	if err := Register(srv, &twoLayers{}); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	conn, err := client.Dial(t.Context(), hs.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	var list api.SessionListBlocksResult
	call(t, conn, "session.list_blocks", map[string]any{"session_id": "s1"}, &list)
	want := map[string]string{"b1": "l1", "b2": "l2", "b3": ""}
	if len(list.Blocks) != 3 {
		t.Fatalf("list_blocks = %+v", list.Blocks)
	}
	for _, b := range list.Blocks {
		id := api.Val(b.BlockID)
		if got := api.Val(b.LayerID); got != want[id] {
			t.Errorf("list_blocks %s layer_id = %q, want %q", id, got, want[id])
		}
		if !slices.Equal(b.Ui, []string{"terminal"}) {
			t.Errorf("list_blocks %s ui = %q, want [terminal]", id, b.Ui)
		}
	}

	var d api.SessionDescribeBlockResult
	call(t, conn, "session.describe_block", map[string]any{"session_id": "s1", "block_id": "b2"}, &d)
	if api.Val(d.Block.LayerID) != "l2" || !slices.Equal(d.Block.Ui, []string{"terminal"}) {
		t.Errorf("describe_block b2 = layer %q ui %q, want l2 [terminal]", api.Val(d.Block.LayerID), d.Block.Ui)
	}
}
