package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/robsonek/simple-panel/internal/status"
)

// Sender looks at a report and sends what is new.
type Sender struct {
	Settings
	Name string // of this computer

	// Look gets a report. An error is news as well.
	Look func(context.Context) (status.Report, error)

	// Places are the files where it may keep its memory, the best one first. The next one is for a disk that is full,
	// which is just what somebody has to be told: without a memory it would tell that at each look.
	Places []string

	Log *slog.Logger

	now    func() time.Time
	moment func() (Moment, error)
	server func(Settings, string) server
}

// NewSender returns a sender for this computer.
func NewSender(s Settings, name string, look func(context.Context) (status.Report, error), places []string, log *slog.Logger) *Sender {
	return &Sender{Settings: s, Name: name, Look: look, Places: places, Log: log, now: time.Now, moment: ThisMoment("/proc"), server: Settings.server}
}

// ThisMoment returns a function that tells the present moment from the files of the kernel in a directory.
func ThisMoment(proc string) func() (Moment, error) {
	return func() (Moment, error) {
		boot, err := os.ReadFile(proc + "/sys/kernel/random/boot_id")
		if err != nil {
			return Moment{}, err
		}
		up, err := os.ReadFile(proc + "/uptime")
		if err != nil {
			return Moment{}, err
		}
		seconds, _, _ := strings.Cut(string(up), " ")
		at, err := strconv.ParseFloat(seconds, 64)
		if err != nil {
			return Moment{}, fmt.Errorf("%s/uptime: %w", proc, err)
		}
		return Moment{strings.TrimSpace(string(boot)), time.Duration(at * float64(time.Second))}, nil
	}
}

// Newest returns the memory that was written last of what is in some files, or an empty one. Those that nobody can read
// do not count: then what is there is told once more.
func Newest(files ...[]byte) *Memory {
	best := &Memory{Version: formatVersion}
	for _, data := range files {
		m := new(Memory)
		if err := json.Unmarshal(data, m); err == nil && m.Seq > best.Seq {
			best = m
		}
	}
	return best
}

func (s *Sender) load() *Memory {
	var files [][]byte
	for _, path := range s.Places {
		data, err := readMemory(path)
		if err == nil {
			files = append(files, data)
		} else if !errors.Is(err, fs.ErrNotExist) {
			s.Log.Warn("cannot read what was told before", "error", err)
		}
	}
	return Newest(files...)
}

// readMemory reads the file of a memory. One that is larger than any that was written does not count, and the next one
// takes its place.
func readMemory(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MostMemory+1))
	if err == nil && len(data) > MostMemory {
		return nil, fmt.Errorf("%s is too large", path)
	}
	return data, err
}

// save keeps the memory in the first place that takes it.
func (s *Sender) save(m *Memory) error {
	m.Version = formatVersion
	m.Seq++
	data, err := m.encode()
	if err != nil {
		return err
	}
	var problems error
	for _, path := range s.Places {
		if err = replaceFile(path, data); err == nil {
			return nil
		}
		problems = errors.Join(problems, err)
	}
	return fmt.Errorf("cannot remember what was told, so nothing is sent: %w", problems)
}

// replaceFile leaves the file as it was, or with all of the data. The directory belongs to the sender, and only one
// runs at a time.
func replaceFile(path string, data []byte) error {
	next := path + ".new"
	f, err := os.OpenFile(next, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(next, path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(next))
	}
	// Or the file could be the one before after a power failure, although the mail is out.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// neverEnded is the reason if nobody has noted how an attempt ended.
const neverEnded = "the program that sends the mails has ended in the middle of an attempt. If that happens again and again, the mail server answers with something that it cannot take. Its log says more: sudo journalctl -u " + Service

// Run looks once, and sends one mail at most. It is an error only if it cannot do its work: a mail server that refuses
// something is noted, for the panel to say.
func (s *Sender) Run(ctx context.Context) error {
	now, err := s.moment()
	if err != nil {
		return err
	}
	report, err := s.Look(ctx)
	if ctx.Err() != nil {
		return ctx.Err() // somebody has stopped this, which says nothing about the server
	}
	if err != nil {
		s.Log.Warn("there is no report", "error", err)
		report = status.Nothing(status.AboutServer, "The program that looks at the server has given no answer. What it says is in its log: sudo journalctl -u 'simple-panel-look@*'", s.now())
	}
	report.Finish()

	m := s.load()
	elapsed := m.passes(now)
	if m.Trying { // the power has failed, or the attempt itself ends this program each time
		m.fails(neverEnded, s.now().UTC().Truncate(time.Second))
	}
	m.uses(s.Settings)
	n, due, check := m.next(report, elapsed)
	if !due && !check {
		return s.save(m)
	}
	to, id := s.server(s.Settings, s.Name), ""
	if due {
		id = m.begins(n, newID(s.From.String()))
	}
	// Before the attempt, so that a mail that arrives twice has the same ID, and one that never ends is noted.
	m.Trying = true
	if err := s.save(m); err != nil {
		return err
	}
	if check {
		err = to.login(ctx)
	} else {
		subject, text := tells(n, s.Name, s.address(), !n.why.Free && m.calm() == mostMails-1)
		err = s.mail(ctx, to, id, subject, text)
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return err
	case err != nil:
		s.Log.Error("cannot send", "error", err)
		m.fails(err.Error(), s.now().UTC().Truncate(time.Second))
	case check:
		m.works()
	default:
		s.Log.Info("a mail was sent", "new", len(n.New), "gone", len(n.Gone))
		m.arrived(n, s.now().UTC().Truncate(time.Second))
	}
	return s.save(m)
}

func (s *Sender) mail(ctx context.Context, to server, id, subject, text string) error {
	data, err := message{ID: id, Name: s.Name, From: s.From.String(), To: s.To.String(), Subject: subject, Text: text, At: s.now()}.encode()
	if err != nil {
		return err
	}
	return to.send(ctx, data)
}

// Test sends a test mail. It remembers nothing.
func (s *Sender) Test(ctx context.Context) error {
	subject, text := testText(s.Name)
	return s.mail(ctx, s.server(s.Settings, s.Name), newID(s.From.String()), subject, text)
}
