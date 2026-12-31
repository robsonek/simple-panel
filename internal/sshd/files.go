package sshd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/robsonek/simple-panel/internal/sysrun"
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

// fieldsOf splits a line. A value may be quoted or follow a "=".
func fieldsOf(line string) []string {
	return strings.Fields(strings.NewReplacer("=", " ", `"`, " ").Replace(line))
}

// MayApply reports whether the line counts for an existing user, be it only for
// connections from some address or to some port.
func (l Line) MayApply(user string, groups []string) bool {
	if l.Match == "" {
		return true
	}
	fits := func(patterns, name string) bool {
		found := false
		for pattern := range strings.SplitSeq(patterns, ",") {
			pattern, not := strings.CutPrefix(pattern, "!")
			if Match(pattern, name) {
				if not {
					return false
				}
				found = true
			}
		}
		return found
	}
	criteria := fieldsOf(l.Match)[1:]
	for i := 0; i < len(criteria); i++ {
		switch strings.ToLower(criteria[i]) {
		case "all":
			return true
		case "invalid-user":
			return false
		case "user", "group":
			names := []string{user}
			if strings.EqualFold(criteria[i], "group") {
				names = groups
			}
			if i+1 == len(criteria) || !slices.ContainsFunc(names, func(name string) bool { return fits(criteria[i+1], name) }) {
				return false
			}
		}
		i++ // its value
	}
	return true
}

// Parse splits a file into its lines, without comments.
func Parse(file, text string) []Line {
	var lines []Line
	match := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		fields := fieldsOf(line)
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
	lines, _, _, err := load(root)
	return lines, err
}

// load returns the lines and the files that they are in. dirs are the directories of files that
// Include names. They change when such a file is deleted, which sshd does not complain about.
func load(root string) (lines []Line, paths, dirs []string, err error) {
	var read func(file, match string, depth int) error
	read = func(file, match string, depth int) error {
		if depth > 16 { // as in sshd
			return errors.New("the files of the SSH server include each other")
		}
		data, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return err
		}
		paths = append(paths, file)
		for _, line := range Parse(file, string(data)) {
			if line.Match == "" {
				line.Match = match // of the file that includes this one
			}
			lines = append(lines, line)
			if !strings.EqualFold(line.Keyword, "Include") {
				continue
			}
			for _, pattern := range line.Args {
				pattern = included(pattern)
				if tells(pattern) {
					dirs = append(dirs, filepath.Dir(pattern))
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
	err = read(mainFile, "", 0)
	return lines, paths, dirs, err
}

// included is what an argument of Include names.
func included(pattern string) string {
	if filepath.IsAbs(pattern) {
		return pattern
	}
	return filepath.Join("/etc/ssh", pattern)
}

// tells reports whether the directory of files that Include names shows that one has gone, which nothing else does. One such as
// /etc changes all the time for other reasons, and so does /etc/ssh itself with every editor.
func tells(pattern string) bool {
	const wildcards = `*?[\`
	dir := filepath.Dir(pattern)
	return dir != "/etc/ssh" && !strings.ContainsAny(dir, wildcards) && (strings.HasPrefix(dir, "/etc/ssh/") || strings.ContainsAny(filepath.Base(pattern), wildcards))
}

// Unwatched returns the first line of Include with files of which nobody could tell that one has gone, if there is any. The
// directory can be gone as a whole, and a link in its place can lead to another one than before.
func Unwatched(root string) (line Line, found bool, err error) {
	lines, err := Lines(root)
	if err != nil {
		return Line{}, false, err
	}
	for _, line := range lines {
		if !strings.EqualFold(line.Keyword, "Include") {
			continue
		}
		for _, pattern := range line.Args {
			if pattern = included(pattern); !tells(pattern) {
				return line, true, nil
			}
			info, err := os.Lstat(filepath.Join(root, filepath.Dir(pattern)))
			gone := errors.Is(err, os.ErrNotExist)
			if err != nil && !gone {
				return Line{}, false, err
			}
			if gone || !info.IsDir() {
				return line, true, nil
			}
		}
	}
	return Line{}, false, nil
}

// Watched returns whatever changes together with the configuration of sshd: its files, also those without a line, and the
// directories from which it includes some, because only these tell that a file has gone. Not all of it need be there.
func Watched(root string) ([]string, error) {
	_, paths, dirs, err := load(root)
	return append(append(paths, DropInDir), dirs...), err
}

// Stale reports whether somebody has changed the files of the configuration after the
// running server has read them. "sshd -T" starts a new program, which tells what is in the
// files and not what the server does. changedAt is Changed, but for tests, which cannot set that time.
func Stale(ctx context.Context, r sysrun.Runner, root string, changedAt func(path string) (time.Time, error)) (bool, error) {
	return newer(ctx, r, root, func(path string, since int64) (bool, error) {
		changed, err := changedAt(path)
		if err != nil {
			return false, err
		}
		// The clock of a server can be ahead at its first start. Such a time says nothing,
		// and would do so until it has passed.
		return changed.Unix() > since && !changed.After(time.Now()), nil
	})
}

// OtherPort reports whether these ports of the configuration are others than those at which the
// SSH server listens now. A reload then opens and closes ports, whatever the firewall lets in.
// Without any server there is nothing to reload. Only that of ssh.service counts, which a reload
// is about, and not another one of the owner, whose port may be the one that is new here. systemd is
// asked which one it is, unless there is only one and all is the same, as on nearly every server.
func OtherPort(ctx context.Context, r sysrun.Runner, root string, ports []int) (bool, error) {
	processes, err := Processes(root)
	if err != nil || len(processes) == 0 || len(processes) == 1 && slices.Equal(processes[0].Ports, ports) {
		return false, err
	}
	res, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/systemctl", Args: []string{"show", "--property=MainPID", "--value", "ssh.service"}})
	if err != nil {
		return false, err
	}
	main := slices.IndexFunc(processes, func(p Process) bool { return p.PID == strings.TrimSpace(res.Stdout) })
	return main < 0 || !slices.Equal(processes[main].Ports, ports), nil
}

// Changed returns when a file was put where it is or changed last. Nobody can set that
// back, unlike the time of its content, which copies and backups keep.
func Changed(path string) (time.Time, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return time.Time{}, err
	}
	return time.Unix(st.Ctim.Unix()), nil
}

// newer reports whether changed is true for a file of the configuration. since is when the
// running server has read them.
func newer(ctx context.Context, r sysrun.Runner, root string, changed func(path string, since int64) (bool, error)) (bool, error) {
	paths, err := Watched(root)
	if err != nil {
		return false, err
	}
	// A reload changes the state for a moment.
	res, err := r.Run(ctx, sysrun.Cmd{Path: "/usr/bin/systemctl", Args: []string{"show", "--property=StateChangeTimestamp", "--timestamp=unix", "--value", "ssh.service"}})
	if err != nil {
		return false, err
	}
	answer := strings.TrimSpace(res.Stdout)
	if answer == "" {
		return false, nil // it has never run
	}
	since, err := strconv.ParseInt(strings.TrimPrefix(answer, "@"), 10, 64)
	if err != nil {
		return false, fmt.Errorf("systemd does not say since when the SSH server runs: %q", answer)
	}
	for _, path := range paths {
		found, err := changed(filepath.Join(root, path), since)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// Options returns the options with which /etc/default/ssh starts sshd, one for each line that
// has any. They override its configuration.
func Options(root string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(root, "/etc/default/ssh"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var options []string
	for line := range strings.Lines(string(data)) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "SSHD_OPTS=")
		if ok && !slices.Contains([]string{"", `""`, "''"}, value) {
			options = append(options, value)
		}
	}
	return options, nil
}

// Overrides reports whether options from Options name another file of the configuration or
// change a setting, unlike such as -4.
func Overrides(options string) bool {
	const withValue = "CEbcghkpu" // in the same word or in the next one
	words := strings.Fields(strings.NewReplacer(`"`, "", `'`, "").Replace(options))
	for i := 0; i < len(words); i++ {
		letters, ok := strings.CutPrefix(words[i], "-")
		if !ok {
			continue
		}
		for at, letter := range letters {
			if letter == 'f' || letter == 'o' {
				return true
			}
			if strings.ContainsRune(withValue, letter) {
				if at == len(letters)-1 {
					i++
				}
				break
			}
		}
	}
	return false
}

// IncludesDropIns reports whether sshd reads DropInDir for all connections. conf
// is the text of sshd_config.
func IncludesDropIns(conf string) bool {
	for line := range strings.Lines(conf) {
		fields := fieldsOf(line)
		switch {
		case len(fields) == 0:
		case strings.EqualFold(fields[0], "Match"):
			return false
		case strings.EqualFold(fields[0], "Include") && slices.ContainsFunc(fields[1:], func(pattern string) bool {
			return pattern == DropInDir+"/*.conf" || pattern == "sshd_config.d/*.conf" // in /etc/ssh
		}):
			return true
		}
	}
	return false
}

// Where names the line for people.
func (l Line) Where() string {
	text := fmt.Sprintf("%s has the line %q", l.File, l.Text)
	if l.Match != "" {
		text += fmt.Sprintf(" below %q", l.Match)
	}
	return text
}

// Uncertain reports whether nobody can tell from what is known about a connection of a
// user if the line counts for it, because its Match block names more than users and groups.
// known says for whom and from where the connection is.
func (l Line) Uncertain(known Config) bool {
	if l.Match == "" {
		return false
	}
	criteria := fieldsOf(l.Match)[1:]
	for i := 0; i < len(criteria); i++ {
		switch strings.ToLower(criteria[i]) {
		case "all", "invalid-user":
			continue
		case "user", "group":
		case "address":
			if !known.From.IsValid() {
				return true
			}
		default:
			return true
		}
		i++ // its value
	}
	return false
}

// Anywhere is what is known if the connection may come from anywhere.
func (c Config) Anywhere() Config { return Config{} }

// addList adds the line to the lists of who can log in, if it is one of them.
func (c *Config) addList(l Line) {
	for keyword, list := range map[string]*[]string{
		"allowusers": &c.AllowUsers, "denyusers": &c.DenyUsers, "allowgroups": &c.AllowGroups, "denygroups": &c.DenyGroups,
	} {
		if strings.EqualFold(l.Keyword, keyword) {
			*list = append(*list, l.Args...)
		}
	}
}

// keptOutBySome says which Match block keeps a user out on some connections, for
// example from certain addresses, or returns "". The lists of all blocks that apply
// to a connection add up.
func keptOutBySome(lines []Line, conf Config, name string, groups []string) string {
	type block struct{ file, match string }
	some := map[block]*Config{} // each with the lists that always apply
	for _, line := range lines {
		if line.Uncertain(conf.Anywhere()) && line.MayApply(name, groups) {
			some[block{line.File, line.Match}] = &Config{}
		}
	}
	for at, c := range some {
		for _, line := range lines {
			always := line.Match != "" && !line.Uncertain(conf.Anywhere()) && line.MayApply(name, groups)
			if always || at == (block{line.File, line.Match}) {
				c.addList(line)
			}
		}
	}
	for _, line := range lines {
		if c := some[block{line.File, line.Match}]; c != nil {
			if where, directive := c.Access(name, groups); where != Always && strings.EqualFold(line.Keyword, directive) {
				return keptOutSometimes(line, name)
			}
		}
	}
	return ""
}

func keptOutSometimes(line Line, name string) string {
	return fmt.Sprintf("SSH does not let %s in on some connections, because %s.", name, line.Where())
}

// Admits returns an error if sshd keeps a user out, with the line to change, and
// otherwise what limits him to some addresses, or "". groups are those of the
// user. pattern is what the advice adds to a list of those who may log in: the
// name of the user or a pattern that it fits. For a list of groups it is group.
// Match blocks count if conf is that of the user, see EffectiveFrom. One that depends on
// more than is known about the connection only limits him.
func Admits(root string, conf Config, name string, groups []string, pattern, group string) (limit string, err error) {
	where, directive := conf.Access(name, groups)
	if where == Always && conf.User == "" {
		return "", nil
	}
	lines, err := Lines(root)
	if err != nil {
		return "", err
	}
	if where == Always {
		return keptOutBySome(lines, conf, name, groups), nil
	}
	// inEffect tells the lines that the directive comes from: those of a Match block
	// replace the others.
	inEffect := func(line Line) bool {
		if conf.User == "" {
			return line.Match == ""
		}
		return line.MayApply(name, groups) && !slices.ContainsFunc(line.Args, func(entry string) bool {
			return !slices.Contains(conf.Settings[strings.ToLower(directive)], entry)
		})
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
		if !strings.EqualFold(line.Keyword, directive) || !inEffect(line) {
			continue
		}
		found := line.Where()
		if where == Never && line.Uncertain(conf) {
			if limit == "" {
				limit = keptOutSometimes(line, name)
			}
			continue // another line may do it on all connections
		}
		if where == Sometimes {
			if slices.ContainsFunc(line.Args, func(entry string) bool { return scope(entry) == Sometimes }) {
				return fmt.Sprintf("SSH lets %s in from some addresses only, because %s. Make sure that yours is one of them.", name, found), nil
			}
			continue
		}
		var advice string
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
		return "", fmt.Errorf("the SSH server does not let the user %s in: %s. %s. Then run: sudo simple-panel setup", name, found, advice)
	}
	if limit != "" {
		return limit, nil
	}
	return "", fmt.Errorf("the SSH server does not let the user %s in, because of %s in its configuration", name, directive)
}
