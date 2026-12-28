// Package viewer is Herdrex's com.superlogical.viewer.file block: a program
// that runs in a terminal and shows one file, folder or archive, as Rex's
// own viewer does, and the checks and types the bridge needs to start it.
package viewer

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// An Item is one thing a viewer shows, as viewer.open and
// session.open_items name it.
type Item struct {
	Kind string `json:"kind"`           // file or directory
	Name string `json:"name,omitempty"` // the title; the last part of Path when empty
	Path string `json:"path"`           // absolute, on the viewer's machine
	Mime string `json:"mime,omitempty"` // empty to detect
}

// Title is the name the viewer shows for it.
func (it Item) Title() string {
	if it.Name != "" {
		return it.Name
	}
	return filepath.Base(it.Path)
}

// byExtension are the types a name gives, longest suffix first where they
// overlap.
var byExtension = []struct{ ext, mime string }{
	{".tar.gz", "application/x-compressed-tar"},
	{".tgz", "application/x-compressed-tar"},
	{".tar", "application/x-tar"},
	{".zip", "application/zip"},
	{".gz", "application/gzip"},
	{".json", "application/json"},
	{".csv", "text/csv"},
	{".tsv", "text/tab-separated-values"},
	{".md", "text/markdown"},
	{".markdown", "text/markdown"},
	{".txt", "text/plain"},
	{".log", "text/plain"},
	{".html", "text/html"},
	{".htm", "text/html"},
	{".xml", "application/xml"},
	{".yaml", "application/yaml"},
	{".yml", "application/yaml"},
	{".toml", "application/toml"},
	{".go", "text/x-go"},
	{".py", "text/x-python"},
	{".js", "text/javascript"},
	{".ts", "text/x-typescript"},
	{".sh", "application/x-shellscript"},
	{".c", "text/x-c"},
	{".h", "text/x-c"},
	{".rs", "text/x-rust"},
	{".png", "image/png"},
	{".jpg", "image/jpeg"},
	{".jpeg", "image/jpeg"},
	{".gif", "image/gif"},
	{".webp", "image/webp"},
	{".svg", "image/svg+xml"},
	{".pdf", "application/pdf"},
}

// Detect finds the type of the file or folder at path: a folder is
// inode/directory, a known extension decides, and otherwise the first bytes
// do.
func Detect(path string) (string, error) { return DetectNamed(path, "") }

// DetectNamed is Detect for a file whose name, when not empty, gives the
// extension in place of the last part of path, as session.open_items's
// name does.
func DetectNamed(path, name string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "inode/directory", nil
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("cannot open %s: it is not a regular file", path)
	}
	lower := strings.ToLower(cmp.Or(name, filepath.Base(path)))
	for _, e := range byExtension {
		if strings.HasSuffix(lower, e.ext) {
			return e.mime, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	return sniff(head[:n]), nil
}

// sniff is the type of content that starts with head.
func sniff(head []byte) string {
	if len(head) == 0 {
		return "text/plain"
	}
	for _, magic := range [][]byte{
		{0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf},
		{0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe},
	} {
		if bytes.HasPrefix(head, magic) {
			return "application/x-mach-o"
		}
	}
	if bytes.HasPrefix(head, []byte("\x7fELF")) {
		return "application/x-executable"
	}
	if bytes.HasPrefix(head, []byte("PK\x03\x04")) {
		return "application/zip"
	}
	if bytes.HasPrefix(head, []byte{0x1f, 0x8b}) {
		return "application/gzip"
	}
	if textual(head) {
		return "text/plain"
	}
	t := http.DetectContentType(head)
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = t[:i]
	}
	return t
}

// textual reports whether head reads as text: valid UTF-8, allowing a rune
// cut at the end, with no NUL or other control bytes but tab, newline,
// carriage return, form feed and escape.
func textual(head []byte) bool {
	for i := 0; i < len(head); {
		c := head[i]
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' && c != '\f' && c != 0x1b {
			return false
		}
		r, size := utf8.DecodeRune(head[i:])
		if r == utf8.RuneError && size == 1 {
			return len(head)-i < utf8.UTFMax && !utf8.FullRune(head[i:])
		}
		i += size
	}
	return true
}

// IsText reports whether a file of type mime shows as text.
func IsText(mime string) bool {
	switch mime {
	case "application/json", "application/xml", "application/yaml", "application/toml",
		"application/x-shellscript", "image/svg+xml":
		return true
	}
	return strings.HasPrefix(mime, "text/")
}

// Check answers viewer.open for items shown from index as Rex's viewer
// does: declined for an item at index of a kind it does not show, and an
// error, which the bridge sends as refused, for one it cannot show. Only the
// item at index has to exist.
func Check(items []Item, index int) (declined bool, err error) {
	if len(items) == 0 {
		return false, fmt.Errorf("there are no items to open")
	}
	if index < 0 || index >= len(items) {
		return false, fmt.Errorf("there is no item %d to open: the list has %d, counted from 0", index, len(items))
	}
	it := items[index]
	if it.Kind != "file" && it.Kind != "directory" {
		return true, nil
	}
	if !filepath.IsAbs(it.Path) {
		return false, fmt.Errorf("cannot open %s: its path is not absolute", it.Path)
	}
	st, err := os.Stat(it.Path)
	if err != nil {
		return false, fmt.Errorf("cannot open %s: %v", it.Path, err)
	}
	switch {
	case it.Kind == "directory" && !st.IsDir():
		return false, fmt.Errorf("cannot open %s: it is not a folder", it.Path)
	case it.Kind == "file" && !st.Mode().IsRegular():
		return false, fmt.Errorf("cannot open %s: it is not a regular file", it.Path)
	}
	return false, nil
}
