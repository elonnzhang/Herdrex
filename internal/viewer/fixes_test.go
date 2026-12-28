package viewer

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func checkScreenSafe(t *testing.T, what string, rows []string, w int) {
	t.Helper()
	for i, row := range rows {
		for _, r := range row {
			if isControlRune(r) {
				t.Errorf("%s row %d has control rune %U: %q", what, i, r, row)
			}
		}
		if got := cells(row); got != w {
			t.Errorf("%s row %d is %d cells, want %d: %q", what, i, got, w, row)
		}
	}
}

// Terminal control characters in file contents, folded names, archive entry
// names and error text never reach the screen, and the screen rows keep
// their width.
func TestScreenStripsControls(t *testing.T) {
	d := t.TempDir()
	name := "evil\x1b]52;c;AAAA\x07\u009b31m\u009d\x7f.txt"
	content := "start\x1b]0;title\x07mid\x1b[31mred\x1b[0m\u009b2J\u009d0;x\x07\fend\x7f\r\n"
	p := filepath.Join(d, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("control characters are not allowed in Windows file names")
		}
		t.Fatal(err)
	}

	rows := New([]Item{{Kind: "file", Path: p}}, 0).Screen(60, 8)
	if len(rows) != 8 {
		t.Fatalf("file screen has %d rows, want 8", len(rows))
	}
	checkScreenSafe(t, "file", rows, 60)
	joined := strings.Join(rows, "")
	for _, want := range []string{"start", "mid", "red", "end"} {
		if !strings.Contains(joined, want) {
			t.Errorf("file screen lost %q:\n%s", want, joined)
		}
	}

	if got, want := sanitize(name), "evil]52;c;AAAA31m.txt"; got != want {
		t.Errorf("sanitize(%q) = %q, want %q", name, got, want)
	}
	if got := sanitize("a\u0085b\u009fc"); got != "abc" {
		t.Errorf("sanitize C1 = %q, want abc", got)
	}

	rows = New([]Item{{Kind: "directory", Path: d}}, 0).Screen(60, 8)
	checkScreenSafe(t, "folder", rows, 60)
	if !strings.Contains(strings.Join(rows, "\n"), "evil]52") {
		t.Errorf("folder list lost the file name:\n%s", strings.Join(rows, "\n"))
	}

	// An archive entry name with controls as well.
	zp := filepath.Join(t.TempDir(), "arc.zip")
	zf, err := os.Create(zp)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("ent\x1b]0;x\x07\u009b31m.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}
	av := New([]Item{{Kind: "file", Path: zp}}, 0)
	rows = av.Screen(70, 8)
	checkScreenSafe(t, "archive", rows, 70)
	if !strings.Contains(strings.Join(rows, "\n"), "ent]0;x") {
		t.Errorf("archive list lost the entry name:\n%s", strings.Join(rows, "\n"))
	}
	av.Key("]")
	rows = av.Screen(70, 8)
	checkScreenSafe(t, "archive entry", rows, 70)

	// Error text made from a name with controls.
	missing := filepath.Join(d, "gone\x1b[31m\u009b.txt")
	rows = New([]Item{{Kind: "file", Path: missing}}, 0).Screen(70, 8)
	checkScreenSafe(t, "error", rows, 70)
	if !strings.Contains(strings.Join(rows, "\n"), "cannot open gone[31m.txt") {
		t.Errorf("error lost the name:\n%s", strings.Join(rows, "\n"))
	}
}

func TestCellsStripControls(t *testing.T) {
	if got := cells("a\x1b\u009bb\x7f"); got != 2 {
		t.Errorf("cells with controls = %d, want 2", got)
	}
	if got := cut("\x1b[31mabc", 3); got != "[31" {
		t.Errorf("cut = %q, want %q", got, "[31")
	}
	if got := pad("a\x1b\u009b", 4); got != "a   " {
		t.Errorf("pad = %q, want %q", got, "a   ")
	}
	if got := skipCells("\x1b[31mabc", 1); got != "31mabc" {
		t.Errorf("skipCells = %q, want 31mabc", got)
	}
}

func TestScreenNonPositiveSize(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := New([]Item{{Kind: "file", Path: filepath.Join(d, "a.txt")}}, 0)
	for _, sz := range [][2]int{{-3, -4}, {-1, 5}, {5, -1}, {0, 0}, {9, 2}, {10, 3}} {
		rows := v.Screen(sz[0], sz[1])
		if len(rows) != max(sz[1], 0) {
			t.Errorf("Screen(%d, %d) has %d rows, want %d", sz[0], sz[1], len(rows), max(sz[1], 0))
		}
		for i, row := range rows {
			if got := cells(row); got != max(sz[0], 0) {
				t.Errorf("Screen(%d, %d) row %d is %d cells, want %d", sz[0], sz[1], i, got, max(sz[0], 0))
			}
		}
	}
}

func TestHeaderLineFitsWidth(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		w           int
		want        string
	}{
		{"a.txt", "text  1-3/3", 13, "a text  1-3/3"},
		{"a.txt", "text  1-3/3", 11, "text  1-3/3"},
		{"a.txt", "text  1-3/3", 10, "text  1-3/"},
		{"long-left", "right", 10, "long right"},
	} {
		got := headerLine(tc.left, tc.right, tc.w)
		if got != tc.want {
			t.Errorf("headerLine(%q, %q, %d) = %q, want %q", tc.left, tc.right, tc.w, got, tc.want)
		}
		if c := cells(got); c != tc.w {
			t.Errorf("headerLine(%q, %q, %d) is %d cells, want %d", tc.left, tc.right, tc.w, c, tc.w)
		}
	}
}

// In wrap mode a file with a few very long lines still scrolls, and end
// reaches the tail.
func TestWrapScrollClampsToWrappedRows(t *testing.T) {
	d := t.TempDir()
	text := strings.Repeat("a", 600) + "\n" + strings.Repeat("b", 1200) + "\n"
	p := filepath.Join(d, "long.txt")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	v := New([]Item{{Kind: "file", Path: p}}, 0)
	v.Key("w")
	got := screen(v, 80, 14)
	if !strings.Contains(strings.Join(got, "\n"), "aaaa") {
		t.Fatalf("wrap screen:\n%s", strings.Join(got, "\n"))
	}
	v.Key("down")
	down := screen(v, 80, 14)
	if strings.Join(got, "\n") == strings.Join(down, "\n") {
		t.Fatal("down did not scroll a wrapped view with few lines")
	}
	v.Key("end")
	end := screen(v, 80, 14)
	joined := strings.Join(end, "\n")
	if !strings.Contains(joined, "bbbb") {
		t.Fatalf("end did not reach the last line:\n%s", joined)
	}
	if strings.Contains(joined, "aaaa") {
		t.Fatalf("end still showed the first line:\n%s", joined)
	}
}

// The footer describes the forced info view, not the view it replaced.
func TestFooterUnderForcedInfo(t *testing.T) {
	d := stamped(t)
	v := open(t, d, "a.txt")
	if _, _, err := v.Do("show_view", json.RawMessage(`{"view":"info"}`)); err != nil {
		t.Fatal(err)
	}
	got := screen(v, 90, 14)
	footer := got[len(got)-1]
	if strings.Contains(footer, "w wrap") || strings.Contains(footer, "# numbers") {
		t.Errorf("footer under forced info = %q, want info keys", footer)
	}
	if !strings.HasSuffix(got[0], "info") {
		t.Errorf("header under forced info = %q, want info", got[0])
	}
}
