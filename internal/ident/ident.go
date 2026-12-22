// Package ident holds identifier types that cannot be constructed with an
// invalid value. Their contents end up in file paths, configuration files, SQL
// identifiers and program arguments, so every type keeps its value unexported
// and validates it both in ParseX and when decoded from JSON.
//
// JSON cannot validate a field that is missing altogether: run RequireSet on
// every decoded request.
package ident

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode"
	"unicode/utf8"
)

// maxQuoted is how much of a rejected input an error message repeats.
const maxQuoted = 40

// invalid builds an error that is safe to show next to a form field.
func invalid(what, input, reason string) error {
	return fmt.Errorf("invalid %s %s: %s", what, quote(input), reason)
}

func quote(s string) string {
	n := 0
	for i := range s {
		if n == maxQuoted {
			return strconv.Quote(s[:i]) + "..."
		}
		n++
	}
	return strconv.Quote(s)
}

// hasControl reports control characters and bytes that are not UTF-8.
func hasControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func marshalString(what, s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("cannot encode an unset %s", what)
	}
	return json.Marshal(s)
}

// unmarshalString decodes data, which must be a JSON string, and parses it
// into dst. dst is left untouched on error.
func unmarshalString[T any](dst *T, data []byte, parse func(string) (T, error)) error {
	if string(data) == "null" {
		return errors.New("null is not a valid value")
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	v, err := parse(s)
	if err != nil {
		return err
	}
	*dst = v
	return nil
}
