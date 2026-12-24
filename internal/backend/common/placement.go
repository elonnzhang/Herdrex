package common

import (
	"context"
	"encoding/json"

	"github.com/elonnzhang/herdrex/pkg/rex/api"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// terminalUI is what every Herdrex block presents: a terminal.
var terminalUI = []string{"terminal"}

// trackPlacement wraps session.list_blocks and session.describe_block so
// that each block names the layer session.view shows it in, and says that
// it presents a terminal, as Rex 1.1 does. A block the view does not show,
// or a view that fails, leaves the layer out.
func trackPlacement(b server.Backend, h server.Handler) server.Handler {
	cm := commonOf(b)
	if cm == nil {
		return h
	}
	return func(ctx context.Context, c *server.Client, raw json.RawMessage) (any, error) {
		res, err := h(ctx, c, raw)
		if err != nil {
			return res, err
		}
		var blocks []*api.SessionDescribeBlockResultBlockInfo
		switch r := res.(type) {
		case *api.SessionListBlocksResult:
			for i := range r.Blocks {
				blocks = append(blocks, &r.Blocks[i])
			}
		case *api.SessionDescribeBlockResult:
			blocks = append(blocks, &r.Block)
		}
		if len(blocks) == 0 {
			return res, err
		}
		var p struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(raw, &p)
		layers := cm.layersOf(ctx, c, p.SessionID)
		for _, blk := range blocks {
			blk.Ui = terminalUI
			if l, ok := layers[api.Val(blk.BlockID)]; ok && blk.LayerID == nil {
				blk.LayerID = &l
			}
		}
		return res, err
	}
}

// layersOf maps each block of session sid's view to its layer.
func (c *Common) layersOf(ctx context.Context, cl *server.Client, sid string) map[string]string {
	v, err := c.Self.SessionView(ctx, cl, &api.SessionViewParams{SessionID: sid})
	if err != nil || v == nil {
		return nil
	}
	out := map[string]string{}
	for _, w := range v.Windows {
		for _, l := range w.Layers {
			for _, b := range l.Blocks {
				if l.LayerID != nil {
					out[api.Val(b.BlockID)] = *l.LayerID
				}
			}
		}
	}
	return out
}
