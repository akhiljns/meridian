package engine

import (
	"cmp"
	"container/heap"
	"slices"
	"sort"
	"strings"
)

// IDs may contain '/', so two distinct paths can have the same key.
// Preserve DFS order in that case, as a stable sort would.
type rankedPath struct {
	Path
	key   string
	order int
}

func comparePaths(p, q rankedPath) int {
	if p.Score != q.Score {
		return cmp.Compare(q.Score, p.Score)
	}
	if p.key != q.key {
		return cmp.Compare(p.key, q.key)
	}
	return cmp.Compare(p.order, q.order)
}

// pathHeap keeps the worst retained leaf at the root.
type pathHeap []rankedPath

func (h pathHeap) Len() int           { return len(h) }
func (h pathHeap) Less(i, j int) bool { return comparePaths(h[i], h[j]) > 0 }
func (h pathHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *pathHeap) Push(x any)        { *h = append(*h, x.(rankedPath)) }
func (h *pathHeap) Pop() any {
	last := len(*h) - 1
	p := (*h)[last]
	*h = (*h)[:last]
	return p
}

func (h *pathHeap) consider(ids []string, score float64, order, limit int) {
	p := rankedPath{Path: Path{Score: score}, key: strings.Join(ids, "/"), order: order}
	if len(*h) < limit {
		p.IDs = slices.Clone(ids)
		*h = append(*h, p)
	} else if comparePaths(p, (*h)[0]) < 0 {
		old := heap.Pop(h).(rankedPath)
		p.IDs = append(old.IDs[:0], ids...)
		heap.Push(h, p)
	}
}

func (e *Engine) collectPaths(forest []*TreeNode, leaves int, hasNaN bool) []Path {
	if leaves == 0 {
		return nil
	}
	limit := e.settings.MaxPaths
	// Traversal order is already close to ranked order, and a heap scrambles
	// it. Unless the limit discards most leaves, sorting them all is cheaper.
	// A NaN breaks both the subtree bound and the heap ordering, so it also
	// needs every leaf.
	if hasNaN || limit > leaves/4 {
		limit = leaves
	}
	best := make(pathHeap, 0, min(limit, leaves))
	var order int
	var ids []string
	var walk func([]*TreeNode)
	walk = func(nodes []*TreeNode) {
		for _, t := range nodes {
			// Siblings are sorted by Best, an upper bound on every leaf
			// below them. Equal scores can still win on the path key.
			if len(best) == limit && t.Best < best[0].Score {
				break
			}
			ids = append(ids, t.ID)
			if len(t.Children) > 0 {
				walk(t.Children)
			} else {
				order++
				best.consider(ids, t.PathScore, order, limit)
				if order == limit && limit < leaves {
					heap.Init(&best)
				}
			}
			ids = ids[:len(ids)-1]
		}
	}
	walk(forest)
	if hasNaN {
		// Match the original stable sort, which leaves NaN where it lands.
		sort.SliceStable(best, func(i, j int) bool {
			if best[i].Score != best[j].Score {
				return best[i].Score > best[j].Score
			}
			return best[i].key < best[j].key
		})
	} else {
		slices.SortFunc(best, comparePaths)
	}
	best = best[:min(len(best), e.settings.MaxPaths)]
	paths := make([]Path, len(best))
	for i, p := range best {
		paths[i] = p.Path
	}
	return paths
}
