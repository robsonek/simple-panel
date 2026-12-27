package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/ident"
)

const programUsage = `usage: simple-panel program list DOMAIN
       simple-panel program stop | start | restart DOMAIN NAME

Shows the programs of a site that run all the time, and how they are. "stop" has one
finish its work, for which there is no limit of time, and pauses it. It stays so until
"start", also over a restart of the server. "restart" has it finish its work and starts it
with the present files. The user of the site can do the same without the domain.`

// programWords are the commands, with how many names of programs follow.
var programWords = map[string]int{"list": 0, "stop": 1, "start": 1, "restart": 1}

// programCommand is run for root.
func programCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	word := ""
	if len(args) > 0 {
		word = args[0]
	}
	if names, known := programWords[word]; !known || len(args) != 2+names {
		fmt.Fprintln(stderr, programUsage)
		return 2
	}
	code := 0
	return max(asRootQuietly("program "+word, stderr, func() error {
		site, err := siteNamed(args[1])
		if err == nil {
			code = newProgramClient(*site, true).run(ctx, word, args[2:], stdout, stderr)
		}
		return err
	}), code)
}

// programClient pauses and starts the programs of a site. It asks nobody for that: it writes into a file, and the
// script that is the first process of a program looks there every two seconds, see program-run.sh. So this works
// for the site with its own rights, from wherever its code runs.
//
// Whoever begins a pause here writes that first and then reads what the script says. The script does it the other
// way round before it starts the command. So one of the two always sees the other.
type programClient struct {
	siteAccount
	root bool // whoever has called it is root

	commands string // the directory with a file for each program of the site
	logs     string
	wanted   string // the links of systemd to what starts with the server

	poll time.Duration
	// young is how long a script may take to write something for the first time. One from before version 0.4 never
	// does. late is how long a program may take to start: systemd waits for at most a minute before it starts one
	// again that has ended with an error.
	young, late time.Duration
}

func newProgramClient(site siteAccount, root bool) programClient {
	return programClient{siteAccount: site, root: root,
		commands: filepath.Join(api.ProgramDir, site.user), logs: filepath.Join(api.SiteLogDir, site.domain.String()), wanted: "/etc/systemd/system/multi-user.target.wants",
		poll: 500 * time.Millisecond, young: 5 * time.Second, late: 90 * time.Second}
}

// ownProgram is one of the programs, by its files.
type ownProgram struct {
	programClient
	name string
}

func (p ownProgram) pause() string {
	return filepath.Join(p.logs, filepath.Base(api.ProgramPause(p.domain, p.name)))
}
func (p ownProgram) says() string {
	return filepath.Join(p.logs, filepath.Base(api.ProgramSays(p.domain, p.name)))
}

// isWanted reports whether the server is to run it. systemd has a link for that, which everybody can see.
func (p ownProgram) isWanted() bool {
	_, err := os.Lstat(filepath.Join(p.wanted, "sp-program-"+p.user+"-"+p.name+".service"))
	return err == nil
}

// how returns a command as whoever reads it can use it, followed by the names of programs.
func (c programClient) how(command string, names ...string) string {
	words := []string{"simple-panel", command}
	if c.root {
		words = []string{"sudo", "simple-panel", command, c.domain.String()}
	}
	return strings.Join(append(words, names...), " ")
}

// readStart returns the first line of a small file, which the site can have made as large as it likes.
func readStart(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

// state is what the script has written last, "" if nothing. works reports whether it runs: then it keeps a lock.
func (p ownProgram) state() (said string, works bool) {
	f, err := os.Open(p.says())
	if err != nil {
		return "", false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	return readStart(p.says()), errors.Is(err, syscall.EWOULDBLOCK)
}

func (p ownProgram) isPaused() bool {
	info, err := os.Stat(p.pause())
	return err == nil && info.Size() > 0
}

// stateOnce is state, once that makes sense. It can be about to be written for the first time, and what the site has
// put there itself is not.
func (p ownProgram) stateOnce() (said string, works bool) {
	for range 20 {
		if said, works = p.state(); slices.Contains([]string{saysBegins, saysRuns, saysEnds, saysPaused}, said) {
			return said, works
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "", works
}

// describe says how it is, for the list.
func (p ownProgram) describe() string {
	said, works := p.stateOnce()
	switch {
	case !p.isWanted():
		return "off"
	case !works && said == "":
		return "not known, because it was started before an update of the panel"
	case said == "":
		return "not known right now"
	case !works || said == saysBegins:
		return "about to start"
	case said == saysPaused:
		if at, err := strconv.ParseInt(readStart(p.pause()), 10, 64); err == nil && at > 0 && at <= time.Now().Unix() {
			return "paused since " + time.Unix(at, 0).UTC().Format("2 Jan 2006, 15:04 UTC")
		}
		return "paused"
	case said == saysEnds && p.isPaused():
		return "finishing its work, then paused"
	case said == saysEnds:
		return "finishing its work"
	}
	return "running"
}

// What program-run.sh writes. Before it looks whether there is a pause, it writes something else.
const (
	saysBegins = "begins"
	saysRuns   = "runs"
	saysEnds   = "ends"
	saysPaused = "paused"
)

func (c programClient) run(ctx context.Context, word string, names []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	do := func() error {
		if word == "list" {
			return c.list(stdout)
		}
		p, err := c.named(names[0])
		if err != nil {
			return err
		}
		switch word {
		case "stop":
			return p.stop(ctx, stdout)
		case "start":
			return p.start(ctx, stdout)
		default:
			return p.restart(ctx, stdout)
		}
	}
	err := do()
	if err != nil {
		fmt.Fprintf(stderr, "simple-panel program %s: %v\n", word, err)
	}
	switch {
	case ctx.Err() != nil && err != nil:
		return 130
	case err != nil:
		return 1
	}
	return 0
}

func (c programClient) all() (programs []ownProgram, err error) {
	entries, err := os.ReadDir(c.commands) // sorted
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		text, ok := strings.CutSuffix(entry.Name(), ".command")
		if name, err := ident.ParseProgramName(text); ok && err == nil {
			programs = append(programs, ownProgram{c, name.String()})
		}
	}
	return programs, nil
}

func (c programClient) list(stdout io.Writer) error {
	programs, err := c.all()
	if err == nil && len(programs) == 0 {
		err = errors.New("this site has no programs. They are added in the panel, on the tab Programs of the site")
	}
	for _, p := range programs {
		fmt.Fprintf(stdout, "%-31s  %s\n", p.name, p.describe())
	}
	return err
}

func (c programClient) named(name string) (ownProgram, error) {
	programs, err := c.all()
	if err != nil {
		return ownProgram{}, err
	}
	var names []string
	for _, p := range programs {
		if p.name == name {
			return p, nil
		}
		names = append(names, p.name)
	}
	if len(names) == 0 {
		return ownProgram{}, fmt.Errorf("there is no program %q: this site has none", name)
	}
	return ownProgram{}, fmt.Errorf("there is no program %q. This site has: %s", name, strings.Join(names, ", "))
}

func (p ownProgram) off() error {
	return fmt.Errorf("%s is off: it is switched off in the panel, or the site is disabled or being restored", p.name)
}

// beginPause leaves a pause from earlier as it is.
func (p ownProgram) beginPause() error {
	for _, path := range []string{p.pause(), p.says()} {
		if info, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("the files for a pause of %s are missing. Apply the settings of the site again in the panel", p.name)
		} else if err != nil {
			return err
		}
		if err := os.Chmod(path, 0o640); err != nil { // the site can have taken it away
			return err
		}
	}
	if p.isPaused() {
		return nil
	}
	return p.write(strconv.FormatInt(time.Now().Unix(), 10) + "\n")
}

func (p ownProgram) endPause() error {
	if !p.isPaused() {
		return nil
	}
	return p.write("")
}

// write never creates the file: only root can, and it would belong to the wrong user then.
func (p ownProgram) write(text string) error {
	f, err := os.OpenFile(p.pause(), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

// until asks again and again whether something is so.
func (p ownProgram) until(ctx context.Context, is func() (bool, error)) error {
	for {
		if done, err := is(); err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.poll):
		}
	}
}

// earlier returns an error if the program was started by a script from before there was a pause. That says nothing,
// also after some time.
func (p ownProgram) earlier(ctx context.Context) error {
	began := time.Now()
	return p.until(ctx, func() (bool, error) {
		if said, _ := p.state(); said != "" {
			return true, nil
		}
		if time.Since(began) < p.young {
			return false, nil
		}
		return false, errors.Join(fmt.Errorf("%s was started before the panel was updated, and cannot be paused until it has started once more. Have it do that with \"%s\" or in the panel, and then try this again", p.name, p.how("site reload")), p.endPause())
	})
}

// noticed waits until the script has seen the pause, or until the command has ended as well.
func (p ownProgram) noticed(ctx context.Context, ended bool, stdout io.Writer) error {
	waits := false
	return p.until(ctx, func() (bool, error) {
		said, works := p.state()
		switch {
		case works && (said == saysPaused || said == saysEnds && !ended):
			return true, nil
		case !works && said != "":
			return true, nil // nothing runs, and the script looks for a pause before it starts anything
		case !works:
			if err := p.earlier(ctx); err != nil {
				return false, err
			}
		}
		if !p.isPaused() {
			return false, fmt.Errorf("%s is not paused any more: somebody has started it, or it was changed in the panel", p.name)
		}
		if !waits {
			waits = true
			fmt.Fprintf(stdout, "Waiting until %s has finished what it is doing. This has no time limit.\n", p.name)
		}
		return false, nil
	})
}

// begun waits until the command was started. finishing is that it still has to end before that, for which this only
// waits if ended is true.
func (p ownProgram) begun(ctx context.Context, ended bool) (finishing bool, err error) {
	since := time.Now()
	err = p.until(ctx, func() (bool, error) {
		said, works := p.state()
		switch {
		case works && said == saysRuns:
			return true, nil
		case works && said == saysEnds:
			if finishing = !ended; finishing {
				return true, nil
			}
			since = time.Now()
		case !works && said == "":
			if err := p.earlier(ctx); err != nil {
				return false, err
			}
		}
		switch {
		case p.isPaused():
			return false, fmt.Errorf("somebody has paused %s again", p.name)
		case time.Since(since) > p.late:
			return false, fmt.Errorf("%s does not start. Its page in the panel says more", p.name)
		}
		return false, nil
	})
	return finishing, err
}

func (p ownProgram) stop(ctx context.Context, stdout io.Writer) error {
	if !p.isWanted() {
		return p.off()
	}
	if err := p.beginPause(); err != nil {
		return err
	}
	if err := p.noticed(ctx, true, stdout); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("nobody waits any more. %s goes on finishing its work, and is paused after that. To have it run again: %s", p.name, p.how("program start", p.name))
		}
		return err
	}
	fmt.Fprintf(stdout, "%s is paused. It starts again with: %s\n", p.name, p.how("program start", p.name))
	return nil
}

func (p ownProgram) start(ctx context.Context, stdout io.Writer) error {
	if err := p.endPause(); err != nil {
		return err
	}
	if !p.isWanted() {
		return fmt.Errorf("%w. It is not paused any more", p.off())
	}
	switch finishing, err := p.begun(ctx, false); {
	case err != nil:
		return err
	case finishing:
		fmt.Fprintf(stdout, "%s is still finishing what it is doing, and starts again after that.\n", p.name)
	default:
		fmt.Fprintf(stdout, "%s runs.\n", p.name)
	}
	return nil
}

// restart pauses the program only until its script knows of it. That starts it again after its work by itself, also
// if nobody waits here any more.
func (p ownProgram) restart(ctx context.Context, stdout io.Writer) error {
	if !p.isWanted() {
		return p.off()
	}
	if err := p.beginPause(); err != nil {
		return err
	}
	err := errors.Join(p.noticed(ctx, false, stdout), p.endPause())
	if err == nil {
		_, err = p.begun(ctx, true)
	}
	if ctx.Err() != nil && err != nil {
		return fmt.Errorf("nobody waits any more. If %s has begun to finish its work, it starts again after that", p.name)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s has started again.\n", p.name)
	return nil
}
