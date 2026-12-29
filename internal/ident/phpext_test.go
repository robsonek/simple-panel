package ident

import (
	"slices"
	"testing"
)

func TestParsePHPExtension(t *testing.T) {
	var cases []parseCase
	var names []string
	for _, e := range PHPExtensions() {
		names = append(names, e.String())
		cases = append(cases, parseCase{e.String(), e.String(), true})
	}
	// No name of a package that somebody chooses. The first two would take others along.
	for _, s := range []string{"", "igbinary", "common", "fpm", "xdebug", "Imagick", "imagick ", "imagick-", "imagick\n", "imagick php8.5-xdebug", "-o", "../imagick", "php8.5-imagick"} {
		cases = append(cases, parseCase{s, "", false})
	}
	runParse(t, ParsePHPExtension, cases)
	if !slices.IsSorted(names) || len(names) == 0 {
		t.Errorf("%q", names)
	}
}

func TestWhatComesWithPHP(t *testing.T) {
	if !slices.IsSorted(comesWithPHP) || !ComesWithPHP("mysql") || ComesWithPHP("yaml") || ComesWithPHP("") {
		t.Errorf("%q", comesWithPHP)
	}
	for _, e := range PHPExtensions() {
		if ComesWithPHP(e.String()) {
			t.Errorf("%s can be added, and comes with PHP", e)
		}
	}
}
