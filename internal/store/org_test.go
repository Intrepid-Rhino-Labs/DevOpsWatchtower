package store

import (
	"context"
	"math"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
)

// Two organizations each have a source named web-1: each sees its own samples, sources, seqs and metric
// names, and keeps them across a restart; deleting one leaves the other.
func TestOrganizationsAreApart(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	ctx := context.Background()
	home, other := s.Org(""), s.Org("7")
	if home != Tenant(s) {
		t.Fatal("the home organization's view is the store itself")
	}
	if _, err := home.Ingest(ctx, push("web-1", "a", batch(1, t0))); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Ingest(ctx, push("web-1", "b", batch(1, t0), batch(2, t0.Add(1e9)))); err != nil {
		t.Fatal(err)
	}
	check := func(s *Store) {
		t.Helper()
		for org, want := range map[string]int{"": 1, "7": 2} {
			v := s.Org(org)
			series, err := v.Query(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, NameLabel, "test.value"))
			if err != nil {
				t.Fatal(err)
			}
			if len(series) != 1 || len(series[0].Points) != want {
				t.Errorf("org %q: series %+v, want one with %d points", org, series, want)
			}
			// A query that names another organization is held to its own.
			series, _ = v.Query(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, OrgLabel, "9"),
				labels.MustNewMatcher(labels.MatchEqual, NameLabel, "test.value"))
			if len(series) != 1 || len(series[0].Points) != want {
				t.Errorf("org %q with a matcher for org 9: %+v", org, series)
			}
			src := v.Sources()
			if len(src) != 1 || src[0].Name != "web-1" || src[0].AckedSeq != uint64(want) {
				t.Errorf("org %q: sources %+v", org, src)
			}
			names, _ := v.MetricNames(ctx, "web-1", math.MinInt64, math.MaxInt64)
			if !slices.Contains(names, "test.value") {
				t.Errorf("org %q: metric names %v", org, names)
			}
		}
		if n := s.Org("8").Sources(); len(n) != 0 {
			t.Errorf("an organization with nothing pushed sees %+v", n)
		}
	}
	check(s)
	s.Close()
	s = openStore(t, dir)
	defer s.Close()
	check(s)
	if c := s.SourceCounts(); c[""] != 1 || c["7"] != 1 {
		t.Errorf("source counts = %v", c)
	}
	if err := s.DeleteOrg(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if series, _ := s.Org("7").Query(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, NameLabel, "test.value")); len(series) != 0 || len(s.Org("7").Sources()) != 0 {
		t.Errorf("after delete: %+v", series)
	}
	if series, _ := s.Query(ctx, math.MinInt64, math.MaxInt64, labels.MustNewMatcher(labels.MatchEqual, NameLabel, "test.value")); len(series) != 1 {
		t.Errorf("home after the other's delete: %+v", series)
	}
	if s.DeleteOrg(ctx, "") == nil {
		t.Error("the home organization was deleted")
	}
}
