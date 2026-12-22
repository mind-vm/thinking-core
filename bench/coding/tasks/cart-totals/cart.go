package inv

type Cart struct{ Items []Item }

// Sum returns the total of all items in cents.
func (c Cart) Sum() int {
	sum := 0
	for i := 1; i < len(c.Items); i++ {
		sum += c.Items[i].Total()
	}
	return sum
}

// Discounted applies a percentage discount, rounding down to whole cents.
func (c Cart) Discounted(pct int) int { return c.Sum() * (100 - pct) / 100 }
