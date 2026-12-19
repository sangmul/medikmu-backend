package domain

import "testing"

func TestStockStatus(t *testing.T) {
	for _, c := range []struct {
		name          string
		sellable, min int
		want          string
	}{
		{"nothing left", 0, 5, StockOut}, {"negative is out", -1, 0, StockOut}, {"below minimum", 4, 5, StockLow},
		{"exactly the minimum", 5, 5, StockOK}, {"plenty", 50, 5, StockOK}, {"no minimum, one left", 1, 0, StockOK},
	} {
		if got := StockStatus(c.sellable, c.min); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMarginPct(t *testing.T) {
	cost := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		price int64
		cost  *int64
		want  float64
		ok    bool
	}{{28000, cost(17000), 39.3, true}, {100, cost(100), 0, true}, {100, cost(150), -50, true}, {0, cost(10), 0, false}, {100, nil, 0, false}} {
		got, ok := MarginPct(c.price, c.cost)
		if ok != c.ok || got != c.want {
			t.Errorf("MarginPct(%d, %v) = %v, %v; want %v, %v", c.price, c.cost, got, ok, c.want, c.ok)
		}
	}
}
