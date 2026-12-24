package viewer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var stamp = time.Date(2026, 12, 24, 18, 19, 0, 0, time.Local)

// stamped is files(t) with every modification time at stamp.
func stamped(t *testing.T) string {
	t.Helper()
	d := files(t)
	filepath.Walk(d, func(p string, _ os.FileInfo, _ error) error {
		return os.Chtimes(p, stamp, stamp)
	})
	return d
}

// screen is v's screen at w x h, each line without trailing spaces.
func screen(v *Viewer, w, h int) []string {
	lines := v.Screen(w, h)
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return lines
}

// header is a header line of width w with left and right ends.
func header(w int, left, right string) string {
	return left + strings.Repeat(" ", w-len([]rune(left))-len([]rune(right))) + right
}

// body is lines padded with empty lines to n.
func body(n int, lines ...string) []string {
	for len(lines) < n {
		lines = append(lines, "")
	}
	return lines
}

func check(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d lines, want %d:\n%s", what, len(got), len(want), strings.Join(got, "\n"))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s line %d:\n got %q\nwant %q", what, i, got[i], want[i])
		}
	}
}

func open(t *testing.T, d, name string) *Viewer {
	t.Helper()
	kind := "file"
	if st, err := os.Stat(filepath.Join(d, name)); err == nil && st.IsDir() {
		kind = "directory"
	}
	return New([]Item{{Kind: kind, Path: filepath.Join(d, name)}}, 0)
}

// Each file shows as Rex 1.1.0-preview.2's viewer showed the same file in a
// 90 x 14 pane: the name and the view on the first line, the content, and
// the keys on the last.
func TestScreens(t *testing.T) {
	d := stamped(t)
	const w, h = 90, 14
	textKeys := "tab hex · i details · w wrap · # numbers · R reload · q close"
	for _, test := range []struct {
		name string
		want []string
	}{
		{"a.txt", append(append([]string{header(w, "a.txt", "text  1-3/3")},
			body(12, "  1 hello viewer", "  2 line two", "  3         indented")...), textKeys)},
		{"notes.md", append(append([]string{header(w, "notes.md", "text  1-5/5")},
			body(12, "  1 # Title", "  2", "  3 Some *markdown* text.", "  4", "  5 - item")...), textKeys)},
		{"d.json", append(append([]string{header(w, "d.json", "json  1-7/7")},
			body(12, "  1 {", `  2   "a": 1,`, `  3   "b": [`, "  4     1,", "  5     2", "  6   ]", "  7 }")...),
			"tab text · x hex · i details · w wrap · # numbers · R reload · q close")},
		{"t.csv", append(append([]string{header(w, "t.csv", "table  1-2/2")},
			body(12, "    name   qty", "  1 apple  3", "  2 pear   5")...),
			"tab text · x hex · i details · t header · R reload · q close")},
		{"empty.txt", append(append([]string{header(w, "empty.txt", "text")}, body(12, "(empty)")...), textKeys)},
		{"bin.dat", append(append([]string{header(w, "bin.dat", "info")},
			body(12, "", "  bin.dat", "", "  Type       macOS program", "  Size       12 bytes",
				"  Modified   2026-12-24 18:19", "  Mode       -rw-r--r--", "  MIME type  application/x-mach-o")...),
			"tab text · x hex · i details · R reload · q close")},
		{"dir", append([]string{header(w, "dir", "folder  2 items"),
			"  one.txt           │",
			"  sub/              │   dir",
			"                    │",
			"                    │   Type        Folder",
			"                    │   Contents    1 file, 1 folder",
			"                    │   Total size  2 bytes",
			"                    │   Modified    2026-12-24 18:19",
			"                    │   Mode        drwxr-xr-x",
			"                    │", "                    │", "                    │", "                    │"},
			"] next · [ previous · n list · / filter · tab info · i details · R reload · q close")},
	} {
		t.Run(test.name, func(t *testing.T) {
			check(t, test.name, screen(open(t, d, test.name), w, h), test.want)
		})
	}
}

// A long file shows the lines that fit, and the header counts them.
func TestScreenScrolls(t *testing.T) {
	d := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	os.WriteFile(filepath.Join(d, "long.txt"), []byte(b.String()), 0o644)
	v := open(t, d, "long.txt")
	got := screen(v, 90, 14)
	if got[0] != header(90, "long.txt", "text  1-12/200") || got[1] != "  1 row 1" || got[12] != " 12 row 12" {
		t.Fatalf("top:\n%s", strings.Join(got, "\n"))
	}
	v.Key("down")
	got = screen(v, 90, 14)
	if got[0] != header(90, "long.txt", "text  2-13/200") || got[1] != "  2 row 2" {
		t.Fatalf("after down:\n%s", strings.Join(got, "\n"))
	}
	v.Key("end")
	got = screen(v, 90, 14)
	if got[0] != header(90, "long.txt", "text  189-200/200") || got[12] != "200 row 200" {
		t.Fatalf("after end:\n%s", strings.Join(got, "\n"))
	}
}

// An archive lists its entries, in the order it holds them, beside its
// card, as Rex 1.1.0-preview.2 showed arc.tar.gz.
func TestScreenArchive(t *testing.T) {
	d := stamped(t)
	st, _ := os.Stat(filepath.Join(d, "arc.tar.gz"))
	got := screen(open(t, d, "arc.tar.gz"), 90, 14)
	want := []string{
		header(90, "arc.tar.gz", "archive  2 entries"),
		"  dir/              │",
		"  dir/one.txt       │   arc.tar.gz",
		"                    │",
		"                    │   Type       Tar archive, gzip",
		"                    │   Contents   1 file, 1 folder",
		"                    │   Unpacked   2 bytes",
		fmt.Sprintf("                    │   Size       %d bytes", st.Size()),
		"                    │   Modified   2026-12-24 18:19",
		"                    │   Mode       -rw-r--r--",
		"                    │   MIME type  application/x-compressed-tar",
		"                    │", "                    │",
		"] next · [ previous · n list · / filter · tab text · x hex · i details · q close",
	}
	check(t, "arc.tar.gz", got, want)
}

// ] steps into a folder's first entry and shows it beside the list, and
// backspace steps out, as in Rex 1.1.0-preview.2's viewer at 80 x 10.
func TestScreenFolderSteps(t *testing.T) {
	d := stamped(t)
	v := open(t, d, "dir")
	v.Key("]")
	got := screen(v, 80, 10)
	want := []string{
		header(80, "dir · one.txt · 1 of 2", "text  1/1"),
		"❯ one.txt         │   1 x",
		"  sub/            │",
		"                  │", "                  │", "                  │", "                  │",
		"                  │", "                  │",
		"] next · [ previous · n list · backspace out · tab hex · i details · q close",
	}
	check(t, "dir stepped", got, want)
	if v.Title() != "one.txt" {
		t.Errorf("title = %q, want one.txt", v.Title())
	}
	v.Key("backspace")
	got = screen(v, 80, 10)
	if got[0] != header(80, "dir", "folder  2 items") || got[2] != "  sub/            │   dir" {
		t.Fatalf("after backspace:\n%s", strings.Join(got, "\n"))
	}
	if v.Title() != "dir" {
		t.Errorf("title = %q, want dir", v.Title())
	}
}

// x shows the bytes as Rex 1.1.0-preview.2's viewer did for a.txt at 80
// columns, and tab goes back to the text.
func TestScreenHex(t *testing.T) {
	d := stamped(t)
	v := open(t, d, "a.txt")
	v.Key("x")
	got := screen(v, 80, 10)
	if got[0] != header(80, "a.txt", "hex  100% of 32 bytes") ||
		got[1] != "00000000  68 65 6c 6c 6f 20 76 69  65 77 65 72 0a 6c 69 6e  |hello viewer.lin|" ||
		got[2] != "00000010  65 20 74 77 6f 0a 09 69  6e 64 65 6e 74 65 64 0a  |e two..indented.|" {
		t.Fatalf("hex:\n%s", strings.Join(got, "\n"))
	}
	v.Key("tab")
	if got := screen(v, 80, 10); got[0] != header(80, "a.txt", "text  1-3/3") {
		t.Fatalf("tab from hex:\n%s", strings.Join(got, "\n"))
	}
}

// q and escape close the viewer; other keys do not.
func TestKeysClose(t *testing.T) {
	d := stamped(t)
	for _, k := range []string{"q", "escape"} {
		if !open(t, d, "a.txt").Key(k) {
			t.Errorf("%s did not close", k)
		}
	}
	for _, k := range []string{"x", "tab", "i", "]", "down", "a"} {
		if open(t, d, "a.txt").Key(k) {
			t.Errorf("%s closed", k)
		}
	}
}

// Several items step with ] and [, and } and { go to the last and first,
// as in revision 63.
func TestSeveralItems(t *testing.T) {
	d := stamped(t)
	items := []Item{{Kind: "file", Path: d + "/a.txt"}, {Kind: "file", Path: d + "/t.csv"}, {Kind: "file", Path: d + "/notes.md"}}
	v := New(items, 1)
	if v.Title() != "t.csv" {
		t.Fatalf("title = %q, want t.csv", v.Title())
	}
	for _, step := range []struct{ key, title string }{{"]", "notes.md"}, {"]", "notes.md"}, {"{", "a.txt"}, {"[", "a.txt"}, {"}", "notes.md"}} {
		v.Key(step.key)
		if v.Title() != step.title {
			t.Errorf("after %s title = %q, want %q", step.key, v.Title(), step.title)
		}
	}
	if got := screen(v, 90, 14); !strings.HasPrefix(got[0], "notes.md · 3 of 3") {
		t.Errorf("header = %q", got[0])
	}
}

// A file that cannot be read shows why.
func TestScreenMissing(t *testing.T) {
	d := t.TempDir()
	got := screen(New([]Item{{Kind: "file", Path: d + "/gone.txt"}}, 0), 90, 14)
	if !strings.HasPrefix(got[1], "cannot open gone.txt: stat ") {
		t.Fatalf("missing:\n%s", strings.Join(got, "\n"))
	}
}
