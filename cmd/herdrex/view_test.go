package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/elonnzhang/herdrex/internal/backend"
	"github.com/elonnzhang/herdrex/internal/viewer"
)

// The items session.open_items leaves beside the control socket carry the
// name, kind and detected type of each item; the viewer shows them, and
// removes the file.
func TestViewItemsReadsManifest(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(a, []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "viewer.sock")
	items := []viewer.Item{
		{Kind: "file", Name: "x.json", Path: a, Mime: "application/json"},
		{Kind: "file", Name: "later.txt", Path: filepath.Join(dir, "later.txt")},
	}
	data, _ := json.Marshal(backend.ViewerManifest{Items: items, Index: 1})
	if err := os.WriteFile(backend.OpenItemsFile(sock), data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, index, err := viewItems(nil, sock, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if index != 1 || !slices.Equal(got, items) {
		t.Fatalf("viewItems = %+v, index %d; want %+v, index 1", got, index, items)
	}
	if _, err := os.Stat(backend.OpenItemsFile(sock)); !os.IsNotExist(err) {
		t.Errorf("the items file is still there: %v", err)
	}

	// The name and type reach the display: a.txt named x.json shows as JSON
	// under that name.
	v := viewer.New(got[:1], 0)
	if v.Title() != "x.json" {
		t.Errorf("title = %q, want x.json", v.Title())
	}
	body := strings.Join(v.Screen(90, 14), "\n")
	if !strings.Contains(body, `"a": 1`) || strings.Contains(body, `{"a":1}`) {
		t.Errorf("a.txt named x.json did not show as JSON:\n%s", body)
	}

	// An explicit --index wins over the file's.
	if err := os.WriteFile(backend.OpenItemsFile(sock), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, index, err := viewItems(nil, sock, 0, false); err != nil || index != 1 {
		t.Errorf("viewItems with the file's index = %d, %v; want 1", index, err)
	}
}

// Running view directly still takes file paths, made absolute, with a folder
// marked as one.
func TestViewItemsFromArgs(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(a, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	items, index, err := viewItems([]string{a, dir}, "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []viewer.Item{{Kind: "file", Path: a}, {Kind: "directory", Path: dir}}
	if index != 0 || !slices.Equal(items, want) {
		t.Errorf("viewItems = %+v, index %d; want %+v", items, index, want)
	}
	// A missing items file falls back to the paths, kept as the bridge sent them.
	sock := filepath.Join(dir, "missing.sock")
	items, _, err = viewItems([]string{"relative.txt"}, sock, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Path != "relative.txt" {
		t.Errorf("viewItems without a manifest = %+v, want the path as given", items)
	}
	// A corrupt manifest is an error, not a silently wrong view.
	if err := os.WriteFile(backend.OpenItemsFile(sock), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := viewItems(nil, sock, 0, false); err == nil {
		t.Error("a corrupt items file was accepted")
	}
}
