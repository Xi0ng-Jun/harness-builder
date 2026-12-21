package experiment

import (
	"slices"
	"testing"
)

func TestComparisonEligibility(t *testing.T) {
	full, zero := 1., 0.
	a := observation{Area: "dev", Pool: "baseline", Task: "D01", Hash: "initial", Version: "v0", Condition: "same", Allowed: true, Score: &full, Run: "r1"}
	a.Invalid.Verdict = "valid"
	b := a
	b.Pool, b.Hash, b.Version, b.Score, b.Run = "dev", "new", "v1", &zero, "r2"
	missing := a
	missing.Score = nil
	missing.Failure = -0.5
	missing.Run = "r3"
	base, pair := comparisons([]string{"D02", "D01"}, []observation{a, b, missing}, "v1")
	if base["mean"] != 0.25 || base["missing_scores"] != 1 || pair["delta"] != -0.25 || !slices.Equal(pair["regressions"].([]string), []string{"D01"}) || !slices.Equal(pair["unverified"].([]string), []string{"D02"}) {
		t.Fatal(base, pair)
	}
	for _, change := range []func(*observation){
		func(o *observation) { o.Allowed = false }, func(o *observation) { o.Shortened = true }, func(o *observation) { o.Hash = a.Hash }, func(o *observation) { o.Condition = "other" }, func(o *observation) { o.Invalid.Verdict = "invalid" }, func(o *observation) { o.Version = "v2" }, func(o *observation) { o.Pool = "delivery" },
	} {
		bad := b
		change(&bad)
		_, pair := comparisons([]string{"D01"}, []observation{a, bad}, "v1")
		if pair["common"] != 0 || pair["delta"] != nil {
			t.Fatal(bad, pair)
		}
	}
	other := a
	other.Hash = "another"
	base, pair = comparisons([]string{"D01"}, []observation{a, b, other}, "v1")
	if base["covered"] != 0 || pair["common"] != 0 {
		t.Fatal(base, pair)
	}
}
