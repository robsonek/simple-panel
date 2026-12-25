package web

import (
	"fmt"
	"net/http"

	"github.com/robsonek/simple-panel/internal/api"
)

// Some settings of the server are not those of the panel, but decide how well everything runs. The
// panel says what is wrong with them and what that leads to, and has the commands that correct it. It
// changes none of them by itself.

// advice is about one of these settings.
type advice struct {
	Key   string // one of adviceTopics
	State string // another one whenever the advice is, so that one that somebody has hidden comes back

	Title, Why string

	// Commands are for somebody with sudo, to be pasted as they are. Nothing is lost if they run
	// twice, or if the server has a part of it already. They are "" if something has to be done first.
	Commands string
}

const (
	clockAdvice = "clock"
	swapAdvice  = "swap"
	poolAdvice  = "buffer-pool"
)

// adviceTopics are the keys that there are, and what the audit log calls them.
var adviceTopics = map[string]string{clockAdvice: "the clock", swapAdvice: "the swap", poolAdvice: "the memory of MariaDB"}

// maxAdviceState is how long the state in a form can be.
const maxAdviceState = 64

// adviceOf returns what should be changed, the most important first. What is not known is left out:
// unknownSettings has that.
func adviceOf(s api.ServerSettings) []advice {
	var all []advice
	if s.ClockKnown && !s.ClockSynced {
		all = append(all, adviceAboutClock)
	}
	if s.SwapMB == 0 {
		all = append(all, adviceAboutSwap(s.FreeMB))
	}
	if s.Database != nil && s.MemoryMB > 0 {
		if a, ok := adviceAboutPool(s.MemoryMB, *s.Database); ok {
			all = append(all, a)
		}
	}
	return all
}

// unknownSettings names what adviceOf would have to know.
func unknownSettings(s api.ServerSettings) []unchecked {
	h := new(health) // only for its list
	if !s.ClockKnown {
		h.cannotCheck("whether the clock is right", inAgentLog)
	}
	if s.SwapMB < 0 {
		h.cannotCheck("the swap", inAgentLog)
	}
	if s.SwapMB == 0 && s.FreeMB < 0 {
		h.cannotCheck("how much of the disk with / is free", inAgentLog)
	}
	if s.MemoryMB == 0 {
		h.cannotCheck("how much memory the server has", inAgentLog)
	}
	if s.Database == nil {
		reason := s.DatabaseUnknown
		if reason == "" {
			reason = inAgentLog
		}
		h.cannotCheck("the memory of MariaDB", reason)
	}
	return h.Unchecked
}

// Another program that sets the clock is turned on if the server has one, such as chrony. Only
// without any is one installed, because it would take the place of that. systemd-timedated goes on
// with the programs that were there when it was started, so it has to look again.
// apt waits for the daily updates, which can run at that moment.
var adviceAboutClock = advice{
	Key: clockAdvice, State: "unsynchronized",
	Title: "The clock of this server is not synchronized",
	Why: "Nothing sets it by the time of the internet, so it goes wrong little by little. Once it is wrong, nobody can sign in to this panel, because the codes of the authenticator app depend on the time. Certificates seem to have expired, cron jobs run at the wrong time, and no old backup is deleted.\n" +
		"After the commands it takes up to a minute until this goes away. If it stays, the network of the server lets no time through: that is NTP, port 123 over UDP.",
	Commands: `sudo systemctl stop systemd-timedated
sudo timedatectl set-ntp true || { sudo apt-get install -y -o DPkg::Lock::Timeout=300 systemd-timesyncd && sudo systemctl stop systemd-timedated && sudo timedatectl set-ntp true; }`,
}

const (
	swapSize = 2048     // in MB
	swapRoom = 3 * 2048 // what has to be free on the disk, so that enough is left
)

// The first command uses a file that is there already, and only makes one if there is none that can be
// used. An empty line comes before the one in fstab, whose last line may have no end.
const swapCommands = `grep -q '^/swapfile ' /proc/swaps || sudo swapon /swapfile 2>/dev/null || { sudo rm -f /swapfile && sudo mkswap --size 2G --file /swapfile && sudo swapon /swapfile; }
grep -q '^/swapfile ' /proc/swaps && { grep -q '^/swapfile[[:space:]]' /etc/fstab || printf '\n/swapfile none swap nofail 0 0\n' | sudo tee -a /etc/fstab; }`

func adviceAboutSwap(freeMB int) advice {
	a := advice{
		Key: swapAdvice, Title: "This server has no swap",
		Why: "Swap is a part of the disk that helps out when the memory is full. Without it, the system ends a program as soon as that happens, often MariaDB because it is the largest, and then all sites are without their databases.\n",
	}
	switch {
	case freeMB < 0:
		a.State = "unknown-room"
		a.Why += "It would take 2 GB of the disk with /, but it is not known how much of that is free. The commands are here once it is."
	case freeMB < swapRoom:
		a.State = "no-room"
		a.Why += fmt.Sprintf("It would take 2 GB of the disk with /, but that has only %s left. Make room first, or get a larger disk: the commands are here once 6 GB are free.", humanSize(int64(freeMB)<<20))
	default:
		a.State, a.Commands = "make", swapCommands
		a.Why += "The commands make the file /swapfile with 2 GB, and have it used now and after every start of the server. The sites go on meanwhile."
	}
	return a
}

const (
	poolStep  = 128 // MB; that is also what MariaDB has by default
	poolLarge = 60  // percent of the memory, from which on there may be too little for the rest
)

// adviceAboutPool compares the memory of MariaDB with its data. The size that it advises is never more
// than a quarter of the memory, because the PHP of all sites needs the rest.
func adviceAboutPool(memoryMB int, db api.DatabaseMemory) (a advice, ok bool) {
	roomy := (db.DataMB*5 + 3) / 4 // the data and a quarter
	size := max(poolStep, min((roomy+poolStep-1)/poolStep*poolStep, memoryMB/4/poolStep*poolStep))
	megabytes := func(n int) string { return humanSize(int64(n) << 20) }
	a.Key = poolAdvice
	switch {
	case db.PoolMB < db.DataMB && db.PoolMB < size:
		a.State, a.Title = fmt.Sprintf("raise-%d", size), "MariaDB has too little memory for its data"
		a.Why = fmt.Sprintf("It can keep %s of its data in the memory, but has %s. It reads the rest from the disk again and again, which makes sites slow. The commands give it %s of the %s that this server has.",
			megabytes(db.PoolMB), megabytes(db.DataMB), megabytes(size), megabytes(memoryMB))
	case db.PoolMB*100 > memoryMB*poolLarge && db.PoolMB > size:
		a.State, a.Title = fmt.Sprintf("lower-%d", size), "MariaDB may take too much of the memory"
		a.Why = fmt.Sprintf("It may take %s for its data alone, and this server has %s. Once the memory is full, the system ends a program, often MariaDB because it is the largest, and then all sites are without their databases. The commands leave it %s, for %s of data.",
			megabytes(db.PoolMB), megabytes(memoryMB), megabytes(size), megabytes(db.DataMB))
	default:
		return advice{}, false
	}
	a.Why += "\nMariaDB restarts for that: all databases are gone for some seconds, and sites that need one show errors until then. If a backup or a restore is running, the restart waits for its end.\n" +
		"The file is yours: neither the panel nor an update changes it. If this advice stays, another file in that directory, with a later name, sets innodb_buffer_pool_size as well. Change it there."
	// systemd counts how often a service is started, and would leave MariaDB stopped after five times
	// within ten seconds. The lock is that of the backups, see databaseLock of the agent.
	a.Commands = fmt.Sprintf(`printf '[mariadbd]\ninnodb_buffer_pool_size = %dM\n' | sudo install -m 644 /dev/stdin /etc/mysql/mariadb.conf.d/95-buffer-pool.cnf
sudo systemctl reset-failed mariadb
sudo flock /run/simple-panel-mariadb.lock systemctl restart mariadb`, size)
	return a, true
}

// aboutSettings sorts the advice. hidden has the state in which somebody has hidden it, by key.
func (h *health) aboutSettings(hidden map[string]string) {
	if h.Settings == nil {
		return
	}
	h.NotKnown = unknownSettings(*h.Settings)
	for _, a := range adviceOf(*h.Settings) {
		if state, ok := hidden[a.Key]; ok && state == a.State {
			h.Hidden = append(h.Hidden, a)
			continue
		}
		h.Advice = append(h.Advice, a)
		if a.Key == clockAdvice { // the others can wait
			h.warn(warning{Kind: "warning", Path: "/server", Section: adviceSection, Title: a.Title, Text: "Once it is wrong, nobody can sign in to this panel any more. The page Server has the commands that correct this."})
		}
	}
}

// advised counts the advice that is no warning, in words, or returns "" if there is none.
func (h *health) advised() string {
	n := 0
	for _, a := range h.Advice {
		if a.Key != clockAdvice {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return counted(n, "recommendation")
}

// hideAdvice needs no code: whoever comes later finds it below the others.
func (s *server) hideAdvice(w http.ResponseWriter, r *http.Request) error {
	key, state := r.PostForm.Get("key"), r.PostForm.Get("state")
	if adviceTopics[key] == "" || state == "" || len(state) > maxAdviceState {
		return &statusError{http.StatusBadRequest, "The panel has no such recommendation."}
	}
	if err := s.Store.HideAdvice(r.Context(), key, state); err != nil {
		return err
	}
	return s.adviceChanged(w, r, "advice.hide", key)
}

func (s *server) showAdvice(w http.ResponseWriter, r *http.Request) error {
	key := r.PostForm.Get("key")
	if adviceTopics[key] == "" {
		return &statusError{http.StatusBadRequest, "The panel has no such recommendation."}
	}
	if err := s.Store.ShowAdvice(r.Context(), key); err != nil {
		return err
	}
	return s.adviceChanged(w, r, "advice.show", key)
}

func (s *server) adviceChanged(w http.ResponseWriter, r *http.Request, action, key string) error {
	s.audit(r, visitOf(r).session.Login, action, adviceTopics[key], resultOK)
	http.Redirect(w, r, "/server#"+adviceSection, http.StatusSeeOther)
	return nil
}
