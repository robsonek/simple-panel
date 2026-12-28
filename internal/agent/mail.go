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
// they are left out if the owner has set another program there. PHP reads mailINI also after a file that is given with -c or
// PHPRC, and then only "-d sendmail_path=..." counts more. A site without PHP has none of this.

//go:embed templates/sendmail.sh
var sendmailScript []byte

var (
	mailSetting = regexp.MustCompile(`^[ \t]*sendmail_path[ \t]*=[ \t]*(.*?)[ \t\r]*$`)
	iniSection  = regexp.MustCompile(`^[ \t]*\[[ \t]*(\w*)`)
	// defaultMail is what PHP has by itself. To write it down is no choice of another program.
	defaultMail = regexp.MustCompile(`^["']?/usr/(?:sbin|lib)/sendmail(?:[ \t]+-(?:t|i|ti|it|oi))*["']?[ \t]*(?:;.*)?$`)
	perSite     = regexp.MustCompile(`(?i)^(HOST|PATH)`)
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
	dir, user := filepath.Join("/etc/php", spec.PHP.Version.String()), spec.User.String()
	// If nobody can tell, a site keeps what it has.
	has := func(path string) bool {
		data, err := os.ReadFile(a.at(path))
		return err == nil && strings.Contains(string(data), mailProgram(user))
	}
	own := func(name, first, ours string) bool {
		set, err := a.setsMail(filepath.Join(dir, name), first)
		if err != nil {
			slog.Error("it cannot be told whether somebody has set sendmail_path, so mail() of the site stays as it is", "site", spec.Domain.String(), "error", err)
			return !has(ours)
		}
		return set
	}
	return ownMail{fpm: own("fpm", "php-fpm-fcgi.ini", poolPath(user)), cli: own("cli", "php-cli.ini", mailINI(user))}
}

// setsMail reports whether the files of PHP in dir name another program than the default. The last one counts, as for PHP, which
// reads first in place of php.ini.
func (a *Agent) setsMail(dir, first string) (own bool, err error) {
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
		if value, set := mailValue(data); set {
			own = !defaultMail.MatchString(value)
		}
	}
	return own, nil
}

func (a *Agent) isRegular(path string) bool {
	info, err := os.Stat(a.at(path))
	return err == nil && info.Mode().IsRegular()
}

// mailValue returns the last sendmail_path of a file that counts for all sites, and not only below [HOST=...] or [PATH=...].
func mailValue(data []byte) (value string, set bool) {
	forAll := true
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSuffix(line, "\n")
		if section := iniSection.FindStringSubmatch(line); section != nil {
			forAll = !perSite.MatchString(section[1])
		} else if m := mailSetting.FindStringSubmatch(line); m != nil && forAll {
			value, set = m[1], true
		}
	}
	return value, set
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
