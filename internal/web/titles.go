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
	english := texts.InEnglish(title)
	text, err := texts.Marshal(title)
	if err != nil { // then it is English everywhere
		if testing.Testing() {
			panic(err)
		}
		slog.Error("the title of a job is stored in English only", "title", english, "error", err)
	}
	return store.NewTitle(english, text)
}

// jobTitle is the title of a job for a page. A job from before the panel stored the text has only the English title, and one
// from another version can have a text that this one does not know.
func jobTitle(job store.NewJob) texts.Text {
	if site, ok := strings.CutPrefix(job.Title, store.SetUpCron); ok && job.TitleText == "" {
		return texts.Of("titles.cron_set_up", "site", site)
	}
	text, err := texts.Unmarshal(job.TitleText)
	if err == nil {
		_, err = texts.English().Plain(text)
	}
	if err != nil {
		return texts.OnlyEnglish(job.Title)
	}
	return text
}

// scheduleTitle is that of the job which changes how often backups are made.
func scheduleTitle(hours int) texts.Text {
	if hours == 24 {
		return texts.Of("titles.backup_every_day")
	}
	return texts.Of("titles.backup_every_hours", "n", hours)
}
