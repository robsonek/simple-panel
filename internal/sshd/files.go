package sshd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// DropInDir is where the files belong that change the configuration.
	DropInDir = "/etc/ssh/sshd_config.d"

	// IncludeLine makes sshd read them. Debian has it at the top of sshd_config.
	IncludeLine = "Include " + DropInDir + "/*.conf"

	mainFile = "/etc/ssh/sshd_config"
)

// Line is a line in the configuration of sshd.
type Line struct {
	File, Text string
	Keyword    string
	Args       []string
	Match      string // the line of the Match block it belongs to, or ""
}

// Parse splits a file into its lines, without comments.
func Parse(file, text string) []Line {
	var lines []Line
	match := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		// A value may be quoted or follow a "=".
		fields := strings.Fields(strings.NewReplacer("=", " ", `"`, " ").Replace(line))
		if len(fields) == 0 || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.EqualFold(fields[0], "Match") {
			match = line
		}
		lines = append(lines, Line{File: file, Text: line, Keyword: fields[0], Args: fields[1:], Match: match})
	}
	return lines
}

// Lines returns the configuration of sshd with all files that it includes, in
// the order in which sshd reads them. root is the directory that stands for /,
// which only differs in tests.
func Lines(root string) ([]Line, error) {
	var lines []Line
	var read func(file, match string, depth int) error
	read = func(file, match string, depth int) error {
		if depth > 16 { // as in sshd
			return errors.New("the files of the SSH server include each other")
		}
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return err
		}
		for _, line := range Parse(file, string(data)) {
			if line.Match == "" {
				line.Match = match // of the file that includes this one
			}
			lines = append(lines, line)
			if !strings.EqualFold(line.Keyword, "Include") {
				continue
			}
			for _, pattern := range line.Args {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join("/etc/ssh", pattern)
				}
				files, err := filepath.Glob(filepath.Join(root, pattern))
				if err != nil {
					return err
				}
				for _, file := range files {
					if err := read(strings.TrimPrefix(file, root), line.Match, depth+1); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	err := read(mainFile, "", 0)
	return lines, err
}

// IncludesDropIns reports whether sshd reads DropInDir for all connections. conf
// is the text of sshd_config.
func IncludesDropIns(conf string) bool {
	for line := range strings.Lines(conf) {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case strings.EqualFold(fields[0], "Match"):
			return false
		case strings.EqualFold(fields[0], "Include") && slices.Contains(fields[1:], DropInDir+"/*.conf"):
			return true
		}
	}
	return false
}

// Admits returns an error if sshd keeps a user out, with the line to change, and
// otherwise what limits him to some addresses, or "". groups are those of the
// user. pattern is what the advice adds to a list of those who may log in: the
// name of the user or a pattern that it fits. For a list of groups it is group.
func Admits(root string, conf Config, name string, groups []string, pattern, group string) (limit string, err error) {
	where, directive := conf.Access(name, groups)
	if where == Always {
		return "", nil
	}
	lines, err := Lines(root)
	if err != nil {
		return "", err
	}
	scope := func(entry string) Scope {
		if !strings.HasSuffix(directive, "Groups") {
			return ScopeOf(entry, name)
		}
		if slices.ContainsFunc(groups, func(group string) bool { return Match(entry, group) }) {
			return Always
		}
		return Never
	}
	for _, line := range lines {
		if line.Match != "" || !strings.EqualFold(line.Keyword, directive) {
			continue
		}
		found := fmt.Sprintf("%s has the line %q", line.File, line.Text)
		if where == Sometimes {
			if slices.ContainsFunc(line.Args, func(entry string) bool { return scope(entry) == Sometimes }) {
				return fmt.Sprintf("SSH lets %s in from some addresses only, because %s. Make sure that yours is one of them.", name, found), nil
			}
			continue
		}
		advice := ""
		kept := slices.DeleteFunc(slices.Clone(line.Args), func(entry string) bool { return scope(entry) == Always })
		switch {
		case strings.HasPrefix(directive, "Allow"):
			advice = fmt.Sprintf("Change it to %q", line.Text+" "+group)
			if directive == "AllowUsers" {
				advice = fmt.Sprintf("Change it to %q", line.Text+" "+pattern)
			}
		case len(kept) == len(line.Args):
			continue // another line does it
		case len(kept) == 0:
			advice = "The user is all it names, so delete it"
		default:
			advice = fmt.Sprintf("Change it to %q", line.Keyword+" "+strings.Join(kept, " "))
		}
		return "", fmt.Errorf("the SSH server does not let the user %s in: %s. %s. Then run: systemctl reload ssh", name, found, advice)
	}
	return "", fmt.Errorf("the SSH server does not let the user %s in, because of %s in its configuration", name, directive)
}
