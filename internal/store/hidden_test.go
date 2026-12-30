package store

import (
	"maps"
	"testing"
)

func TestHiddenProblems(t *testing.T) {
	s := openTemp(t)
	want := func(when string, all ...HiddenProblem) {
		t.Helper()
		want := map[HiddenProblem]bool{}
		for _, one := range all {
			want[one] = true
		}
		if got, err := s.HiddenProblems(t.Context()); err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: %v, %v, want %v", when, got, err, want)
		}
	}
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nginx, mariadb, site := HiddenProblem{"service-down", "", "nginx", "danger"}, HiddenProblem{"service-down", "", "mariadb", "danger"}, HiddenProblem{"site-unknown", "a.example", "", "warning"}
	less := mariadb
	less.Level = "warning"
	want("at first")
	do(s.HideProblems(t.Context(), nginx, mariadb))
	do(s.HideProblems(t.Context(), mariadb, less, site))
	want("four, one of them twice", nginx, mariadb, less, site)
	do(s.ShowProblems(t.Context(), nginx, site, less))
	do(s.ShowProblems(t.Context(), nginx))
	do(s.ShowProblems(t.Context()))
	want("shown again", mariadb)
}
