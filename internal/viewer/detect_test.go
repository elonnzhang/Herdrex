package viewer

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// files makes a folder holding one file of each type Rex 1.1.0-preview.2's
// viewer was shown, and returns its path.
func files(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	put := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(d, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("a.txt", []byte("hello viewer\nline two\n\tindented\n"))
	put("notes.md", []byte("# Title\n\nSome *markdown* text.\n\n- item\n"))
	put("d.json", []byte(`{"a":1,"b":[1,2]}`+"\n"))
	put("t.csv", []byte("name,qty\napple,3\npear,5\n"))
	put("t.tsv", []byte("name\tqty\napple\t3\n"))
	put("empty.txt", nil)
	put("bin.dat", []byte{0xcf, 0xfa, 0xed, 0xfe, 7, 0, 0, 1, 3, 0, 0, 0})
	put("elf.bin", []byte("\x7fELF\x02\x01\x01\x00\x00\x00"))
	put("img.png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x02\x00\x00\x00\x03\x08\x02\x00\x00\x00"))
	put("noext", []byte("plain words\n"))
	if err := os.MkdirAll(filepath.Join(d, "dir", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	put("dir/one.txt", []byte("x\n"))
	put("dir/sub/two.txt", []byte("y\n"))

	zf, _ := os.Create(filepath.Join(d, "arc.zip"))
	zw := zip.NewWriter(zf)
	w, _ := zw.Create("dir/one.txt")
	w.Write([]byte("x\n"))
	zw.Close()
	zf.Close()

	tf, _ := os.Create(filepath.Join(d, "arc.tar.gz"))
	gw := gzip.NewWriter(tf)
	tw := tar.NewWriter(gw)
	tw.WriteHeader(&tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "dir/one.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	tw.Write([]byte("x\n"))
	tw.Close()
	gw.Close()
	tf.Close()
	return d
}

// The types are those Rex 1.1.0-preview.2's session.open_items returned for
// the same files.
func TestDetect(t *testing.T) {
	d := files(t)
	for name, want := range map[string]string{
		"a.txt":      "text/plain",
		"notes.md":   "text/markdown",
		"d.json":     "application/json",
		"t.csv":      "text/csv",
		"t.tsv":      "text/tab-separated-values",
		"empty.txt":  "text/plain",
		"bin.dat":    "application/x-mach-o",
		"elf.bin":    "application/x-executable",
		"img.png":    "image/png",
		"noext":      "text/plain",
		"dir":        "inode/directory",
		"arc.zip":    "application/zip",
		"arc.tar.gz": "application/x-compressed-tar",
	} {
		got, err := Detect(filepath.Join(d, name))
		if err != nil || got != want {
			t.Errorf("Detect(%s) = %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := Detect(filepath.Join(d, "missing")); err == nil {
		t.Error("Detect of a missing file did not fail")
	}
}

// Check answers as Rex 1.1.0-preview.2's viewer.open did, in its words.
func TestCheck(t *testing.T) {
	d := files(t)
	file := func(p string) Item { return Item{Kind: "file", Path: p} }
	for _, test := range []struct {
		name     string
		items    []Item
		index    int
		declined bool
		err      string
	}{
		{"a file", []Item{file(d + "/a.txt")}, 0, false, ""},
		{"a folder", []Item{{Kind: "directory", Path: d + "/dir"}}, 0, false, ""},
		{"only the item at index must exist", []Item{file(d + "/gone"), file(d + "/a.txt")}, 1, false, ""},
		{"relative", []Item{file("relative.txt")}, 0, false, "cannot open relative.txt: its path is not absolute"},
		{"missing", []Item{file(d + "/nope")}, 0, false, "cannot open " + d + "/nope: stat " + d + "/nope: no such file or directory"},
		{"a file said to be a folder", []Item{{Kind: "directory", Path: d + "/a.txt"}}, 0, false, "cannot open " + d + "/a.txt: it is not a folder"},
		{"data", []Item{{Kind: "data", Path: d + "/a.txt"}}, 0, true, ""},
		{"no items", nil, 0, false, "there are no items to open"},
		{"index past the end", []Item{file(d + "/a.txt")}, 3, false, "there is no item 3 to open: the list has 1, counted from 0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			declined, err := Check(test.items, test.index)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if declined != test.declined || got != test.err {
				t.Errorf("Check = %v, %q; want %v, %q", declined, got, test.declined, test.err)
			}
		})
	}
}
