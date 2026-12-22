// Package expr wraps CEL for Meridian: typed fact schemas, load-time type
// checking, and deterministic evaluation.
package expr

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"cel.dev/cel-go/cel"
)

// Schema maps a variable name to a type name: int, double, bool, string,
// list<string>, list<int>, list<double>, map, dyn.
type Schema map[string]string

// Env is a CEL environment built from a Schema.
type Env struct {
	env    *cel.Env
	schema Schema
}

// NewEnv builds an environment declaring every variable in the schema.
func NewEnv(schema Schema) (*Env, error) {
	opts := make([]cel.EnvOption, 0, len(schema))
	for name, tn := range schema {
		t, err := parseType(tn)
		if err != nil {
			return nil, fmt.Errorf("schema %q: %w", name, err)
		}
		opts = append(opts, cel.Variable(name, t))
	}
	// Let authors write `overdue_amount > 0` for a double fact.
	opts = append(opts, cel.CrossTypeNumericComparisons(true))
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, err
	}
	return &Env{env: env, schema: schema}, nil
}

func parseType(s string) (*cel.Type, error) {
	switch strings.TrimSpace(s) {
	case "int":
		return cel.IntType, nil
	case "double":
		return cel.DoubleType, nil
	case "bool":
		return cel.BoolType, nil
	case "string":
		return cel.StringType, nil
	case "list<string>":
		return cel.ListType(cel.StringType), nil
	case "list<int>":
		return cel.ListType(cel.IntType), nil
	case "list<double>":
		return cel.ListType(cel.DoubleType), nil
	case "map":
		return cel.MapType(cel.StringType, cel.DynType), nil
	case "dyn":
		return cel.DynType, nil
	}
	return nil, fmt.Errorf("unknown type %q", s)
}

// Kind is the result type an expression must have.
type Kind int

const (
	// Bool requires a boolean result.
	Bool Kind = iota
	// Number requires an int or double result.
	Number
)

// Program is a compiled, type-checked expression.
type Program struct {
	prg   cel.Program
	kind  Kind
	src   string
	facts []string
}

// FactNames returns a conservative list of schema names referenced by the
// checked expression. A comprehension variable may shadow a fact of the same name.
func (p *Program) FactNames() []string {
	return slices.Clone(p.facts)
}

func (e *Env) program(ast *cel.Ast, src string, kind Kind) (*Program, error) {
	prg, err := e.env.Program(ast)
	if err != nil {
		return nil, err
	}
	var facts []string
	for _, ref := range ast.NativeRep().ReferenceMap() {
		if _, ok := e.schema[ref.Name]; ok {
			facts = append(facts, ref.Name)
		}
	}
	slices.Sort(facts)
	return &Program{prg: prg, kind: kind, src: src, facts: slices.Compact(facts)}, nil
}

// Compile parses and type-checks src against the schema.
func (e *Env) Compile(src string, kind Kind) (*Program, error) {
	ast, iss := e.env.Compile(src)
	if err := iss.Err(); err != nil {
		return nil, err
	}
	ot := ast.OutputType()
	ok := false
	switch kind {
	case Bool:
		ok = ot.IsExactType(cel.BoolType) || ot.IsExactType(cel.DynType)
	case Number:
		ok = ot.IsExactType(cel.IntType) || ot.IsExactType(cel.DoubleType) || ot.IsExactType(cel.DynType)
	}
	if !ok {
		want := map[Kind]string{Bool: "bool", Number: "number"}[kind]
		return nil, fmt.Errorf("expression %q has type %s, want %s", src, ot, want)
	}
	return e.program(ast, src, kind)
}

// EvalBool evaluates a Bool program.
func (p *Program) EvalBool(vars map[string]any) (bool, error) {
	out, _, err := p.prg.Eval(vars)
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("expression %q returned %T, want bool", p.src, out.Value())
	}
	return b, nil
}

// EvalNumber evaluates a Number program and returns a float64.
func (p *Program) EvalNumber(vars map[string]any) (float64, error) {
	out, _, err := p.prg.Eval(vars)
	if err != nil {
		return 0, err
	}
	var f float64
	switch v := out.Value().(type) {
	case int64:
		f = float64(v)
	case uint64:
		f = float64(v)
	case float64:
		f = v
	default:
		return 0, fmt.Errorf("expression %q returned %T, want number", p.src, v)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("expression %q returned %v", p.src, f)
	}
	return f, nil
}

// Coerce converts facts to the types the schema declares (for example a Go int
// or a JSON number for a double fact). Facts not in the schema are ignored.
// A fact with the wrong type is an error. Missing facts are not an error here;
// an expression that reads one fails when evaluated.
func (e *Env) Coerce(facts map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(facts))
	for name, tn := range e.schema {
		v, ok := facts[name]
		if !ok {
			continue
		}
		c, err := coerce(tn, v)
		if err != nil {
			return nil, fmt.Errorf("fact %q: %w", name, err)
		}
		out[name] = c
	}
	return out, nil
}

func coerce(tn string, v any) (any, error) {
	switch tn {
	case "double":
		if f, ok := toFloat(v); ok {
			return f, nil
		}
	case "int":
		if f, ok := toFloat(v); ok && f == math.Trunc(f) {
			return int64(f), nil
		}
	case "bool":
		if b, ok := v.(bool); ok {
			return b, nil
		}
	case "string":
		if s, ok := v.(string); ok {
			return s, nil
		}
	default: // lists, maps, dyn pass through; CEL converts native values
		return v, nil
	}
	return nil, fmt.Errorf("want %s, got %T", tn, v)
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// CompileAs compiles src and checks that its result can be stored in a fact
// of the given schema type. Only int, double, bool and string are supported.
// An int result may be stored in a double fact.
func (e *Env) CompileAs(src, typeName string) (*Program, error) {
	var kind Kind
	switch typeName {
	case "int", "double":
		kind = Number
	case "bool":
		kind = Bool
	case "string":
		kind = -1
	default:
		return nil, fmt.Errorf("cannot assign to a %s fact; only int, double, bool and string", typeName)
	}
	if kind >= 0 {
		p, err := e.Compile(src, kind)
		if err != nil {
			return nil, err
		}
		if typeName == "int" {
			if err := e.requireType(src, cel.IntType); err != nil {
				return nil, err
			}
		}
		return p, nil
	}
	ast, iss := e.env.Compile(src)
	if err := iss.Err(); err != nil {
		return nil, err
	}
	if ot := ast.OutputType(); !ot.IsExactType(cel.StringType) && !ot.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("expression %q has type %s, want string", src, ot)
	}
	return e.program(ast, src, kind)
}

func (e *Env) requireType(src string, want *cel.Type) error {
	ast, iss := e.env.Compile(src)
	if err := iss.Err(); err != nil {
		return err
	}
	if ot := ast.OutputType(); !ot.IsExactType(want) && !ot.IsExactType(cel.DynType) {
		return fmt.Errorf("expression %q has type %s, want %s", src, ot, want)
	}
	return nil
}

// EvalAs evaluates the program and converts the result to the Go type for a
// fact of typeName (int64, float64, bool or string).
func (p *Program) EvalAs(vars map[string]any, typeName string) (any, error) {
	out, _, err := p.prg.Eval(vars)
	if err != nil {
		return nil, err
	}
	v, err := coerce(typeName, out.Value())
	if err != nil {
		return nil, fmt.Errorf("expression %q: %w", p.src, err)
	}
	if f, ok := v.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
		return nil, fmt.Errorf("expression %q returned %v", p.src, f)
	}
	return v, nil
}
