package agent

import (
	_ "embed" // for the program
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// mail() of PHP starts the program in its setting sendmail_path. The sandbox of a site takes from the one of Postfix what it
// needs, and then it never ends, and the process of PHP neither. So a site gets a program of ours in its place, which fails at
// once then, says so in the log of the site, and starts any other as before. See sendmail.sh.
//
// PHP-FPM has the setting in its pool, which takes a reload and no restart. Whatever else runs PHP for a site finds mailINI,
// because PHP_INI_SCAN_DIR names the directory of the site after that of Debian. Both count more than all files in /etc/php, so
// they are left out if the owner has set another program there: for the command line in any version, because a site can start each
// of them with the same directory. PHP reads mailINI also after a file that is given with -c or
// PHPRC, and then only "-d sendmail_path=..." counts more. A site without PHP has none of this.

//go:embed templates/sendmail.sh
var sendmailScript []byte

var (
	mailSetting = regexp.MustCompile(`\bsendmail_path\b`)
	// defaultMail is a line with what PHP has by itself, as a whole and in one of the ways in which PHP reads just that. To write
	// it down is no choice of another program.
	defaultMail = func() *regexp.Regexp {
		const value = `/usr/(?:sbin|lib)/sendmail(?:[ \t]+-(?:t|i|ti|it|oi))*[ \t]*`
		return regexp.MustCompile(`^[ \t]*sendmail_path[ \t]*=[ \t]*(?:` + value + `|"` + value + `"|'` + value + `')[ \t]*(?:;.*)?$`)
	}()
	// These are the lines that can only mean one thing, wherever they are, unless a text goes on over them.
	plainComment = regexp.MustCompile(`^[ \t]*(?:;.*)?$`)
	plainSetting = regexp.MustCompile(`^[ \t]*[\w.-]+[ \t]*=[ \t]*(?:[\w./:,&~ \t+-]*|"[^"\\$]*"|'[^'\\$]*')[ \t]*(?:;.*)?$`)
	plainSection = regexp.MustCompile(`^\[[\w. -]+\][ \t]*$`)
	perSite      = regexp.MustCompile(`(?i)^\[(?:HOST|PATH)=[\w./-]+\][ \t]*$`)
)

func mailProgram(user string) string { return filepath.Join(siteBin(user), "sendmail") }
func mailINI(user string) string     { return filepath.Join(siteBin(user), "mail.ini") }

// sendmailPath is the value of the setting for a site.
func sendmailPath(user string, domain ident.Domain) string {
	return mailProgram(user) + " --log " + phpLog(domain) + " -t -i"
}

// ownMail says where the owner of the server has set sendmail_path himself: for PHP-FPM and for PHP on the command line.
type ownMail struct{ fpm, cli bool }

func (a *Agent) ownMailOf(spec api.SiteSpec) ownMail {
	if spec.PHP == nil {
		return ownMail{}
	}
	user, version := spec.User.String(), spec.PHP.Version.String()
	own := func(ours string, of []phpSettings) bool {
		var failed error
		for _, settings := range of {
			set, err := a.setsMail(settings)
			if set {
				return true
			}
			failed = errors.Join(failed, err)
		}
		if failed == nil {
			return false
		}
		slog.Error("it cannot be told whether somebody has set sendmail_path, so mail() of the site stays as it is", "site", spec.Domain.String(), "error", failed)
		data, err := os.ReadFile(a.at(ours))
		return err != nil || !strings.Contains(string(data), mailProgram(user))
	}
	return ownMail{fpm: own(poolPath(user), []phpSettings{{"/etc/php/" + version + "/fpm", "php-fpm-fcgi.ini"}}), cli: own(mailINI(user), a.commandLines(version))}
}

// phpSettings is where a program of PHP has its files. It reads first in place of php.ini, if that is there.
type phpSettings struct{ dir, first string }

// commandLines returns the settings of all that starts PHP on the command line, for a version and all others that the server has. A
// site can start each of them, and its mailINI counts for all.
func (a *Agent) commandLines(version string) (all []phpSettings) {
	for _, program := range []struct{ name, dir, first string }{{"php", "cli", "php-cli.ini"}, {"php-cgi", "cgi", "php-cgi-fcgi.ini"}, {"phpdbg", "phpdbg", "php-phpdbg.ini"}} {
		dirs, _ := filepath.Glob(a.at("/etc/php/*/" + program.dir)) // the pattern is a good one
		for _, dir := range dirs {
			of := filepath.Base(filepath.Dir(dir))
			there, err := a.exists("/usr/bin/" + program.name + of) // settings stay after a removal
			if there || err != nil || of == version && program.name == "php" {
				all = append(all, phpSettings{filepath.Join("/etc/php", of, program.dir), program.first})
			}
		}
	}
	return all
}

// setsMail reports whether the files of a program of PHP name another program than the default anywhere.
//
// Which of several values counts, and what a line within a longer text means, only PHP knows for certain. So each line that is
// not just the default counts, unless it is for certain about one site alone. By mistake a site is then left as it was, and
// never loses a way to send mails that has worked.
func (a *Agent) setsMail(of phpSettings) (set bool, failed error) {
	paths := []string{filepath.Join(of.dir, "php.ini")}
	if a.isRegular(filepath.Join(of.dir, of.first)) {
		paths[0] = filepath.Join(of.dir, of.first)
	}
	scanned, _ := filepath.Glob(a.at(filepath.Join(of.dir, "conf.d", "*.ini"))) // the pattern is a good one
	for _, path := range scanned {
		paths = append(paths, filepath.Join(of.dir, "conf.d", filepath.Base(path)))
	}
	for _, path := range paths {
		if !a.isRegular(path) { // PHP leaves out what is none
			continue
		}
		data, err := os.ReadFile(a.at(path))
		if err == nil && NamesMailProgram(string(data)) {
			return true, nil
		}
		failed = errors.Join(failed, err) // another one can say for certain that there is one
	}
	return false, failed
}

// NamesMailProgram is setsMail for the content of a file.
//
// It does not read the file as PHP does. It believes only lines that are plain: a comment, a section, and a setting with at most one
// text that ends in its line. From the first other one on, such as one with a backslash, a text may go on over the lines, so nothing
// is left out any more until the end of the file, neither a comment nor what is for a single site.
func NamesMailProgram(data string) bool {
	plain, oneSite := true, false
	for line := range strings.SplitSeq(strings.ReplaceAll(data, "\r", "\n"), "\n") {
		setting := false
		if plain {
			switch {
			case plainComment.MatchString(line):
				continue
			case perSite.MatchString(line):
				oneSite = true
				continue
			case plainSection.MatchString(line):
				oneSite = false
				continue
			}
			setting = plainSetting.MatchString(line)
			plain = setting
		}
		if (!setting || !oneSite) && mailSetting.MatchString(line) && !defaultMail.MatchString(line) {
			return true
		}
	}
	return false
}

func (a *Agent) isRegular(path string) bool {
	info, err := os.Stat(a.at(path))
	return err == nil && info.Mode().IsRegular()
}

// mailFiles are in the directory of the commands of a site with PHP.
func mailFiles(spec api.SiteSpec, own ownMail) []file {
	user := spec.User.String()
	settings := "; Managed by simple-panel; changes are overwritten.\n"
	if own.cli {
		settings += "; PHP on the command line has a sendmail_path of its own on this server.\n"
	} else {
		settings += "; For mail() in cron jobs, programs and SSH sessions. To use another program, set sendmail_path in a file in\n" +
			"; /etc/php/" + spec.PHP.Version.String() + "/cli/conf.d.\n" +
			"sendmail_path = \"" + sendmailPath(user, spec.Domain) + "\"\n"
	}
	return []file{{path: mailProgram(user), data: sendmailScript, mode: 0o755}, {path: mailINI(user), data: []byte(settings), mode: 0o644}}
}
