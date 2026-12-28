package agent

import (
	_ "embed" // for the program
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

// mail() of PHP starts the program in its setting sendmail_path. The sandbox of a site takes from the one of Postfix what it
// needs, and then it never ends, and the process of PHP neither. So a site gets a program of ours in its place, which fails at
// once then, says so in the log of the site, and starts any other as before. See sendmail.sh.
//
// PHP-FPM has the setting in its pool, which takes a reload and no restart. Whatever else runs PHP for a site finds mailINI,
// because PHP_INI_SCAN_DIR names the directory of the site before that of Debian: the first of them is read first, so what is
// in a later one counts more. A sendmail_path of the owner stays in any case.

//go:embed templates/sendmail.sh
var sendmailScript []byte

var mailSetting = regexp.MustCompile(`(?m)^[ \t]*sendmail_path[ \t]*=`)

func mailProgram(user string) string { return filepath.Join(siteBin(user), "sendmail") }
func mailINI(user string) string     { return filepath.Join(siteBin(user), "mail.ini") }

// sendmailPath is the value of the setting for a site.
func sendmailPath(user string, domain ident.Domain) string {
	return mailProgram(user) + " --log " + phpLog(domain) + " -t -i"
}

// ownMail says where the owner of the server has set sendmail_path himself: for PHP-FPM and for PHP on the command line.
type ownMail struct{ fpm, cli bool }

func (a *Agent) ownMailOf(spec api.SiteSpec) (own ownMail, err error) {
	if spec.PHP == nil {
		return own, nil
	}
	for name, set := range map[string]*bool{"fpm": &own.fpm, "cli": &own.cli} {
		dir := a.at(filepath.Join("/etc/php", spec.PHP.Version.String(), name))
		paths, err := filepath.Glob(filepath.Join(dir, "conf.d", "*.ini"))
		if err != nil {
			return own, err
		}
		for _, path := range append(paths, filepath.Join(dir, "php.ini")) {
			data, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.EISDIR) { // a link of a package that is gone, and what PHP does not read either
				return own, err
			}
			*set = *set || mailSetting.Match(data)
		}
	}
	return own, nil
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
