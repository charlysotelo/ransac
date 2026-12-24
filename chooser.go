package ransac

import (
	"iter"
	"math/rand"
	"slices"
)

// RandomGonumChooser yields uniformly random combinations of K distinct
// indices out of N, each sorted in ascending order.
// Note that it may yield the same combination multiple times.
// It uses math/rand's global generator. The name is kept for compatibility.
func RandomGonumChooser(N, K uint) iter.Seq[[]int] {
	return randomChooser(N, K, nil)
}

// randomChooser is RandomGonumChooser drawing from r, or from math/rand's
// global generator when r is nil
func randomChooser(N, K uint, r *rand.Rand) iter.Seq[[]int] {
	intn := rand.Intn
	if r != nil {
		intn = r.Intn
	}
	return func(yield func([]int) bool) {
		if K > N {
			return
		}
		for {
			if !yield(randomCombination(int(N), int(K), intn)) {
				return
			}
		}
	}
}

// randomCombination picks k distinct indices in [0, n) uniformly at random
// using Robert Floyd's sampling algorithm
func randomCombination(n, k int, intn func(int) int) []int {
	result := make([]int, 0, k)
	chosen := make(map[int]struct{}, k)
	for j := n - k; j < n; j++ {
		t := intn(j + 1)
		if _, ok := chosen[t]; ok {
			t = j
		}
		chosen[t] = struct{}{}
		result = append(result, t)
	}
	slices.Sort(result)
	return result
}
