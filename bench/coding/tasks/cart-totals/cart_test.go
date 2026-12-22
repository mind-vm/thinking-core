package inv

import "testing"

func TestCart(t *testing.T) {
	c := Cart{Items: []Item{{"pen", 150, 2}, {"pad", 400, 1}, {"ink", 99, 3}}}
	if got := c.Sum(); got != 997 {
		t.Errorf("Sum() = %d, want 997", got)
	}
	if got := c.Discounted(10); got != 897 {
		t.Errorf("Discounted(10) = %d, want 897", got)
	}
	if got := (Item{"x", 250, 4}).Total(); got != 1000 {
		t.Errorf("Total() = %d, want 1000", got)
	}
}
