package viewer

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func filterFolder(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, name := range []string{"alpha.txt", "beta.txt", "gamma.txt"} {
		if err := os.WriteFile(filepath.Join(d, name), []byte("CONTENT-"+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(d, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "sub", "delta.txt"), []byte("CONTENT-delta.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

// Filtering a folder keeps the currently shown file when its name does not
// match, and clearing the filter keeps it selected.
func TestFilterKeepsCurrentEntry(t *testing.T) {
	d := filterFolder(t)
	v := New([]Item{{Kind: "directory", Path: d}}, 0)
	v.Key("]")
	v.Key("]")
	if v.Title() != "beta.txt" {
		t.Fatalf("title = %q, want beta.txt", v.Title())
	}
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"alpha"}`)); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("after filter title = %q, want beta.txt", v.Title())
	}
	got := screen(v, 90, 14)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "CONTENT-beta.txt") {
		t.Fatalf("filter changed the shown content:\n%s", joined)
	}
	for _, row := range got {
		if list, _, ok := strings.Cut(row, "│"); ok {
			if strings.Contains(list, "gamma.txt") || strings.Contains(list, "beta.txt") {
				t.Errorf("list still shows an entry that does not match: %q", list)
			}
		}
	}
	if !strings.Contains(joined, "alpha.txt") {
		t.Errorf("list does not show the matching entry:\n%s", joined)
	}

	if _, _, err := v.Do("clear_filter", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("after clear_filter title = %q, want beta.txt", v.Title())
	}
	if _, _, err := v.Do("select_next", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "gamma.txt" {
		t.Fatalf("select_next after clear_filter = %q, want gamma.txt", v.Title())
	}
}

// When the shown entry still matches, its index follows the filtered list.
func TestFilterSyncsSelectedIndex(t *testing.T) {
	d := filterFolder(t)
	v := New([]Item{{Kind: "directory", Path: d}}, 0)
	v.Key("]")
	v.Key("]") // beta
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"beta"}`)); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("title = %q, want beta.txt", v.Title())
	}
	if got := screen(v, 90, 14)[0]; !strings.Contains(got, "1 of 1") {
		t.Errorf("header = %q, want 1 of 1", got)
	}
	if _, _, err := v.Do("select_next", nil); err == nil {
		t.Error("select_next at the only filtered entry did not fail")
	}
	if _, _, err := v.Do("clear_filter", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.Do("select_previous", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "alpha.txt" {
		t.Fatalf("select_previous after clear_filter = %q, want alpha.txt", v.Title())
	}
}

// Escape clears the filter and keeps the current file selected.
func TestEscapeClearsFilterKeepingEntry(t *testing.T) {
	d := filterFolder(t)
	v := New([]Item{{Kind: "directory", Path: d}}, 0)
	v.Key("]")
	v.Key("]") // beta
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"gamma"}`)); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("title after filter = %q, want beta.txt", v.Title())
	}
	if v.Key("escape") {
		t.Fatal("escape closed the viewer while a filter was active")
	}
	if v.filter != "" {
		t.Fatalf("filter = %q, want empty after escape", v.filter)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("title after escape = %q, want beta.txt", v.Title())
	}
	if _, _, err := v.Do("select_previous", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "alpha.txt" {
		t.Fatalf("select_previous after escape = %q, want alpha.txt", v.Title())
	}
}

// Typing a filter keeps the current file, takes spaces, and ctrl-c cancels
// instead of typing q or closing.
func TestTypingFilterKeys(t *testing.T) {
	d := filterFolder(t)
	v := New([]Item{{Kind: "directory", Path: d}}, 0)
	v.Key("]")
	v.Key("]") // beta
	v.Key("/")
	v.Key("a")
	v.Key("l")
	if v.filter != "al" {
		t.Fatalf("filter after typing al = %q", v.filter)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("typing filter changed the shown file to %q", v.Title())
	}
	v.Key("space")
	if v.filter != "al " {
		t.Fatalf("filter after space = %q, want %q", v.filter, "al ")
	}
	if v.Key("ctrl+c") {
		t.Fatal("ctrl+c closed the viewer while typing a filter")
	}
	if v.typing || v.filter != "" {
		t.Fatalf("ctrl+c left typing=%v filter=%q, want false and empty", v.typing, v.filter)
	}
	if v.Title() != "beta.txt" {
		t.Fatalf("ctrl+c changed the shown file to %q", v.Title())
	}
	if _, _, err := v.Do("select_previous", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "alpha.txt" {
		t.Fatalf("select_previous after cancel = %q, want alpha.txt", v.Title())
	}
	if !v.Key("ctrl+c") {
		t.Fatal("ctrl+c in normal mode did not close the viewer")
	}
}

// Entering a folder clears the filter of the folder it came from.
func TestEnterFolderClearsFilter(t *testing.T) {
	d := filterFolder(t)
	v := New([]Item{{Kind: "directory", Path: d}}, 0)
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"sub"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.Do("open_entry", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.Do("open_entry", nil); err != nil {
		t.Fatal(err)
	}
	if v.filter != "" {
		t.Fatalf("filter after entering sub = %q, want empty", v.filter)
	}
	got := screen(v, 90, 14)
	if !strings.Contains(strings.Join(got, "\n"), "delta.txt") {
		t.Fatalf("sub folder should list all entries:\n%s", strings.Join(got, "\n"))
	}
}

// Filtering several items filters the list and navigation over the matches
// while leaving the shown item unchanged.
func TestMultiItemFilter(t *testing.T) {
	d := stamped(t)
	items := []Item{
		{Kind: "file", Path: d + "/a.txt"},
		{Kind: "file", Path: d + "/t.csv"},
		{Kind: "file", Path: d + "/notes.md"},
	}
	v := New(items, 1)
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"md"}`)); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "t.csv" {
		t.Fatalf("filter changed the shown item to %q", v.Title())
	}
	joined := strings.Join(screen(v, 90, 14), "\n")
	if !strings.Contains(joined, "notes.md") {
		t.Errorf("filtered list lost notes.md:\n%s", joined)
	}
	for _, row := range screen(v, 90, 14) {
		if list, _, ok := strings.Cut(row, "│"); ok && strings.Contains(list, "a.txt") {
			t.Errorf("filtered list still shows a.txt: %q", list)
		}
	}
	if _, _, err := v.Do("select_next", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "notes.md" {
		t.Fatalf("select_next under filter = %q, want notes.md", v.Title())
	}
	_, _, err := v.Do("select_next", nil)
	var ce *ErrConflict
	if !errors.As(err, &ce) || ce.Reason != "This is the last item." {
		t.Fatalf("select_next at last filtered item = %v", err)
	}
	if v.filter != "md" {
		t.Fatalf("select_next cleared the filter to %q", v.filter)
	}
	if _, _, err := v.Do("clear_filter", nil); err != nil {
		t.Fatal(err)
	}
	if v.Title() != "notes.md" {
		t.Fatalf("clear_filter changed the item to %q", v.Title())
	}

	// No matches: the shown item stays and stepping reports there is nothing.
	u := New(items, 0)
	if _, _, err := u.Do("filter", json.RawMessage(`{"text":"zzz"}`)); err != nil {
		t.Fatal(err)
	}
	if u.Title() != "a.txt" {
		t.Fatalf("filter with no matches changed the item to %q", u.Title())
	}
	_, _, err = u.Do("select_next", nil)
	if !errors.As(err, &ce) || ce.Reason != "This is the last item." {
		t.Fatalf("select_next with no matches = %v", err)
	}
}

// Stepping into a folder or archive entry reuses the entry's document
// instead of reading and decompressing it for every screen.
func TestEntryDocCached(t *testing.T) {
	d := stamped(t)
	v := open(t, d, "dir")
	v.Key("]") // one.txt
	if a, b := v.shown(), v.shown(); a != b {
		t.Error("folder entry doc was read again on each call")
	}

	av := open(t, d, "arc.tar.gz")
	av.Key("]")
	av.Key("]") // dir/one.txt
	if a, b := av.shown(), av.shown(); a != b {
		t.Error("archive entry doc was decompressed again on each call")
	}
}
