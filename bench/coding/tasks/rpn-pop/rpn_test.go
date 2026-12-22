package calc

import "testing"

func TestEval(t *testing.T) {
	for _, c := range []struct {
		expr string
		want float64
	}{
		{"3 4 +", 7},
		{"10 2 -", 8},
		{"3 4 + 2 *", 14},
		{"8 2 /", 4},
		{"5 1 2 + 4 * + 3 -", 14},
	} {
		got, err := Eval(c.expr)
		if err != nil || got != c.want {
			t.Errorf("Eval(%q) = %v, %v; want %v", c.expr, got, err, c.want)
		}
	}
}
