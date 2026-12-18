package hc

import (
	"cmp"
	"context"
	"os"
	"os/user"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
)

const scrollbackLines = 1000

// TerminalFormat reads what the hc terminal shows along with its scrollback.
// Common pages the result when the caller set max_bytes.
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
	text, err := b.HC.Read(ctx, addr, scrollbackLines)
	if err != nil {
		return nil, hcError(err)
	}
	content := strings.ToValidUTF8(text, "\uFFFD")
	if format == "" || format == "text" {
		content = backend.StripANSI(content)
	}
	if p.Trim != nil && *p.Trim {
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
	term, err := b.freshTerminal(ctx, addr)
	if err != nil {
		return nil, err
	}
	if d := pwdOf(term); d != "" {
		return &backend.TerminalPwdResult{Pwd: ptr(b.pwdURL(term.MachineName(), d))}, nil
	}
	return &backend.TerminalPwdResult{}, nil
}

func (b *Backend) TerminalTitle(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalTitleResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	term, err := b.freshTerminal(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &backend.TerminalTitleResult{Title: term.Title}, nil
}

func (b *Backend) TerminalProcess(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProcessResult, error) {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	term, err := b.freshTerminal(ctx, addr)
	if err != nil {
		return nil, err
	}
	local := b.Files == nil && term.MachineName() == ""
	var uid int64
	var uname *string
	if local {
		uid = int64(os.Getuid())
		if u, err := user.Current(); err == nil {
			uname = &u.Username
		}
	}
	res := &backend.TerminalProcessResult{}
	if term.MachineName() == "" {
		// The home hc's machine has; a remote machine's is not known here.
		res.Home = optional(b.homeDir())
	}
	if term.PID > 0 {
		child := &backend.Child{
			PID:    int64(term.PID),
			UserID: uid,
			User:   uname,
			Name:   cmp.Or(foregroundOrCmd(term), "shell"),
			Cwd:    optional(term.CWD),
		}
		if len(term.Argv) > 0 {
			child.Argv0 = ptr(term.Argv[0])
		}
		res.Child = child
	}
	if term.Foreground != nil {
		res.Foreground = &backend.Child{
			PID:    int64(term.Foreground.PID),
			UserID: uid,
			User:   uname,
			Name:   term.Foreground.Name,
			Cwd:    optional(term.Foreground.CWD),
			Argv0:  optional(term.Foreground.Argv0()),
		}
	}
	if term.ExitCode != nil {
		res.LastExit = &backend.LastExit{ExitCode: int64(*term.ExitCode)}
	}
	return res, nil
}

func (b *Backend) TerminalProgramStatus(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProgramStatusResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalProgramStatusResult{Records: []backend.TerminalProgramStatusResultRecord{}}
	if blk := w.ByAddr[addr]; blk != nil {
		if rec := b.statusRecord(blk.Terminal); rec != nil {
			res.Records = append(res.Records, backend.TerminalProgramStatusResultRecord{
				State:     rec["state"].(string),
				UpdatedAt: rec["updated_at"].(string),
			})
		}
	}
	return res, nil
}

// TerminalClear clears the screens of connected Rex viewers without writing
// escape sequences into PTY stdin.
func (b *Backend) TerminalClear(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	if h := b.hub(addr); h != nil {
		h.sendViewerBytes([]byte("\x1b[2J\x1b[3J\x1b[H"))
	}
	return nil
}

// TerminalReset resets the screens of connected Rex viewers without writing
// RIS into PTY stdin, preserving the program's DECSET 2004 state.
func (b *Backend) TerminalReset(ctx context.Context, _ *server.Client, t backend.BlockTarget) error {
	addr, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return err
	}
	if h := b.hub(addr); h != nil {
		h.sendViewerBytes([]byte("\x1bc"))
	}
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
	if h := b.hub(addr); h != nil {
		h.sendTheme(theme)
	}
	return nil
}

func (b *Backend) TerminalModes(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalModesResult, error) {
	if _, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "herdr-core does not expose terminal DEC/ANSI mode flags", 400)
}

func (b *Backend) TerminalInputMode(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalInputModeResult, error) {
	if _, _, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID); err != nil {
		return nil, err
	}
	return nil, rex.NewError(rex.CodeNotSupported, "herdr-core does not expose terminal input mode details", 400)
}
