package tmux

import (
	"cmp"
	"context"
	"os/user"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
	tmuxctl "github.com/elonnzhang/herdrex/pkg/tmux"
)

// scrollbackLines is how much history terminal.format reads above the screen.
const scrollbackLines = 1000

// TerminalFormat reads what the pane shows, with its history. Common pages
// the result when the caller set max_bytes.
func (b *Backend) TerminalFormat(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.TerminalFormatParams) (*backend.TerminalFormatResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	format := backend.Val(p.Format)
	switch format {
	case "", "text", "vt", "html":
	default:
		return nil, badRequest("unsupported format " + format)
	}
	trim := p.Trim != nil && *p.Trim
	unwrap := p.Unwrap != nil && *p.Unwrap
	text, err := b.D.FormatPane(ctx, addr, format == "vt" || format == "html", !trim, unwrap, scrollbackLines)
	if err != nil {
		return nil, tmuxError(err)
	}
	content := strings.ToValidUTF8(text, "\uFFFD")
	if format == "" || format == "text" {
		content = termcodec.StripANSI(content)
	}
	if trim {
		content = termcodec.TrimTrailingSpaces(content)
	}
	if format == "html" {
		content = termcodec.ANSIToHTML(content)
	}
	return b.Page(t.BlockID, content, p.MaxBytes)
}

func (b *Backend) TerminalPwd(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalPwdResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if w.ByAddr[addr].Kind.Creator == rex.ViewerCreator {
		return &backend.TerminalPwdResult{}, nil // as Rex's viewer: it has none
	}
	blk, err := b.freshBlock(ctx, addr)
	if err != nil {
		return nil, err
	}
	if d := pwdOf(blk); d != "" {
		return &backend.TerminalPwdResult{Pwd: backend.Ptr(b.pwdURL(d))}, nil
	}
	return &backend.TerminalPwdResult{}, nil
}

func (b *Backend) TerminalTitle(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalTitleResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	blk, err := b.freshBlock(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &backend.TerminalTitleResult{Title: blk.Pane.Title}, nil
}

func (b *Backend) TerminalProcess(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProcessResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if w.ByAddr[addr].Kind.Creator == rex.ViewerCreator {
		return &backend.TerminalProcessResult{}, nil // as Rex's viewer: no process
	}
	blk, err := b.freshBlock(ctx, addr)
	if err != nil {
		return nil, err
	}
	pane := blk.Pane
	uid := int64(b.localUID())
	var uname *string // this machine's user names say nothing of another's
	if b.Files == nil {
		if u, err := user.Current(); err == nil {
			uname = &u.Username
		}
	}
	name := cmp.Or(pane.CurrentCommand, "shell")
	res := &backend.TerminalProcessResult{Home: backend.Optional(b.homeDir())}
	if pane.PID > 0 {
		child := &backend.Child{PID: int64(pane.PID), UserID: uid, User: uname, Name: name, Cwd: backend.Optional(pane.CurrentPath)}
		if f := strings.Fields(pane.StartCommand); len(f) > 0 {
			child.Argv0 = &f[0]
		}
		res.Child = child
	}
	b.readForegrounds(ctx, []tmuxctl.Pane{pane})
	b.mu.Lock()
	fg := b.foregroundOf(addr, pane)
	b.mu.Unlock()
	if fg.PID > 0 {
		res.Foreground, res.Ancestors = b.foreground(fg, pane)
		res.Foreground.User, res.Foreground.Name = uname, cmp.Or(fg.Name, name)
	}
	if pane.DeadStatus != nil {
		res.LastExit = &backend.LastExit{ExitCode: int64(*pane.DeadStatus)}
	}
	return res, nil
}

func (b *Backend) TerminalProgramStatus(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProgramStatusResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalProgramStatusResult{Records: []backend.TerminalProgramStatusResultRecord{}}
	if w.ByAddr[addr].Kind.Creator == rex.ViewerCreator {
		return res, nil
	}
	b.mu.Lock()
	st, ok := b.statuses[addr]
	b.mu.Unlock()
	if ok {
		res.Records = append(res.Records, statusRecordOf(st))
	}
	return res, nil
}

// TerminalClear clears the pane's history and the screens of the viewers.
// Nothing is typed into the pane. While a full-screen program is using the
// alternate screen, clear is a no-op so it does not wipe or desynchronize
// the viewer.
func (b *Backend) TerminalClear(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	blk, err := b.freshBlock(ctx, addr)
	if err != nil {
		return err
	}
	if blk.Pane.AlternateOn {
		return nil
	}
	if err := b.D.ClearHistory(ctx, addr); err != nil {
		return tmuxError(err)
	}
	b.notifyPane(addr, notice{kind: noticeRaw, raw: []byte("\x1b[2J\x1b[3J\x1b[H")})
	return nil
}

// TerminalReset resets the screens of the viewers; the pane's program is
// left alone.
func (b *Backend) TerminalReset(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	b.notifyPane(addr, notice{kind: noticeRaw, raw: []byte("\x1bc")})
	return nil
}

func (b *Backend) TerminalSetTheme(ctx context.Context, _ *server.Client, t backend.BlockTarget, p *backend.TerminalSetThemeParams) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	var theme map[string]any
	if err := backend.Convert(p, &theme); err != nil {
		return err
	}
	b.mu.Lock()
	b.themes[t.BlockID] = theme
	b.mu.Unlock()
	b.notifyPane(addr, notice{kind: noticeTheme, theme: theme})
	return nil
}

func (b *Backend) TerminalModes(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalModesResult, error) {
	if _, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "tmux does not expose terminal DEC/ANSI mode flags", 400)
}

func (b *Backend) TerminalInputMode(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalInputModeResult, error) {
	if _, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "tmux does not expose terminal input mode details", 400)
}
