package herdr

import (
	"context"

	"github.com/elonnzhang/herdrex/internal/backend"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// The Rex calls served by the handlers carried over from the bridge, which
// read their payload as a P.

func (b *Backend) BlockClose(ctx context.Context, c *rexsvr.Client, p *backend.BlockCloseParams) (*backend.BlockCloseResult, error) {
	return serve[backend.BlockCloseResult](ctx, b, c, hBlockClose, p)
}

func (b *Backend) ClientKey(ctx context.Context, c *rexsvr.Client, p *backend.ClientKeyParams) (*backend.ClientKeyResult, error) {
	return serve[backend.ClientKeyResult](ctx, b, c, hClientKey, p)
}

func (b *Backend) ServerStop(ctx context.Context, c *rexsvr.Client, p *backend.ServerStopParams) error {
	return run(ctx, b, c, hServerStop, p)
}

func (b *Backend) SessionAttach(ctx context.Context, c *rexsvr.Client, p *backend.SessionAttachParams) (*backend.SessionAttachResult, error) {
	return serve[backend.SessionAttachResult](ctx, b, c, hAttach, p)
}

func (b *Backend) SessionAttachAll(ctx context.Context, c *rexsvr.Client, p *backend.SessionAttachAllParams) (*backend.SessionAttachAllResult, error) {
	return serve[backend.SessionAttachAllResult](ctx, b, c, hAttachAll, p)
}

func (b *Backend) SessionBootstrap(ctx context.Context, c *rexsvr.Client, p *backend.SessionBootstrapParams) (*backend.SessionBootstrapResult, error) {
	args := params(p)
	if p.AttachSessionIDs != nil && len(p.AttachSessionIDs) == 0 {
		args["attach_session_ids"] = []any{} // attach none, unlike a missing list
	}
	return typed[backend.SessionBootstrapResult](hBootstrap(ctx, b, c, args))
}

func (b *Backend) SessionCloseLayer(ctx context.Context, c *rexsvr.Client, p *backend.SessionCloseLayerParams) (*backend.SessionCloseLayerResult, error) {
	return serve[backend.SessionCloseLayerResult](ctx, b, c, hCloseLayer, p)
}

func (b *Backend) SessionCloseWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionCloseWindowParams) (*backend.SessionCloseWindowResult, error) {
	return serve[backend.SessionCloseWindowResult](ctx, b, c, tabOp("tab.close", false), p)
}

func (b *Backend) SessionCreate(ctx context.Context, c *rexsvr.Client, p *backend.SessionCreateParams) (*backend.SessionCreateResult, error) {
	return serve[backend.SessionCreateResult](ctx, b, c, hCreate, p)
}

func (b *Backend) SessionDescribeBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionDescribeBlockParams) (*backend.SessionDescribeBlockResult, error) {
	r, err := serve[backend.SessionDescribeBlockResult](ctx, b, c, hDescribeBlock, p)
	if err != nil {
		return nil, err
	}
	api := backend.TerminalCreator(b.IDs.HostID).API
	r.API = &api
	return r, nil
}

func (b *Backend) SessionDestroy(ctx context.Context, c *rexsvr.Client, p *backend.SessionDestroyParams) error {
	return run(ctx, b, c, hDestroy, p)
}

func (b *Backend) SessionDetachBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionDetachBlockParams) (*backend.SessionDetachBlockResult, error) {
	return serve[backend.SessionDetachBlockResult](ctx, b, c, hDetachBlock, p)
}

func (b *Backend) SessionFloatBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionFloatBlockParams) (*backend.SessionFloatBlockResult, error) {
	return serve[backend.SessionFloatBlockResult](ctx, b, c, hFloatBlock, p)
}

func (b *Backend) SessionFocusBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusBlockParams) (*backend.SessionFocusBlockResult, error) {
	return serve[backend.SessionFocusBlockResult](ctx, b, c, hFocusBlock, p)
}

func (b *Backend) SessionFocusDirection(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusDirectionParams) (*backend.SessionFocusDirectionResult, error) {
	return serve[backend.SessionFocusDirectionResult](ctx, b, c, hFocusDirection, p)
}

func (b *Backend) SessionFocusNextPane(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusNextPaneParams) (*backend.SessionFocusNextPaneResult, error) {
	return serve[backend.SessionFocusNextPaneResult](ctx, b, c, focusPane(1), p)
}

func (b *Backend) SessionFocusNextWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusNextWindowParams) (*backend.SessionFocusNextWindowResult, error) {
	return serve[backend.SessionFocusNextWindowResult](ctx, b, c, focusWindow(1), p)
}

func (b *Backend) SessionFocusPreviousPane(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusPreviousPaneParams) (*backend.SessionFocusPreviousPaneResult, error) {
	return serve[backend.SessionFocusPreviousPaneResult](ctx, b, c, focusPane(-1), p)
}

func (b *Backend) SessionFocusPreviousWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusPreviousWindowParams) (*backend.SessionFocusPreviousWindowResult, error) {
	return serve[backend.SessionFocusPreviousWindowResult](ctx, b, c, focusWindow(-1), p)
}

func (b *Backend) SessionFocusWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionFocusWindowParams) (*backend.SessionFocusWindowResult, error) {
	return serve[backend.SessionFocusWindowResult](ctx, b, c, tabOp("tab.focus", false), p)
}

func (b *Backend) SessionList(ctx context.Context, c *rexsvr.Client) (*backend.SessionListResult, error) {
	return serve[backend.SessionListResult](ctx, b, c, hList, nil)
}

func (b *Backend) SessionListBlocks(ctx context.Context, c *rexsvr.Client, p *backend.SessionListBlocksParams) (*backend.SessionListBlocksResult, error) {
	return serve[backend.SessionListBlocksResult](ctx, b, c, hListBlocks, p)
}

func (b *Backend) SessionListClients(ctx context.Context, c *rexsvr.Client, p *backend.SessionListClientsParams) (*backend.SessionListClientsResult, error) {
	return serve[backend.SessionListClientsResult](ctx, b, c, hListClients, p)
}

func (b *Backend) SessionLowerLayer(ctx context.Context, c *rexsvr.Client, p *backend.SessionLowerLayerParams) (*backend.SessionLowerLayerResult, error) {
	return serve[backend.SessionLowerLayerResult](ctx, b, c, restack(false), p)
}

func (b *Backend) SessionMove(ctx context.Context, c *rexsvr.Client, p *backend.SessionMoveParams) error {
	return run(ctx, b, c, hMove, p)
}

func (b *Backend) SessionMoveBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionMoveBlockParams) (*backend.SessionMoveBlockResult, error) {
	return serve[backend.SessionMoveBlockResult](ctx, b, c, hMoveBlock, p)
}

func (b *Backend) SessionMoveWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionMoveWindowParams) (*backend.SessionMoveWindowResult, error) {
	return serve[backend.SessionMoveWindowResult](ctx, b, c, hMoveWindow, p)
}

func (b *Backend) SessionNewBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionNewBlockParams) (*backend.SessionNewBlockResult, error) {
	return serve[backend.SessionNewBlockResult](ctx, b, c, hNewBlock, p)
}

func (b *Backend) SessionNewLayer(ctx context.Context, c *rexsvr.Client, p *backend.SessionNewLayerParams) (*backend.SessionNewLayerResult, error) {
	return serve[backend.SessionNewLayerResult](ctx, b, c, hNewLayer, p)
}

func (b *Backend) SessionNewSplit(ctx context.Context, c *rexsvr.Client, p *backend.SessionNewSplitParams) (*backend.SessionNewSplitResult, error) {
	return serve[backend.SessionNewSplitResult](ctx, b, c, hNewSplit, p)
}

func (b *Backend) SessionNewWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionNewWindowParams) (*backend.SessionNewWindowResult, error) {
	return serve[backend.SessionNewWindowResult](ctx, b, c, hNewWindow, p)
}

func (b *Backend) SessionRaiseLayer(ctx context.Context, c *rexsvr.Client, p *backend.SessionRaiseLayerParams) (*backend.SessionRaiseLayerResult, error) {
	return serve[backend.SessionRaiseLayerResult](ctx, b, c, restack(true), p)
}

func (b *Backend) SessionResizeLayer(ctx context.Context, c *rexsvr.Client, p *backend.SessionResizeLayerParams) (*backend.SessionResizeLayerResult, error) {
	return serve[backend.SessionResizeLayerResult](ctx, b, c, hResizeLayer, p)
}

func (b *Backend) SessionResizePane(ctx context.Context, c *rexsvr.Client, p *backend.SessionResizePaneParams) (*backend.SessionResizePaneResult, error) {
	return serve[backend.SessionResizePaneResult](ctx, b, c, hResizePane, p)
}

func (b *Backend) SessionSetBlockLabel(ctx context.Context, c *rexsvr.Client, p *backend.SessionSetBlockLabelParams) (*backend.SessionSetBlockLabelResult, error) {
	return serve[backend.SessionSetBlockLabelResult](ctx, b, c, hSetBlockLabel, p)
}

func (b *Backend) SessionSetLabel(ctx context.Context, c *rexsvr.Client, p *backend.SessionSetLabelParams) (*backend.SessionSetLabelResult, error) {
	return serve[backend.SessionSetLabelResult](ctx, b, c, hSetLabel, p)
}

func (b *Backend) SessionSetLayerState(ctx context.Context, c *rexsvr.Client, p *backend.SessionSetLayerStateParams) (*backend.SessionSetLayerStateResult, error) {
	return serve[backend.SessionSetLayerStateResult](ctx, b, c, hSetLayerState, p)
}

func (b *Backend) SessionSetWindowLabel(ctx context.Context, c *rexsvr.Client, p *backend.SessionSetWindowLabelParams) (*backend.SessionSetWindowLabelResult, error) {
	return serve[backend.SessionSetWindowLabelResult](ctx, b, c, tabOp("tab.rename", true), p)
}

func (b *Backend) SessionSwapBlocks(ctx context.Context, c *rexsvr.Client, p *backend.SessionSwapBlocksParams) (*backend.SessionSwapBlocksResult, error) {
	return serve[backend.SessionSwapBlocksResult](ctx, b, c, hSwap, p)
}

func (b *Backend) SessionTransferWindow(ctx context.Context, c *rexsvr.Client, p *backend.SessionTransferWindowParams) (*backend.SessionTransferWindowResult, error) {
	return serve[backend.SessionTransferWindowResult](ctx, b, c, hTransferWindow, p)
}

func (b *Backend) SessionZoomBlock(ctx context.Context, c *rexsvr.Client, p *backend.SessionZoomBlockParams) (*backend.SessionZoomBlockResult, error) {
	return serve[backend.SessionZoomBlockResult](ctx, b, c, hZoom, p)
}

func (b *Backend) TargetComplete(ctx context.Context, c *rexsvr.Client, p *backend.TargetCompleteParams) (*backend.TargetCompleteResult, error) {
	return serve[backend.TargetCompleteResult](ctx, b, c, hComplete, p)
}

func (b *Backend) TargetResolve(ctx context.Context, c *rexsvr.Client, p *backend.TargetResolveParams) (*backend.TargetResolveResult, error) {
	return serve[backend.TargetResolveResult](ctx, b, c, hResolve, p)
}
