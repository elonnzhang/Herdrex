package backend

import (
	"slices"
)

// LongestRising is the longest run of seq, in order, whose positions in pos
// rise: the items a reorder can leave where they are.
func LongestRising(seq []string, pos map[string]int) map[string]bool {
	n := len(seq)
	length, prev := make([]int, n), make([]int, n)
	best := -1
	for i := range seq {
		length[i], prev[i] = 1, -1
		for j := range i {
			if pos[seq[j]] < pos[seq[i]] && length[j]+1 > length[i] {
				length[i], prev[i] = length[j]+1, j
			}
		}
		if best < 0 || length[i] > length[best] {
			best = i
		}
	}
	keep := map[string]bool{}
	for i := best; i >= 0; i = prev[i] {
		keep[seq[i]] = true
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
