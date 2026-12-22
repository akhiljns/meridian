package engine_test

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/akhiljns/meridian/engine"
	"github.com/akhiljns/meridian/graph"
	"github.com/akhiljns/meridian/meridiantest"
)

func creditGraph(b *testing.B) *graph.Document {
	b.Helper()
	f, err := os.Open("../examples/credit/graph.json")
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	doc, err := graph.Parse(f)
	if err != nil {
		b.Fatal(err)
	}
	return doc
}

func BenchmarkCompileCredit(b *testing.B) {
	doc := creditGraph(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := engine.Compile(doc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEvaluate(b *testing.B) {
	b.Run("Small", func(b *testing.B) {
		doc := &graph.Document{Name: "simple", Version: "1",
			Nodes: []graph.Node{nd("a", true, "4"), nd("b", true, "3"), nd("c", false, "2")},
			Edges: []graph.Edge{next("a", "c"), next("b", "c")},
		}
		benchmarkEvaluate(b, doc, nil)
	})
	b.Run("Credit", func(b *testing.B) {
		doc := creditGraph(b)
		cases, err := meridiantest.LoadCases("../examples/credit/cases.json")
		if err != nil {
			b.Fatal(err)
		}
		benchmarkEvaluate(b, doc, cases[0].Facts)
	})

	// Five choices at each of five layers, with every node connected
	// to the next layer: 25 nodes, 3,125 leaves. The default limit returns 50.
	for _, mode := range []string{"Ranked", "Tied", "AllPaths", "SparseEffects", "DenseEffects"} {
		b.Run(mode, func(b *testing.B) {
			doc := &graph.Document{Name: "layers", Version: "1", Schema: map[string]string{"x": "int"}}
			if mode == "AllPaths" {
				doc.Settings.MaxPaths = 3125
			}
			var prev []string
			for layer := 0; layer < 5; layer++ {
				var ids []string
				for i := 0; i < 5; i++ {
					id := fmt.Sprintf("n%d_%d", layer, i)
					n := nd(id, layer == 0, strconv.Itoa(i+1))
					switch mode {
					case "Tied":
						n.Weights = w("v", "1")
					case "SparseEffects", "DenseEffects":
						if layer == 0 {
							n.Effects = map[string]string{"x": "x + 1"}
						}
						if layer == 1 || mode == "DenseEffects" {
							n.AppliesWhen = "x >= 0"
						}
					}
					doc.Nodes = append(doc.Nodes, n)
					for _, from := range prev {
						doc.Edges = append(doc.Edges, next(from, id))
					}
					ids = append(ids, id)
				}
				prev = ids
			}
			benchmarkEvaluate(b, doc, map[string]any{"x": 1})
		})
	}

	// A flat graph where the limit drops one path.
	b.Run("KeepMost", func(b *testing.B) {
		doc := &graph.Document{Name: "flat", Version: "1", Settings: graph.Settings{MaxPaths: 999}}
		for i := range 1000 {
			doc.Nodes = append(doc.Nodes, nd(fmt.Sprintf("n%04d", i), true, "1"))
		}
		benchmarkEvaluate(b, doc, nil)
	})
}

func benchmarkEvaluate(b *testing.B, doc *graph.Document, facts map[string]any) {
	eng, err := engine.Compile(doc)
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := eng.Evaluate(ctx, facts); err != nil {
			b.Fatal(err)
		}
	}
}
