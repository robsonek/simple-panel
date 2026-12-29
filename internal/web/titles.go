package web

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/store"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// titled is the title of a new job: in English, for the audit log and for whoever reads the database, and its text with the
// values, from which the pages make it in their own language.
func titled(title texts.Text) store.Title {
	english, err := texts.English().Plain(title)
	text := ""
	if err == nil {
		text, err = texts.Marshal(title)
	} else {
		english = unnamedJob
	}
	if err != nil { // a mistake of the program, for which nobody's work has to wait
		if testing.Testing() {
			panic(err)
		}
		slog.Error("the title of a job cannot be stored as it should be", "title", english, "error", err)
	}
	return store.NewTitle(english, text)
}

// unnamedJob is the title of a job whose own one cannot be written.
const unnamedJob = "A job of the panel"

// jobTitle is the title of a job for a page. A job from before the panel stored the text has only the English title, and so has
// one whose text cannot be written, because another version has stored it.
func jobTitle(job store.NewJob) texts.Text {
	english := texts.OnlyEnglish(job.Title)
	if site, ok := strings.CutPrefix(job.Title, store.SetUpCron); ok && job.TitleText == "" {
		return texts.Else(texts.Of("titles.cron_set_up", "site", site), english)
	}
	text, err := texts.Unmarshal(job.TitleText)
	if err != nil {
		return english
	}
	return texts.Else(text, english)
}

// scheduleTitle is that of the job which changes how often backups are made.
func scheduleTitle(hours int) texts.Text {
	if hours == 24 {
		return texts.Of("titles.backup_every_day")
	}
	return texts.Of("titles.backup_every_hours", "n", hours)
}
