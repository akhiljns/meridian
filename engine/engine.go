// Package engine compiles a graph document and evaluates facts against it.
// Evaluation is pure: no network, no database, no clock, no randomness.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/akhiljns/meridian/expr"
	"github.com/akhiljns/meridian/graph"
	"github.com/akhiljns/meridian/trace"
)

type effect struct {
	fact string
	typ  string
	prog *expr.Program
}

type cnode struct {
	n       graph.Node
	applies *expr.Program
	weights map[string]*expr.Program
	dims    []string // sorted weight names
	effects []effect // sorted by fact
	inputs  []string // facts read by applies_when and weights
}

// The scorer only sees weight dimensions. Edges and effects are evaluated
// separately on each path, so they do not affect reuse of the node score.
func (cn *cnode) inputFacts() []string {
	var facts []string
	if cn.applies != nil {
		facts = cn.applies.FactNames()
	}
	for _, d := range cn.dims {
		facts = append(facts, cn.weights[d].FactNames()...)
	}
	slices.Sort(facts)
	return slices.Compact(facts)
}

type cedge struct {
	e    graph.Edge
	when *expr.Program
	w    float64 // next: multiplier (0 in the document means 1)
}

// WeightSetRef identifies the weight set an engine was derived with.
type WeightSetRef struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Digest  string `json:"digest"`
}

// Engine is a compiled graph. It is immutable and safe for concurrent use.
type Engine struct {
	doc        *graph.Document
	digest     string
	settings   graph.Settings
	env        *expr.Env
	scorer     *expr.Program // nil means sum of dimensions
	nodes      map[string]*cnode
	order      []string // node ids, sorted
	allDims    []string // every weight dimension used by any node, sorted
	next       map[string][]*cedge
	requires   map[string][]*cedge // by target
	excludes   map[string][]*cedge // under both ends
	boosts     map[string][]*cedge // by target
	hasNext    map[string]bool     // node has an incoming next edge
	hasEffects bool
	ws         *WeightSetRef
}

// Compile validates the document and compiles every expression. All
// expression errors are reported here, so a bad graph fails at load time.
func Compile(doc *graph.Document) (*Engine, error) {
	if err := doc.Validate(); err != nil {
		return nil, err
	}
	canon, err := doc.Canonical()
	if err != nil {
		return nil, err
	}
	digest, err := doc.Digest()
	if err != nil {
		return nil, err
	}
	env, err := expr.NewEnv(canon.Schema)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		doc:      canon,
		digest:   digest,
		settings: canon.Settings,
		env:      env,
		nodes:    make(map[string]*cnode, len(canon.Nodes)),
		next:     map[string][]*cedge{},
		requires: map[string][]*cedge{},
		excludes: map[string][]*cedge{},
		boosts:   map[string][]*cedge{},
		hasNext:  map[string]bool{},
	}

	var errs []error
	dimSet := map[string]bool{}
	for _, n := range canon.Nodes {
		cn := &cnode{n: n, weights: map[string]*expr.Program{}}
		if n.AppliesWhen != "" {
			p, err := env.Compile(n.AppliesWhen, expr.Bool)
			if err != nil {
				errs = append(errs, fmt.Errorf("node %q applies_when: %w", n.ID, err))
			}
			cn.applies = p
		}
		for dim, w := range n.Weights {
			p, err := env.Compile(string(w), expr.Number)
			if err != nil {
				errs = append(errs, fmt.Errorf("node %q weight %q: %w", n.ID, dim, err))
			}
			cn.weights[dim] = p
			cn.dims = append(cn.dims, dim)
			dimSet[dim] = true
		}
		sort.Strings(cn.dims)

		facts := make([]string, 0, len(n.Effects))
		for f := range n.Effects {
			facts = append(facts, f)
		}
		sort.Strings(facts)
		for _, f := range facts {
			typ, ok := canon.Schema[f]
			if !ok {
				errs = append(errs, fmt.Errorf("node %q effect %q: fact is not in the schema", n.ID, f))
				continue
			}
			p, err := env.CompileAs(n.Effects[f], typ)
			if err != nil {
				errs = append(errs, fmt.Errorf("node %q effect %q: %w", n.ID, f, err))
				continue
			}
			cn.effects = append(cn.effects, effect{fact: f, typ: typ, prog: p})
			e.hasEffects = true
		}
		e.nodes[n.ID] = cn
		e.order = append(e.order, n.ID)
	}

	for _, ed := range canon.Edges {
		ce := &cedge{e: ed, w: ed.Weight}
		if ed.Type == graph.EdgeNext && ce.w == 0 {
			ce.w = 1
		}
		if ed.When != "" {
			p, err := env.Compile(ed.When, expr.Bool)
			if err != nil {
				errs = append(errs, fmt.Errorf("edge %s -%s-> %s when: %w", ed.From, ed.Type, ed.To, err))
			}
			ce.when = p
		}
		switch ed.Type {
		case graph.EdgeNext:
			e.next[ed.From] = append(e.next[ed.From], ce)
			e.hasNext[ed.To] = true
		case graph.EdgeRequires:
			e.requires[ed.To] = append(e.requires[ed.To], ce)
		case graph.EdgeExcludes:
			e.excludes[ed.From] = append(e.excludes[ed.From], ce)
			e.excludes[ed.To] = append(e.excludes[ed.To], ce)
		case graph.EdgeBoosts:
			e.boosts[ed.To] = append(e.boosts[ed.To], ce)
		}
	}

	for d := range dimSet {
		e.allDims = append(e.allDims, d)
	}
	sort.Strings(e.allDims)

	if canon.Scorer != "" {
		dimSchema := expr.Schema{}
		for _, d := range e.allDims {
			dimSchema[d] = "double"
		}
		senv, err := expr.NewEnv(dimSchema)
		if err == nil {
			e.scorer, err = senv.Compile(canon.Scorer, expr.Number)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("scorer: %w", err))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if e.hasEffects {
		for _, cn := range e.nodes {
			cn.inputs = cn.inputFacts()
		}
	}
	return e, nil
}

// WithWeightSet returns a new engine whose node weights are overridden by ws.
// The receiver is unchanged. The graph digest stays the same; the weight set
// is identified separately in every Result. Every node and dimension must
// already exist in the graph.
func (e *Engine) WithWeightSet(ws *graph.WeightSet) (*Engine, error) {
	if err := ws.Validate(); err != nil {
		return nil, err
	}
	if ws.Graph != e.doc.Name {
		return nil, fmt.Errorf("weight set is for graph %q, engine is %q", ws.Graph, e.doc.Name)
	}
	digest, err := ws.Digest()
	if err != nil {
		return nil, err
	}
	e2 := *e
	e2.nodes = make(map[string]*cnode, len(e.nodes))
	for id, cn := range e.nodes {
		e2.nodes[id] = cn
	}
	var errs []error
	for _, id := range ws.Nodes() {
		cn, ok := e.nodes[id]
		if !ok {
			errs = append(errs, fmt.Errorf("weight set: node %q is not in the graph", id))
			continue
		}
		ncn := *cn
		ncn.weights = make(map[string]*expr.Program, len(cn.weights))
		for d, p := range cn.weights {
			ncn.weights[d] = p
		}
		dims := make([]string, 0, len(ws.Overrides[id]))
		for d := range ws.Overrides[id] {
			dims = append(dims, d)
		}
		sort.Strings(dims)
		for _, d := range dims {
			if _, ok := cn.weights[d]; !ok {
				errs = append(errs, fmt.Errorf("weight set: node %q has no weight %q", id, d))
				continue
			}
			p, err := e.env.Compile(string(ws.Overrides[id][d]), expr.Number)
			if err != nil {
				errs = append(errs, fmt.Errorf("weight set: node %q weight %q: %w", id, d, err))
				continue
			}
			ncn.weights[d] = p
		}
		if e.hasEffects {
			ncn.inputs = ncn.inputFacts()
		}
		e2.nodes[id] = &ncn
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	e2.ws = &WeightSetRef{Name: ws.Name, Version: ws.Version, Digest: digest}
	return &e2, nil
}

// Digest is the identity of the compiled graph version.
func (e *Engine) Digest() string { return e.digest }

// Document returns the canonical document the engine was compiled from.
func (e *Engine) Document() *graph.Document { return e.doc }

// InputsHash is a hash of the facts the graph reads (extra facts are
// ignored, numbers are normalised to the schema types). Store it to tie a
// decision record to its inputs without keeping the facts. A hash of
// low-entropy facts can be brute-forced, so treat it as pseudonymous, not
// anonymous.
func (e *Engine) InputsHash(facts map[string]any) (string, error) {
	vars, err := e.env.Coerce(facts)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(vars) // map keys are sorted
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// TreeNode is one option in the decision forest.
type TreeNode struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	// Score is the node's own score at this point on the path, including any boost.
	Score float64 `json:"score"`
	// Boost is the factor applied by boosts edges; omitted when 1.
	Boost float64 `json:"boost,omitempty"`
	// PathScore is the path aggregate from the root to here.
	PathScore float64 `json:"path_score"`
	// Best is the highest PathScore in this subtree.
	Best     float64     `json:"best"`
	Depth    int         `json:"depth"`
	Children []*TreeNode `json:"children,omitempty"`
}

// Path is one root-to-leaf route through the forest.
type Path struct {
	IDs   []string `json:"ids"`
	Score float64  `json:"score"`
}

// NodeRef points at a node.
type NodeRef struct {
	ID    string  `json:"id"`
	Score float64 `json:"score"`
	Best  float64 `json:"best"`
}

// Result is the outcome of one evaluation.
type Result struct {
	GraphName  string        `json:"graph_name"`
	Version    string        `json:"version"`
	Digest     string        `json:"digest"`
	WeightSet  *WeightSetRef `json:"weight_set,omitempty"`
	InputsHash string        `json:"inputs_hash"`
	// Forest is the free-flowing decision tree: one tree per root, best first.
	Forest []*TreeNode `json:"forest"`
	// Paths is every root-to-leaf path, best first, capped by settings.max_paths.
	Paths []Path `json:"paths"`
	// Next is the immediately actionable options (the forest roots), best first.
	Next []NodeRef `json:"next"`
	// Trace explains the evaluation. Node outcomes describe the initial
	// facts; with effects, a node can still be reached later on a path once
	// earlier steps have changed the facts.
	Trace trace.Trace `json:"trace"`
}

type nodeEval struct {
	outcome string // trace.Eligible, trace.NotApplicable or trace.Error
	err     string
	weights map[string]float64
	score   float64
}

// evalNode checks applies_when and scores the node against vars. The min-score
// cut is applied by the caller, after boosts.
// Only the initial evaluation needs a weight breakdown for the trace.
func (e *Engine) evalNode(cn *cnode, vars map[string]any, traceWeights bool) nodeEval {
	if cn.applies != nil {
		ok, err := cn.applies.EvalBool(vars)
		if err != nil {
			return nodeEval{outcome: trace.Error, err: err.Error()}
		}
		if !ok {
			return nodeEval{outcome: trace.NotApplicable}
		}
	}
	var dims map[string]any
	if e.scorer != nil {
		dims = make(map[string]any, len(e.allDims))
	}
	var ws map[string]float64
	if traceWeights {
		ws = make(map[string]float64, len(cn.dims))
	}
	var s float64
	for _, d := range cn.dims {
		v, err := cn.weights[d].EvalNumber(vars)
		if err != nil {
			return nodeEval{outcome: trace.Error, err: fmt.Sprintf("weight %q: %v", d, err)}
		}
		if traceWeights {
			ws[d] = v
		}
		if e.scorer != nil {
			dims[d] = v
		} else {
			s += v // cn.dims is sorted for deterministic summation
		}
	}
	if e.scorer != nil {
		for _, d := range e.allDims { // dimensions a node does not define count as zero
			if _, ok := dims[d]; !ok {
				dims[d] = 0.0
			}
		}
		v, err := e.scorer.EvalNumber(dims)
		if err != nil {
			return nodeEval{outcome: trace.Error, err: fmt.Sprintf("scorer: %v", err)}
		}
		s = v
	}
	return nodeEval{outcome: trace.Eligible, weights: ws, score: s}
}

type acc struct {
	sum, max float64
	n        int
}

func (a acc) add(c float64) acc {
	if a.n == 0 || c > a.max {
		a.max = c
	}
	a.sum += c
	a.n++
	return a
}

func (a acc) score(agg string) float64 {
	switch agg {
	case graph.AggMax:
		return a.max
	case graph.AggMean:
		return a.sum / float64(a.n)
	}
	return a.sum
}

type edgeKey struct {
	ed    *cedge
	fired bool
}

type run struct {
	ctx      context.Context
	e        *Engine
	base     map[string]nodeEval // every node against the initial facts
	trNode   map[string]*trace.Node
	trEdges  []trace.Edge
	edgeSeen map[edgeKey]bool
	warnings map[string]bool
	onPath   map[string]bool
	writes   map[string]int // number of ancestors writing each fact
}

// Evaluate runs the facts through the graph. Facts are coerced to the declared
// schema; a wrongly typed fact is an error. An expression that fails (for
// example it reads a missing fact) drops that node, edge or effect and is
// recorded in the trace; it does not fail the evaluation.
func (e *Engine) Evaluate(ctx context.Context, facts map[string]any) (*Result, error) {
	vars, err := e.env.Coerce(facts)
	if err != nil {
		return nil, err
	}
	inputs, err := e.InputsHash(facts)
	if err != nil {
		return nil, err
	}
	r := &run{
		ctx:      ctx,
		e:        e,
		base:     make(map[string]nodeEval, len(e.order)),
		trNode:   make(map[string]*trace.Node, len(e.order)),
		edgeSeen: map[edgeKey]bool{},
		warnings: map[string]bool{},
		onPath:   map[string]bool{},
	}
	if e.hasEffects {
		r.writes = make(map[string]int)
	}
	for _, id := range e.order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ev := e.evalNode(e.nodes[id], vars, true)
		r.base[id] = ev
		tn := &trace.Node{ID: id, Outcome: ev.outcome, Error: ev.err, Weights: ev.weights}
		if ev.outcome == trace.Eligible {
			tn.Score = ev.score
			if ev.score < e.settings.MinScore {
				tn.Outcome = trace.BelowMinScore
			}
		}
		r.trNode[id] = tn
	}

	var forest []*TreeNode
	for _, id := range e.order {
		cn := e.nodes[id]
		if !cn.n.Entry && e.hasNext[id] {
			continue
		}
		ev, score, boost, ok := r.admit(id, vars)
		if !ok {
			continue
		}
		if t := r.expand(id, ev, score, boost, 0, acc{}, 1, vars); t != nil {
			forest = append(forest, t)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sortTrees(forest)
	var mark func(ts []*TreeNode)
	mark = func(ts []*TreeNode) {
		for _, t := range ts {
			r.trNode[t.ID].Reached = true
			mark(t.Children)
		}
	}
	mark(forest) // after beam truncation, so cut nodes stay unreached

	res := &Result{
		GraphName:  e.doc.Name,
		Version:    e.doc.Version,
		Digest:     e.digest,
		WeightSet:  e.ws,
		InputsHash: inputs,
		Forest:     forest,
		Paths:      e.collectPaths(forest),
	}
	for _, t := range forest {
		res.Next = append(res.Next, NodeRef{ID: t.ID, Score: t.Score, Best: t.Best})
	}
	for _, id := range e.order {
		res.Trace.Nodes = append(res.Trace.Nodes, *r.trNode[id])
	}
	res.Trace.Edges = r.trEdges
	for w := range r.warnings {
		res.Trace.Warnings = append(res.Trace.Warnings, w)
	}
	sort.Strings(res.Trace.Warnings)
	return res, nil
}

// edgeOn evaluates an edge condition against vars (true if there is none) and
// records each distinct outcome once in the trace.
func (r *run) edgeOn(ed *cedge, vars map[string]any) bool {
	fired, errMsg := true, ""
	if ed.when != nil {
		ok, err := ed.when.EvalBool(vars)
		if err != nil {
			fired, errMsg = false, err.Error()
		} else {
			fired = ok
		}
	}
	k := edgeKey{ed, fired}
	if !r.edgeSeen[k] {
		r.edgeSeen[k] = true
		r.trEdges = append(r.trEdges, trace.Edge{
			From: ed.e.From, To: ed.e.To, Type: string(ed.e.Type), Fired: fired, Error: errMsg,
		})
	}
	return fired
}

// admit decides whether node id may join the current path (r.onPath) given
// the facts vars: it must apply, satisfy its requires, not be excluded by a
// node already on the path, and still score at least min_score after boosts.
func (r *run) admit(id string, vars map[string]any) (ev nodeEval, score, boost float64, ok bool) {
	e := r.e
	cn := e.nodes[id]
	ev = r.base[id]
	for _, fact := range cn.inputs {
		if r.writes[fact] > 0 {
			ev = e.evalNode(cn, vars, false)
			break
		}
	}
	if ev.outcome != trace.Eligible {
		return ev, 0, 0, false
	}
	for _, rq := range e.requires[id] {
		if !r.onPath[rq.e.From] && r.edgeOn(rq, vars) {
			return ev, 0, 0, false
		}
	}
	for _, ex := range e.excludes[id] {
		other := ex.e.From
		if other == id {
			other = ex.e.To
		}
		if r.onPath[other] && r.edgeOn(ex, vars) {
			return ev, 0, 0, false
		}
	}
	boost = 1
	for _, b := range e.boosts[id] { // canonical edge order, so the product is deterministic
		if r.onPath[b.e.From] && r.edgeOn(b, vars) {
			boost *= b.e.Weight
		}
	}
	score = ev.score * boost
	if score < e.settings.MinScore {
		return ev, 0, 0, false
	}
	return ev, score, boost, true
}

// applyEffects returns the facts after taking cn. vars is not modified. A
// failing effect returns ok=false and the node is dropped with a warning.
func (r *run) applyEffects(cn *cnode, vars map[string]any) (map[string]any, bool) {
	if len(cn.effects) == 0 {
		return vars, true
	}
	post := make(map[string]any, len(vars))
	for k, v := range vars {
		post[k] = v
	}
	for _, ef := range cn.effects {
		v, err := ef.prog.EvalAs(vars, ef.typ) // all against the pre-state
		if err != nil {
			r.warnings[fmt.Sprintf("node %q effect %q: %v", cn.n.ID, ef.fact, err)] = true
			return nil, false
		}
		post[ef.fact] = v
	}
	return post, true
}

// expand builds the subtree under node id, which has been admitted onto the
// path with the given score and boost, under the facts vars.
func (r *run) expand(id string, _ nodeEval, score, boost float64, depth int, a acc, edgeW float64, vars map[string]any) *TreeNode {
	if r.ctx.Err() != nil {
		return nil
	}
	e := r.e
	cn := e.nodes[id]
	post, ok := r.applyEffects(cn, vars)
	if !ok {
		return nil
	}

	a = a.add(math.Pow(e.settings.DepthDiscount, float64(depth)) * edgeW * score)
	t := &TreeNode{
		ID:        id,
		Kind:      cn.n.Kind,
		Payload:   cn.n.Payload,
		Score:     score,
		PathScore: a.score(e.settings.Aggregate),
		Depth:     depth,
	}
	if boost != 1 {
		t.Boost = boost
	}
	t.Best = t.PathScore

	if depth < e.settings.MaxDepth {
		r.onPath[id] = true
		for _, ef := range cn.effects {
			r.writes[ef.fact]++
		}
		for _, ed := range e.next[id] {
			to := ed.e.To
			if r.onPath[to] || !r.edgeOn(ed, post) {
				continue
			}
			ev2, sc2, b2, ok := r.admit(to, post)
			if !ok {
				continue
			}
			if c := r.expand(to, ev2, sc2, b2, depth+1, a, ed.w, post); c != nil {
				t.Children = append(t.Children, c)
			}
		}
		for _, ef := range cn.effects {
			r.writes[ef.fact]--
		}
		delete(r.onPath, id)
		sortTrees(t.Children)
		if len(t.Children) > e.settings.BeamWidth {
			t.Children = t.Children[:e.settings.BeamWidth]
		}
		if len(t.Children) > 0 && t.Children[0].Best > t.Best {
			t.Best = t.Children[0].Best
		}
	}
	return t
}

func sortTrees(ts []*TreeNode) {
	sort.SliceStable(ts, func(i, j int) bool {
		if ts[i].Best != ts[j].Best {
			return ts[i].Best > ts[j].Best
		}
		return ts[i].ID < ts[j].ID
	})
}

func (e *Engine) collectPaths(forest []*TreeNode) []Path {
	var paths []Path
	var walk func(t *TreeNode, prefix []string)
	walk = func(t *TreeNode, prefix []string) {
		ids := append(append([]string(nil), prefix...), t.ID)
		if len(t.Children) == 0 {
			paths = append(paths, Path{IDs: ids, Score: t.PathScore})
			return
		}
		for _, c := range t.Children {
			walk(c, ids)
		}
	}
	for _, t := range forest {
		walk(t, nil)
	}
	sort.SliceStable(paths, func(i, j int) bool {
		if paths[i].Score != paths[j].Score {
			return paths[i].Score > paths[j].Score
		}
		return strings.Join(paths[i].IDs, "/") < strings.Join(paths[j].IDs, "/")
	})
	if len(paths) > e.settings.MaxPaths {
		paths = paths[:e.settings.MaxPaths]
	}
	return paths
}
