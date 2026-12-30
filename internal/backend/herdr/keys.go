package herdr

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/pkg/herdr/term"
	rexsvr "github.com/elonnzhang/herdrex/pkg/rex/server"
)

// Herdr's send_keys has no names for these, so send the escape sequences.
var rawKeys = map[string]string{
	"delete": "\x1b[3~", "home": "\x1b[H", "end": "\x1b[F",
	"page_up": "\x1b[5~", "page_down": "\x1b[6~", "insert": "\x1b[2~",
}

var herdrKeys = map[string]string{
	"enter": "enter", "numpad_enter": "enter", "tab": "tab", "backspace": "backspace",
	"space": "space", "escape": "esc", "arrow_up": "up", "arrow_down": "down",
	"arrow_left": "left", "arrow_right": "right",
}

var fnKey = regexp.MustCompile(`^f\d{1,2}$`)

// sendKey turns a Rex key event (the client.key "key" object) into Herdr input.
// A key in an unfinished composition, such as a dead key, types nothing: the
// key that ends it carries the composed text. Ctrl and alt make a chord only
// when the layout did not use them for the text, so an Option key that types
// a character on a Mac layout types that character.
func (b *Backend) sendKey(ctx context.Context, pane string, k backend.P) error {
	if composing, _ := k["composing"].(bool); composing || k.Str("action") == "release" {
		return nil
	}
	mods := map[string]bool{}
	for m := range strings.SplitSeq(k.Str("mods"), "+") {
		mods[m] = true
	}
	if mods["super"] {
		return nil
	}
	for m := range strings.SplitSeq(k.Str("consumed_mods"), "+") {
		if m == "ctrl" || m == "alt" {
			delete(mods, m)
		}
	}
	b.unscroll(ctx, pane)
	name := k.Str("key")
	text := k.Str("text")
	chord := mods["ctrl"] || mods["alt"]
	if text != "" && !chord {
		// Short keystrokes can use an existing controlling attach. Keep
		// paste markers literal and use send_text for bulk writes and
		// TerminalWrite, where Herdr renders the echo sooner.
		const maxKeyBytes = 64
		if len(text) <= maxKeyBytes && !strings.Contains(text, pasteStart) {
			if h := b.hub(pane); h != nil && h.control && !h.ended() {
				if err := ctx.Err(); err != nil {
					return err
				}
				err := h.conn.Input([]byte(text))
				// Never retry a key that may have arrived; only a write that
				// sent none of the message falls through to pane.send_text.
				var we *term.WriteError
				if err == nil || !errors.As(err, &we) || we.Written > 0 {
					return err
				}
			}
		}
		return b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": text}, nil)
	}
	if raw, ok := rawKeys[name]; ok && !chord {
		return b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": raw}, nil)
	}
	base := herdrKeys[name]
	if base == "" && fnKey.MatchString(name) {
		base = name
	}
	if base == "" {
		if cp := int(k.Num("unshifted_codepoint")); cp > 0 {
			base = string(rune(cp))
		} else if after, ok := strings.CutPrefix(name, "key_"); ok {
			base = after
		} else if after, ok := strings.CutPrefix(name, "digit_"); ok {
			base = after
		}
	}
	if base == "" {
		return nil
	}
	var parts []string
	for _, m := range []string{"ctrl", "alt", "shift"} {
		if mods[m] {
			parts = append(parts, m)
		}
	}
	key := strings.Join(append(parts, base), "+")
	return b.call(ctx, "pane.send_keys", map[string]any{"pane_id": pane, "keys": []string{key}}, nil)
}

// focusedPane finds the pane that has focus in a session's active window.
func (b *Backend) focusedPane(ctx context.Context, sessionID string) (string, error) {
	wid, err := b.herdrID(sessionID, "session")
	if err != nil {
		return "", err
	}
	s, err := b.fresh(ctx)
	if err != nil {
		return "", err
	}
	for _, w := range s.Workspaces {
		if w.ID == wid && w.ActiveTabID != "" {
			l, err := b.navigationTree(ctx, s, w.ActiveTabID)
			if err != nil {
				return "", err
			}
			return l.Focused, nil
		}
	}
	return "", nil
}

// sendKeyChord turns a Rex key chord string (such as "ctrl+b", "alt+x",
// "escape", "arrow_up", "delete") into Herdr input.
func (b *Backend) sendKeyChord(ctx context.Context, pane, chord string) error {
	chord = strings.TrimSpace(chord)
	if chord == "" {
		return nil
	}
	var rawParts []string
	var keyToken string
	switch {
	case chord == "+":
		keyToken = "+"
	case strings.HasSuffix(chord, "++"):
		rawParts = strings.Split(chord[:len(chord)-2], "+")
		keyToken = "+"
	default:
		parts := strings.Split(chord, "+")
		rawParts = parts[:len(parts)-1]
		keyToken = parts[len(parts)-1]
	}
	mods := map[string]bool{}
	for _, m := range rawParts {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "ctrl", "control":
			mods["ctrl"] = true
		case "alt", "opt", "option":
			mods["alt"] = true
		case "shift":
			mods["shift"] = true
		case "super", "cmd", "meta":
			mods["super"] = true
		}
	}
	if mods["super"] {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(keyToken))
	if name == "" {
		return nil
	}
	b.unscroll(ctx, pane)
	hasChord := mods["ctrl"] || mods["alt"]
	if raw, ok := rawKeys[name]; ok && !hasChord && !mods["shift"] {
		return b.call(ctx, "pane.send_text", map[string]any{"pane_id": pane, "text": raw}, nil)
	}
	base := herdrKeys[name]
	if base == "" {
		switch {
		case fnKey.MatchString(name):
			base = name
		case strings.HasPrefix(name, "key_"):
			base = strings.TrimPrefix(name, "key_")
		case strings.HasPrefix(name, "digit_"):
			base = strings.TrimPrefix(name, "digit_")
		default:
			base = name
		}
	}
	var out []string
	for _, m := range []string{"ctrl", "alt", "shift"} {
		if mods[m] {
			out = append(out, m)
		}
	}
	key := strings.Join(append(out, base), "+")
	return b.call(ctx, "pane.send_keys", map[string]any{"pane_id": pane, "keys": []string{key}}, nil)
}

func hClientKey(ctx context.Context, b *Backend, c *rexsvr.Client, p backend.P) (any, error) {
	sid := p.Str("session_id")
	pane := ""
	if id := p.Str("block_id"); id != "" {
		if sid != "" {
			if _, err := b.herdrID(sid, "session"); err != nil {
				return nil, err
			}
		}
		h, err := b.herdrID(id, "block")
		if err != nil {
			return nil, err
		}
		if sid != "" {
			if _, err := b.checkBlockInSession(ctx, sid, id, h); err != nil {
				return nil, err
			}
		}
		pane = h
	} else {
		f, err := b.focusedPane(ctx, sid)
		if err != nil {
			return nil, err
		}
		pane = f
	}
	if pane == "" {
		return map[string]any{"handled": false}, nil
	}
	if prefix, ok := p["prefix"].([]any); ok {
		for _, raw := range prefix {
			switch pk := raw.(type) {
			case string:
				if err := b.sendKeyChord(ctx, pane, pk); err != nil {
					return map[string]any{"handled": false}, err
				}
			case map[string]any:
				if err := b.sendKey(ctx, pane, backend.P(pk)); err != nil {
					return map[string]any{"handled": false}, err
				}
			}
		}
	}
	err := b.sendKey(ctx, pane, p.Obj("key"))
	return map[string]any{"handled": false}, err
}
