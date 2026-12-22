package agent

import "testing"

func TestTheCheckInComesAfterFifteenScriptsThatOnlyLook(t *testing.T) {
	var s lookStreak
	ask := func(n int) (at []int) {
		for i := 1; i <= n; i++ {
			if s.next() != "" {
				at = append(at, i)
			}
		}
		return at
	}
	if at := ask(31); len(at) != 2 || at[0] != 15 || at[1] != 30 {
		t.Fatalf("asked at %v, want 15 and 30", at)
	}
	// A script that acts starts the count again.
	s.act()
	if at := ask(15); at != nil {
		t.Errorf("asked at %v although the first of these scripts acted", at)
	}
	if at := ask(1); len(at) != 1 {
		t.Error("not asked after fifteen more that only looked")
	}
}
