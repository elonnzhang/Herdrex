package backend

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// EncodeRexKey converts a Rex key event object into the raw VT/xterm bytes a
// terminal reads for it, so a backend can write it straight to the pane.
func EncodeRexKey(k P) []byte {
	if composing, _ := k["composing"].(bool); composing || k.Str("action") == "release" {
		return nil
	}
	mods := map[string]bool{}
	for m := range strings.SplitSeq(k.Str("mods"), "+") {
		if m != "" {
			mods[m] = true
		}
	}
	if mods["super"] {
		return nil
	}
	for m := range strings.SplitSeq(k.Str("consumed_mods"), "+") {
		if m == "ctrl" || m == "alt" {
			delete(mods, m)
		}
	}
	name := k.Str("key")
	text := k.Str("text")
	hasCtrl, hasAlt, hasShift := mods["ctrl"], mods["alt"], mods["shift"]

	// Standard xterm modifier parameter: 1 + shift(1) + alt(2) + ctrl(4).
	modParam := 1
	if hasShift {
		modParam += 1
	}
	if hasAlt {
		modParam += 2
	}
	if hasCtrl {
		modParam += 4
	}

	csiLetter := func(final byte) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[1;%d%c", modParam, final)
		}
		return []byte{'\x1b', '[', final}
	}
	csiTilde := func(num int) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[%d;%d~", num, modParam)
		}
		return fmt.Appendf(nil, "\x1b[%d~", num)
	}
	ss3OrCSI := func(final byte) []byte {
		if modParam > 1 {
			return fmt.Appendf(nil, "\x1b[1;%d%c", modParam, final)
		}
		return []byte{'\x1b', 'O', final}
	}

	// Handle named special keys before plain text so chords like Shift+Tab
	// with non-empty text (e.g. "\t") still emit CSI Z rather than raw text.
	switch name {
	case "enter", "numpad_enter":
		if hasAlt {
			return []byte("\x1b\r")
		}
		return []byte("\r")
	case "tab":
		if hasShift {
			return []byte("\x1b[Z")
		}
		if hasAlt {
			return []byte("\x1b\t")
		}
		return []byte("\t")
	case "backspace":
		if hasAlt {
			return []byte("\x1b\x7f")
		}
		if hasCtrl {
			return []byte("\x08")
		}
		return []byte("\x7f")
	case "escape":
		return []byte("\x1b")
	case "space":
		if hasCtrl {
			return []byte{0}
		}
		if hasAlt {
			return []byte("\x1b ")
		}
		return []byte(" ")
	case "arrow_up":
		return csiLetter('A')
	case "arrow_down":
		return csiLetter('B')
	case "arrow_right":
		return csiLetter('C')
	case "arrow_left":
		return csiLetter('D')
	case "home":
		return csiLetter('H')
	case "end":
		return csiLetter('F')
	case "insert":
		return csiTilde(2)
	case "delete":
		return csiTilde(3)
	case "page_up":
		return csiTilde(5)
	case "page_down":
		return csiTilde(6)
	case "f1":
		return ss3OrCSI('P')
	case "f2":
		return ss3OrCSI('Q')
	case "f3":
		return ss3OrCSI('R')
	case "f4":
		return ss3OrCSI('S')
	case "f5":
		return csiTilde(15)
	case "f6":
		return csiTilde(17)
	case "f7":
		return csiTilde(18)
	case "f8":
		return csiTilde(19)
	case "f9":
		return csiTilde(20)
	case "f10":
		return csiTilde(21)
	case "f11":
		return csiTilde(23)
	case "f12":
		return csiTilde(24)
	}

	// Plain UTF-8 text when no ctrl/alt chord is held.
	if text != "" && !hasCtrl && !hasAlt {
		return []byte(text)
	}

	// Single character with Ctrl and/or Alt.
	var r rune
	if cp := int(k.Num("unshifted_codepoint")); cp > 0 {
		r = rune(cp)
	} else if len(text) == 1 {
		r = rune(text[0])
	} else if strings.HasPrefix(name, "key_") && len(name) == 5 {
		r = rune(name[4])
	} else if strings.HasPrefix(name, "digit_") && len(name) == 7 {
		r = rune(name[6])
	}
	if r == 0 {
		return nil
	}
	var out []byte
	if hasAlt {
		out = append(out, '\x1b')
	}
	if hasCtrl {
		if r >= 'a' && r <= 'z' {
			out = append(out, byte(r-'a'+1))
			return out
		}
		if r >= 'A' && r <= 'Z' {
			out = append(out, byte(r-'A'+1))
			return out
		}
		switch r {
		case '[', '3':
			out = append(out, 0x1b)
		case '\\', '4':
			out = append(out, 0x1c)
		case ']', '5':
			out = append(out, 0x1d)
		case '^', '6':
			out = append(out, 0x1e)
		case '_', '7', '/':
			out = append(out, 0x1f)
		case ' ', '2', '@':
			out = append(out, 0x00)
		default:
			out = append(out, string(r)...)
		}
		return out
	}
	if text != "" {
		out = append(out, text...)
	} else {
		out = append(out, string(r)...)
	}
	return out
}

// EncodeKeyChord converts a Rex key chord string (such as "ctrl+b", "alt+x",
// "escape", "arrow_up", "delete", "ctrl++") into raw VT/xterm bytes.
func EncodeKeyChord(chord string) []byte {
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
	trimmed := strings.TrimSpace(keyToken)
	name := strings.ToLower(trimmed)
	if name == "" {
		return nil
	}
	switch name {
	case "esc":
		name = "escape"
	case "return":
		name = "enter"
	case "bs":
		name = "backspace"
	case "del":
		name = "delete"
	case "up":
		name = "arrow_up"
	case "down":
		name = "arrow_down"
	case "left":
		name = "arrow_left"
	case "right":
		name = "arrow_right"
	}
	var modList []string
	for _, m := range []string{"ctrl", "alt", "shift"} {
		if mods[m] {
			modList = append(modList, m)
		}
	}
	k := P{
		"key":  name,
		"mods": strings.Join(modList, "+"),
	}
	if utf8.RuneCountInString(trimmed) == 1 {
		r, _ := utf8.DecodeRuneInString(trimmed)
		text := trimmed
		if mods["shift"] && r >= 'a' && r <= 'z' {
			text = strings.ToUpper(trimmed)
		}
		k["text"] = text
		k["unshifted_codepoint"] = float64(r)
	} else if strings.HasPrefix(name, "key_") && len(name) == 5 && mods["shift"] {
		k["text"] = strings.ToUpper(name[4:])
	}
	return EncodeRexKey(k)
}

// KeyParams is k as the payload EncodeRexKey reads.
func KeyParams(k Key) P {
	return P{
		"key": k.Key, "mods": k.Mods, "consumed_mods": k.ConsumedMods, "text": k.Text,
		"unshifted_codepoint": float64(k.UnshiftedCodepoint), "composing": k.Composing, "action": k.Action,
	}
}
