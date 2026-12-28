package viewer

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// multiFilteredItems returns files for the given names and a viewer on them,
// filtered to "match" so that the matching items are match-one.txt (1) and
// match-two.txt (3), with hidden items at 0, 2 and 4.
func multiFilteredViewer(t *testing.T, at int) *Viewer {
	t.Helper()
	d := t.TempDir()
	names := []string{"head.txt", "match-one.txt", "middle.txt", "match-two.txt", "tail.txt"}
	items := make([]Item, len(names))
	for i, name := range names {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte("CONTENT-"+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		items[i] = Item{Kind: "file", Path: p}
	}
	v := New(items, at)
	if _, _, err := v.Do("filter", json.RawMessage(`{"text":"match"}`)); err != nil {
		t.Fatal(err)
	}
	if v.filter != "match" {
		t.Fatalf("filter = %q, want match", v.filter)
	}
	return v
}

func titleIs(t *testing.T, v *Viewer, want string) {
	t.Helper()
	if got := v.Title(); got != want {
		t.Fatalf("title = %q, want %q (index %d)", got, want, v.index)
	}
}

func conflictReason(err error) string {
	var ce *ErrConflict
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

// With a filter active and the current item filtered out, select_next and
// select_previous move to the next or previous matching item relative to the
// current index, and report no such item at the ends.
func TestFilteredSelectHiddenCurrent(t *testing.T) {
	t.Run("before first match", func(t *testing.T) {
		v := multiFilteredViewer(t, 0)
		titleIs(t, v, "head.txt")

		var ce *ErrConflict
		_, _, err := v.Do("select_previous", nil)
		if !errors.As(err, &ce) || ce.Reason != "This is the first item." {
			t.Fatalf("select_previous before first match = %v, want first item conflict", err)
		}
		titleIs(t, v, "head.txt")

		if _, _, err := v.Do("select_next", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-one.txt")

		// select_previous from a matching item still works relative to it.
		v = multiFilteredViewer(t, 0)
		if _, _, err := v.Do("select_next", nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := v.Do("select_previous", nil); !errors.As(err, &ce) || ce.Reason != "This is the first item." {
			t.Fatalf("select_previous at first match = %v", err)
		}
		titleIs(t, v, "match-one.txt")
	})

	t.Run("between matches", func(t *testing.T) {
		v := multiFilteredViewer(t, 2)
		titleIs(t, v, "middle.txt")

		if _, _, err := v.Do("select_previous", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-one.txt")

		v = multiFilteredViewer(t, 2)
		if _, _, err := v.Do("select_next", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-two.txt")
	})

	t.Run("after last match", func(t *testing.T) {
		v := multiFilteredViewer(t, 4)
		titleIs(t, v, "tail.txt")

		var ce *ErrConflict
		_, _, err := v.Do("select_next", nil)
		if !errors.As(err, &ce) || ce.Reason != "This is the last item." {
			t.Fatalf("select_next after last match = %v, want last item conflict", err)
		}
		titleIs(t, v, "tail.txt")

		if _, _, err := v.Do("select_previous", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-two.txt")
	})
}

// With a hidden current item, select_first and select_last jump to the ends of
// the filtered list.
func TestFilteredSelectFirstLastHiddenCurrent(t *testing.T) {
	for _, at := range []int{0, 2, 4} {
		v := multiFilteredViewer(t, at)
		if _, _, err := v.Do("select_first", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-one.txt")

		v = multiFilteredViewer(t, at)
		if _, _, err := v.Do("select_last", nil); err != nil {
			t.Fatal(err)
		}
		titleIs(t, v, "match-two.txt")
	}
}

// With a hidden current item, the [ ] { } keys move through the filtered list
// relative to the current index and clamp at its ends.
func TestFilteredStepKeysHiddenCurrent(t *testing.T) {
	t.Run("before first match", func(t *testing.T) {
		v := multiFilteredViewer(t, 0)
		v.Key("[")
		titleIs(t, v, "head.txt")
		v.Key("]")
		titleIs(t, v, "match-one.txt")
		v.Key("{")
		titleIs(t, v, "match-one.txt")
		v.Key("}")
		titleIs(t, v, "match-two.txt")
	})

	t.Run("between matches", func(t *testing.T) {
		v := multiFilteredViewer(t, 2)
		v.Key("[")
		titleIs(t, v, "match-one.txt")

		v = multiFilteredViewer(t, 2)
		v.Key("]")
		titleIs(t, v, "match-two.txt")

		v = multiFilteredViewer(t, 2)
		v.Key("{")
		titleIs(t, v, "match-one.txt")

		v = multiFilteredViewer(t, 2)
		v.Key("}")
		titleIs(t, v, "match-two.txt")
	})

	t.Run("after last match", func(t *testing.T) {
		v := multiFilteredViewer(t, 4)
		v.Key("]")
		titleIs(t, v, "tail.txt")
		v.Key("[")
		titleIs(t, v, "match-two.txt")
	})

	t.Run("at first match", func(t *testing.T) {
		v := multiFilteredViewer(t, 1)
		v.Key("[")
		titleIs(t, v, "match-one.txt")
		v.Key("]")
		titleIs(t, v, "match-two.txt")
		v.Key("]")
		titleIs(t, v, "match-two.txt")
	})
}
