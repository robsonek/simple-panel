package web

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// A job is stored once, and each account reads its title in its own language, also long after that. What an earlier or a later
// version of the panel has stored is shown in English, which is always there.
func TestTitlesOfJobsInAnotherLanguage(t *testing.T) {
	p := signedIn(t)
	add := func(title store.Title) string {
		t.Helper()
		id, err := p.Store.CreateTitledJob(t.Context(), "test.op", title, nil, 0, p.time)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("/jobs/%d", id)
	}
	at := time.Date(2026, 12, 23, 9, 1, 30, 0, time.UTC)
	named := add(titled(texts.Of("titles.restore_files", "site", domain("a.example"), "backup", "aaaaaaaa", "time", at)))
	listed := add(titled(texts.Of("titles.updates_install", "sources", []texts.Text{texts.Verbatim("nginx"), texts.Of("server.panel_in_text")})))
	number := add(titled(scheduleTitle(6)))
	before := add("Install PHP 8.4")
	later := add(store.NewTitle("Paint the site", `{"key":"titles.site_paint","values":{"site":"a.example"}}`))
	other := add(store.NewTitle("Create a.example", `{"key":"titles.site_create","values":{"name":"a.example"}}`))
	broken := add(store.NewTitle("Delete a.example", `{"key"`))
	added := add(store.Title(store.SetUpCron + "a.example"))

	english := map[string]string{
		named: "Restore the files of a.example from the backup aaaaaaaa of 23 Dec 2026, 09:01 UTC", listed: "Install the updates of nginx and this panel", number: "Back up every 6 hours",
		before: "Install PHP 8.4", later: "Paint the site", other: "Create a.example", broken: "Delete a.example", added: "Set up the cron jobs of a.example",
	}
	for path, want := range english {
		wantText(t, path, p.get(path), want)
	}
	wantText(t, "the list", p.get("/jobs"), slices.Collect(maps.Values(english))...)

	p.speaks(anotherLanguage(t))
	for path, want := range map[string]string{
		named: "Ｒｅｓｔｏｒｅ ｔｈｅ ｆｉｌｅｓ ｏｆ a.example ｆｒｏｍ ｔｈｅ ｂａｃｋｕｐ aaaaaaaa ｏｆ 23 Ｄｅｃ 2026, 09:01", listed: "Ｉｎｓｔａｌｌ ｔｈｅ ｕｐｄａｔｅｓ ｏｆ nginx ａｎｄ ｔｈｉｓ ｐａｎｅｌ",
		number: "Ｂａｃｋ ｕｐ ｅｖｅｒｙ 6 ｈｏｕｒｓ", added: "Ｓｅｔ ｕｐ ｔｈｅ ｃｒｏｎ ｊｏｂｓ ｏｆ a.example",
	} {
		wantText(t, path, p.get(path), want)
		wantText(t, path+" in the list", p.get("/jobs"), want)
	}
	for _, path := range []string{before, later, other, broken} {
		if page := p.get(path); page.StatusCode != 200 || !strings.Contains(page.body, `<span lang="en" dir="ltr">`+english[path]+"</span>") {
			t.Errorf("%s: %d, %q is not marked as English", path, page.StatusCode, english[path])
		}
	}
}

// The title says how often backups are made as the form does, for each choice that this has.
func TestTheTitleOfEachSchedule(t *testing.T) {
	for _, language := range []*texts.Language{texts.English(), anotherLanguage(t)} {
		for _, hours := range api.BackupHours {
			title, err := language.Plain(scheduleTitle(hours))
			every, wrong := language.Plain(intervalName(hours))
			if err != nil || wrong != nil || !strings.HasSuffix(title, " "+every) {
				t.Errorf("%d hours: %q %v, and the form says %q %v", hours, title, err, every, wrong)
			}
		}
	}
	if got := texts.InEnglish(scheduleTitle(1)); got != "Back up every hour" {
		t.Error(got)
	}
}

// Every title in the files can be stored and comes back as it was.
func TestEveryTitleCanBeStored(t *testing.T) {
	content, err := os.ReadFile("texts/en/titles.json")
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]any{}
	if err := json.Unmarshal(content, &all); err != nil {
		t.Fatal(err)
	}
	for name := range all {
		var pairs []any
		for _, value := range texts.English().Names()["titles."+name] {
			switch value {
			case "n":
				pairs = append(pairs, value, 3)
			case "time":
				pairs = append(pairs, value, time.Date(2026, 12, 23, 9, 1, 0, 0, time.UTC))
			default:
				pairs = append(pairs, value, "x-"+value)
			}
		}
		title := texts.Of("titles."+name, pairs...)
		text, err := texts.Marshal(title)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		back := jobTitle(store.NewJob{Op: api.OpSiteApply, Title: "in English only", TitleText: text})
		if got, want := texts.InEnglish(back), texts.InEnglish(title); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}
