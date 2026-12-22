package engine_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/akhiljns/meridian/engine"
	"github.com/akhiljns/meridian/graph"
	"github.com/akhiljns/meridian/trace"
)

func nd(id string, entry bool, v string) graph.Node {
	return graph.Node{ID: id, Entry: entry, Weights: w("v", v)}
}

func next(from, to string) graph.Edge { return graph.Edge{From: from, To: to, Type: graph.EdgeNext} }

func pathsOf(r *engine.Result) [][]string {
	var out [][]string
	for _, p := range r.Paths {
		out = append(out, p.IDs)
	}
	return out
}

func hasPath(r *engine.Result, want ...string) bool {
	for _, p := range r.Paths {
		if reflect.DeepEqual(p.IDs, want) {
			return true
		}
	}
	return false
}

func TestRequiresBlocksUntilPrerequisiteOnPath(t *testing.T) {
	// c is reachable from a and from b, but requires b on the path.
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Settings: graph.Settings{DepthDiscount: 1},
		Nodes:    []graph.Node{nd("a", true, "1"), nd("b", true, "1"), nd("c", false, "1")},
		Edges: []graph.Edge{
			next("a", "c"), next("b", "c"),
			{From: "b", To: "c", Type: graph.EdgeRequires},
		},
	})
	r := eval(t, e, nil)
	if hasPath(r, "a", "c") {
		t.Errorf("a->c must be blocked: %v", pathsOf(r))
	}
	if !hasPath(r, "b", "c") {
		t.Errorf("b->c must be allowed: %v", pathsOf(r))
	}
}

func TestRequiresWaivedWhenConditionFalse(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"strict": "bool"},
		Nodes:  []graph.Node{nd("a", true, "1"), nd("b", true, "1"), nd("c", false, "1")},
		Edges: []graph.Edge{
			next("a", "c"),
			{From: "b", To: "c", Type: graph.EdgeRequires, When: "strict"},
		},
	})
	if r := eval(t, e, map[string]any{"strict": true}); hasPath(r, "a", "c") {
		t.Error("strict: a->c must be blocked")
	}
	if r := eval(t, e, map[string]any{"strict": false}); !hasPath(r, "a", "c") {
		t.Error("not strict: requirement waived, a->c must be allowed")
	}
}

func TestRequiresNodeIsNeverARoot(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Nodes: []graph.Node{nd("a", true, "1"), nd("b", true, "1")},
		Edges: []graph.Edge{{From: "a", To: "b", Type: graph.EdgeRequires}},
	})
	r := eval(t, e, nil)
	if got := ids(r.Forest); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("roots = %v, want [a]", got)
	}
}

func TestExcludesKeepsPairOffTheSamePath(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Nodes: []graph.Node{nd("a", true, "5"), nd("b", true, "3"), nd("c", false, "1")},
		Edges: []graph.Edge{
			next("a", "b"), next("a", "c"), next("b", "c"),
			{From: "b", To: "a", Type: graph.EdgeExcludes}, // direction must not matter
		},
	})
	r := eval(t, e, nil)
	for _, p := range r.Paths {
		hasA, hasB := false, false
		for _, id := range p.IDs {
			hasA = hasA || id == "a"
			hasB = hasB || id == "b"
		}
		if hasA && hasB {
			t.Errorf("a and b share path %v", p.IDs)
		}
	}
	if !hasPath(r, "a", "c") || !hasPath(r, "b", "c") {
		t.Errorf("both alternatives should survive as separate branches: %v", pathsOf(r))
	}
}

func TestBoostsMultiplyScoreWhenSourceOnPath(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Settings: graph.Settings{DepthDiscount: 1},
		Nodes:    []graph.Node{nd("a", true, "10"), nd("b", true, "10"), nd("c", false, "10")},
		Edges: []graph.Edge{
			next("a", "c"), next("b", "c"),
			{From: "a", To: "c", Type: graph.EdgeBoosts, Weight: 1.5},
		},
	})
	r := eval(t, e, nil)
	var viaA, viaB *engine.TreeNode
	for _, root := range r.Forest {
		switch root.ID {
		case "a":
			viaA = root.Children[0]
		case "b":
			viaB = root.Children[0]
		}
	}
	if viaA.Score != 15 || viaA.Boost != 1.5 {
		t.Errorf("via a: score=%v boost=%v, want 15 and 1.5", viaA.Score, viaA.Boost)
	}
	if viaB.Score != 10 || viaB.Boost != 0 {
		t.Errorf("via b: score=%v boost=%v, want 10 and none", viaB.Score, viaB.Boost)
	}
}

func TestEffectsChangeFactsForLaterSteps(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"debt": "double", "loans": "int"},
		Nodes: []graph.Node{
			{ID: "pay", Entry: true, Weights: w("v", "10"), Effects: map[string]string{"debt": "0.0", "loans": "loans - 1"}},
			{ID: "borrow", AppliesWhen: "debt == 0.0 && loans < 1", Weights: w("v", "5")},
		},
		Edges: []graph.Edge{next("pay", "borrow")},
	})
	facts := map[string]any{"debt": 100, "loans": 1}
	r := eval(t, e, facts)
	if !hasPath(r, "pay", "borrow") {
		t.Fatalf("borrow should open after pay: %v", pathsOf(r))
	}
	for _, n := range r.Trace.Nodes {
		if n.ID == "borrow" && (n.Outcome != trace.NotApplicable || !n.Reached) {
			t.Errorf("borrow trace = %+v, want not_applicable at the initial facts but reached", n)
		}
	}
	// Facts the caller passed in are untouched.
	if facts["debt"] != 100 || facts["loans"] != 1 {
		t.Errorf("caller facts were modified: %v", facts)
	}
}

func TestEffectsAreEvaluatedAgainstThePreState(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"a": "int", "b": "int"},
		Nodes: []graph.Node{
			{ID: "swap", Entry: true, Weights: w("v", "1"), Effects: map[string]string{"a": "b", "b": "a"}},
			{ID: "check", AppliesWhen: "a == 2 && b == 1", Weights: w("v", "1")},
		},
		Edges: []graph.Edge{next("swap", "check")},
	})
	if r := eval(t, e, map[string]any{"a": 1, "b": 2}); !hasPath(r, "swap", "check") {
		t.Errorf("swap must exchange a and b atomically: %v", pathsOf(r))
	}
}

func TestEffectsStateIsPerPath(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"n": "int"},
		Nodes: []graph.Node{
			{ID: "up", Entry: true, Weights: w("v", "2"), Effects: map[string]string{"n": "n + 1"}},
			{ID: "other", Entry: true, Weights: w("v", "1")},
			{ID: "big", AppliesWhen: "n >= 1", Weights: w("v", "1")},
		},
		Edges: []graph.Edge{next("up", "big"), next("other", "big")},
	})
	r := eval(t, e, map[string]any{"n": 0})
	if !hasPath(r, "up", "big") || hasPath(r, "other", "big") {
		t.Errorf("effect of up must not leak into the other branch: %v", pathsOf(r))
	}
}

func TestFailingEffectDropsNodeWithWarning(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"x": "int", "y": "int"},
		Nodes: []graph.Node{
			{ID: "bad", Entry: true, Weights: w("v", "1"), Effects: map[string]string{"x": "y + 1"}},
			nd("ok", true, "1"),
		},
	})
	r := eval(t, e, map[string]any{"x": 1}) // y is missing
	if got := ids(r.Forest); !reflect.DeepEqual(got, []string{"ok"}) {
		t.Errorf("forest = %v", got)
	}
	if len(r.Trace.Warnings) != 1 || !strings.Contains(r.Trace.Warnings[0], `node "bad" effect "x"`) {
		t.Errorf("warnings = %v", r.Trace.Warnings)
	}
}

func TestEffectCompileErrors(t *testing.T) {
	_, err := engine.Compile(&graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"x": "int", "tags": "list<string>", "f": "double"},
		Nodes: []graph.Node{{ID: "a", Entry: true, Weights: w("v", "1"), Effects: map[string]string{
			"nope": "1", "tags": "tags", "x": "1.5", "f": "true",
		}}},
	})
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{`effect "nope": fact is not in the schema`, `effect "tags"`, `effect "x"`, `effect "f"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in\n%v", want, err)
		}
	}
}

func TestAggregates(t *testing.T) {
	build := func(agg string) *engine.Engine {
		return compile(t, &graph.Document{Name: "g", Version: "1",
			Settings: graph.Settings{DepthDiscount: 1, Aggregate: agg},
			Nodes:    []graph.Node{nd("a", true, "10"), nd("b", false, "20"), nd("c", false, "30")},
			Edges:    []graph.Edge{next("a", "b"), next("b", "c")},
		})
	}
	for agg, want := range map[string]float64{"sum": 60, "max": 30, "mean": 20} {
		r := eval(t, build(agg), nil)
		if got := r.Paths[0].Score; got != want {
			t.Errorf("%s: path score = %v, want %v", agg, got, want)
		}
	}
}

func TestWeightSetOverridesWithoutChangingGraphDigest(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Nodes: []graph.Node{nd("a", true, "10"), nd("b", true, "5")}})
	if got := eval(t, e, nil).Next[0].ID; got != "a" {
		t.Fatalf("baseline first = %s", got)
	}
	ws := &graph.WeightSet{Graph: "g", Name: "tuned", Version: "1",
		Overrides: map[string]map[string]graph.Weight{"b": {"v": "50"}}}
	e2, err := e.WithWeightSet(ws)
	if err != nil {
		t.Fatal(err)
	}
	r := eval(t, e2, nil)
	if r.Next[0].ID != "b" || r.Next[0].Score != 50 {
		t.Errorf("tuned first = %+v", r.Next[0])
	}
	if r.Digest != e.Digest() || r.WeightSet == nil || r.WeightSet.Name != "tuned" || r.WeightSet.Digest == "" {
		t.Errorf("result identity: digest=%s ws=%+v", r.Digest, r.WeightSet)
	}
	if again := eval(t, e, nil); again.Next[0].ID != "a" || again.WeightSet != nil {
		t.Error("original engine must be unchanged")
	}
}

func TestWeightSetRejectsBadOverrides(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1", Schema: map[string]string{"x": "int"},
		Nodes: []graph.Node{nd("a", true, "1")}})
	cases := map[string]*graph.WeightSet{
		"unknown node":      {Graph: "g", Name: "n", Version: "1", Overrides: map[string]map[string]graph.Weight{"zz": {"v": "1"}}},
		"unknown dimension": {Graph: "g", Name: "n", Version: "1", Overrides: map[string]map[string]graph.Weight{"a": {"zz": "1"}}},
		"bad expression":    {Graph: "g", Name: "n", Version: "1", Overrides: map[string]map[string]graph.Weight{"a": {"v": "x >"}}},
		"wrong result type": {Graph: "g", Name: "n", Version: "1", Overrides: map[string]map[string]graph.Weight{"a": {"v": "x > 1"}}},
		"other graph":       {Graph: "other", Name: "n", Version: "1", Overrides: map[string]map[string]graph.Weight{"a": {"v": "1"}}},
	}
	for name, ws := range cases {
		if _, err := e.WithWeightSet(ws); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestInputsHashIgnoresExtrasAndNumberRepresentation(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1",
		Schema: map[string]string{"n": "int", "d": "double"}, Nodes: []graph.Node{nd("a", true, "1")}})
	h := func(f map[string]any) string {
		s, err := e.InputsHash(f)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := h(map[string]any{"n": 3, "d": 2})
	b := h(map[string]any{"n": 3.0, "d": 2.0, "unrelated": "x"})
	if a != b {
		t.Errorf("hash differs: %s vs %s", a, b)
	}
	if a == h(map[string]any{"n": 4, "d": 2}) {
		t.Error("hash must change with the facts")
	}
	if got := eval(t, e, map[string]any{"n": 3, "d": 2}).InputsHash; got != a {
		t.Error("result must carry the same inputs hash")
	}
}

func TestCancelledContext(t *testing.T) {
	e := compile(t, &graph.Document{Name: "g", Version: "1", Nodes: []graph.Node{nd("a", true, "1")}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Evaluate(ctx, nil); err == nil {
		t.Fatal("want error")
	}
}

func TestOverlappingEffectsAndWeightSetInputs(t *testing.T) {
	// Traversal visits "b" before "z". Leaving b must restore a's write
	// to x for the direct a -> z branch, then restore the original for c.
	e := compile(t, &graph.Document{
		Name: "g", Version: "1", Schema: map[string]string{"x": "int"},
		Scorer: "v * 2.0", Settings: graph.Settings{DepthDiscount: 1},
		Nodes: []graph.Node{
			{ID: "a", Effects: map[string]string{"x": "10"}, Weights: w("v", "1")},
			{ID: "b", Effects: map[string]string{"x": "x + 1"}, Weights: w("v", "1")},
			nd("c", true, "1"), nd("z", false, "1"),
		},
		Edges: []graph.Edge{next("a", "b"), next("b", "z"), next("a", "z"), next("c", "z")},
	})
	tuned, err := e.WithWeightSet(&graph.WeightSet{
		Graph: "g", Name: "tuned", Version: "1",
		Overrides: map[string]map[string]graph.Weight{"z": w("v", "x")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		eng  *engine.Engine
		want []float64
	}{
		{tuned, []float64{26, 22, 6}},
		{e, []float64{6, 4, 4}},
	} {
		r := eval(t, tc.eng, map[string]any{"x": 2})
		var got []float64
		for _, p := range r.Paths {
			got = append(got, p.Score)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("path scores = %v, want %v", got, tc.want)
		}
	}
}

func TestEffectsSupplyMissingFactInsideComprehension(t *testing.T) {
	e := compile(t, &graph.Document{
		Name: "g", Version: "1", Schema: map[string]string{"x": "int"},
		Nodes: []graph.Node{
			{ID: "set", Effects: map[string]string{"x": "2"}},
			{ID: "check", AppliesWhen: "[1, 2].exists(i, i == x)"},
		},
		Edges: []graph.Edge{next("set", "check")},
	})
	r := eval(t, e, nil)
	if !hasPath(r, "set", "check") || r.Trace.Nodes[0].Outcome != trace.Error {
		t.Fatalf("paths = %v, trace = %+v", pathsOf(r), r.Trace)
	}
}
