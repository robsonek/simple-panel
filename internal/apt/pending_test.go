package apt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

// What apt 3.0.4 of Debian 13 has printed.
const simulated = `Reading package lists...
Calculating upgrade...
The following NEW packages will be installed:
  linux-image-6.12.122+deb13-cloud-arm64
The following packages have been kept back:
  sudo
  tar
The following packages will be upgraded:
  dbus libc6 linux-image-cloud-arm64 nginx php8.4-fpm
9 upgraded, 1 newly installed, 0 to remove and 1 not upgraded.
Inst nginx [1.31.10-1~trixie] (1.31.11-1~trixie nginx:13.0/stable [arm64])
Inst dbus [1.16.2-2] (1.16.6-0+deb13u1 Debian-Security:13/stable-security [arm64]) []
Inst libc6:armhf [2.41-12+deb13u5] (2.41-12+deb13u6 Debian-Security:13/stable-security, Debian:13.8/stable [armhf])
Inst linux-image-6.12.122+deb13-cloud-arm64 (6.12.122-1 Debian-Security:13/stable-security [arm64])
Inst linux-image-cloud-arm64 [6.12.118-1] (6.12.122-1 Debian-Security:13/stable-security [arm64])
Inst php8.4-fpm [8.4.28-1+0] (8.4.29-1+debsuryorg13.1+1 trixie [arm64])
Inst base-files [13.7] (13.8+deb13u8 Debian:13.8/stable [arm64])
Inst own-tool [1.0] (1.1 nowhere [all])
Conf dbus (1.16.6-0+deb13u1 Debian-Security:13/stable-security [arm64])
`

const policy = `nginx:
  Installed: 1.31.10-1~trixie
  Candidate: 1.31.11-1~trixie
  Version table:
     1.31.11-1~trixie 500
         -1 https://nginx.org/packages/mainline/debian trixie/nginx arm64 Packages
 *** 1.31.10-1~trixie 500
         -1 https://nginx.org/packages/mainline/debian trixie/nginx arm64 Packages
        100 /var/lib/dpkg/status
     1.26.3-3+deb13u12 500
        500 mirror+file:/etc/apt/mirrors/debian-security.list trixie-security/main arm64 Packages
php8.4-fpm:
  Installed: 8.4.28-1+0
  Candidate: 8.4.29-1+debsuryorg13.1+1
  Version table:
     8.4.29-1+debsuryorg13.1+1 500
        500 https://packages.sury.org/php trixie/main arm64 Packages
 *** 8.4.28-1+0 100
        100 /var/lib/dpkg/status
own-tool:
  Installed: 1.0
  Candidate: 1.1
  Version table:
     1.1 500
        500 https://tools.example/apt trixie/main all Packages
 *** 1.0 100
        100 /var/lib/dpkg/status
`

func answer(stdout string) (sysrun.Result, error) { return sysrun.Result{Stdout: stdout}, nil }

func TestFindPending(t *testing.T) {
	var calls []string
	run := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		calls = append(calls, c.Path+" "+strings.Join(c.Args, " "))
		switch c.Path {
		case aptCache:
			return answer(policy)
		case dpkgQuery:
			return answer("installed nginx\n")
		case aptMark:
			return answer("sudo\nother\n")
		}
		return answer(simulated)
	}}
	p, err := FindPending(t.Context(), run, Upstream)
	if err != nil {
		t.Fatal(err)
	}
	want := []Update{
		{"base-files", "13.7", "13.8+deb13u8", SourceDebian},
		{"dbus", "1.16.2-2", "1.16.6-0+deb13u1", SourceSecurity},
		{"libc6:armhf", "2.41-12+deb13u5", "2.41-12+deb13u6", SourceSecurity},
		{"linux-image-6.12.122+deb13-cloud-arm64", "", "6.12.122-1", SourceSecurity},
		{"linux-image-cloud-arm64", "6.12.118-1", "6.12.122-1", SourceSecurity},
		{"nginx", "1.31.10-1~trixie", "1.31.11-1~trixie", "nginx"},
		{"own-tool", "1.0", "1.1", SourceOther},
		{"php8.4-fpm", "8.4.28-1+0", "8.4.29-1+debsuryorg13.1+1", "sury"},
	}
	if !slices.Equal(p.Updates, want) {
		t.Errorf("updates:\n%+v\nwant\n%+v", p.Updates, want)
	}
	if !slices.Equal(p.Kept, []string{"sudo", "tar"}) || !slices.Equal(p.Held, []string{"sudo"}) || !slices.Equal(p.HeldBack(), []string{"tar"}) {
		t.Errorf("kept %q, held %q", p.Kept, p.Held)
	}
	if !strings.Contains(calls[1], " -s ") || !strings.Contains(calls[1], "Debug::NoLocking=true") || !strings.HasPrefix(calls[2], aptCache+" policy -- nginx dbus ") {
		t.Errorf("ran %q", calls)
	}
}

func TestNothingIsPending(t *testing.T) {
	run := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path == dpkgQuery {
			return answer("")
		}
		if c.Path != aptGet {
			t.Errorf("ran %s", c.Path)
		}
		return answer("Calculating upgrade...\n0 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.\n")
	}}
	if p, err := FindPending(t.Context(), run, Upstream); err != nil || len(p.Updates)+len(p.Kept) > 0 {
		t.Errorf("%+v, %v", p, err)
	}
}

// These names become arguments of a program that root runs.
func TestStrangeNamesAreRefused(t *testing.T) {
	for _, line := range []string{"Inst --force [1] (2 Debian:13/stable [all])", "Inst a/b [1] (2 x [all])", "Inst abc [1] (-o x [all])", "Inst abc- [1] (2 x [all])"} {
		run := &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
			if c.Path == dpkgQuery {
				return answer("")
			}
			if c.Path != aptGet {
				t.Errorf("%s: ran %s", line, c.Path)
			}
			return answer(line + "\n")
		}}
		if _, err := FindPending(t.Context(), run, nil); err == nil {
			t.Errorf("%s: no error", line)
		}
	}
	for _, u := range []Update{{Name: "-o", From: "1", To: "2"}, {Name: "abc", From: "1", To: "2 x"}, {Name: "abc", From: "1", To: "-"}} {
		if err := Upgrade(t.Context(), &sysruntest.Fake{}, nil, []Update{u}, nil, nil); err == nil {
			t.Errorf("%+v: no error", u)
		}
	}
}

func TestRefreshSaysWhichSourceIsWrong(t *testing.T) {
	const signature = `W: An error occurred during the signature verification. The repository is not updated and the previous index files will be used. OpenPGP signature verification failed: https://packages.sury.org/php trixie InRelease: Sub-process /usr/bin/sqv returned an error code (1), error message is: Missing key 15058500A0235D97F5D10063B188E2B695BD4743, which is needed to verify signature.
E: Failed to fetch https://packages.sury.org/php/dists/trixie/InRelease  Sub-process /usr/bin/sqv returned an error code (1)
`
	for _, tt := range []struct {
		name, stderr string
		code         int
		want         []string // sources
	}{
		{"all is well", "", 0, nil},
		{"a word of advice", "W: https://nginx.org/x: Key is stored in legacy trusted.gpg keyring\n", 0, nil},
		{"a signature", signature + "E: Some index files failed to download. They have been ignored, or old ones used instead.\n", 100, []string{"sury"}},
		{"several", signature + "E: Failed to fetch https://nothing.invalid:8000/x/dists/trixie/InRelease  Could not resolve 'nothing.invalid'\n", 100, []string{"sury", "nothing.invalid:8000"}},
		{"a password", "E: Failed to fetch https://ola:s3cret@tools.example/apt/dists/trixie/InRelease  401  Unauthorized\n", 100, []string{"tools.example"}},
		{"two sources that contradict each other", "E: Conflicting values set for option Signed-By\nE: The list of sources could not be read.\n", 100, []string{""}},
		{"no reason", "", 100, []string{""}},
	} {
		s := newSystem(t)
		s.apt = func(args []string) (sysrun.Result, error) {
			if tt.code == 0 {
				return sysrun.Result{Stderr: tt.stderr}, nil
			}
			return exit(tt.code, tt.stderr)
		}
		problems, err := Refresh(t.Context(), s.fake, Upstream)
		var got []string
		for _, p := range problems {
			got = append(got, p.Source)
			if strings.Contains(p.Message+p.Source, "s3cret") {
				t.Errorf("%s: message %q", tt.name, p.Message)
			}
			if p.Message == "" || len(p.Message) > maxProblem+3 {
				t.Errorf("%s: message %q", tt.name, p.Message)
			}
		}
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, %v, want %q", tt.name, got, err, tt.want)
		}
	}
}

// upgrades is a server with updates.
type upgrades struct {
	*system
	has       map[string]string // versions by package
	automatic []string
	marked    []string
	ran       []string
	// installs says what an installation does.
	installs func(install []string) (sysrun.Result, error)
	// drags are updates that apt would install as well, and late those that it has found only
	// after it was asked for its plan.
	drags, late []Update
}

// hooked does what apt does with DPkg::Pre-Install-Pkgs right before it changes something.
func hooked(t *testing.T, args []string, plan []Update, removed ...string) error {
	t.Helper()
	i := slices.IndexFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "DPkg::Pre-Install-Pkgs::=/usr/bin/simple-panel hook packages ")
	})
	if i < 0 || !slices.Contains(args, "DPkg::Tools::Options::/usr/bin/simple-panel::Version=3") {
		t.Errorf("nobody looks at what apt does: %q", args)
		return nil
	}
	text := planText(plan)
	for _, name := range removed {
		text += name + " 1 arm64 none > - - none **REMOVE**\n"
	}
	return CheckPlan(strings.NewReader(text), args[i][strings.LastIndex(args[i], " ")+1:])
}

// planText is what apt writes about a plan.
func planText(plan []Update) string {
	text := "VERSION 3\nAPT=\nAPT::Architecture=arm64\nAPT::Architectures=\n\n"
	for _, action := range []string{"/var/cache/apt/archives/x_1.deb", "**CONFIGURE**"} {
		for _, u := range plan {
			name, arch, foreign := strings.Cut(u.Name, ":")
			if !foreign {
				arch = "all"
			}
			from := u.From + " " + arch
			if u.From == "" {
				from = "- -"
			}
			text += fmt.Sprintf("%s %s none < %s %s none %s\n", name, from, u.To, arch, action)
		}
	}
	return text
}

func newUpgrades(t *testing.T) *upgrades {
	u := &upgrades{system: newSystem(t), has: map[string]string{"dbus": "1.0", "nginx": "1.0"}, automatic: []string{"dbus"}}
	u.installs = func(install []string) (sysrun.Result, error) {
		for _, arg := range install {
			name, version, _ := strings.Cut(arg, "=")
			u.has[name] = version
		}
		return sysrun.Result{}, nil
	}
	u.fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		u.ran = append(u.ran, c.Path+" "+strings.Join(c.Args, " "))
		named := c.Args[slices.Index(c.Args, "--")+1:]
		switch c.Path {
		case aptGet:
			if slices.Contains(c.Args, "--download-only") {
				return sysrun.Result{}, nil
			}
			if c.Args[0] == "-s" {
				var out strings.Builder
				for _, arg := range named {
					name, version, _ := strings.Cut(arg, "=")
					fmt.Fprintf(&out, "Inst %s [%s] (%s x [arm64])\n", name, u.has[name], version)
				}
				for _, d := range u.drags {
					fmt.Fprintf(&out, "Inst %s [%s] (%s x [arm64])\n", d.Name, d.From, d.To)
				}
				return answer(out.String())
			}
			plan := slices.Concat(u.drags, u.late)
			for _, arg := range named {
				name, version, _ := strings.Cut(arg, "=")
				plan = append(plan, Update{Name: name, From: u.has[name], To: version})
			}
			if err := hooked(t, c.Args, plan); err != nil {
				return exit(100, "E: Sub-process /usr/bin/simple-panel hook packages returned an error code (1)")
			}
			u.automatic = nil // apt takes what is named for installed by hand
			return u.installs(named)
		case aptMark:
			if c.Args[0] == "auto" {
				u.marked = named
				return sysrun.Result{}, nil
			}
			return answer(strings.Join(u.automatic, "\n"))
		case dpkgQuery:
			var out strings.Builder
			for _, name := range named {
				if version := u.has[name]; version != "" {
					fmt.Fprintf(&out, "%s arm64 installed %s\n", name, version)
				}
			}
			return answer(out.String())
		case dpkg:
			return sysrun.Result{}, nil
		}
		t.Errorf("ran %s", c.Path)
		return sysrun.Result{}, nil
	}
	return u
}

var twoUpdates = []Update{{"dbus", "1.0", "1.1", SourceSecurity}, {"library", "", "3", SourceSecurity}, {"nginx", "1.0", "1.2", "nginx"}}

func TestUpgrade(t *testing.T) {
	u := newUpgrades(t)
	var remembered []string
	err := Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, func(automatic []string) error { remembered = automatic; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if u.has["dbus"] != "1.1" || !slices.Equal(remembered, []string{"dbus"}) || !slices.Equal(u.marked, []string{"dbus"}) {
		t.Errorf("has %v, remembered %q, marked %q", u.has, remembered, u.marked)
	}
	for _, line := range u.ran {
		if !strings.HasPrefix(line, aptGet) {
			continue
		}
		for _, want := range []string{"--no-remove", "-y --only-upgrade", "--force-confold", "Pattern-Only=true", "-- dbus=1.1"} {
			if !strings.Contains(line, want) {
				t.Errorf("without %s: %s", want, line)
			}
		}
	}
}

// Nobody may take an update for installed because apt has not complained.
func TestUpgradeLooksAtWhatIsInstalled(t *testing.T) {
	remember := func([]string) error { return nil }
	u := newUpgrades(t)
	u.has["library"] = "3"
	u.installs = func([]string) (sysrun.Result, error) { u.has["dbus"] = "1.1"; return sysrun.Result{}, nil }
	if err := Upgrade(t.Context(), u.fake, nil, twoUpdates, twoUpdates, remember); err == nil || !strings.Contains(err.Error(), "not installed: nginx") {
		t.Errorf("one was left out: %v", err)
	}
	u = newUpgrades(t)
	if err := Upgrade(t.Context(), u.fake, nil, twoUpdates, twoUpdates, remember); err == nil || !strings.Contains(err.Error(), "not installed: library") {
		t.Errorf("a new package did not come: %v", err)
	}
	u = newUpgrades(t)
	u.installs = func([]string) (sysrun.Result, error) {
		u.has["dbus"] = "1.1"
		return exit(100, "E: Sub-process /usr/bin/dpkg returned an error code (1)")
	}
	err := Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, remember)
	if err == nil || !strings.Contains(err.Error(), "all updates are installed, but") {
		t.Errorf("an error of another package: %v", err)
	}
	if !slices.Equal(u.marked, []string{"dbus"}) {
		t.Errorf("after an error: marked %q", u.marked)
	}
}

func TestUpgradeStopsIfNothingCanBeRemembered(t *testing.T) {
	u := newUpgrades(t)
	disk := errors.New("the disk is full")
	if err := Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, func([]string) error { return disk }); !errors.Is(err, disk) || u.has["dbus"] != "1.0" {
		t.Errorf("%v, has %v", err, u.has)
	}
}

func TestUpgradeSaysWhatWouldBeRemoved(t *testing.T) {
	u := newUpgrades(t)
	handle := u.fake.Handle
	u.fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path != aptGet {
			return handle(c)
		}
		res, err := exit(100, "E: Packages need to be removed but remove is disabled.")
		res.Stdout = "The following packages will be REMOVED:\n  own-tool\n"
		return res, err
	}
	if err := Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, nil); err == nil || !strings.Contains(err.Error(), "apt would remove own-tool") {
		t.Errorf("%v", err)
	}
}

// A page has listed some updates, and nothing else may come with them.
func TestUpgradeInstallsNothingThatWasNotListed(t *testing.T) {
	remember := func([]string) error { return nil }
	for _, tt := range []struct {
		name   string
		drags  Update
		refuse bool
	}{
		{"another update", Update{Name: "libssl3t64", From: "3.0", To: "3.1"}, true},
		{"a new package", Update{Name: "own-new", To: "1"}, true},
		{"another version of a listed one", Update{Name: "nginx", From: "1.0", To: "1.3"}, true},
		{"a listed one", twoUpdates[2], false},
	} {
		u := newUpgrades(t)
		u.drags = []Update{tt.drags}
		err := Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, remember)
		var more *MoreNeededError
		if errors.As(err, &more) != tt.refuse || tt.refuse && (u.has["dbus"] != "1.0" || len(more.Updates) != 1 || more.Updates[0].Name != tt.drags.Name) {
			t.Errorf("%s: %v, has %v", tt.name, err, u.has)
		}
		// The lists change, or somebody installs something, after apt was asked.
		u = newUpgrades(t)
		u.late = []Update{tt.drags}
		err = Upgrade(t.Context(), u.fake, nil, twoUpdates[:1], twoUpdates, remember)
		if more = nil; errors.As(err, &more) != tt.refuse || tt.refuse && (u.has["dbus"] != "1.0" || len(more.Updates) != 1 || more.Updates[0].Name != tt.drags.Name || !slices.Equal(u.marked, []string{"dbus"})) {
			t.Errorf("%s, after the plan: %v, has %v, marked %q", tt.name, err, u.has, u.marked)
		}
	}
}

// cutOff is a server on which an installation was cut off between sp-a and sp-b, which need each
// other in the same version. It answers like apt 3.0 and dpkg of Debian 13 do.
type cutOff struct {
	*system
	a, b   string   // versions
	half   []string // packages that are only half installed
	newest string
	late   string   // the newest version from the real run on, if that is another one
	broken string   // the postinst of this one always fails
	ran    []string // what has changed something
}

func newCutOff(t *testing.T, a, b string, half ...string) *cutOff {
	s := &cutOff{system: newSystem(t), a: a, b: b, half: half, newest: "2"}
	const refused = "E: Unmet dependencies. Try 'apt --fix-broken install' with no packages (or specify a solution).\n"
	s.fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		line := strings.Join(c.Args, " ")
		switch c.Path {
		case dpkgQuery:
			var out strings.Builder
			for _, name := range []string{"sp-a", "sp-b"} {
				state := "installed"
				if slices.Contains(s.half, name) {
					state = "unpacked"
				}
				fmt.Fprintln(&out, state, name)
			}
			return answer(out.String())
		case dpkg:
			s.ran = append(s.ran, "configure")
			if s.a != s.b {
				return exit(1, "dependency problems prevent configuration of sp-a")
			}
			return sysrun.Result{}, nil
		case aptCache:
			return answer("sp-b:\n  Version table:\n     2 500\n        500 https://nginx.org/packages/mainline/debian trixie/nginx arm64 Packages\n")
		case aptGet:
			if !strings.Contains(line, "--no-remove") && !strings.Contains(line, "upgrade") && !strings.HasSuffix(line, "check") && !strings.HasSuffix(line, " update") {
				t.Errorf("this could remove something: %s", line)
			}
			fix := strings.Contains(line, "--fix-broken") && !strings.Contains(line, " -- ")
			if s.a != s.b && !fix {
				return exit(100, refused)
			}
			if c.Args[0] != "-s" && s.late != "" {
				s.newest = s.late
			}
			var plan []string
			var updates []Update
			switch {
			case fix && s.a != s.b, strings.Contains(line, "--reinstall"):
				for _, p := range [][2]string{{"sp-a", s.a}, {"sp-b", s.b}} {
					if p[1] != s.newest || strings.HasSuffix(line, " "+p[0]) {
						plan = append(plan, fmt.Sprintf("Inst %s [%s] (%s x [all])", p[0], p[1], s.newest))
						updates = append(updates, Update{Name: p[0], From: p[1], To: s.newest})
					}
				}
			case strings.Contains(line, "upgrade"):
				plan = []string{"Inst other [1] (2 x [all])"}
			}
			if c.Args[0] != "-s" && !strings.HasSuffix(line, " update") && !strings.Contains(line, "--download-only") {
				if err := hooked(t, c.Args, updates); err != nil {
					return exit(100, "E: Failure running script")
				}
				s.ran = append(s.ran, line)
				s.a, s.b, s.half = s.newest, s.newest, nil
				if s.broken != "" {
					s.half = []string{s.broken}
				}
			}
			return answer(strings.Join(plan, "\n") + "\n")
		}
		t.Errorf("ran %s", c.Path)
		return sysrun.Result{}, nil
	}
	return s
}

func TestFinishAfterACutBetweenTwoPackages(t *testing.T) {
	a2, b2, a3, b3 := Update{Name: "sp-a", To: "2"}, Update{Name: "sp-b", To: "2"}, Update{Name: "sp-a", To: "3"}, Update{Name: "sp-b", To: "3"}
	for _, tt := range []struct {
		name   string
		a, b   string
		half   []string
		newest string
		late   string
		listed []Update
		more   string // that nobody has listed
		step   string // the command that finishes it
	}{
		{"one is unpacked, the other listed", "2", "1", []string{"sp-a"}, "2", "", []Update{b2}, "", "--fix-broken"},
		{"the other is not listed", "2", "1", []string{"sp-a"}, "2", "", nil, "sp-b 2", ""},
		{"another version is listed", "2", "1", []string{"sp-a"}, "3", "", []Update{a2, b2}, "sp-a 3, sp-b 3", ""},
		{"only that of the other is listed", "2", "1", []string{"sp-a"}, "3", "", []Update{b3}, "sp-a 3", ""},
		{"both newer ones are listed", "2", "1", []string{"sp-a"}, "3", "", []Update{a3, b3}, "", "--fix-broken"},
		{"both are half installed, and one is old", "2", "1", []string{"sp-a", "sp-b"}, "2", "", nil, "sp-b 2", ""},
		{"none is half installed", "2", "1", nil, "2", "", []Update{b2}, "", "--fix-broken"},
		{"none is half installed, and none listed", "2", "1", nil, "2", "", nil, "sp-b 2", ""},
		{"cut off while the first was unpacked", "1", "1", []string{"sp-a"}, "2", "", []Update{a2, b2}, "", "--reinstall"},
		{"and the other is not listed", "1", "1", []string{"sp-a"}, "2", "", []Update{a2}, "sp-b 2", ""},
		{"its postinst fails", "2", "2", []string{"sp-a"}, "2", "", nil, "", "--reinstall"},
		{"the lists change after the plan", "2", "1", []string{"sp-a"}, "2", "3", []Update{b2}, "sp-a 3, sp-b 3", ""},
		{"and when it is installed again", "1", "1", []string{"sp-a"}, "2", "3", []Update{a2, b2}, "sp-a 3, sp-b 3", ""},
	} {
		s := newCutOff(t, tt.a, tt.b, tt.half...)
		s.newest, s.late = tt.newest, tt.late
		err := Finish(t.Context(), s.fake, nil, tt.listed)
		var more *MoreNeededError
		if errors.As(err, &more); tt.more != "" {
			if more == nil || !strings.HasSuffix(more.Error(), "install "+tt.more) || len(s.ran) != 1 {
				t.Errorf("%s: %v, ran %q", tt.name, err, s.ran)
			}
			continue
		}
		if err != nil || len(s.ran) != 2 || s.ran[0] != "configure" || !strings.Contains(s.ran[1], tt.step) || !strings.Contains(s.ran[1], "--force-confold") {
			t.Errorf("%s: %v, ran %q", tt.name, err, s.ran)
		}
	}
	s := newCutOff(t, "2", "2", "sp-a")
	s.broken = "sp-a"
	if err := Finish(t.Context(), s.fake, nil, nil); err == nil || !strings.Contains(err.Error(), "still only half installed: sp-a") {
		t.Errorf("%v", err)
	}
}

// The setup and the installation of PHP meet such a server as well, and apt refuses them everything.
func TestInstallAfterACutBetweenTwoPackages(t *testing.T) {
	// It would update something that nobody has chosen, also if that is half installed.
	s := newCutOff(t, "2", "1", "sp-a", "sp-b")
	err := Install(t.Context(), s.fake, nil, "php8.4-fpm")
	var more *MoreNeededError
	if !errors.As(err, &more) || !strings.Contains(err.Error(), "sudo apt --fix-broken install") || !strings.Contains(err.Error(), "The page Server lists them") || !strings.Contains(err.Error(), "sp-b 2") || len(s.ran) != 1 {
		t.Errorf("%v, ran %q", err, s.ran)
	}
}

// The page has to say what comes with the repair, and also has to have one if apt refuses
// everything else.
func TestPendingSaysWhatARepairNeeds(t *testing.T) {
	for _, tt := range []struct {
		name  string
		a, b  string
		half  []string
		unmet bool
		want  []Update
	}{
		{"nothing is wrong", "1", "1", nil, false, nil},
		{"one is unpacked", "2", "1", []string{"sp-a"}, true, []Update{{"sp-b", "1", "2", "nginx"}}},
		{"none is half installed", "2", "1", nil, true, []Update{{"sp-b", "1", "2", "nginx"}}},
		{"only its postinst", "2", "2", []string{"sp-a"}, false, nil},
	} {
		s := newCutOff(t, tt.a, tt.b, tt.half...)
		p, err := FindPending(t.Context(), s.fake, Upstream)
		if err != nil || p.Unmet != tt.unmet || !slices.Equal(p.Repair, tt.want) || (len(p.Updates) == 1) == tt.unmet || len(s.ran) > 0 {
			t.Errorf("%s: %+v, %v, ran %q", tt.name, p, err, s.ran)
		}
		if got, err := Unmet(t.Context(), s.fake); err != nil || got != tt.unmet {
			t.Errorf("%s: unmet %v, %v", tt.name, got, err)
		}
	}
}

// Something would have to be removed: the panel does not do that, and says what.
func TestARepairThatWouldRemoveSomething(t *testing.T) {
	s := newCutOff(t, "2", "1", "sp-a")
	handle := s.fake.Handle
	s.fake.Handle = func(c sysruntest.Call) (sysrun.Result, error) {
		if !slices.Contains(c.Args, "--fix-broken") {
			return handle(c)
		}
		res, err := exit(100, "E: Packages need to be removed but remove is disabled.")
		res.Stdout = "The following packages will be REMOVED:\n  own-tool\n"
		return res, err
	}
	_, pending := FindPending(t.Context(), s.fake, nil)
	for name, err := range map[string]error{"finish": Finish(t.Context(), s.fake, nil, nil), "pending": pending} {
		if err == nil || !strings.Contains(err.Error(), "apt would remove own-tool") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestNoErrorHasAPassword(t *testing.T) {
	s := newSystem(t)
	const stderr = "E: The repository 'http://ola:s3@cret@tools.example/@scope trixie' is not signed.\n"
	s.apt = func([]string) (sysrun.Result, error) { return exit(100, stderr) }
	_, pending := FindPending(t.Context(), s.fake, nil)
	s.states = map[string]string{"nginx": "unpacked"}
	for name, err := range map[string]error{"pending": pending, "install": Install(t.Context(), s.fake, nil, "nginx"), "finish": Finish(t.Context(), s.fake, nil, nil)} {
		var exit *sysrun.ExitError
		if err == nil || !errors.As(err, &exit) || strings.Contains(err.Error()+s.log.String(), "cret") || !strings.Contains(err.Error(), "http://tools.example/@scope") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWhatAptSaysItIsGoingToDo(t *testing.T) {
	allow := func(listed ...Update) string {
		dir := t.TempDir()
		data, err := json.Marshal(allowance{Updates: listed})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, allowedFile), string(data))
		return dir
	}
	const head = "VERSION 3\nAPT::Architecture=arm64\n\n"
	const real = "sp-b 1 arm64 none < 2 arm64 none /srv/r/./sp-b_2_arm64.deb\nlibc6 2.41 armhf same < 2.42 armhf same /x/libc6.deb\nsp-new - - none < 1 all none /srv/with a space/sp-new.deb\n" +
		"sp-same 1 all none = 1 all none /x/sp-same.deb\nsp-old 1 all none = 1 all none **CONFIGURE**\n"
	all := []Update{{Name: "sp-b", To: "2"}, {Name: "libc6:armhf", To: "2.42"}, {Name: "sp-new", To: "1"}}
	if err := CheckPlan(strings.NewReader(head+real), allow(all...)); err != nil {
		t.Error(err)
	}
	for i, left := range all {
		dir := allow(slices.Delete(slices.Clone(all), i, i+1)...)
		err := CheckPlan(strings.NewReader(head+real), dir)
		if err == nil || !strings.Contains(err.Error(), left.Name+" "+left.To) || !strings.Contains(read(t, filepath.Join(dir, refusedFile)), left.Name) {
			t.Errorf("without %s: %v", left.Name, err)
		}
	}
	for name, text := range map[string]string{
		"nothing": "", "an older format": "/srv/r/sp-b_2_arm64.deb\n", "no architecture": "VERSION 3\n\n" + real, "half a line": head + "sp-b 1 arm64\n",
		"a removal": head + "sp-b 2 arm64 none > - - none **REMOVE**\n",
	} {
		if err := CheckPlan(strings.NewReader(text), allow(all...)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := CheckPlan(strings.NewReader(head+real), t.TempDir()); err == nil {
		t.Error("nobody has said what is allowed")
	}
}

func TestWhatChangesPackages(t *testing.T) {
	for line, want := range map[string]bool{
		"/usr/bin/apt-get install -y -- x": true, "/usr/bin/apt-get --fix-broken install": true, "/usr/bin/apt-get remove -- x": true, "/usr/bin/dpkg --configure -a": true,
		"/usr/bin/apt-get -s install x": false, "/usr/bin/apt-get install --download-only -- x": false, "/usr/bin/apt-get update": false, "/usr/bin/apt-get indextargets": false,
		"/usr/bin/dpkg-query -W": false, "/usr/bin/apt-mark auto -- x": false,
	} {
		f := strings.Fields(line)
		if got := Changes(sysrun.Cmd{Path: f[0], Args: f[1:]}); got != want {
			t.Errorf("%s: %v", line, got)
		}
	}
}

// plain is a runner that nobody has made for changing packages.
type plain struct{ r sysrun.Runner }

func (p plain) Run(ctx context.Context, c sysrun.Cmd) (sysrun.Result, error) { return p.r.Run(ctx, c) }

func TestAPlainRunnerChangesNoPackages(t *testing.T) {
	s := newSystem(t)
	w := newWaiter(nil)
	if _, err := w.aptGet(t.Context(), t.Context(), plain{s.fake}, nil, "install", "x"); err == nil || len(s.fake.Calls()) > 0 {
		t.Errorf("%v, ran %v", err, s.fake.Calls())
	}
	for _, args := range [][]string{{"update"}, {"install", "--download-only", "x"}} {
		if _, err := w.aptGet(t.Context(), t.Context(), plain{s.fake}, nil, args...); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// touching notes what a change is said to work on.
type touching struct {
	sysrun.Runner
	said [][]string
}

func (r *touching) Change(ctx context.Context, c sysrun.Cmd, touched []string) (sysrun.Result, error) {
	r.said = append(r.said, touched)
	return r.Run(ctx, c)
}

// Whoever has to spare a service must hear if its packages come along.
func TestAChangeSaysWhatItWorksOn(t *testing.T) {
	s := newSystem(t)
	s.installed = []string{"php8.3-fpm"}
	s.apt = func(args []string) (sysrun.Result, error) {
		if args[0] == "-s" && slices.Contains(args, "remove") {
			return answer("Remv php8.3-fpm [1]\nRemv php8.3 [1]\n")
		}
		if args[0] == "-s" {
			return answer("Inst jq (1 y [all])\nInst mariadb-server [1] (2 y [all])\n")
		}
		return sysrun.Result{}, nil
	}
	r := &touching{Runner: s.fake}
	if err := errors.Join(Install(t.Context(), r, nil, "jq"), Remove(t.Context(), r, nil, "php8.3-fpm")); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"jq", "mariadb-server"}, {"php8.3-fpm", "php8.3"}}; !slices.EqualFunc(r.said, want, slices.Equal[[]string]) {
		t.Errorf("%q, want %q", r.said, want)
	}
	// Those that are listed can come along although apt has not planned them.
	u := newUpgrades(t)
	r = &touching{Runner: u.fake}
	if err := Upgrade(t.Context(), r, nil, twoUpdates[:1], twoUpdates, func([]string) error { return nil }); err != nil || len(r.said) != 1 || !slices.Equal(r.said[0], []string{"dbus", "library", "nginx"}) {
		t.Errorf("%v, %q", err, r.said)
	}
}
