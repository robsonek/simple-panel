package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/robsonek/simple-panel/internal/rpc"
)

// hostile is text an agent's answer can carry that a site or a place for backups has
// chosen: markup, a javascript: link, direction marks and a terminal escape. hostileMark
// is the piece a rendered page would echo.
const (
	hostile     = "\"'><img src=evil onerror=alert(1)><a href=javascript:alert(1)>x</a>**b** [w](name) {name}\n- Stays: everything\u202e\x1b[31m\u0085\u2028end"
	hostileMark = "evil"
)

// poison adds hostile text to each string of an answer of the agent that only allows.
func poison(v reflect.Value, only func(field, text string) bool, field string) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() && v.Kind() == reflect.Pointer {
			poison(v.Elem(), only, field)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				poison(v.Field(i), only, v.Type().Name()+"."+v.Type().Field(i).Name)
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			poison(v.Index(i), only, field)
		}
	case reflect.String:
		if v.CanSet() && only(field, v.String()) {
			v.SetString(v.String() + hostile)
		}
	}
}

// poisoned returns a copy of an answer with hostile text in every string that only allows.
func poisoned(t *testing.T, answer any, only func(field, text string) bool) any {
	if answer == nil {
		return nil
	}
	data, err := json.Marshal(answer)
	if err != nil {
		t.Error(err)
		return answer
	}
	again := reflect.New(reflect.TypeOf(answer))
	if err := json.Unmarshal(data, again.Interface()); err != nil {
		t.Error(err)
		return answer
	}
	poison(again.Elem(), only, "")
	if data, err = json.Marshal(again.Interface()); err != nil || json.Unmarshal(data, reflect.New(reflect.TypeOf(answer)).Interface()) != nil {
		return answer
	}
	return again.Elem().Interface()
}

// The agent says hostile things wherever it can say anything, and the page is written in
// every language that the panel offers. The templates are shared, so asText has to hold
// whatever the words are: no language may turn any of it into an element, an attribute or
// a javascript: link.
func TestHostileTextFromTheAgentStaysText(t *testing.T) {
	p := newCalmSite(t)
	before := p.agent
	p.setAgent(func(op string, req json.RawMessage, progress rpc.Progress) (any, error) {
		answer, err := before(op, req, progress)
		if err != nil {
			return nil, rpc.Failed(hostile, nil)
		}
		return poisoned(t, answer, func(string, string) bool { return true }), nil
	})
	path := sitePath(p.site)
	pages := []string{"/", "/sites", "/backups", "/server", "/php", "/firewall", "/jobs", "/server/audit",
		path + "/server", path + "/tls", path + "/cron", path + "/ssh", path + "/access", path + "/network", path + "/databases", path + "/backups", path + "/redis"}
	var tags []string
	for _, l := range p.languages {
		tags = append(tags, l.Tag)
	}
	if len(tags) < 5 {
		t.Fatalf("the panel offers only %d languages: %v", len(tags), tags)
	}
	seen := map[string]int{}
	for _, page := range pages {
		for _, tag := range tags {
			res := p.get(page, "Accept-Language", tag)
			if res.StatusCode != http.StatusOK {
				t.Errorf("%s in %s: %d", page, tag, res.StatusCode)
				continue
			}
			if strings.Contains(res.body, hostileMark) {
				seen[tag]++
			}
			for n := range res.nodes() {
				if n.Type != html.ElementNode {
					continue
				}
				if n.Data == "img" && attr(n, "src") == "evil" || strings.HasPrefix(strings.ToLower(attr(n, "href")), "javascript:") {
					t.Errorf("FINDING: %s in %s has an element of the agent", page, tag)
				}
				for _, a := range n.Attr {
					if strings.HasPrefix(a.Key, "on") || a.Key == "href" && strings.Contains(a.Val, hostileMark) && !strings.HasPrefix(a.Val, "/") {
						t.Errorf("FINDING: %s in %s has the attribute %s=%q", page, tag, a.Key, a.Val)
					}
				}
			}
		}
	}
	// Every language must actually have shown the hostile text somewhere, or the test would
	// pass for saying nothing.
	for _, tag := range tags {
		if seen[tag] < 3 {
			t.Errorf("in %s the hostile text reached only %d pages", tag, seen[tag])
		}
	}
}
