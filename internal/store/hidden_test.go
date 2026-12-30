package store

import (
	"maps"
	"testing"
)

func TestHiddenProblems(t *testing.T) {
	s := openTemp(t)
	want := func(when string, want map[HiddenProblem]string) {
		t.Helper()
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
	nginx, mariadb, site := HiddenProblem{"service-down", "", "nginx"}, HiddenProblem{"service-down", "", "mariadb"}, HiddenProblem{"service-down", "a.example", ""}
	want("at first", nil)
	do(s.HideProblems(t.Context(), "danger", nginx, mariadb))
	do(s.HideProblems(t.Context(), "warning", mariadb, site))
	want("three, one of them twice", map[HiddenProblem]string{nginx: "danger", mariadb: "warning", site: "warning"})
	do(s.ShowProblems(t.Context(), nginx, site))
	do(s.ShowProblems(t.Context(), nginx))
	want("shown again", map[HiddenProblem]string{mariadb: "warning"})
}
