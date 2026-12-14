package config

import (
	"slices"
	"testing"
)

func TestSessionShares(t *testing.T) {
	c := Config{
		SessionTotal: &SessionTotal{MemoryMax: 100},
		Sessions:     []Session{{User: "a", MemoryMax: 40}, {User: "b"}, {User: "c", SwapMax: 7}},
	}
	var mem, swap []Size
	for _, s := range c.SessionShares() {
		mem, swap = append(mem, s.MemoryMax), append(swap, s.SwapMax)
	}
	if !slices.Equal(mem, []Size{40, 30, 30}) || !slices.Equal(swap, []Size{0, 0, 7}) {
		t.Fatalf("memory = %v, swap = %v", mem, swap)
	}
	if c.Sessions[1].MemoryMax != 0 {
		t.Fatal("shares were written back to the config")
	}
}
