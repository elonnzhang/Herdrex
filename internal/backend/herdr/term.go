package herdr

import (
	"context"
	"os"
	"os/user"
	"strings"

	"github.com/elonnzhang/herdrex/pkg/herdr/jsonapi"
	"github.com/elonnzhang/herdrex/pkg/rex"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

func (b *Backend) pane(ctx context.Context, id string) (jsonapi.Pane, error) {
	var r struct {
		Pane jsonapi.Pane `json:"pane"`
	}
	err := b.call(ctx, "pane.get", map[string]any{"pane_id": id}, &r)
	return r.Pane, err
}

func (b *Backend) paneSize(ctx context.Context, id string) (cols, rows int) {
	s, err := b.fresh(ctx)
	if err != nil {
		return 80, 24
	}
	for _, l := range s.Layouts {
		for _, x := range l.Panes {
			if x.PaneID == id {
				return x.Rect.Width, x.Rect.Height
			}
		}
	}
	return 80, 24
}

// termProcess maps pane.process_info. Herdr reports neither user IDs nor
// exit status, so the bridge assumes it runs as the same user as Herdr and
// leaves last_exit null. Like Rex, it returns argv0 but no other arguments.
func termProcess(ctx context.Context, b *Backend, pane string) (any, error) {
	r, _, err := processInfo(ctx, b, pane)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// processInfo is termProcess's result, and the pid of the pane's shell.
func processInfo(ctx context.Context, b *Backend, pane string) (map[string]any, int, error) {
	var r struct {
		Info struct {
			ShellPID int `json:"shell_pid"`
			FgPGID   int `json:"foreground_process_group_id"`
			Procs    []struct {
				PID   int      `json:"pid"`
				Name  string   `json:"name"`
				Argv  []string `json:"argv"`
				Argv0 string   `json:"argv0"`
				CWD   string   `json:"cwd"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if err := b.call(ctx, "pane.process_info", map[string]any{"pane_id": pane}, &r); err != nil {
		return nil, 0, err
	}
	var uid int
	name := ""
	home := ""
	if b.Files == nil {
		uid = os.Getuid()
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
		home, _ = os.UserHomeDir()
	} else {
		home, _ = b.Files.HomeDir(ctx)
	}
	var fg, child any
	for _, p := range r.Info.Procs {
		proc := map[string]any{"pid": p.PID, "user_id": uid, "name": p.Name}
		if name != "" {
			proc["user"] = name
		}
		// Herdr's argv0 field drops a login shell's dash, which argv[0]
		// keeps; it is all there is when Herdr sends no argv, as for pi.
		if len(p.Argv) > 0 {
			proc["argv0"] = p.Argv[0]
		} else if p.Argv0 != "" {
			proc["argv0"] = p.Argv0
		}
		if p.CWD != "" {
			proc["cwd"] = p.CWD
		}
		if p.PID == r.Info.FgPGID || fg == nil {
			fg = proc
		}
		if p.PID == r.Info.ShellPID {
			child = proc
		}
	}
	return map[string]any{"last_exit": nil, "child": child, "foreground": fg, "ancestors": nil, "home": home}, r.Info.ShellPID, nil
}

// hBlockEvent forwards keys, pastes, mouse and wheel events. Focus has no
// Herdr counterpart for a single pane and is accepted without effect.
func hBlockEvent(ctx context.Context, b *Backend, c *rexsvr.Client, p P) (any, error) {
	sid := p.str("session_id")
	if sid != "" {
		if _, err := b.herdrID(sid, "session"); err != nil {
			return nil, err
		}
	}
	blockID := p.str("block_id")
	pane, err := b.herdrID(blockID, "block")
	if err != nil {
		return nil, err
	}
	if sid != "" {
		if _, err := b.checkBlockInSession(ctx, sid, blockID, pane); err != nil {
			return nil, err
		}
	}
	ev := p.obj("event")
	switch ev.str("type") {
	case "paste":
		b.unscroll(ctx, pane)
		return nil, b.call(ctx, "pane.send_text",
			map[string]any{
				"pane_id": pane,
				"text":    ev.obj("payload").str("text"),
			}, nil)
	case "key":
		k := ev.obj("payload")
		if inner := k.obj("key"); inner != nil { // payload may wrap the key object
			k = inner
		}
		return nil, b.sendKey(ctx, pane, k)
	case "mouse":
		return nil, b.mouseEvent(ctx, c, pane, ev.obj("payload"))
	case "wheel":
		return nil, b.wheelEvent(ctx, pane, ev.obj("payload"))
	case "focus":
		return nil, nil
	}
	return nil, rex.NewError(rex.CodeBadRequest, "unsupported block event type "+ev.str("type"), 400)
}

const pasteStart, pasteEnd = "\x1b[200~", "\x1b[201~"

// pasted returns the text of a write that is exactly one bracketed paste,
// the form Herdr's attach input recognizes.
func pasted(data string) (string, bool) {
	rest, ok := strings.CutPrefix(data, pasteStart)
	if !ok {
		return "", false
	}
	text, after, ok := strings.Cut(rest, pasteEnd)
	return text, ok && after == ""
}

// pasteInput delivers a bracketed paste. Through the pane's controlling
// attach, Herdr marks it again only if the program asked for bracketed paste,
// as it does for its own attach client. pane.send_text would pass the markers
// to a program that never asked for them, so without that attach the text
// goes unmarked.
func (b *Backend) pasteInput(ctx context.Context, pane, data, text string) error {
	if h := b.hub(pane); h != nil && h.control {
		return h.conn.Input([]byte(data))
	}
	return b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": text}, nil)
}
