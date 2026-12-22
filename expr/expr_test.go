package expr_test

import (
	"slices"
	"testing"

	"github.com/akhiljns/meridian/expr"
)

func TestFactNames(t *testing.T) {
	env, err := expr.NewEnv(expr.Schema{"limit": "int", "user.age": "int", "unused": "int"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := env.Compile("[1, 2].exists(i, i < limit && user.age + i > limit)", expr.Bool)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"limit", "user.age"}
	got := p.FactNames()
	if !slices.Equal(got, want) {
		t.Fatalf("facts = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if !slices.Equal(p.FactNames(), want) {
		t.Fatal("FactNames exposed the program's slice")
	}
}
