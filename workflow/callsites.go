package workflow

// AuthorSites turns the call sites the sandbox reported for a workflow run
// into positions in the author's own code. The sandbox counts from the script
// it was given, which is wrapWorkflow(code): the prefix is one line, so every
// author line is one further down. Two kinds of frame are not the author's and
// are dropped: one before the code (the prefix line itself, line < 1 after the
// shift) and one after it (the suffix's closing call sits on the line past the
// author's last, and would otherwise be taken for a call there).
//
// It lives at the workflow level, not in diagram, because it knows the wrapper
// and diagram must stay free of the engine; anything that maps a run's sites
// to a diagram (the report now, live state and coverage later) calls it first.
// Columns are goja's UTF-8 bytes and need no change: the prefix ends in a
// newline, so no author line shares a line with it.
func AuthorSites(code string, sites [][2]int) [][2]int {
	last := countCodeLines(code)
	var out [][2]int
	for _, s := range sites {
		line := s[0] - 1
		if line < 1 || line > last {
			continue
		}
		out = append(out, [2]int{line, s[1]})
	}
	return out
}

// countCodeLines counts lines the way goja does: \n, \r\n (one), a lone \r,
// U+2028 and U+2029 all end a line, string literals included. The sandbox
// judges its frames by the same rule, and counting only \n would put the
// suffix frame of a script with a lone \r inside the code.
func countCodeLines(code string) int {
	n := 1
	for i := 0; i < len(code); i++ {
		switch code[i] {
		case '\r':
			if i+1 < len(code) && code[i+1] == '\n' {
				i++
			}
			n++
		case '\n':
			n++
		case 0xE2:
			if i+2 < len(code) && code[i+1] == 0x80 && (code[i+2] == 0xA8 || code[i+2] == 0xA9) {
				i += 2
				n++
			}
		}
	}
	return n
}
