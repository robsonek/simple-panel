package web

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/api"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/web/texts"
)

// The browser goes on sending a password of the gate that was changed, and five such requests
// close the panel to its owner.
func TestPagesStopAskingOnceTheGateRefusesThem(t *testing.T) { runScript(t, "gate_test.js") }

func TestTimesAreInTheZoneOfTheBrowser(t *testing.T) { runScript(t, "times_test.js") }

func TestMenusOpenAndClose(t *testing.T) { runScript(t, "menu_test.js") }

// Such requests do not keep the session alive. Whoever reads the log of a broken program must not end up
// at the login because of them.
func TestAPageThatWatchesSomethingStaysOpen(t *testing.T) { runScript(t, "watch_test.js") }

func TestAPartThatDoesNotLoadSaysSo(t *testing.T) { runScript(t, "load_test.js") }

func TestButtonsCopyWhatTheyAreFor(t *testing.T) { runScript(t, "copy_test.js") }

func TestTheLogSaysWhyItStops(t *testing.T) { runScript(t, "log_test.js") }

func TestALinkUnfoldsWhatItLeadsTo(t *testing.T) { runScript(t, "fold_test.js") }

func TestWhatIsNotAsUsualStaysUnfolded(t *testing.T) { runScript(t, "loaded_test.js") }

// scriptWords returns what the layout gives app.js to say, as the script has it: under data-not-copied it finds notCopied.
func scriptWords(t *testing.T, language *texts.Language) map[string]string {
	t.Helper()
	layout, err := newSpoken(language, englishPages().pages, slog.Default()).make("error", "layout", page{Title: texts.Of("error.title_failed"), Data: errorPage{Text: texts.Of("error.failed")}})
	if err != nil {
		t.Fatal(err)
	}
	words := map[string]string{}
	for n := range (response{body: string(layout)}).nodes() {
		if !strings.HasSuffix(attr(n, "src"), "/app.js") {
			continue
		}
		for _, a := range n.Attr {
			if name, ok := strings.CutPrefix(a.Key, "data-"); ok {
				parts := strings.Split(name, "-")
				for i := range parts[1:] {
					parts[i+1] = capital(parts[i+1])
				}
				words[strings.Join(parts, "")] = a.Val
			}
		}
	}
	return words
}

// A sentence that the script says and nobody gives it would be "undefined".
func TestTheScriptHasItsWords(t *testing.T) {
	script, err := os.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	says := map[string]bool{}
	for _, m := range regexp.MustCompile(`\bwords\.(\w+)`).FindAllStringSubmatch(string(script), -1) {
		says[m[1]] = true
	}
	words := scriptWords(t, texts.English())
	if len(says) < 20 || !slices.Equal(slices.Sorted(maps.Keys(says)), slices.Sorted(maps.Keys(words))) {
		t.Errorf("the script says %q, and the layout has %q", slices.Sorted(maps.Keys(says)), slices.Sorted(maps.Keys(words)))
	}
	if words["time"] != "%d %m %y, %c UTC" || len(strings.Fields(words["months"])) != 12 || strings.Count(words["passkeyFailed"], "%s") != 1 {
		t.Errorf("what the script puts together: %q, %q, %q", words["time"], words["months"], words["passkeyFailed"])
	}
	for name, text := range scriptWords(t, anotherLanguage(t)) {
		if regexp.MustCompile(`[A-Za-z]{2,}`).MatchString(strings.ReplaceAll(text, "UTC", "")) {
			t.Errorf("%s is not from the files: %q", name, text)
		}
	}
	// No sentence is left in the script itself.
	for line := range strings.SplitSeq(string(script), "\n") {
		code, _, _ := strings.Cut(line, "// ")
		if m := regexp.MustCompile("[\"'`][A-Z][a-z]+ [a-z]+ [^\"'`]*[\"'`]").FindString(code); m != "" {
			t.Errorf("the script has a text of its own: %s", m)
		}
	}
}

// The script puts the time of the browser in the place of that in a choice, so it has to write the one of the server as the server does.
func TestTheScriptFindsTheTimeOfAChoice(t *testing.T) {
	at := time.Date(2026, 8, 3, 7, 5, 9, 0, time.UTC)
	for _, offered := range newPanel(t).languages {
		language := offered.ready().Language
		words := scriptWords(t, language)
		want := strings.NewReplacer("%d", "3", "%m", strings.Fields(words["months"])[7], "%y", "2026", "%c", "07:05:09").Replace(words["time"])
		b := describeBackup(api.BackupSnapshot{ID: "0123abcd", Time: at, Place: api.BackupLocal}, domain("a.test"), "a.test")
		if got, err := language.Plain(b.label()); err != nil || !strings.HasPrefix(got, want+", ") {
			t.Errorf("%s: %q does not begin with %q: %v", language.Tag, got, want, err)
		}
	}
}

// runScript runs a test of app.js in testdata. The computers of the CI have node.
func runScript(t *testing.T, name string) {
	t.Helper()
	node := programInPath("node")
	if node == "" {
		t.Skip("node is not installed")
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	words, err := json.Marshal(scriptWords(t, texts.English()))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{filepath.Join(here, "testdata", name), filepath.Join(here, "static/app.js"), string(words)}
	_, err = sysrun.Exec{}.Run(t.Context(), sysrun.Cmd{Path: node, Args: args})
	var exit *sysrun.ExitError
	if errors.As(err, &exit) {
		t.Fatal(exit.Stderr)
	} else if err != nil {
		t.Fatal(err)
	}
}

// programInPath returns where a program of the developer is, or "".
func programInPath(name string) string {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() && filepath.IsAbs(path) {
			return path
		}
	}
	return ""
}
