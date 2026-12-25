package herdr

import (
	"context"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

// The terminal block methods Herdr can answer. Common serves size, resize's
// arbitration, uploads, downloads, list_dir, blobs, clipboards, ports and
// program_resume_records.

func (b *Backend) TerminalFormat(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget, p *backend.TerminalFormatParams) (*backend.TerminalFormatResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	reqFmt := backend.Val(p.Format)
	herdrFmt := "text"
	switch reqFmt {
	case "", "text":
	case "vt", "html":
		herdrFmt = "ansi"
	default:
		return nil, rex.NewError(rex.CodeBadRequest, "unsupported format "+reqFmt, 400)
	}
	if p.MaxBytes != nil && *p.MaxBytes < 0 {
		return nil, rex.NewError(rex.CodeBadRequest, "max_bytes must not be negative", 400)
	}
	src := "recent"
	if backend.Val(p.Unwrap) {
		src = "recent_unwrapped"
	}
	r, err := b.H.PaneRead(ctx, jsonapi.PaneReadParams{PaneID: pane, Source: src, Format: herdrFmt, Lines: 1000})
	if he, ok := err.(*jsonapi.Error); ok && he.Code == "pane_not_found" {
		return nil, rex.NewError(rex.CodeNotFound, "block not found", 404)
	}
	if err != nil {
		return nil, err
	}
	content := strings.ToValidUTF8(r.Text, "\uFFFD")
	if backend.Val(p.Trim) {
		content = termcodec.TrimTrailingSpaces(content)
	}
	if reqFmt == "html" {
		content = termcodec.ANSIToHTML(content)
	}
	return b.Page(t.BlockID, content, p.MaxBytes)
}

// TerminalWrite types data into the pane. A write that is exactly one
// bracketed paste, as Common sends uploaded paths, is delivered as a paste.
func (b *Backend) TerminalWrite(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget, p *backend.TerminalWriteParams) (*backend.TerminalWriteResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	b.unscroll(ctx, pane)
	res := &backend.TerminalWriteResult{BytesWritten: int64(len(p.Data))}
	if text, ok := pasted(p.Data); ok {
		return res, b.pasteInput(ctx, pane, p.Data, text)
	}
	return res, b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": p.Data}, nil)
}

func (b *Backend) TerminalTitle(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalTitleResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	x, err := b.pane(ctx, pane)
	if err != nil {
		return nil, err
	}
	return &backend.TerminalTitleResult{Title: x.TerminalTitle}, nil
}

func (b *Backend) TerminalPwd(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalPwdResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if b.isViewerBlock(ctx, t) {
		return &backend.TerminalPwdResult{}, nil // as Rex's viewer: it has none
	}
	x, err := b.pane(ctx, pane)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalPwdResult{}
	if d := pwdOf(x); d != "" {
		u := b.pwdURL(d)
		res.Pwd = &u
	}
	return res, nil
}

// TerminalClear clears the pane. Herdr cannot reset its emulator, so reset
// clears too.
func (b *Backend) TerminalClear(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) error {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	if err := b.call(ctx, "pane.clear", map[string]any{"pane_id": pane}, nil); err != nil {
		return err
	}
	if h := b.hub(pane); h != nil { // pane.clear erases Herdr's history
		h.dropHistory()
	}
	return nil
}

func (b *Backend) TerminalReset(ctx context.Context, c *rexsvr.Client, t backend.BlockTarget) error {
	return b.TerminalClear(ctx, c, t)
}

// TerminalSetTheme keeps the theme for the block's data streams, which relay
// it; Herdr keeps its own colors.
func (b *Backend) TerminalSetTheme(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget, p *backend.TerminalSetThemeParams) error {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	theme := map[string]any(params(p))
	b.mu.Lock()
	b.themes[t.BlockID] = theme
	b.mu.Unlock()
	if h := b.hub(pane); h != nil {
		h.sendTheme(theme)
	}
	return nil
}

func (b *Backend) TerminalProcess(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalProcessResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if b.isViewerBlock(ctx, t) {
		return &backend.TerminalProcessResult{}, nil // as Rex's viewer: no process
	}
	res, _, err := processInfo(ctx, b, pane)
	return res, err
}

func (b *Backend) TerminalProgramStatus(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalProgramStatusResult, error) {
	pane, err := b.blockPane(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	x, err := b.pane(ctx, pane)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalProgramStatusResult{Records: []backend.TerminalProgramStatusResultRecord{}}
	if b.viewerSocket(x) != "" {
		return res, nil
	}
	if rec := b.statusRecord(x); rec != nil {
		res.Records = append(res.Records, *rec)
	}
	return res, nil
}

func (b *Backend) TerminalModes(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalModesResult, error) {
	if _, err := b.blockPane(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdr does not expose terminal DEC/ANSI mode flags", 400)
}

func (b *Backend) TerminalInputMode(ctx context.Context, _ *rexsvr.Client, t backend.BlockTarget) (*backend.TerminalInputModeResult, error) {
	if _, err := b.blockPane(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "Herdr does not expose terminal input mode details", 400)
}

func (b *Backend) BlockEvent(ctx context.Context, c *rexsvr.Client, p *backend.BlockEventParams) error {
	return run(ctx, b, c, hBlockEvent, p)
}
