package ident

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type embedded struct {
	Owner SiteUser `json:"owner"`
}

type spec struct {
	Version PHPVersion `json:"version"`
}

type request struct {
	embedded
	Domain  Domain          `json:"domain"`
	Aliases []Domain        `json:"aliases"`
	Dir     PublicDir       `json:"dir"`
	PHP     *spec           `json:"php"`
	Proxy   *ProxyTarget    `json:"proxy"`
	Extra   DBName          `json:"extra,omitzero"`
	Legacy  Port            `json:"legacy,omitempty"`
	Block   spec            `json:"block,omitzero"`
	Jobs    []spec          `json:"jobs,omitempty"`
	ByName  map[string]spec `json:"by_name"`
	Skipped Domain          `json:"-"`
	private Domain          //nolint:unused // RequireSet must pass over it
}

const complete = `{"owner":"sp_a_0123ab","domain":"example.com"}`

func TestRequireSet(t *testing.T) {
	tests := []struct {
		name, in, missing string
	}{
		{"complete", complete, ""},
		{"optional values given", `{"owner":"sp_a_0123ab","domain":"example.com","aliases":["a.pl"],"php":{"version":"8.3"},"extra":"db","block":{"version":"8.4"}}`, ""},
		{"empty", `{}`, "owner"},
		{"embedded", `{"domain":"example.com"}`, "owner"},
		{"domain", `{"owner":"sp_a_0123ab"}`, "domain"},
		{"behind pointer", `{"owner":"sp_a_0123ab","domain":"example.com","php":{}}`, "php.version"},
		{"in optional slice", `{"owner":"sp_a_0123ab","domain":"example.com","jobs":[{"version":"8.3"},{}]}`, "jobs[1].version"},
		{"in map", `{"owner":"sp_a_0123ab","domain":"example.com","by_name":{"x":{}}}`, `by_name["x"].version`},
	}
	for _, tt := range tests {
		var r request
		if err := json.Unmarshal([]byte(tt.in), &r); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		for _, v := range []any{r, &r, []any{&r}} {
			err := RequireSet(v)
			switch {
			case tt.missing == "" && err != nil:
				t.Errorf("%s: %v", tt.name, err)
			case tt.missing != "" && (err == nil || !strings.Contains(err.Error(), tt.missing+" is required")):
				t.Errorf("%s: error = %v, want %q to be required", tt.name, err, tt.missing)
			}
		}
	}
}

func TestRequireSetTopLevel(t *testing.T) {
	if err := RequireSet([]Domain{{}}); err == nil || err.Error() != "[0] is required" {
		t.Errorf("zero element: %v", err)
	}
	if err := RequireSet(Domain{}); err == nil || err.Error() != "value is required" {
		t.Errorf("zero value: %v", err)
	}
	for _, v := range []any{nil, (*request)(nil), PublicDir{}, "", 0, []*Domain{nil}} {
		if err := RequireSet(v); err != nil {
			t.Errorf("RequireSet(%#v) = %v", v, err)
		}
	}
}

func TestJSONNullIsAnErrorInsideRequests(t *testing.T) {
	for _, in := range []string{`{"domain":null}`, `{"aliases":[null]}`, `{"dir":null}`, `{"php":{"version":null}}`} {
		var r request
		if err := json.Unmarshal([]byte(in), &r); err == nil {
			t.Errorf("unmarshal %s: no error", in)
		}
	}
}

func TestRequireSetQuotesMapKeys(t *testing.T) {
	key := "x\nFAKE LOG LINE" + strings.Repeat("a", 2000)
	err := RequireSet(map[string]spec{key: {}})
	if err == nil {
		t.Fatal("no error")
	}
	msg := err.Error()
	if len(msg) > 100 || strings.Contains(msg, "\n") || !strings.Contains(msg, `["x\nFAKE LOG LINE`) {
		t.Errorf("unsuitable message (%d bytes): %q", len(msg), msg)
	}
}

// notRequired are the types whose zero value is a value like any other, and why.
var notRequired = map[string]string{
	"PublicDir": "it means that the whole directory of the site is public",
}

// JSON cannot notice that a field is missing, so a type that nobody has thought of lets a request
// through with an empty value. This finds each type that is decoded in a way of its own.
func TestRequireSetCoversEveryType(t *testing.T) {
	known := map[string]bool{}
	for typ := range required {
		known[typ.Name()] = true
		if err := RequireSet(reflect.Zero(typ).Interface()); err == nil {
			t.Errorf("%s: the zero value was accepted", typ)
		}
	}
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || f.Recv == nil || f.Name.Name != "UnmarshalJSON" {
				continue
			}
			receiver := f.Recv.List[0].Type
			if pointer, ok := receiver.(*ast.StarExpr); ok {
				receiver = pointer.X
			}
			name, ok := receiver.(*ast.Ident)
			if !ok {
				t.Fatalf("%s: a receiver of another kind", path)
			}
			found[name.Name] = true
			if known[name.Name] == (notRequired[name.Name] != "") {
				t.Errorf("%s has to be either in required or in notRequired, with a reason", name.Name)
			}
		}
	}
	for name := range known {
		if !found[name] {
			t.Errorf("%s was not found, so this test looks in the wrong place", name)
		}
	}
	for name := range notRequired {
		if !found[name] {
			t.Errorf("%s is gone, take it out of notRequired", name)
		}
	}
}
