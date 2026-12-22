package calc

import (
	"fmt"
	"strconv"
	"strings"
)

// Eval evaluates a space-separated RPN expression such as "3 4 + 2 *".
func Eval(expr string) (float64, error) {
	var s Stack
	for _, tok := range strings.Fields(expr) {
		switch tok {
		case "+", "-", "*", "/":
			b, ok1 := s.Pop()
			a, ok2 := s.Pop()
			if !ok1 || !ok2 {
				return 0, fmt.Errorf("stack underflow at %q", tok)
			}
			switch tok {
			case "+":
				s.Push(a + b)
			case "-":
				s.Push(a - b)
			case "*":
				s.Push(a * b)
			case "/":
				s.Push(a / b)
			}
		default:
			v, err := strconv.ParseFloat(tok, 64)
			if err != nil {
				return 0, err
			}
			s.Push(v)
		}
	}
	v, ok := s.Pop()
	if !ok {
		return 0, fmt.Errorf("empty expression")
	}
	return v, nil
}
