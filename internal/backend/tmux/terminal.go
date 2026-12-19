package tmux

import (
	"cmp"
	"context"
	"os/user"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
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
	format := val(p.Format)
	switch format {
	case "", "text", "vt", "html":
	default:
		return nil, badRequest("unsupported format " + format)
	}
	trim := p.Trim != nil && *p.Trim
	text, err := b.D.FormatPane(ctx, addr, format == "vt" || format == "html", !trim, scrollbackLines)
	if err != nil {
		return nil, tmuxError(err)
	}
	content := strings.ToValidUTF8(text, "\uFFFD")
	if format == "" || format == "text" {
		content = backend.StripANSI(content)
	}
	if trim {
		content = backend.TrimTrailingSpaces(content)
	}
	if format == "html" {
		content = backend.ANSIToHTML(content)
	}
	return b.Page(t.BlockID, content, p.MaxBytes)
}

func (b *Backend) TerminalPwd(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalPwdResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	blk, err := b.freshBlock(ctx, addr)
	if err != nil {
		return nil, err
	}
	if d := pwdOf(blk); d != "" {
		return &backend.TerminalPwdResult{Pwd: ptr(b.pwdURL(d))}, nil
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
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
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
	res := &backend.TerminalProcessResult{Home: optional(b.homeDir())}
	if pane.PID > 0 {
		child := &backend.Child{PID: int64(pane.PID), UserID: uid, User: uname, Name: name, Cwd: optional(pane.CurrentPath)}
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
		res.Foreground = &backend.Child{PID: int64(fg.PID), UserID: uid, User: uname, Name: cmp.Or(fg.Name, name), Cwd: optional(pane.CurrentPath), Argv0: optional(fg.Argv0)}
	}
	if pane.DeadStatus != nil {
		res.LastExit = &backend.LastExit{ExitCode: int64(*pane.DeadStatus)}
	}
	return res, nil
}

func (b *Backend) TerminalProgramStatus(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProgramStatusResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalProgramStatusResult{Records: []backend.TerminalProgramStatusResultRecord{}}
	b.mu.Lock()
	st, ok := b.statuses[addr]
	b.mu.Unlock()
	if ok {
		var rec backend.TerminalProgramStatusResultRecord
		if err := convert(statusRecordOf(st), &rec); err != nil {
			return nil, err
		}
		res.Records = append(res.Records, rec)
	}
	return res, nil
}

// TerminalClear clears the pane's history and the screens of the viewers.
// Nothing is typed into the pane.
func (b *Backend) TerminalClear(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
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
	if err := convert(p, &theme); err != nil {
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
