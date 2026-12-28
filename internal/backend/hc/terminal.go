package hc

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	hcctl "github.com/elonnzhang/herdrex/pkg/hc"
	"github.com/elonnzhang/herdrex/pkg/rex"
	"github.com/elonnzhang/herdrex/pkg/rex/server"
	"github.com/elonnzhang/herdrex/pkg/rex/termcodec"
)

const scrollbackLines = 1000

// TerminalFormat reads what the hc terminal shows along with its scrollback.
// Common pages the result when the caller set max_bytes.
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
	text, err := b.HC.Read(ctx, addr, scrollbackLines)
	if err != nil {
		return nil, hcError(err)
	}
	content := strings.ToValidUTF8(text, "\uFFFD")
	if format == "" || format == "text" {
		content = termcodec.StripANSI(content)
	}
	if p.Trim != nil && *p.Trim {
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
	if b.isViewer(w.ByAddr[addr].Terminal) {
		return &backend.TerminalPwdResult{}, nil // as Rex's viewer: it has none
	}
	term, err := b.freshTerminal(ctx, addr)
	if err != nil {
		return nil, err
	}
	if d := pwdOf(term); d != "" {
		return &backend.TerminalPwdResult{Pwd: backend.Ptr(b.pwdURL(term.MachineName(), d))}, nil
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

func rootProcessName(t hcctl.Terminal) string {
	if len(t.Argv) > 0 && t.Argv[0] != "" {
		if base := strings.TrimPrefix(filepath.Base(t.Argv[0]), "-"); base != "" {
			return base
		}
	}
	if t.Foreground != nil && t.Foreground.PID == t.PID && t.Foreground.Name != "" {
		return t.Foreground.Name
	}
	if t.Template != "" {
		return t.Template
	}
	return "shell"
}

func (b *Backend) TerminalProcess(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProcessResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	if b.isViewer(w.ByAddr[addr].Terminal) {
		return &backend.TerminalProcessResult{}, nil // as Rex's viewer: no process
	}
	term, err := b.freshTerminal(ctx, addr)
	if err != nil {
		return nil, err
	}
	local := b.local(term)
	var uid int64
	var uname *string
	if local {
		uid, uname = int64(os.Getuid()), backend.LocalUser()
	}
	res := &backend.TerminalProcessResult{}
	if term.MachineName() == "" {
		// The home hc's machine has; a remote machine's is not known here.
		res.Home = backend.Optional(b.homeDir())
	}
	if term.PID > 0 {
		child := &backend.Child{
			PID:    int64(term.PID),
			UserID: uid,
			User:   uname,
			Name:   rootProcessName(term),
			Cwd:    backend.Optional(term.CWD),
		}
		if len(term.Argv) > 0 {
			child.Argv0 = backend.Ptr(term.Argv[0])
		}
		if local {
			b.Procs.Fill(child, int64(term.PID))
		}
		res.Child = child
	}
	if fg, ancestors := b.foreground(term); fg != nil {
		fg.User = uname
		res.Foreground, res.Ancestors = fg, ancestors
	}
	if term.ExitCode != nil || term.Signal != "" {
		ce := childExited(term)
		res.LastExit = &backend.LastExit{ExitCode: ce.ExitCode, Error: ce.Error}
	} else if term.State == "finished" && term.Reason != "" {
		res.LastExit = &backend.LastExit{ExitCode: -1, Error: backend.Ptr(term.Reason)}
	}
	return res, nil
}

func (b *Backend) TerminalProgramStatus(ctx context.Context, _ *server.Client, t backend.BlockTarget) (*backend.TerminalProgramStatusResult, error) {
	addr, w, err := b.checkBlockInSession(ctx, t.SessionID, t.BlockID)
	if err != nil {
		return nil, err
	}
	res := &backend.TerminalProgramStatusResult{Records: []backend.TerminalProgramStatusResultRecord{}}
	if blk := w.ByAddr[addr]; blk != nil && !b.isViewer(blk.Terminal) {
		if rec := b.statusRecord(blk.Terminal); rec != nil {
			res.Records = append(res.Records, *rec)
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
	if err := backend.Convert(p, &theme); err != nil {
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
