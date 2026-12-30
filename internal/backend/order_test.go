package backend

import (
	"maps"
	"slices"
	"testing"
)

func TestLongestRising(t *testing.T) {
	pos := map[string]int{"a": 0, "b": 1, "c": 2, "d": 3, "e": 4}
	for _, tc := range []struct {
		seq  []string
		want []string
	}{
		{[]string{"a", "b", "c", "d"}, []string{"a", "b", "c", "d"}},
		{[]string{"d", "a", "b", "c"}, []string{"a", "b", "c"}},
		{[]string{"b", "a", "d", "c"}, []string{"b", "d"}},
		{nil, nil},
		{[]string{"c"}, []string{"c"}},
		{[]string{"a", "d", "b", "c"}, []string{"a", "b", "c"}},
		{[]string{"e", "a", "b", "c", "d"}, []string{"a", "b", "c", "d"}},
		{[]string{"b", "c", "d", "e", "a"}, []string{"b", "c", "d", "e"}},
	} {
		got := slices.Sorted(maps.Keys(LongestRising(tc.seq, pos)))
		if !slices.Equal(got, tc.want) {
			t.Errorf("LongestRising(%v) = %v, want %v", tc.seq, got, tc.want)
		}
	}
}

func TestReorderList(t *testing.T) {
	order := []string{"a", "b", "c"}
	for _, tc := range []struct {
		id, before string
		want       []string
		ok         bool
	}{
		{"c", "a", []string{"c", "a", "b"}, true},
		{"a", "", []string{"b", "c", "a"}, true},
		{"b", "b", []string{"a", "b", "c"}, true},
		{"a", "c", []string{"b", "a", "c"}, true},
		{"x", "", []string{"a", "b", "c"}, false},
		{"a", "x", []string{"a", "b", "c"}, false},
	} {
		got, ok := ReorderList(order, tc.id, tc.before)
		if !slices.Equal(got, tc.want) || ok != tc.ok {
			t.Errorf("ReorderList(%v, %q, %q) = %v, %v, want %v, %v", order, tc.id, tc.before, got, ok, tc.want, tc.ok)
		}
	}
	if !slices.Equal(order, []string{"a", "b", "c"}) {
		t.Errorf("ReorderList changed its input: %v", order)
	}
}

func TestStepIdx(t *testing.T) {
	for _, tc := range []struct {
		i, d, n int
		wrap    bool
		want    int
	}{
		{0, 1, 3, false, 1},
		{2, 1, 3, false, 2},
		{2, 1, 3, true, 0},
		{0, -1, 3, true, 2},
		{0, -1, 3, false, 0},
		{1, -5, 3, true, 2},
		{0, 1, 0, true, 0},
	} {
		if got := StepIdx(tc.i, tc.d, tc.n, tc.wrap); got != tc.want {
			t.Errorf("StepIdx(%d, %d, %d, %v) = %d, want %d", tc.i, tc.d, tc.n, tc.wrap, got, tc.want)
		}
	}
}

// For every ordering of six sessions, compare with exhaustive enumeration.
// Try earlier items first so ties select the same move events as before.
func TestLongestRisingTies(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f"}
	pos := map[string]int{"a": 0, "b": 1, "c": 2, "d": 3, "e": 4, "f": 5}
	var permute func(int)
	permute = func(i int) {
		if i < len(ids) {
			for j := i; j < len(ids); j++ {
				ids[i], ids[j] = ids[j], ids[i]
				permute(i + 1)
				ids[i], ids[j] = ids[j], ids[i]
			}
			return
		}
		var best []string
		for mask := 1<<len(ids) - 1; mask > 0; mask-- {
			var run []string
			for j, id := range ids {
				if mask&(1<<(len(ids)-1-j)) != 0 {
					run = append(run, id)
				}
			}
			if len(run) > len(best) && slices.IsSorted(run) {
				best = run
			}
		}
		got := slices.Sorted(maps.Keys(LongestRising(ids, pos)))
		if !slices.Equal(got, best) {
			t.Fatalf("order %v: kept %v, want %v", ids, got, best)
		}
	}
	permute(0)
}
