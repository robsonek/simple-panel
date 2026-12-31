package sshd

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/sysrun"
	"github.com/robsonek/simple-panel/internal/sysrun/sysruntest"
)

func effective(t *testing.T, output string) (Config, error) {
	t.Helper()
	return Effective(t.Context(), &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		if c.Path != Program || fmt.Sprint(c.Args) != "[-T]" {
			t.Errorf("ran %s %v", c.Path, c.Args)
		}
		return sysrun.Result{Stdout: output}, nil
	}})
}

func TestEffectiveReadsThePorts(t *testing.T) {
	for _, tt := range []struct{ name, output, ports, listen string }{
		{"default", "port 22\nlistenaddress [::]:22\nlistenaddress 0.0.0.0:22\n", "[22]", "[[::]:22 0.0.0.0:22]"},
		{"two ports", "port 2222\nport 22\nlistenaddress [::]:2222\nlistenaddress 0.0.0.0:2222\nlistenaddress [::]:22\n", "[22 2222]", ""},
		// The address decides where sshd listens, whatever Port says.
		{"address with a port", "port 22\nlistenaddress 192.0.2.1:2200\n", "[2200]", "[192.0.2.1:2200]"},
		{"routing domain", "port 22\nlistenaddress 192.0.2.1:2200 rdomain red\n", "[2200]", ""},
	} {
		c, err := effective(t, tt.output)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got := fmt.Sprint(c.Ports()); got != tt.ports {
			t.Errorf("%s: ports %s, want %s", tt.name, got, tt.ports)
		}
		if got := fmt.Sprint(c.Listen); tt.listen != "" && got != tt.listen {
			t.Errorf("%s: listens at %s, want %s", tt.name, got, tt.listen)
		}
	}
	for _, output := range []string{"", "port 22\n", "listenaddress nonsense\n"} {
		if c, err := effective(t, output); err == nil {
			t.Errorf("%q: %+v, want an error", output, c)
		}
	}
}

func TestEffectiveReadsWhoCanLogIn(t *testing.T) {
	const listen = "listenaddress 0.0.0.0:22\n"
	for _, tt := range []struct {
		output                    string
		passwords, root, authInfo bool
	}{
		{"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin no\nexposeauthinfo yes\n", false, false, true},
		{"passwordauthentication yes\nkbdinteractiveauthentication no\npermitrootlogin no\n", true, false, false},
		{"passwordauthentication no\nkbdinteractiveauthentication yes\npermitrootlogin no\n", true, false, false},
		{"passwordauthentication no\nkbdinteractiveauthentication no\npermitrootlogin without-password\n", false, true, false},
		// What sshd does not say is not taken for safe.
		{"", true, true, false},
	} {
		c, err := effective(t, listen+tt.output)
		if err != nil || c.Passwords() != tt.passwords || c.Root != tt.root || c.ExposesAuthInfo != tt.authInfo {
			t.Errorf("%q: %+v, %v", tt.output, c, err)
		}
	}
}

func TestEffectiveSaysWhySshdFailed(t *testing.T) {
	_, err := Effective(t.Context(), &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) {
		return sysrun.Result{}, &sysrun.ExitError{Cmd: Program, Code: 255, Stderr: "line 3: Bad configuration option: x\n"}
	}})
	if want := "/usr/sbin/sshd: exit status 255: line 3: Bad configuration option: x"; err == nil || err.Error() != want {
		t.Errorf("error %v, want %s", err, want)
	}
}

// A block for a port makes sshd refuse the plain question, whatever is in it.
func TestEffectiveWithABlockForAPort(t *testing.T) {
	var asked []string
	c, err := Effective(t.Context(), &sysruntest.Fake{Handle: func(c sysruntest.Call) (sysrun.Result, error) {
		asked = append(asked, fmt.Sprint(c.Args))
		if len(c.Args) == 1 {
			return sysrun.Result{}, &sysrun.ExitError{Cmd: Program, Code: 255, Stderr: "'Match LocalPort' in configuration but 'lport' not in connection test specification.\r\n"}
		}
		return sysrun.Result{Stdout: "listenaddress 0.0.0.0:22\n"}, nil
	}})
	if err != nil || fmt.Sprint(c.Ports()) != "[22]" || fmt.Sprint(asked) != "[[-T] [-T -C lport=1]]" {
		t.Errorf("%+v, %v, asked %q", c, err, asked)
	}
}

func TestMayApply(t *testing.T) {
	for match, want := range map[string]bool{
		"": true, "Match all": true, "Match User sp_*": true, "match user=sp_*": true, `Match User "x,sp_*"`: true,
		"Match User x": false, "Match User *,!sp_*": false, "Match Group sp_a": true, "Match Group staff": false,
		"Match Address 192.0.2.0/24": true, "Match Address 192.0.2.1 User x": false, "Match LocalPort 22 User sp_a": true,
		"Match Invalid-User": false, "Match User": false,
	} {
		if got := (Line{Match: match}).MayApply("sp_a", []string{"sp_a"}); got != want {
			t.Errorf("%q: %v", match, got)
		}
	}
}

func TestLocal(t *testing.T) {
	for address, want := range map[string]bool{
		"0100007F": true, "3500007F": true, "00000000": false, "7F00000A": false,
		"00000000000000000000000001000000": true, "00000000000000000000000000000000": false,
		"0000000000000000FFFF00000100007F": true, "0000000000000000FFFF00000A0200C0": false, "B80D0120000000000000000001000000": false,
	} {
		if got := (Listener{Address: address}).Local(); got != want {
			t.Errorf("%s: %v", address, got)
		}
	}
}

func TestOverrides(t *testing.T) {
	for options, want := range map[string]bool{
		"-4": false, `"-4 -e"`: false, "-u0": false, "-E /var/log/of": false, "-E/var/log/of": false, "-p 22": false, "-u 0 -4": false, "": false,
		"-f /etc/ssh/other": true, "-f/etc/ssh/other": true, `"-o UseDNS=no"`: true, "-oUseDNS=no": true, "-4o UseDNS=no": true, "-4f x": true,
		"-E log -o UseDNS=no": true, `-4 "-oUseDNS=no"`: true,
	} {
		if got := Overrides(options); got != want {
			t.Errorf("%s: %v", options, got)
		}
	}
}

func TestIncludesDropIns(t *testing.T) {
	for conf, want := range map[string]bool{
		"Include /etc/ssh/sshd_config.d/*.conf\n":                     true,
		"# x\n  include\t/etc/a.conf /etc/ssh/sshd_config.d/*.conf\n": true,
		"Include \"/etc/ssh/sshd_config.d/*.conf\"\n":                 true,
		"Include=/etc/ssh/sshd_config.d/*.conf\n":                     true,
		"Include sshd_config.d/*.conf\n":                              true,
		"#Include /etc/ssh/sshd_config.d/*.conf\n":                    false,
		"Include /etc/ssh/other.d/*.conf\n":                           false,
		"Match User bob\nInclude /etc/ssh/sshd_config.d/*.conf\n":     false,
		"": false,
	} {
		if got := IncludesDropIns(conf); got != want {
			t.Errorf("%q: %v", conf, got)
		}
	}
}

// Only an empty time means that sshd has never run. Any other answer of systemd that cannot be
// read must not look as if sshd had read its files.
func TestStaleNeedsToKnowWhenSshdHasReadItsFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "/etc/ssh/sshd_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "/etc/ssh/sshd_config"), []byte("Port 22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		since        string
		stale, fails bool
	}{
		{"", false, false},
		{"@1", true, false},
		{"@99999999999", false, false},
		{"Fri 2026-12-25 10:00:00 UTC", false, true},
		{"[not set]", false, true},
	} {
		r := &sysruntest.Fake{Handle: func(sysruntest.Call) (sysrun.Result, error) { return sysrun.Result{Stdout: tt.since + "\n"}, nil }}
		if stale, err := Stale(t.Context(), r, root, Changed); stale != tt.stale || (err != nil) != tt.fails {
			t.Errorf("%q: stale %v, %v", tt.since, stale, err)
		}
	}
}

// Whatever else is there than Debian has: nobody could say for certain that none of its files has gone.
func TestWhatIsUnusual(t *testing.T) {
	const file = DropInDir + "/50-own.conf"
	for name, tt := range map[string]struct {
		main, own string
		link      string // is one in place of the real thing
		want      string
	}{
		"Debian":                      {IncludeLine, "PasswordAuthentication no", "", ""},
		"relative":                    {"include sshd_config.d/*.conf", "", "", ""},
		"another, with nothing there": {IncludeLine + "\nInclude own.conf", "", "", mainFile + ` has the line "Include own.conf"`},
		"another directory":           {"Include /etc/ssh/own.d/*.conf\n" + IncludeLine, "", "", mainFile + ` has the line "Include /etc/ssh/own.d/*.conf"`},
		"two in one line":             {IncludeLine + " /etc/own/*.conf", "", "", mainFile},
		"in a file of the directory":  {IncludeLine, "Include /etc/own.conf", "", file + ` has the line "Include /etc/own.conf"`},
		"the directory is a link":     {IncludeLine, "", DropInDir, DropInDir + " is gone or a link"},
		"the file is one":             {IncludeLine, "", mainFile, mainFile + " is gone or a link"},
		"the one above is one":        {IncludeLine, "", "/etc/ssh", "/etc/ssh is gone or a link"},
	} {
		root := t.TempDir()
		at := func(path string) string { return filepath.Join(root, path) }
		if err := errors.Join(os.MkdirAll(at(DropInDir), 0o755), os.WriteFile(at(mainFile), []byte(tt.main+"\n"), 0o600), os.WriteFile(at(file), []byte(tt.own+"\n"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if tt.link != "" {
			if err := errors.Join(os.Rename(at(tt.link), at("/real")), os.Symlink(at("/real"), at(tt.link))); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := Unusual(root); err != nil || !strings.HasPrefix(got, tt.want) || (got == "") != (tt.want == "") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// With other addresses in the files, sshd is no longer at the present one after a reload.
func TestWhereSSHListens(t *testing.T) {
	for _, tt := range []struct {
		hex, files string
		want       bool
	}{
		{"0500000A", "10.0.0.5:22", true}, {"0500000A", "0.0.0.0:22", true}, {"0500000A", "[::]:22", false}, {"0500000A", "10.0.0.5:2222", false}, {"00000000", "10.0.0.5:22", false},
		{"B80D0120000000000000000005000000", "[2001:db8::5]:22", true}, {"B80D0120000000000000000005000000", "[::]:22", true}, {"B80D0120000000000000000005000000", "0.0.0.0:22", false},
		{"000080FE000000000000000005000000", "[fe80::5%eth0]:22", true},
	} {
		at := netip.AddrPortFrom(Listener{Address: tt.hex}.address(), 22)
		if got := (Config{Listen: []netip.AddrPort{netip.MustParseAddrPort(tt.files)}}).ListensAt(at); got != tt.want {
			t.Errorf("%s with %s: %v", at, tt.files, got)
		}
	}
}

// A line of a Match block about root only counts if he gets more there than everywhere else.
func TestExceptionsAboutRoot(t *testing.T) {
	open := map[string]int{"no": 0, "forced-commands-only": 1, "prohibit-password": 2, "without-password": 2, "yes": 2}
	for everywhere, before := range open {
		for there, now := range open {
			lines := Parse("f", "PermitRootLogin "+everywhere+"\nMatch Address 192.0.2.0/24\nPermitRootLogin "+there+"\n")
			if found := Exceptions(lines, everywhere); (len(found) > 0) != (now > before) {
				t.Errorf("%s everywhere, %s there: %v", everywhere, there, found)
			}
		}
	}
	if found := Exceptions(Parse("f", "Match all\nPermitRootLogin\n"), "no"); len(found) != 1 {
		t.Errorf("a line without a value: %v", found)
	}
}
