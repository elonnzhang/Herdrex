package backend

import (
	"slices"
	"sort"
)

// LongestRising is the longest run of seq, in order, whose positions in pos
// rise: the items a reorder can leave where they are.
func LongestRising(seq []string, pos map[string]int) map[string]bool {
	// Work backwards. heads[k] is the largest position that can start
	// a rising sequence of length k+1 in the suffix. The heads decrease,
	// so one binary search gives the length starting at each item.
	length := make([]int, len(seq))
	heads := make([]int, 0, len(seq))
	for i, id := range slices.Backward(seq) {
		p := pos[id]
		k := sort.Search(len(heads), func(j int) bool { return heads[j] <= p })
		if k == len(heads) {
			heads = append(heads, p)
		} else {
			heads[k] = p
		}
		length[i] = k + 1
	}

	// Take the first possible item at each step. Ties must keep the
	// same sessions in place, or clients see different move events.
	left := len(heads)
	keep := make(map[string]bool, left)
	var last int
	for i, id := range seq {
		if length[i] == left && (left == len(heads) || pos[id] > last) {
			keep[id] = true
			last = pos[id]
			left--
		}
	}
	return keep
}

// ReorderList moves id before before, or to the end when before is empty. It
// reports false, and returns order, when either is not in order.
func ReorderList(order []string, id, before string) ([]string, bool) {
	if !slices.Contains(order, id) {
		return order, false
	}
	if before != "" && !slices.Contains(order, before) {
		return order, false
	}
	if id == before {
		return slices.Clone(order), true
	}
	out := make([]string, 0, len(order))
	for _, x := range order {
		if x != id {
			out = append(out, x)
		}
	}
	if before == "" {
		return append(out, id), true
	}
	idx := slices.Index(out, before)
	if idx < 0 {
		return append(out, id), true
	}
	return slices.Insert(out, idx, id), true
}

// StepIdx steps index i by d through n items, wrapping around or stopping at
// the ends.
func StepIdx(i, d, n int, wrap bool) int {
	if n == 0 {
		return 0
	}
	j := i + d
	if j < 0 || j >= n {
		if !wrap {
			return i
		}
		j = (j%n + n) % n
	}
	return j
}
