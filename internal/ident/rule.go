package ident

import "fmt"

// Broken is the error of something that breaks a rule, for whoever has typed it. Rule says it in English, without a point at its
// end and with signs for the values as package fmt has them. The panel finds its text in another language by it.
type Broken struct {
	Rule   string
	Values []any
}

// Rule returns a Broken.
func Rule(rule string, values ...any) error { return &Broken{rule, values} }

func (b *Broken) Error() string {
	if len(b.Values) == 0 {
		return b.Rule
	}
	return fmt.Sprintf(b.Rule, b.Values...)
}

// Invalid is the error of an input that is no value of a type of this package. It is safe to show next to a form field.
type Invalid struct {
	What, Input string // Input is in quotation marks, and cut if it is long
	Reason      *Broken
}

func (i *Invalid) Error() string {
	return "invalid " + i.What + " " + i.Input + ": " + i.Reason.Error()
}

func invalid(what, input, reason string, values ...any) error {
	return &Invalid{what, quote(input), &Broken{reason, values}}
}
