package texts

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// samples are the examples for whole numbers of the CLDR, release 46 (common/supplemental/plurals.xml, Copyright © 1991-2024 Unicode,
// Inc., https://www.unicode.org/license.txt), without those such as 1c6. A form without one is for fractions.
var samples = map[string]map[string]string{
	"ar":                {"zero": "0", "one": "1", "two": "2", "few": "3~10, 103~110, 1003", "many": "11~26, 111, 1011", "other": "100~102, 200~202, 300~302, 400~402, 500~502, 600, 1000, 10000, 100000, 1000000"},
	"bg el hu ka nb tr": {"one": "1", "other": "0, 2~16, 100, 1000, 10000, 100000, 1000000"},
	"bs sr":             {"one": "1, 21, 31, 41, 51, 61, 71, 81, 101, 1001", "few": "2~4, 22~24, 32~34, 42~44, 52~54, 62, 102, 1002", "other": "0, 5~19, 100, 1000, 10000, 100000, 1000000"},
	"cs sk":             {"one": "1", "few": "2~4", "many": "", "other": "0, 5~19, 100, 1000, 10000, 100000, 1000000"},
	"da":                {"one": "1", "other": "0, 2~16, 100, 1000, 10000, 100000, 1000000"},
	"de en fi nl sv":    {"one": "1", "other": "0, 2~16, 100, 1000, 10000, 100000, 1000000"},
	"es":                {"one": "1", "many": "1000000", "other": "0, 2~16, 100, 1000, 10000, 100000"},
	"fa":                {"one": "0, 1", "other": "2~17, 100, 1000, 10000, 100000, 1000000"},
	"fr":                {"one": "0, 1", "many": "1000000", "other": "2~17, 100, 1000, 10000, 100000"},
	"he":                {"one": "1", "two": "2", "other": "0, 3~17, 100, 1000, 10000, 100000, 1000000"},
	"id ja ko th vi zh": {"other": "0~15, 100, 1000, 10000, 100000, 1000000"},
	"it":                {"one": "1", "many": "1000000", "other": "0, 2~16, 100, 1000, 10000, 100000"},
	"lt":                {"one": "1, 21, 31, 41, 51, 61, 71, 81, 101, 1001", "few": "2~9, 22~29, 102, 1002", "many": "", "other": "0, 10~20, 30, 40, 50, 60, 100, 1000, 10000, 100000, 1000000"},
	"pl":                {"one": "1", "few": "2~4, 22~24, 32~34, 42~44, 52~54, 62, 102, 1002", "many": "0, 5~19, 100, 1000, 10000, 100000, 1000000", "other": ""},
	"pt":                {"one": "0, 1", "many": "1000000", "other": "2~17, 100, 1000, 10000, 100000"},
	"ro":                {"one": "1", "few": "0, 2~16, 101, 1001", "other": "20~35, 100, 1000, 10000, 100000, 1000000"},
	"ru uk":             {"one": "1, 21, 31, 41, 51, 61, 71, 81, 101, 1001", "few": "2~4, 22~24, 32~34, 42~44, 52~54, 62, 102, 1002", "many": "0, 5~19, 100, 1000, 10000, 100000, 1000000", "other": ""},
}

func TestTheRulesOfTheCLDR(t *testing.T) {
	var tested []string
	for tags, forms := range samples {
		for tag := range strings.FieldsSeq(tags) {
			tested = append(tested, tag)
			rule, ok := pluralOf(tag + "-XX")
			if has, want := slices.Sorted(slices.Values(rule.categories)), slices.Sorted(maps.Keys(forms)); !ok || !slices.Equal(has, want) {
				t.Errorf("%s has the forms %q, want %q", tag, has, want)
				continue
			}
			for category, numbers := range forms {
				for one := range strings.SplitSeq(numbers, ", ") {
					var first, last uint64
					if n, _ := fmt.Sscanf(one, "%d~%d", &first, &last); n == 1 {
						last = first
					} else if n == 0 {
						first = 1 // there is none
					}
					for n := first; n <= last; n++ {
						if got := rule.of(n); got != category {
							t.Errorf("%s: %d is %s, want %s", tag, n, got, category)
						}
					}
				}
			}
		}
	}
	if slices.Sort(tested); !slices.Equal(tested, slices.Sorted(maps.Keys(plurals))) {
		t.Errorf("tested are %q", tested)
	}
}

func TestAFormForSeveralNumbersShowsThem(t *testing.T) {
	for _, tt := range []struct {
		tag, category string
		want          bool
	}{{"en", "one", false}, {"fr", "one", true}, {"fr", "many", true}, {"ru", "one", true}, {"pl", "one", false}, {"pl", "other", false}, {"ar", "two", false}, {"ar", "other", true}, {"ja", "other", true}} {
		if got := plurals[tt.tag].several(tt.category); got != tt.want {
			t.Errorf("%s, %s: %v", tt.tag, tt.category, got)
		}
	}
}
