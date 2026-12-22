package inv

type Item struct {
	Name  string
	Price int // cents
	Qty   int
}

// Total is price times quantity, in cents.
func (i Item) Total() int { return i.Price + i.Qty }
