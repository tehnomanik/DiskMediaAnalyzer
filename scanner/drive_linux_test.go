//go:build linux

package scanner

import "testing"

func TestRecommendedWorkersLinuxSmoke(t *testing.T) {
	for _, p := range []string{"/", t.TempDir()} {
		w := RecommendedWorkers(p)
		valid := w == workersNetwork || w == workersHDD || (w >= 8 && w <= 32)
		if !valid {
			t.Errorf("RecommendedWorkers(%q) = %d, out of expected bounds", p, w)
		}
	}
}
