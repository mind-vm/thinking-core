package scriptcheck

import "testing"

// A statement must end where its text ends, also when it finishes on a name
// goja measures wrongly: non-ASCII (too long, or one byte too short for three
// 3-byte characters) or escaped.
func TestNodeEndOnNonASCIIAndEscapedNames(t *testing.T) {
	for _, stmt := range []string{
		"x = A000ݥ", "var größe = 1", "größe + 1", "größe", "x = 好好好", "x = a.好好好", "x = 好",
		"x = \\u0061b", "var \\u{1d49c} = 1", "y = 𝒜𝒜", "x = a ? 好好好 : ݥ", "x = -ݥ", "ݥ++",
		"f(ݥ)", "while (a) ݥ", "for (;;) ݥ", "x = ݥ => ݥ", "x = {ݥ}", "x = new ݥ",
	} {
		code := stmt + "\nstage('a');\n"
		prog, body, err := ParseWorkflow(code)
		if err != nil {
			t.Fatalf("%q: %v", stmt, err)
		}
		st := body.List[0]
		from, to := CodeOffset(prog, st.Idx0()), CodeOffset(prog, NodeEnd(prog, st))
		if from != 0 || to < 0 || to > len(code) || code[from:to] != stmt {
			t.Errorf("%q: span %d..%d is %q", stmt, from, to, safeSlice(code, from, to))
		}
	}
}

func safeSlice(s string, a, b int) string {
	if a < 0 || b > len(s) || a > b {
		return "<outside the code>"
	}
	return s[a:b]
}
