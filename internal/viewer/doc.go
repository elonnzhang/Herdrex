package viewer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // image sizes for the image view
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// maxRead is how much of a file the viewer reads.
const maxRead = 8 << 20

// maxArchiveBytes is how many decompressed bytes a gzipped tar may take to
// walk, and maxArchiveEntries how many entries it may list, so a zip bomb
// cannot stall the viewer.
const (
	maxArchiveBytes   = 64 << 20
	maxArchiveEntries = 10000
)

var (
	errArchiveTooLarge = errors.New("archive decompresses to more than 64 MiB")
	errTooManyEntries  = fmt.Errorf("archive holds more than %d entries", maxArchiveEntries)
)

// The views a document can show, by name as the header and the footer name
// them.
const (
	viewText    = "text"
	viewJSON    = "json"
	viewTable   = "table"
	viewHex     = "hex"
	viewInfo    = "info"
	viewImage   = "image"
	viewFolder  = "folder"
	viewArchive = "archive"
)

// An entry is one thing in a folder or an archive.
type entry struct {
	name  string // as listed: a folder's ends in /
	path  string // in a folder, the full path; in an archive, the name in it
	dir   bool
	size  int64
	mode  fs.FileMode
	mtime time.Time
}

// A doc is a file, folder or archive, read and ready to show.
type doc struct {
	name    string
	path    string
	mime    string
	size    int64
	mode    fs.FileMode
	mtime   time.Time
	err     error    // why it could not be read, shown instead
	data    []byte   // the bytes read, up to maxRead
	lines   []string // as text
	pretty  []string // as indented JSON
	rows    [][]string
	entries []entry
	imgW    int
	imgH    int
	// archive is the archive the doc was read from, for an entry of one.
	archive *doc
	// entryDocs caches the docs of entries stepped into below it.
	entryDocs map[string]*doc
	views     []string
}

// load reads item for showing.
func load(it Item) *doc {
	d := &doc{name: it.Title(), path: it.Path, mime: it.Mime}
	if !filepath.IsAbs(it.Path) {
		d.err = fmt.Errorf("cannot open %s: its path is not absolute", it.Path)
		d.views = []string{viewText}
		return d
	}
	st, err := os.Stat(it.Path)
	if err != nil {
		d.err = fmt.Errorf("cannot open %s: %v", d.name, err)
		d.views = []string{viewText}
		return d
	}
	d.size, d.mode, d.mtime = st.Size(), st.Mode(), st.ModTime()
	if st.IsDir() {
		d.mime = "inode/directory"
		d.entries, d.err = readFolder(it.Path)
		d.views = []string{viewFolder, viewInfo}
		return d
	}
	if !st.Mode().IsRegular() {
		d.err = fmt.Errorf("cannot open %s: it is not a regular file", d.name)
		d.views = []string{viewText}
		return d
	}
	if d.mime == "" {
		if d.mime, err = DetectNamed(it.Path, it.Name); err != nil {
			d.err = fmt.Errorf("cannot open %s: %v", d.name, err)
			d.views = []string{viewText}
			return d
		}
	}
	f, err := os.Open(it.Path)
	if err != nil {
		d.err = fmt.Errorf("cannot open %s: %v", d.name, err)
		d.views = []string{viewText}
		return d
	}
	defer f.Close()
	d.data, err = io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil {
		d.err = fmt.Errorf("cannot read %s: %v", d.name, err)
	}
	d.parse()
	return d
}

// loadBytes is the doc of data named name, such as an archive's entry.
func loadBytes(name string, data []byte, size int64, mode fs.FileMode, mtime time.Time) *doc {
	d := &doc{name: name, data: data, size: size, mode: mode, mtime: mtime}
	d.mime = mimeOfName(name)
	if d.mime == "" {
		d.mime = sniff(data[:min(len(data), 512)])
	}
	d.parse()
	return d
}

func mimeOfName(name string) string {
	lower := strings.ToLower(path.Base(name))
	for _, e := range byExtension {
		if strings.HasSuffix(lower, e.ext) {
			return e.mime
		}
	}
	return ""
}

// parse works out the views of d from its type and bytes.
func (d *doc) parse() {
	d.lines = splitLines(d.data)
	switch {
	case d.mime == "application/json":
		var buf bytes.Buffer
		if json.Indent(&buf, bytes.TrimSpace(d.data), "", "  ") == nil {
			d.pretty = splitLines(buf.Bytes())
			d.views = []string{viewJSON, viewText, viewHex}
			return
		}
		d.views = []string{viewText, viewHex}
	case d.mime == "text/csv" || d.mime == "text/tab-separated-values":
		r := csv.NewReader(bytes.NewReader(d.data))
		if d.mime == "text/tab-separated-values" {
			r.Comma = '\t'
		}
		r.FieldsPerRecord = -1
		r.LazyQuotes = true
		if rows, err := r.ReadAll(); err == nil && len(rows) > 0 {
			d.rows = rows
			d.views = []string{viewTable, viewText, viewHex}
			return
		}
		d.views = []string{viewText, viewHex}
	case d.mime == "application/zip" || d.mime == "application/x-tar" ||
		d.mime == "application/x-compressed-tar" || d.mime == "application/gzip" && strings.HasSuffix(d.name, ".tgz"):
		if entries, err := readArchive(d.mime, d.data); err == nil {
			d.entries = entries
			d.views = []string{viewArchive, viewText, viewHex}
			return
		}
		d.views = []string{viewInfo, viewText, viewHex}
	case strings.HasPrefix(d.mime, "image/"):
		if c, _, err := image.DecodeConfig(bytes.NewReader(d.data)); err == nil {
			d.imgW, d.imgH = c.Width, c.Height
			d.views = []string{viewImage, viewText, viewHex}
			return
		}
		d.views = []string{viewInfo, viewText, viewHex}
	case IsText(d.mime) || len(d.data) == 0:
		d.views = []string{viewText, viewHex}
	default:
		d.views = []string{viewInfo, viewText, viewHex}
	}
}

// splitLines is data's lines, with no empty line after a final newline.
func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}

// readFolder lists dir sorted by name, as Rex's viewer lists a folder.
func readFolder(dir string) ([]entry, error) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]entry, 0, len(des))
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			continue
		}
		e := entry{name: de.Name(), path: path.Join(dir, de.Name()), dir: info.IsDir(), size: info.Size(), mode: info.Mode(), mtime: info.ModTime()}
		if e.dir {
			e.name += "/"
		}
		out = append(out, e)
	}
	slices.SortStableFunc(out, func(a, b entry) int {
		return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
	})
	return out, nil
}

// readArchive lists a zip, tar or gzipped tar in the order it holds its
// entries.
func readArchive(mime string, data []byte) ([]entry, error) {
	if mime == "application/zip" {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, err
		}
		if len(zr.File) > maxArchiveEntries {
			return nil, errTooManyEntries
		}
		var out []entry
		for _, f := range zr.File {
			out = append(out, entry{name: f.Name, path: f.Name, dir: strings.HasSuffix(f.Name, "/"), size: int64(f.UncompressedSize64), mode: f.Mode(), mtime: f.Modified})
		}
		return out, nil
	}
	tr, closer, err := tarOf(mime, data)
	if err != nil {
		return nil, err
	}
	defer closer()
	var out []entry
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(out) >= maxArchiveEntries {
			return nil, errTooManyEntries
		}
		name := h.Name
		dir := h.Typeflag == tar.TypeDir
		if dir && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		out = append(out, entry{name: name, path: h.Name, dir: dir, size: h.Size, mode: h.FileInfo().Mode(), mtime: h.ModTime})
	}
}

func tarOf(mime string, data []byte) (*tar.Reader, func(), error) {
	if mime == "application/x-tar" {
		return tar.NewReader(bytes.NewReader(data)), func() {}, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	return tar.NewReader(&capReader{r: gz, max: maxArchiveBytes}), func() { gz.Close() }, nil
}

// capReader reads r but fails with errArchiveTooLarge once more than max
// bytes have come out of it.
type capReader struct {
	r   io.Reader
	n   int64
	max int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.n > c.max {
		return 0, errArchiveTooLarge
	}
	if rem := c.max - c.n + 1; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		return 0, errArchiveTooLarge
	}
	return n, err
}

// entryDoc is the doc of the archive entry e of a.
func (a *doc) entryDoc(e entry) *doc {
	if e.dir {
		return &doc{name: e.name, mime: "inode/directory", mode: e.mode, mtime: e.mtime, views: []string{viewInfo}}
	}
	var data []byte
	if a.mime == "application/zip" {
		zr, err := zip.NewReader(bytes.NewReader(a.data), int64(len(a.data)))
		if err == nil {
			for _, f := range zr.File {
				if f.Name == e.path {
					if rc, err := f.Open(); err == nil {
						data, _ = io.ReadAll(io.LimitReader(rc, maxRead))
						rc.Close()
					}
					break
				}
			}
		}
	} else if tr, closer, err := tarOf(a.mime, a.data); err == nil {
		for n := 0; ; n++ {
			h, err := tr.Next()
			if err != nil || n >= maxArchiveEntries {
				break
			}
			if h.Name == e.path {
				data, _ = io.ReadAll(io.LimitReader(tr, maxRead))
				break
			}
		}
		closer()
	}
	d := loadBytes(path.Base(e.path), data, e.size, e.mode, e.mtime)
	d.archive = a
	return d
}
