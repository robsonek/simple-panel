package main

import (
	"context"
	"crypto/rand"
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
       simple-panel program start --if-paused DOMAIN NAME

Shows the programs of a site that run all the time, and how they are. "stop" has one
finish its work, for which there is no limit of time, and pauses it. It stays so until
"start", also over a restart of the server. "restart" has it finish its work and starts it
with the present files. "start --if-paused" is for scripts: it does nothing, and is no
error, if the program is not paused, is off or does not exist. The user of the site can do
the same without the domain.`

const startIfPaused = "start --if-paused"

// programWords are the commands, with how many names of programs follow.
var programWords = map[string]int{"list": 0, "stop": 1, "start": 1, startIfPaused: 1, "restart": 1}

// programWord takes the command off what follows "program".
func programWord(args []string) (word string, rest []string) {
	switch {
	case len(args) == 0:
		return "", nil
	case len(args) > 1 && args[0]+" "+args[1] == startIfPaused:
		return startIfPaused, args[2:]
	}
	return args[0], args[1:]
}

// programCommand is run for root.
func programCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	word, args := programWord(args)
	if names, known := programWords[word]; !known || len(args) != 1+names {
		fmt.Fprintln(stderr, programUsage)
		return 2
	}
	code := 0
	return max(asRootQuietly("program "+word, stderr, func() error {
		site, err := siteNamed(args[0])
		if err == nil {
			code = newProgramClient(*site, true).run(ctx, word, args[1:], stdout, stderr)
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
	running  string // the links of systemd to what runs now

	poll time.Duration
	// young is how long a script may take to write something for the first time. One from before version 0.4 never
	// does. late is how long a program may take to start: systemd waits for at most a minute before it starts one
	// again that has ended with an error.
	young, late time.Duration
	turn        time.Duration // how long one waits for another command, which only needs a moment
}

func newProgramClient(site siteAccount, root bool) programClient {
	return programClient{siteAccount: site, root: root,
		commands: filepath.Join(api.ProgramDir, site.user), logs: filepath.Join(api.SiteLogDir, site.domain.String()), wanted: "/etc/systemd/system/multi-user.target.wants", running: "/run/systemd/units",
		poll: 500 * time.Millisecond, young: 5 * time.Second, late: 90 * time.Second, turn: 5 * time.Second}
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
	_, err := os.Lstat(filepath.Join(p.wanted, p.unit()))
	return err == nil
}

// isUp reports whether systemd has it running, whether or not its script says anything. The user of a site sees no
// process of another part of his site. But systemd keeps a link for each unit from its start to its end, which everybody
// can see. known is false if those links are not where they should be.
func (p ownProgram) isUp() (up, known bool) {
	if _, err := os.Lstat(filepath.Join(p.running, "invocation:"+p.unit())); err == nil {
		return true, true
	}
	_, err := os.Lstat(p.running)
	return false, err == nil
}

func (p ownProgram) unit() string { return p.unitOf(p.name) }

func (c programClient) unitOf(name string) string {
	return "sp-program-" + c.user + "-" + name + ".service"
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

// isPausedForGood is isPaused without the pause of a restart, which ends it itself.
func (p ownProgram) isPausedForGood() bool { return p.isPaused() && !isBrief(readStart(p.pause())) }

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
	paused := func() string {
		if since := pausedSince(readStart(p.pause())); !since.IsZero() {
			return "paused since " + since.Format("2 Jan 2006, 15:04 UTC")
		}
		return "paused"
	}
	switch {
	case !p.isWanted():
		return "off"
	case !works && said == "":
		// Its script is one from before version 0.4, which says nothing and knows no pause. After its next start it is
		// that of this version.
		switch up, known := p.isUp(); {
		case up:
			return "running"
		case known:
			return "does not run"
		}
		return "not known right now"
	case said == "":
		return "not known right now"
	case !works || said == saysBegins:
		if p.isPausedForGood() { // such as during a reload: the script looks for a pause before it starts anything
			return paused()
		}
		return "about to start"
	case said == saysPaused:
		return paused()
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
		if word == startIfPaused && errors.Is(err, errNoProgram) {
			fmt.Fprintf(stdout, "Nothing was started: %v\n", err)
			return nil
		}
		if err != nil {
			return err
		}
		switch word {
		case "stop":
			return p.stop(ctx, stdout)
		case "start":
			return p.start(ctx, stdout)
		case startIfPaused:
			return p.startIfPaused(ctx, stdout)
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

var errNoProgram = errors.New("there is no program")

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
		return ownProgram{}, fmt.Errorf("%w %q: this site has none", errNoProgram, name)
	}
	return ownProgram{}, fmt.Errorf("%w %q. This site has: %s", errNoProgram, name, strings.Join(names, ", "))
}

func (p ownProgram) off() error {
	return fmt.Errorf("%s is off: it is switched off in the panel, or the site is disabled or being restored", p.name)
}

// A pause is one line, always as long: when it was asked for first, a number of its own for whoever has written it
// last, and whether it lasts. That of a restart does not: it ends as soon as the script knows of it.
//
// Several commands can be at it at once, also one of root next to one of the site. So each decides and writes while
// it has a lock on the file, writes over what is there in one step, and takes back only what is still its own. The
// file is never emptied to be written: the script would take that for the end of the pause. The agent ends a pause
// without the lock, which the site could keep for ever, and empties the same file in one step as well.
const lasting, brief = "s", "r"

func newPause(since time.Time, kind string) string {
	return fmt.Sprintf("%010d %s %s\n", since.Unix(), rand.Text()[:8], kind)
}

// since is when a pause was asked for first, by its line, or zero.
func pausedSince(line string) time.Time {
	number, _, _ := strings.Cut(strings.TrimSpace(line), " ")
	at, err := strconv.ParseInt(number, 10, 64)
	if err != nil || at <= 0 || at > time.Now().Unix() {
		return time.Time{}
	}
	return time.Unix(at, 0).UTC()
}

// changePause puts what next makes of the present pause in its place. "" is none. It never creates the file: only
// root can, and it would belong to the wrong user then.
func (p ownProgram) changePause(next func(now string) string) (err error) {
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
	f, err := os.OpenFile(p.pause(), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }() // with the lock
	for began := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if time.Since(began) > p.turn {
			return fmt.Errorf("another process of the site keeps the file for the pause of %s, so nothing was changed", p.name)
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return err
	}
	now := string(data)
	text := next(now)
	switch text {
	case now:
		return nil
	case "":
		return f.Truncate(0)
	}
	if _, err := f.WriteAt([]byte(text), 0); err != nil || len(now) <= len(text) {
		return err // to set the length for nothing would fill the file with zeros if the agent has just emptied it
	}
	return f.Truncate(int64(len(text))) // the site has made it longer
}

// beginPause begins a pause that lasts, or makes one that is there last. It returns its line.
func (p ownProgram) beginPause() (mine string, err error) {
	err = p.changePause(func(now string) string {
		since := pausedSince(now)
		if since.IsZero() {
			since = time.Now()
		}
		mine = newPause(since, lasting)
		return mine
	})
	return mine, err
}

func (p ownProgram) endPause() error { return p.changePause(func(string) string { return "" }) }

// errPausedAgain is for a pause that somebody else has begun or made his own meanwhile.
var errPausedAgain = errors.New("somebody has paused it meanwhile")

// isBrief reports whether a pause is that of a restart, which ends it.
func isBrief(line string) bool { return strings.HasSuffix(strings.TrimSpace(line), " "+brief) }

// takeBack ends a pause if it is still the one with this line, or gone already. That of another restart is left to it.
func (p ownProgram) takeBack(line string) error {
	other := false
	err := p.changePause(func(now string) string {
		if now == line {
			return ""
		}
		other = now != "" && !isBrief(now)
		return now
	})
	if err == nil && other {
		return errPausedAgain
	}
	return err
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
// also after some time. mine is the pause that whoever asks has begun, or "": it is taken back.
func (p ownProgram) earlier(ctx context.Context, mine string) error {
	began := time.Now()
	return p.until(ctx, func() (bool, error) {
		if said, _ := p.state(); said != "" {
			return true, nil
		}
		if time.Since(began) < p.young {
			return false, nil
		}
		if mine != "" {
			if err := p.takeBack(mine); err != nil && !errors.Is(err, errPausedAgain) { // whoever has does it himself
				return false, err
			}
		}
		return false, fmt.Errorf("%s was started before the panel was updated, and cannot be paused until it has started once more. Have it do that with \"%s\" or in the panel, and then try this again", p.name, p.how("site reload"))
	})
}

// errStarted is for a pause that somebody has ended while it was waited for.
var errStarted = errors.New("not paused any more")

// noticed waits until the script has seen the pause, or until the command has ended as well.
func (p ownProgram) noticed(ctx context.Context, mine string, ended bool, stdout io.Writer) error {
	waits := false
	return p.until(ctx, func() (bool, error) {
		said, works := p.state()
		if !works && said == "" {
			if err := p.earlier(ctx, mine); err != nil {
				return false, err
			}
			return false, nil
		}
		// If the script does not run, nothing does, and it looks for a pause before it starts anything.
		seen := !works || said == saysPaused || said == saysEnds && !ended
		// The pause is looked at last: what the script says can be from before somebody has ended it.
		if !p.isPaused() {
			return false, fmt.Errorf("%s is %w: somebody has started it, or it was changed in the panel", p.name, errStarted)
		}
		if seen {
			return true, nil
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
			if err := p.earlier(ctx, ""); err != nil {
				return false, err
			}
		}
		pause := readStart(p.pause()) // once, because it can end at any moment
		switch {
		case pause != "" && !isBrief(pause):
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
	mine, err := p.beginPause()
	if err != nil {
		return err
	}
	if err := p.noticed(ctx, mine, true, stdout); err != nil {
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

// startIfPaused is for the end of a deployment, which may have paused the program or not, also a former one that has
// failed. It looks at the pause itself and not at what the script says: right after a reload, that says nothing yet.
func (p ownProgram) startIfPaused(ctx context.Context, stdout io.Writer) error {
	switch {
	case !p.isWanted(): // switching it on ends its pause
		fmt.Fprintf(stdout, "Nothing was started: %v\n", p.off())
		return nil
	case !p.isPausedForGood():
		fmt.Fprintf(stdout, "Nothing was started: %s is not paused.\n", p.name)
		return nil
	}
	return p.start(ctx, stdout)
}

// restart pauses the program only until its script knows of it. That starts it again after its work by itself, also
// if nobody waits here any more. A pause that is there already ends with it. But one that somebody begins meanwhile
// stays: he has been told, or will be, that the program stands still.
func (p ownProgram) restart(ctx context.Context, stdout io.Writer) error {
	if !p.isWanted() {
		return p.off()
	}
	var err error
	for range 10 { // each time others were faster
		if err = p.askAgain(ctx, stdout); !errors.Is(err, errStarted) {
			break
		}
		// Another restart was faster, or a start: then the script may not have seen any pause.
	}
	if err == nil {
		_, err = p.begun(ctx, true)
	}
	switch {
	case ctx.Err() != nil && err != nil:
		return fmt.Errorf("nobody waits any more. If %s has begun to finish its work, it starts again after that", p.name)
	case errors.Is(err, errPausedAgain):
		return fmt.Errorf("somebody has paused %s meanwhile, so it stays paused. It starts again with: %s", p.name, p.how("program start", p.name))
	case err != nil:
		return err
	}
	fmt.Fprintf(stdout, "%s has started again.\n", p.name)
	return nil
}

// askAgain has the script of the program end the command, and start it again after that.
func (p ownProgram) askAgain(ctx context.Context, stdout io.Writer) error {
	var line string
	own := false
	if err := p.changePause(func(now string) string {
		if line, own = now, now == ""; own {
			line = newPause(time.Now(), brief)
		}
		return line
	}); err != nil {
		return err
	}
	err := p.noticed(ctx, line, false, stdout)
	if err != nil && !own {
		return err // it belongs to somebody else, for whom it stays
	}
	return errors.Join(err, p.takeBack(line))
}
