package agent

import (
	_ "embed" // for the program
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
	iniSection = regexp.MustCompile(`^[ \t]*\[`)
	perSite    = regexp.MustCompile(`(?i)^\[(?:HOST|PATH)=[^\]\s]+\][ \t]*$`)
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
	user := spec.User.String()
	own := func(ours, name, first string, versions ...string) bool {
		for _, version := range versions {
			set, err := a.setsMail(filepath.Join("/etc/php", version, name), first)
			if err != nil {
				slog.Error("it cannot be told whether somebody has set sendmail_path, so mail() of the site stays as it is", "site", spec.Domain.String(), "error", err)
				data, err := os.ReadFile(a.at(ours))
				return err != nil || !strings.Contains(string(data), mailProgram(user))
			}
			if set {
				return true
			}
		}
		return false
	}
	version := spec.PHP.Version.String()
	return ownMail{fpm: own(poolPath(user), "fpm", "php-fpm-fcgi.ini", version), cli: own(mailINI(user), "cli", "php-cli.ini", a.commandLines(version)...)}
}

// commandLines returns a version of PHP and all others that the server has for the command line. A site can start each of them,
// and its mailINI counts for all.
func (a *Agent) commandLines(version string) []string {
	versions := []string{version}
	dirs, _ := filepath.Glob(a.at("/etc/php/*/cli")) // the pattern is a good one
	for _, dir := range dirs {
		other := filepath.Base(filepath.Dir(dir))
		if there, err := a.exists("/usr/bin/php" + other); other != version && (there || err != nil) { // settings stay after a removal
			versions = append(versions, other)
		}
	}
	return versions
}

// setsMail reports whether the files of PHP in dir name another program than the default anywhere. PHP reads first in place of
// php.ini, if it is there.
//
// Which of several values counts, and what a line within a longer text means, only PHP knows for certain. So each line that is
// not just the default counts, unless it is for certain about one site alone. By mistake a site is then left as it was, and
// never loses a way to send mails that has worked.
func (a *Agent) setsMail(dir, first string) (bool, error) {
	paths := []string{filepath.Join(dir, "php.ini")}
	if a.isRegular(filepath.Join(dir, first)) {
		paths[0] = filepath.Join(dir, first)
	}
	scanned, _ := filepath.Glob(a.at(filepath.Join(dir, "conf.d", "*.ini"))) // the pattern is a good one
	for _, path := range scanned {
		paths = append(paths, filepath.Join(dir, "conf.d", filepath.Base(path)))
	}
	for _, path := range paths {
		if !a.isRegular(path) { // PHP leaves out what is none
			continue
		}
		data, err := os.ReadFile(a.at(path))
		if err != nil {
			return false, err
		}
		if namesMailProgram(string(data)) {
			return true, nil
		}
	}
	return false, nil
}

// namesMailProgram is setsMail for the content of a file.
func namesMailProgram(data string) bool {
	oneSite, quotes := false, 0
	for line := range strings.SplitSeq(strings.ReplaceAll(data, "\r", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), ";") && quotes%2 == 0 {
			continue
		}
		if iniSection.MatchString(line) {
			oneSite = quotes%2 == 0 && perSite.MatchString(line) // and no part of a text that goes over several lines
		}
		if !oneSite && mailSetting.MatchString(line) && !defaultMail.MatchString(line) {
			return true
		}
		quotes += strings.Count(line, `"`) + strings.Count(line, "'")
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
