package termcodec

import (
	"strings"
	"unicode/utf8"
)

// PasteStart and PasteEnd are the DECSET 2004 bracketed paste markers.
const (
	PasteStart = "\x1b[200~"
	PasteEnd   = "\x1b[201~"
)

// SanitizePasteText strips ESC (0x1b) and all C1 control runes/bytes
// (0x80..0x9f / U+0080..U+009F) in a single pass so pasted text cannot inject
// terminal escape sequences or break out of bracketed paste.
func SanitizePasteText(text string) string {
	var sb strings.Builder
	sb.Grow(len(text))
	for i := 0; i < len(text); {
		b := text[i]
		if b == '\x1b' {
			i++
			continue
		}
		if b < utf8.RuneSelf {
			sb.WriteByte(b)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			if b >= 0x80 && b <= 0x9f {
				i++
				continue
			}
			sb.WriteByte(b)
			i++
			continue
		}
		if r >= 0x80 && r <= 0x9f {
			i += size
			continue
		}
		sb.WriteString(text[i : i+size])
		i += size
	}
	return sb.String()
}

// EncodePasteFor encodes pasted text for a terminal whose DECSET 2004 state
// is bracketed.
func EncodePasteFor(text string, bracketed bool) []byte {
	safe := SanitizePasteText(text)
	if bracketed {
		return []byte(PasteStart + safe + PasteEnd)
	}
	return []byte(safe)
}

// UnwrapBracketedPaste returns the inner text of data when data is a single
// bracketed paste (\x1b[200~...\x1b[201~) with no embedded ESC.
func UnwrapBracketedPaste(data string) (string, bool) {
	inner, ok := strings.CutPrefix(data, PasteStart)
	if !ok {
		return "", false
	}
	inner, ok = strings.CutSuffix(inner, PasteEnd)
	if !ok || strings.ContainsRune(inner, '\x1b') {
		return "", false
	}
	return inner, true
}
