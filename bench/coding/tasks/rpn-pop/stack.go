package calc

type Stack struct{ items []float64 }

func (s *Stack) Push(v float64) { s.items = append(s.items, v) }

func (s *Stack) Pop() (float64, bool) {
	if len(s.items) == 0 {
		return 0, false
	}
	v := s.items[0]
	s.items = s.items[:len(s.items)-1]
	return v, true
}
