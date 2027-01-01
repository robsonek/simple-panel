package web

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// What the agent says can quote a site. So nothing of it is more than text on any page: no element, and no sign that turns the
// direction or that a program reads as a command. What a field of a form has is not looked at, because it goes back as it is.
func TestWhatTheAgentSaysIsOnlyText(t *testing.T) {
	const hostile = "\"'><img src=evil><a href=javascript:alert(1)>x</a>**b** [w](name) {name}\n\u202e\x1b[31m\u0085\u2028end"
	// What is one of a few words, or the name by which a page asks for something, would only lead elsewhere.
	choices := []string{"State", "Mode", "Source", "Rules", "Kind", "Preset", "Place", "Reason", "Proto", "Purpose", "Applied", "Domain", "User", "Fingerprint", "ID"}
	var poison func(v reflect.Value, field string)
	poison = func(v reflect.Value, field string) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				poison(v.Elem(), field)
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					poison(v.Field(i), v.Type().Field(i).Name)
				}
			}
		case reflect.Slice:
			for i := range v.Len() {
				poison(v.Index(i), field)
			}
		case reflect.String:
			if v.CanSet() && !slices.Contains(choices, field) {
				v.SetString(v.String() + hostile)
			}
		}
	}
	causes := troublesOfTabs()
	causes["nothing"] = func(*calmSite) {}
	for name, change := range causes {
		p := newCalmSite(t)
		change(p)
		before := p.agent
		p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
			answer, err := before(op, req, progress)
			if answer == nil || err != nil {
				return answer, err
			}
			data, err := json.Marshal(answer) // a copy
			if err != nil {
				return nil, err
			}
			again := reflect.New(reflect.TypeOf(answer))
			if err := json.Unmarshal(data, again.Interface()); err != nil {
				return nil, err
			}
			poison(again.Elem(), "")
			return again.Elem().Interface(), nil
		})
		path, seen := sitePath(p.site), 0
		pages := []string{"/", "/sites", "/sites/new", "/sites/unlisted", "/backups", "/server", "/server/disk", "/php", "/firewall", path + "/server", path + "/program/queue", path + "/cron/1", path + "/logs?kind=error"}
		for _, tab := range siteTabs {
			pages = append(pages, path+tab.Path)
		}
		for _, page := range pages {
			for n := range p.get(page).nodes() {
				switch {
				case n.Type == html.ElementNode && (attr(n, "src") == "evil" || strings.HasPrefix(attr(n, "href"), "javascript:")):
					t.Errorf("%s: %s has an element of the agent", name, page)
				case n.Type == html.TextNode && n.Parent.Data != "textarea":
					if strings.Contains(n.Data, "src=evil") {
						seen++
					}
					if strings.ContainsAny(n.Data, "\u202e\x1b\u0085\u2028") {
						t.Errorf("%s: %s shows %q", name, page, n.Data)
					}
				}
			}
		}
		if seen < 3 {
			t.Errorf("%s: only %d texts have any of it", name, seen)
		}
	}
}
