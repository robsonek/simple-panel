package store

import (
	"maps"
	"testing"
)

func TestHiddenAdvice(t *testing.T) {
	s := openTemp(t)
	want := func(when string, want map[string]string) {
		t.Helper()
		got, err := s.HiddenAdvice(t.Context())
		if err != nil || got == nil || !maps.Equal(got, want) {
			t.Errorf("%s: %v, %v, want %v", when, got, err, want)
		}
	}
	do := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	want("at first", map[string]string{})
	do(s.HideAdvice(t.Context(), "swap", "make"))
	do(s.HideAdvice(t.Context(), "pool", "256"))
	want("two", map[string]string{"swap": "make", "pool": "256"})
	do(s.HideAdvice(t.Context(), "pool", "384"))
	do(s.HideAdvice(t.Context(), "pool", "384"))
	want("another state, twice", map[string]string{"swap": "make", "pool": "384"})
	do(s.ShowAdvice(t.Context(), "swap"))
	do(s.ShowAdvice(t.Context(), "swap"))
	do(s.ShowAdvice(t.Context(), "never hidden"))
	want("shown again", map[string]string{"pool": "384"})
}
