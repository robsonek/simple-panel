//go:build vm

package vm

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"testing"

	"github.com/robsonek/simple-panel/internal/apt"
	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// beforeRun does something right before the first real installation of apt.
type beforeRun struct {
	sysrun.Exec
	do func()
}

func (b *beforeRun) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) {
	if b.do != nil && slices.Contains(c.Args, "DPkg::Tools::Options::/usr/bin/simple-panel::Version=3") {
		do := b.do
		b.do = nil
		do()
	}
	return b.Exec.Run(ctx, c)
}

// The lists of packages change after apt was asked what it would do, and before it does it. Only
// apt itself knows then what it is going to install.
func TestAptInstallsOnlyWhatIsListed(t *testing.T) {
	both := func(what, want string) {
		t.Helper()
		if a, b := version(t, "sp-a"), version(t, "sp-b"); a != want || b != want {
			t.Fatalf("%s: sp-a %q, sp-b %q, want %s", what, a, b, want)
		}
	}
	two := func(versions string) []apt.Update {
		return []apt.Update{{Name: "sp-a", From: "1", To: versions}, {Name: "sp-b", From: "1", To: versions}}
	}
	forget := func([]string) error { return nil }
	refused := func(what string, err error, names ...string) {
		t.Helper()
		var more *apt.MoreNeededError
		if !errors.As(err, &more) {
			t.Fatalf("%s: %v", what, err)
		}
		var got []string
		for _, u := range more.Updates {
			got = append(got, u.Name+" "+u.To)
		}
		if slices.Sort(got); !slices.Equal(got, names) {
			t.Errorf("%s: refused %q, want %q", what, got, names)
		}
	}
	twoPackages(t, 1)
	aptGet(t, "install", "sp-a", "sp-b")

	// sp-a has another partner by now, which is a new package.
	twoPackages(t, 1, 2)
	run := &beforeRun{do: func() {
		offer(t, offered{"sp-a", 2, "sp-b (= 2), sp-new", ""}, offered{"sp-b", 2, "sp-a (= 2)", ""}, offered{"sp-new", 1, "", ""})
	}}
	refused("a new package after the plan", apt.Upgrade(t.Context(), sysruntest.Changer{Runner: run}, nil, two("2"), two("2"), forget), "sp-new 1")
	both("nothing was installed", "1")
	if version(t, "sp-new") != "" {
		t.Error("sp-new is installed")
	}

	twoPackages(t, 1, 2)
	run = &beforeRun{do: func() {}}
	if err := apt.Upgrade(t.Context(), sysruntest.Changer{Runner: run}, nil, two("2"), two("2"), forget); err != nil || run.do != nil {
		t.Fatalf("what is listed: %v, apt was not asked: %v", err, run.do != nil)
	}
	both("what is listed", "2")

	// The same for a repair: sp-a is unpacked in 3, and then there is 4.
	twoPackages(t, 1, 2, 3)
	func() {
		defer holdDailyApt(t)()
		exec.Command("/usr/bin/dpkg", "--unpack", twoDir+"/sp-a_3.deb").Run()
	}()
	run = &beforeRun{do: func() { twoPackages(t, 1, 2, 3, 4) }}
	refused("a repair after another change of the lists", apt.Finish(t.Context(), sysruntest.Changer{Runner: run}, nil, []apt.Update{{Name: "sp-b", To: "3"}}), "sp-a 4", "sp-b 4")
	if b := version(t, "sp-b"); b != "2" {
		t.Errorf("sp-b %q", b)
	}
	if err := apt.Finish(t.Context(), sysruntest.Changer{Runner: &beforeRun{}}, nil, two("4")); err != nil {
		t.Fatal(err)
	}
	both("a repair with what is listed", "4")
}
