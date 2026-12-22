package engine_test

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/akhiljns/meridian/engine"
	"github.com/akhiljns/meridian/graph"
)

// Reference ranking deliberately visits every leaf and uses a stable full sort.
func exhaustivePaths(forest []*engine.TreeNode, limit int) []engine.Path {
	var paths []engine.Path
	var visit func(*engine.TreeNode, []string)
	visit = func(n *engine.TreeNode, prefix []string) {
		ids := append(prefix, n.ID)
		if len(n.Children) == 0 {
			paths = append(paths, engine.Path{IDs: slices.Clone(ids), Score: n.PathScore})
		}
		for _, child := range n.Children {
			visit(child, ids)
		}
	}
	for _, root := range forest {
		visit(root, nil)
	}
	sort.SliceStable(paths, func(i, j int) bool {
		if paths[i].Score != paths[j].Score {
			return paths[i].Score > paths[j].Score
		}
		return strings.Join(paths[i].IDs, "/") < strings.Join(paths[j].IDs, "/")
	})
	return paths[:min(limit, len(paths))]
}

func TestRankedPathsMatchExhaustive(t *testing.T) {
	// The highest prefix can lead to a lower-ranked leaf. "a/b" and
	// ["a", "b"] collide on the joined key, and "a!" sorts before "a/b".
	doc := &graph.Document{
		Name: "paths", Version: "1",
		Nodes: []graph.Node{
			nd("high", true, "20"), nd("low", false, "-16"),
			nd("a", true, "5"), nd("b", false, "0"),
			nd("a/b", true, "5"), nd("a!", true, "5"),
			nd("mid", true, "3"), nd("end", false, "6"),
		},
		Edges: []graph.Edge{next("high", "low"), next("a", "b"), next("mid", "end")},
	}
	// Enough extra leaves for small limits to discard most of them.
	for i := range 28 {
		doc.Nodes = append(doc.Nodes, nd(fmt.Sprintf("t%02d", 27-i), true, strconv.Itoa(3+i%3)))
	}
	for _, agg := range []string{graph.AggSum, graph.AggMean, graph.AggMax} {
		doc.Settings = graph.Settings{DepthDiscount: 1, MinScore: -20, Aggregate: agg}
		var unbounded *engine.Result
		for _, limit := range []int{100, 1, 2, 3, 5, 7, 8, 9, 31, 32, 33} {
			doc.Settings.MaxPaths = limit
			got := eval(t, compile(t, doc), nil)
			if unbounded == nil {
				unbounded = got
			}
			want := exhaustivePaths(unbounded.Forest, limit)
			if !reflect.DeepEqual(got.Paths, want) {
				t.Fatalf("%s limit %d: got %+v, want %+v", agg, limit, got.Paths, want)
			}
			if !reflect.DeepEqual(got.Forest, unbounded.Forest) || !reflect.DeepEqual(got.Trace, unbounded.Trace) {
				t.Fatalf("%s limit %d changed the forest or trace", agg, limit)
			}
		}
	}
}

// A finite discount can still overflow at depth two. The existing evaluator
// returns the resulting NaN to Go callers. Keep the original leaf order.
func TestPathOrderAfterOverflow(t *testing.T) {
	doc := &graph.Document{
		Name: "overflow", Version: "1",
		Settings: graph.Settings{DepthDiscount: 1e200},
		Nodes: []graph.Node{
			nd("root", true, "1"), nd("middle", false, "1"),
			nd("zero", false, "0"), nd("other", true, "20"),
		},
		Edges: []graph.Edge{next("root", "middle"), next("middle", "zero")},
	}
	for i := range 20 {
		doc.Nodes = append(doc.Nodes, nd(fmt.Sprintf("t%02d", i), true, strconv.Itoa(i+1)))
	}
	for _, limit := range []int{1, 2, 5, 22} {
		doc.Settings.MaxPaths = limit
		r := eval(t, compile(t, doc), nil)
		want := exhaustivePaths(r.Forest, limit)
		if len(r.Paths) != len(want) {
			t.Fatalf("limit %d: got %d paths, want %d", limit, len(r.Paths), len(want))
		}
		for i, path := range want {
			got := r.Paths[i]
			if !slices.Equal(got.IDs, path.IDs) || cmp.Compare(got.Score, path.Score) != 0 {
				t.Fatalf("limit %d, path %d: got %v, want %v", limit, i, got, path)
			}
		}
	}
}
