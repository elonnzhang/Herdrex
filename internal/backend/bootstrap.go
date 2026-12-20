package backend

import (
	"context"

	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

// BootstrapTickets issues, for session.bootstrap, the data tickets that reqs
// ask for: one for each block that the active window of an attached session
// shows and whose creator a request names, once each.
func BootstrapTickets(ctx context.Context, srv *server.Server, c *server.Client, attached []AttachedSession, reqs []DataTicket) []SessionBootstrapResultDataTicket {
	var tickets []SessionBootstrapResultDataTicket
	seen := map[server.DataRequest]bool{}
	for _, sess := range attached {
		view := sess.View
		for _, win := range view.Windows {
			if view.ActiveWindowID == nil || win.WindowID == nil || *win.WindowID != *view.ActiveWindowID {
				continue
			}
			floatZoomed := win.ZoomedBlockID != nil && (win.TiledZoomedBlockID == nil || *win.ZoomedBlockID != *win.TiledZoomedBlockID)
			for _, layer := range win.Layers {
				if Val(layer.State) == "minimized" {
					continue
				}
				for _, blk := range layer.Blocks {
					bid := Val(blk.BlockID)
					if floatZoomed && bid != *win.ZoomedBlockID {
						continue
					}
					if !floatZoomed && layer.Kind == "tiled" && win.TiledZoomedBlockID != nil && bid != *win.TiledZoomedBlockID {
						continue
					}
					for _, req := range reqs {
						if Val(blk.CreatorName) != req.CreatorName {
							continue
						}
						dr := server.DataRequest{
							SessionID: Val(view.SessionID), BlockID: bid,
							DataRefID: req.DataRefID, Subprotocol: Val(req.Subprotocol),
						}
						if seen[dr] {
							continue
						}
						seen[dr] = true
						if tk, err := srv.IssueDataTicket(ctx, c, dr); err == nil {
							tickets = append(tickets, SessionBootstrapResultDataTicket{
								SessionID: dr.SessionID, BlockID: dr.BlockID, DataRefID: dr.DataRefID,
								Subprotocol: req.Subprotocol, Ticket: tk.Ticket, ExpiresInMs: int64(tk.ExpiresInMS),
							})
						}
					}
				}
			}
		}
	}
	return tickets
}
