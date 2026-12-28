package viewer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// zeroReader reads zeros forever.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// gzipTar writes a gzipped tar holding entryCount empty entries and one
// entry of bodySize zero bytes.
func gzipTar(t *testing.T, entryCount int, bodySize int64) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for i := 0; i < entryCount; i++ {
		h := &tar.Header{Name: fmt.Sprintf("f%d", i), Typeflag: tar.TypeReg, Mode: 0o644}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if bodySize > 0 {
		h := &tar.Header{Name: "big", Typeflag: tar.TypeReg, Mode: 0o644, Size: bodySize}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if n, err := io.CopyN(tw, zeroReader{}, bodySize); err != nil || n != bodySize {
			t.Fatalf("writing %d zero bytes: %d, %v", bodySize, n, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A tar with more entries than the limit is refused instead of listed.
func TestArchiveEntryLimit(t *testing.T) {
	data := gzipTar(t, maxArchiveEntries+1, 0)
	if _, err := readArchive("application/x-compressed-tar", data); !errors.Is(err, errTooManyEntries) {
		t.Fatalf("readArchive with %d entries = %v, want errTooManyEntries", maxArchiveEntries+1, err)
	}
}

// A gzip bomb is refused after the decompressed byte limit instead of being
// read without end.
func TestArchiveDecompressionLimit(t *testing.T) {
	size := int64(maxArchiveBytes) + 1<<20
	data := gzipTar(t, 0, size)
	if _, err := readArchive("application/x-compressed-tar", data); !errors.Is(err, errArchiveTooLarge) {
		t.Fatalf("readArchive of %d zero bytes decompressed = %v, want errArchiveTooLarge", size, err)
	}

	p := filepath.Join(t.TempDir(), "bomb.tar.gz")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	v := New([]Item{{Kind: "file", Path: p}}, 0)
	got := screen(v, 90, 14)
	if !strings.HasSuffix(got[0], "info") {
		t.Fatalf("bomb header = %q, want info view", got[0])
	}
}

// An item's name decides its type, for the item shown at first and for one
// selected later: a.txt named x.json shows as JSON both ways.
func TestLoadDetectsTypeFromItemName(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(p, []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	named := []Item{{Kind: "file", Path: p}, {Kind: "file", Name: "x.json", Path: p}}
	checkJSON := func(t *testing.T, v *Viewer) {
		t.Helper()
		rows := screen(v, 90, 14)
		if !strings.Contains(rows[0], "x.json") {
			t.Errorf("header = %q, want x.json", rows[0])
		}
		if body := strings.Join(rows, "\n"); !strings.Contains(body, `"a": 1`) {
			t.Errorf("screen is not the pretty JSON:\n%s", body)
		}
	}
	t.Run("index", func(t *testing.T) {
		checkJSON(t, New(named[1:], 0))
	})
	t.Run("selected non-index", func(t *testing.T) {
		v := New(named, 0)
		rows := screen(v, 90, 14)
		if body := strings.Join(rows, "\n"); !strings.Contains(body, `{"a":1}`) {
			t.Fatalf("index 0 screen is not plain text:\n%s", body)
		}
		v.Key("]")
		checkJSON(t, v)
	})
	t.Run("opened non-index", func(t *testing.T) {
		v := New(named[:1], 0)
		v.Open(named, 1)
		checkJSON(t, v)
	})
}
