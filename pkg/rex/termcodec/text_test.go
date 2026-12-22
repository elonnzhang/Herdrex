package termcodec

import (
	"strings"
	"testing"
)

func TestTextFormatting(t *testing.T) {
	if got := TrimTrailingSpaces("a   \nb  \r\nc"); got != "a\nb\r\nc" {
		t.Errorf("TrimTrailingSpaces = %q", got)
	}
	if got := StripANSI("\x1b[31mred\x1b[0m a\x1b中b \x1b(Bc"); got != "red a中b c" {
		t.Errorf("StripANSI = %q", got)
	}
	html := ANSIToHTML("\x1b[1;31m<hi>\x1b[0m")
	if !strings.HasPrefix(html, "<pre>") || !strings.HasSuffix(html, "</pre>") || !strings.Contains(html, "&lt;hi&gt;") || !strings.Contains(html, "font-weight:bold") {
		t.Errorf("ANSIToHTML = %q", html)
	}
}
