package hc

import (
	"context"
	"log"
	"strings"
	"time"

	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termstream"
)

const defaultAttachHistory = 1000

// dataSource serves rex.data.terminal.v1 streams for hc terminals.
func (b *Backend) DataSource(ctx context.Context, c *server.Client, r server.DataRequest) (func(context.Context, *server.DataStream), error) {
	if r.DataRefID != "terminal" {
		return nil, rex.NewError("not_found", "block has no data source "+r.DataRefID, 404)
	}
	addr, _, err := b.checkBlockInSession(ctx, r.SessionID, r.BlockID)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, st *server.DataStream) {
		if st.Send(ctx, termstream.BlankSnapshot) != nil {
			return
		}
		b.streamTerminal(ctx, r.BlockID, addr, st)
	}, nil
}

func (b *Backend) streamTerminal(ctx context.Context, block, addr string, st *server.DataStream) {
	// Ensure the controlling hub is attached first so PTY size reflects the
	// Rex owner before the observer captures its first paint.
	h, noticeCh, err := b.ensureHub(ctx, addr, block, true)
	if err != nil {
		log.Printf("hc attach hub %s: %v", addr, err)
		b.closeStreamForErr(st, err)
		return
	}
	defer h.removeRef(noticeCh)

	sz := h.currentSize()
	cols, rows := sz.Cols, sz.Rows
	if cols == 0 {
		cols = defaultCols
	}
	if rows == 0 {
		rows = defaultRows
	}
	obs, err := b.HC.Attach(ctx, hcctl.AttachParams{
		Terminal:            addr,
		Cols:                cols,
		Rows:                rows,
		Observe:             true,
		ResizeNotifications: true,
		History:             defaultAttachHistory,
		Display:             b.displayFor(block, sz),
	})
	if err != nil {
		log.Printf("hc observe %s: %v", addr, err)
		b.closeStreamForErr(st, err)
		return
	}
	defer obs.Close()

	type obsItem struct {
		ev  hcctl.StreamEvent
		err error
	}
	obsCh := make(chan obsItem, 64)
	go func() {
		defer close(obsCh)
		for {
			ev, err := obs.Next(ctx)
			select {
			case obsCh <- obsItem{ev: ev, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil || ev.Kind == hcctl.KindClose {
				return
			}
		}
	}()

	var curW, curH uint16
	initialized := false
	sendInit := func(cols, rows uint16) error {
		cur := h.currentSize()
		if cols == 0 {
			cols = cur.Cols
		}
		if rows == 0 {
			rows = cur.Rows
		}
		if cols != curW || rows != curH {
			curW, curH = cols, rows
			if err := st.Send(ctx, termstream.Resize(st.Nonce, int(cols), int(rows), int(cur.CellWidthPx), int(cur.CellHeightPx), b.Owner(block))); err != nil {
				return err
			}
		}
		if !initialized {
			initialized = true
			if t := b.theme(block); t != nil {
				if err := st.Send(ctx, termstream.Theme(st.Nonce, t)); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return
		case n := <-noticeCh:
			if n.theme != nil && initialized {
				if st.Send(ctx, termstream.Theme(st.Nonce, n.theme)) != nil {
					return
				}
			}
			if len(n.raw) > 0 {
				if !initialized {
					if sendInit(0, 0) != nil {
						return
					}
				}
				if st.Send(ctx, n.raw) != nil {
					return
				}
			}
		case item, ok := <-obsCh:
			if !ok {
				return
			}
			if item.err != nil {
				if ctx.Err() != nil {
					return
				}
				b.finishStream(ctx, addr, st, item.err.Error())
				return
			}
			ev := item.ev
			switch ev.Kind {
			case hcctl.KindResize:
				if sendInit(ev.Cols, ev.Rows) != nil {
					return
				}
			case hcctl.KindData:
				if !initialized {
					if sendInit(0, 0) != nil {
						return
					}
				}
				if len(ev.Data) > 0 && st.Send(ctx, ev.Data) != nil {
					return
				}
			case hcctl.KindClose:
				b.finishStream(ctx, addr, st, ev.Reason)
				return
			}
		}
	}
}

func (b *Backend) finishStream(_ context.Context, addr string, st *server.DataStream, reason string) {
	qctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t, err := b.HC.Get(qctx, addr)
	if err != nil {
		if hcctl.IsNotFound(err) {
			_ = st.Send(qctx, termstream.ChildExited(st.Nonce, 0))
			st.Close(rex.CloseBlockClosed, "block closed")
			return
		}
		st.Close(rex.CloseReconnectRequired, "data reconnect required")
		return
	}
	if t.State == "finished" || t.ExitCode != nil || t.Signal != "" {
		code := -1
		if t.ExitCode != nil {
			code = *t.ExitCode
		}
		_ = st.Send(qctx, termstream.ChildExited(st.Nonce, code))
		st.Close(rex.CloseBlockClosed, "block closed")
		return
	}
	if strings.Contains(strings.ToLower(reason), "exit") {
		_ = st.Send(qctx, termstream.ChildExited(st.Nonce, 0))
		st.Close(rex.CloseBlockClosed, "block closed")
		return
	}
	st.Close(rex.CloseReconnectRequired, "data reconnect required")
}

func (b *Backend) closeStreamForErr(st *server.DataStream, err error) {
	if hcctl.IsNotFound(err) || strings.Contains(strings.ToLower(err.Error()), "not found") {
		st.Close(rex.CloseBlockClosed, "block closed")
		return
	}
	st.Close(rex.CloseProviderFailed, "data provider failed")
}
