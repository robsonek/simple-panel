package api

import "github.com/robsonek/simple-panel/internal/ident"

// OpLogsTail takes a LogQuery and returns a LogTail. It only reads.
const OpLogsTail = "logs.tail"

// Values of LogQuery.Kind.
const (
	LogAccess = "access" // requests, by nginx
	LogError  = "error"  // problems of nginx with requests
	LogPHP    = "php"    // messages of PHP
	LogCron   = "cron"   // the output of the last run of every cron job
)

const (
	// MaxLogLines is how many lines a LogQuery can ask for.
	MaxLogLines = 2000

	// MaxLogFilter is the longest LogQuery.Contains, in characters.
	MaxLogFilter = 200
)

// LogQuery asks for the last lines of a log of a site.
type LogQuery struct {
	Site     ident.Domain
	Kind     string
	Contains string // only lines with exactly this text; all if empty
	Lines    int    // at most so many, from 1 to MaxLogLines; for LogCron of each job
}

// LogTail is the end of a log. Anybody who sends requests to the site, and the
// site itself, can have written whatever they like into it.
type LogTail struct {
	Parts []LogPart // one, or for LogCron one for each job with matching output
	// Partial: not everything was searched, because that would take too long.
	Partial bool
	// Shortened: there were more matching lines than fit into an answer.
	Shortened bool
	// AllRead: nothing that was to be looked at could not be read. It is also false if an earlier agent answers. Without it,
	// nobody may say that there is nothing in a log: a site can make a file of its own unreadable.
	AllRead bool
}

// LogPart has lines of one file.
type LogPart struct {
	Job   int64  // the cron job, 0 for other logs
	Lines int    // in Text
	Text  []byte // lines that end with a newline, the oldest first
}
