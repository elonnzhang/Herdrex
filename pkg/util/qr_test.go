package util

import (
	"strings"
	"testing"
)

func TestQRGridFitsTheWidth(t *testing.T) {
	codes := []string{"██\n██\n", "▀▀\n▄▄\n", "  \n██\n"}
	labels := []string{"a", "bcd", "e"}
	got := qrGrid(labels, codes, 8, nil)
	want := strings.Join([]string{
		"a    bcd",
		"██   ▀▀",
		"██   ▄▄",
		"",
		"e",
		"",
		"██",
		"",
		"",
	}, "\n")
	if got != want {
		t.Errorf("width 8:\n%q\nwant:\n%q", got, want)
	}
	if got := qrGrid(labels, codes, 0, nil); !strings.HasPrefix(got, "a\n██\n██\n\nbcd\n▀▀\n▄▄\n\ne\n") {
		t.Errorf("unknown width, want one code a row:\n%s", got)
	}
}
