package agent

import (
	"fmt"
	"io/fs"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"text/template"
	"text/template/parse"

	"github.com/robsonek/simple-panel/internal/ident"
)

// templateData is what each template is rendered with. A map stands for one of names and values, of
// which nothing is known but the names.
var templateData = map[string]any{
	"site.conf":           vhostData{},
	"site.slice":          struct{ Domain ident.Domain }{},
	"user.slice":          nil,
	"fpm.conf":            fpmData{},
	"fpm.service":         fpmData{},
	"fpm.socket":          fpmData{},
	"reload.service":      reloadData{},
	"reload.socket":       reloadData{},
	"status.service":      statusData{},
	"status.socket":       statusData{},
	"cron.service":        cronData{},
	"program.service":     programTemplate{},
	"network.nft":         networkData{},
	"network.service":     "",
	"network-site.conf":   false,
	"redis.conf":          redisTemplate{},
	"redis.service":       redisTemplate{},
	"nginx.conf":          map[string]any{},
	"nginx.service":       map[string]any{},
	"panel.conf":          map[string]any{},
	"names.conf":          map[string]any{},
	"mariadb.service":     nil,
	"postgresql.conf":     postgresTemplate{},
	"postgresql.service":  postgresTemplate{},
	"postgresql.slice":    postgresTemplate{},
	"swapfile.swap":       nil,
	"fail2ban-jails.conf": map[string]any{},
	"sandbox":             nil, // only has definitions for others
}

const (
	ofAccount = "constants with the name of the account, which is an ident.SiteUser"
	ofDomain  = "constants with the domain, which is an ident.Domain"
	constant  = "constants"
)

// inserted are the texts that templates insert and whose type does not say that somebody has checked them,
// and why each can have nothing that means something in a configuration, such as a line break. What has
// a type of internal/ident, is a number or an address needs no place here. Before you add one: can it have
// a type of internal/ident instead? What somebody has typed, such as a command, belongs into no template.
var inserted = []struct{ data, fields, why string }{
	{"vhostData", "User Socket", ofAccount},
	{"vhostData", "Certificate LogDir CustomDir Passwords", ofDomain},
	{"vhostData", "ACMEDir CloudflareTrust Authorities", constant},
	{"vhostData", "Root", "the domain and the public directory, which is an ident.PublicDir"},
	{"vhostData", "Plain", "names of the site, each of which is an ident.Domain"},
	{"vhostData", "Proxy ProxyHost", "an ident.ProxyTarget and its host"},
	{"vhostRedirect", "From To", "api.AccessSpec.Check only lets through what means nothing to nginx, see redirectFrom and redirectTo"},

	{"networkData", "Private4 Private6 Translated Secret4 Secret6 Platform", constant},
	{"networkData", "Names", "the domains of the sites, each an ident.Domain, in a comment"},

	{"fpmData", "User Unit Socket Pool Slice Bin", ofAccount},
	{"fpmData", "Home RunDir LogDir Log", ofDomain},
	{"fpmData", "Mail", "the account and the domain, in a fixed text"},

	{"reloadData", "User Unit Socket Slice PHPUnit Pool", ofAccount},
	{"reloadedProgram", "Pattern", "the account and the name of the program, which is an ident.ProgramName"},
	{"reloadData", "Program", "a constant with the version, which is an ident.PHPVersion"},
	{"reloadData", "Marker", ofDomain},

	{"statusData", "User Unit Socket Slice", ofAccount},
	{"statusData", "Panel Command", constant},

	{"cronData", "User Slice", ofAccount},
	{"cronData", "Home LogDir", ofDomain},
	{"cronData", "Script Start", constant},

	{"programTemplate", "User Slice Redis", ofAccount},
	{"programTemplate", "Home LogDir", ofDomain},
	{"programTemplate", "Log", "the domain and the name of the program, which is an ident.ProgramName"},
	{"programTemplate", "Script End", constant},

	{"redisTemplate", "User Slice", ofAccount},
	{"redisTemplate", "Conf Socket Data State", "the names of the account and of the instance, which is an ident.RedisName"},
	{"redisTemplate", "Program Client", constant},

	{"postgresTemplate", "User Slice Data Conf HBA Ident Open TLS Import", ofAccount},
	{"postgresTemplate", "Group Programs Own", constant},
	{"postgresTemplate", "Zone", "a name under which Go has found a time zone in the files of the system"},

	{"nginx.conf", "LogDir VhostDir CloudflareRanges", constant},
	{"nginx.conf", "Resolvers", "addresses that netip has parsed, see NameServers"},
	{"nginx.service", "Conf", constant},
	{"names.conf", "Names", "names of the site, each of which is an ident.Domain"},
	{"names.conf", "Certificate", ofDomain},
	{"names.conf", "ACMEDir", constant},
	{"panel.conf", "Domain", "an ident.Domain"},
	{"panel.conf", "Ungated", "networks that netip has parsed"},
	{"panel.conf", "Certificate AccessLog AllowListPattern Passwords Socket ACMEDir", constant},
	{"fail2ban-jails.conf", "Ports", "numbers"},
}

// A value with a line break or a semicolon in it could add directives to a file that systemd or nginx reads as root, and
// whoever controls the panel would be root. api.Program has a command that somebody has typed next to its name,
// so one wrong word in a template is enough.
func TestTemplatesInsertOnlyWhatIsChecked(t *testing.T) {
	files, err := fs.Glob(templateFiles, "templates/*.tmpl")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	found := map[string]bool{}
	for _, path := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(path, "templates/"), ".tmpl")
		data, ok := templateData[name]
		if !ok {
			t.Errorf("%s is new: say in templateData what it is rendered with", path)
			continue
		}
		texts, err := insertedBy(templates, name, data)
		if err != nil {
			t.Errorf("%s: %v", path, err)
		}
		maps.Copy(found, texts)
	}
	for name := range templateData {
		if !slices.Contains(files, "templates/"+name+".tmpl") {
			t.Errorf("%s is gone, take it out of templateData", name)
		}
	}
	known := map[string]bool{}
	for _, entry := range inserted {
		for _, field := range strings.Fields(entry.fields) {
			known[entry.data+"."+field] = entry.why != ""
		}
	}
	for _, what := range slices.Sorted(maps.Keys(found)) {
		if !known[what] {
			t.Errorf("%s is new: nothing says that this text was checked, see inserted", what)
		}
	}
	for _, what := range slices.Sorted(maps.Keys(known)) {
		if !found[what] {
			t.Errorf("%s is gone, take it out of the list", what)
		}
	}
}

// insertedBy returns the texts that a template inserts, as TYPE.FIELD, or TEMPLATE.NAME for a map.
func insertedBy(all *template.Template, name string, data any) (map[string]bool, error) {
	w := &insertions{all: all, name: name, root: reflect.TypeOf(data), texts: map[string]bool{}}
	parsed := all.Lookup(name + ".tmpl")
	if parsed == nil {
		return nil, fmt.Errorf("there is no template %s", name)
	}
	err := w.list(parsed.Root, value{of: w.root})
	return w.texts, err
}

// value is what an expression in a template stands for: its type, which is nil if it is not known or if there is
// none, and where it comes from.
type value struct {
	of   reflect.Type
	from string
}

type insertions struct {
	all   *template.Template
	name  string
	root  reflect.Type
	texts map[string]bool
}

func (w *insertions) list(list *parse.ListNode, dot value) error {
	if list == nil {
		return nil
	}
	for _, node := range list.Nodes {
		if err := w.node(node, dot); err != nil {
			return err
		}
	}
	return nil
}

func (w *insertions) node(node parse.Node, dot value) error {
	switch n := node.(type) {
	case *parse.TextNode, *parse.CommentNode:
		return nil
	case *parse.ActionNode:
		if len(n.Pipe.Decl) > 0 {
			return fmt.Errorf("%s: this test knows no variables", n)
		}
		// All that is in it, because a function could return it.
		for _, command := range n.Pipe.Cmds {
			for _, arg := range command.Args {
				v, err := w.value(arg, dot)
				if err != nil {
					return err
				}
				if v.from != "" && !checkedType(v.of) {
					w.texts[v.from] = true
				}
			}
		}
		return nil
	case *parse.IfNode: // the condition inserts nothing
		return firstError(w.list(n.List, dot), w.list(n.ElseList, dot))
	case *parse.WithNode:
		v, err := w.pipe(n.Pipe, dot)
		return firstError(err, w.list(n.List, v), w.list(n.ElseList, dot))
	case *parse.RangeNode:
		v, err := w.pipe(n.Pipe, dot)
		if v.of != nil {
			if v.of.Kind() != reflect.Slice {
				return fmt.Errorf("%s: this test only knows lists", n.Pipe)
			}
			v.of = v.of.Elem()
		}
		return firstError(err, w.list(n.List, v), w.list(n.ElseList, dot))
	case *parse.TemplateNode:
		v := value{}
		if n.Pipe != nil {
			var err error
			if v, err = w.pipe(n.Pipe, dot); err != nil {
				return err
			}
		}
		called := w.all.Lookup(n.Name)
		if called == nil {
			return fmt.Errorf("there is no template %s", n.Name)
		}
		return w.list(called.Root, v)
	}
	return fmt.Errorf("%s: this test does not know %T", node, node)
}

func (w *insertions) pipe(pipe *parse.PipeNode, dot value) (value, error) {
	if len(pipe.Decl) > 0 || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return value{}, fmt.Errorf("%s: this test only knows a single value here", pipe)
	}
	return w.value(pipe.Cmds[0].Args[0], dot)
}

func (w *insertions) value(node parse.Node, dot value) (value, error) {
	switch n := node.(type) {
	case *parse.DotNode:
		return dot, nil
	case *parse.FieldNode:
		return w.field(dot, n.Ident)
	case *parse.VariableNode:
		if n.Ident[0] == "$" {
			return w.field(value{of: w.root}, n.Ident[1:])
		}
	case *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.IdentifierNode: // constants, and the names of functions
		return value{}, nil
	}
	return value{}, fmt.Errorf("%s: this test does not know %T", node, node)
}

func (w *insertions) field(v value, names []string) (value, error) {
	for _, name := range names {
		switch {
		case v.of == nil:
			return value{}, fmt.Errorf("nothing is known about what .%s belongs to", name)
		case v.of.Kind() == reflect.Map:
			v = value{from: w.name + "." + name}
		case v.of.Kind() == reflect.Struct:
			field, ok := v.of.FieldByName(name)
			if !ok {
				return value{}, fmt.Errorf("%s has no field %s", v.of, name) // a method could return anything
			}
			v = value{of: field.Type, from: v.of.Name() + "." + name}
		default:
			return value{}, fmt.Errorf("%s has no fields", v.of)
		}
	}
	return v, nil
}

// checkedType reports whether whatever has this type can be in a configuration.
func checkedType(of reflect.Type) bool {
	if of == nil {
		return false
	}
	switch of.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int64, reflect.Uint16:
		return true
	}
	return of == reflect.TypeFor[netip.Prefix]() || of == reflect.TypeFor[netip.Addr]() || of.PkgPath() == reflect.TypeFor[ident.Domain]().PkgPath()
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// What the test finds, in all the ways in which a template can insert something.
func TestWhatATemplateInserts(t *testing.T) {
	for text, want := range map[string]string{
		`{{.Name}} {{.StopMinutes}}`:                          "",
		`ExecStart=/usr/bin/x {{.Command}}`:                   "programTemplate.Command",
		`{{if .Command}}yes{{else}}{{.User}}{{end}}`:          "programTemplate.User",
		`{{with .Command}}{{.}}{{end}}`:                       "programTemplate.Command",
		`{{range .Redis}} {{.}}{{end}}`:                       "programTemplate.Redis",
		`{{range .Redis}}{{$.Log}}{{end}}`:                    "programTemplate.Log",
		`{{printf "%s" .Command}}`:                            "programTemplate.Command",
		`{{.Command | printf "%s"}}`:                          "programTemplate.Command",
		`{{template "x" .}}{{define "x"}}{{.Log}}{{end}}`:     "programTemplate.Log",
		`{{template "x" .Command}}{{define "x"}}{{.}}{{end}}`: "programTemplate.Command",
	} {
		all := template.Must(template.New("t.tmpl").Parse(text))
		texts, err := insertedBy(all, "t", programTemplate{})
		if got := strings.Join(slices.Sorted(maps.Keys(texts)), " "); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", text, got, err, want)
		}
	}
	for _, text := range []string{`{{$x := .Command}}{{$x}}`, `{{.Name.String}}`, `{{.Nothing}}`} {
		all := template.Must(template.New("t.tmpl").Parse(text))
		if texts, err := insertedBy(all, "t", programTemplate{}); err == nil {
			t.Errorf("%s: %v and no error, so nobody would look at it", text, texts)
		}
	}
}
