package knowledge

import "sort"

// scoredItem is a search candidate ranked by score, ties broken by ID so
// results are deterministic regardless of map iteration order.
type scoredItem[T any] struct {
	score float64
	id    string
	item  T
}

func rankedBefore[T any](left, right scoredItem[T]) bool {
	if left.score == right.score {
		return left.id < right.id
	}
	return left.score > right.score
}

// topScored returns the best limit items in rank order. For small limits it
// keeps a bounded min-heap instead of sorting every candidate. The input
// slice is reused.
func topScored[T any](items []scoredItem[T], limit int) []scoredItem[T] {
	if limit <= 0 {
		return items[:0]
	}
	if len(items) > limit && limit*8 < len(items) {
		heap := items[:0:0]
		heap = append(heap, items[:limit]...)
		// Build a heap whose root is the worst kept item.
		for n := limit/2 - 1; n >= 0; n-- {
			siftDownWorst(heap, n)
		}
		for _, item := range items[limit:] {
			if rankedBefore(item, heap[0]) {
				heap[0] = item
				siftDownWorst(heap, 0)
			}
		}
		items = heap
	}
	sort.Slice(items, func(a, b int) bool { return rankedBefore(items[a], items[b]) })
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

// siftDownWorst restores the heap property where every parent ranks after
// (is worse than) its children.
func siftDownWorst[T any](heap []scoredItem[T], n int) {
	for {
		worst := n
		left, right := 2*n+1, 2*n+2
		if left < len(heap) && rankedBefore(heap[worst], heap[left]) {
			worst = left
		}
		if right < len(heap) && rankedBefore(heap[worst], heap[right]) {
			worst = right
		}
		if worst == n {
			return
		}
		heap[n], heap[worst] = heap[worst], heap[n]
		n = worst
	}
}
