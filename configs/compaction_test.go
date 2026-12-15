package configs

import (
	"math"
	"strings"
	"testing"
)

func TestCompactionRatios(t *testing.T) {
	cfg := &Config{}
	for _, n := range []float64{-1, 1.1, math.NaN()} {
		cfg.Context.GoalCompactionRatio = &n
		if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "goal_compaction_ratio") {
			t.Fatal(n, err)
		}
	}
	zero := 0.0
	cfg.Context.GoalCompactionRatio = &zero
	cfg.Context.MinCompactionDeltaRatio = &zero
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "min_compaction_delta_ratio") {
		t.Fatal(err)
	}
}
