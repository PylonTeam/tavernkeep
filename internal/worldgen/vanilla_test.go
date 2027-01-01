package worldgen

import "testing"

func TestVanillaSchedule(t *testing.T) {
	if len(vanillaNames) != 107 || vanillaWeight != 113362.55539226811 {
		t.Fatalf("check 1.4.4.9 pass order and weights: %d / %v", len(vanillaNames), vanillaWeight)
	}
	for _, tc := range []struct {
		overall, current float64
		first, last      int
	}{
		{0, 0, 1, 2},          // Reset and Terrain both start at 0.0%.
		{71.8, 55, 58, 58},    // Wall Variety
		{84.2, 0, 92, 95},     // Four possible starts.
		{60.9, 12.5, 0, 0},    // Torn menu read, no matching pass.
		{100, 99.9, 107, 107}, // Rounding before the final pass ends.
	} {
		p := Progress{Overall: tc.overall, Current: tc.current}
		p.locateVanillaPass()
		if p.PassesComplete || p.PassNumber != tc.first || p.PassRangeEnd != tc.last || p.Passes[57] != "Wall Variety" {
			t.Errorf("%v / %v mapped to %d–%d", tc.overall, tc.current, p.PassNumber, p.PassRangeEnd)
		}
	}
	p := Progress{Overall: 100, Current: 0}
	p.locateVanillaPass()
	if !p.PassesComplete || p.Current != 100 || len(p.Passes) != 107 {
		t.Fatal("lost vanilla schedule during save")
	}
}
