package termcodec

import "testing"

func TestSanitizePasteText(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\n": "plain\ttext\n",
		"a\x1b[201~b":   "a[201~b",
		"raw\x9bc1":     "rawc1",
		"utf8\u009bc1":  "utf8c1",
		"nel\u0085":     "nel",
		"bad\xc0byte":   "bad\xc0byte",
		"nul\x00kept":   "nul\x00kept",
		"中文🚀":           "中文🚀",
	} {
		if got := SanitizePasteText(in); got != want {
			t.Errorf("SanitizePasteText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEncodePasteFor(t *testing.T) {
	if got := string(EncodePasteFor("o\x1bk", true)); got != "\x1b[200~ok\x1b[201~" {
		t.Errorf("bracketed = %q", got)
	}
	if got := string(EncodePasteFor("o\x1bk", false)); got != "ok" {
		t.Errorf("unbracketed = %q", got)
	}
}

func TestUnwrapBracketedPaste(t *testing.T) {
	for _, tc := range []struct {
		in    string
		inner string
		ok    bool
	}{
		{"\x1b[200~hi\nthere\x1b[201~", "hi\nthere", true},
		{"\x1b[200~\x1b[201~", "", true},
		{"\x1b[200~hi", "", false},
		{"hi\x1b[201~", "", false},
		{"\x1b[200~a\x1bb\x1b[201~", "", false},
		{"hi", "", false},
	} {
		if inner, ok := UnwrapBracketedPaste(tc.in); inner != tc.inner || ok != tc.ok {
			t.Errorf("UnwrapBracketedPaste(%q) = %q,%v, want %q,%v", tc.in, inner, ok, tc.inner, tc.ok)
		}
	}
}
