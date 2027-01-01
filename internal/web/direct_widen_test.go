package web

import (
	"strings"
	"testing"
)

// Direct access to a database is on for one narrow address. Widening it — adding a whole
// network — lets in who did not get in before, so it takes a code, and agreeing to the
// question without a valid code creates no job.
func TestWideningDirectDatabaseAccessTakesACode(t *testing.T) {
	p, path := directPanel(t, "203.0.113.9")
	form := p.get(path).form(path + "/direct/change")
	form.Set("addresses", "203.0.113.9\n192.0.2.0/24") // a whole /24 on top of the one address
	res := p.submit(path+"/direct/change", form)
	if !res.isQuestion() || !strings.Contains(res.body, `name="`+codeField+`"`) {
		t.Fatalf("widening direct database access took no code: %d %s", res.StatusCode, res.text())
	}
	jobs := p.jobs()
	after := p.submit(path+"/direct/change", res.form(path+"/direct/change"))
	if p.jobs() != jobs {
		t.Errorf("a widening job was created without a code: %d %s", after.StatusCode, after.text())
	}
}
