package ident

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/randomtest"
)

// What each parser accepts must have nothing in it that means something to nginx, systemd, a shell,
// SQL or a path, however the input was put together.
func TestRandomIdentifiers(t *testing.T) {
	pieces := []string{"a", "b", "0", "9", "-", "_", ".", "..", "/", "//", "*", "@", ":", ";", "{", "}", "$", "\\", "\"", "'", "`", " ", "\t", "\n", "\r", "\x00", "\x7f", "\u0085", "\u200b", "\u2028", "é", "\xff", "%", "%n", "#", "?", "&", "=", "+", "~", "!", "<", ">", "|", "(", ")", "[", "]", ",",
		"example.com", "shop.test", "xn--", "current", "public", ".sp", "http://", "https://", "127.0.0.1", "[::1]", "10.0.0.0/8", "::/0", "3306", "8080", "65536", "00", "@daily", "@reboot", "*/5", "1-5", "* * * * *", "0 3 * * 1", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGma0hsMW2GcI5cUFhQzyVOBfkY5sFX8sXg0Jm8Ck2nN", "ssh-rsa", " x@y", "8.4", "8.5", "soap", "imagick", "main", "second", "sp-", "web_", "sp_", "sp_a_test_", "52dcf5", "sp_shop_example_0f5946"}
	safe := map[string]*regexp.Regexp{
		"domain": regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`),
		"db":     regexp.MustCompile(`^[a-z][a-z0-9_]*$`),
		"user":   regexp.MustCompile(`^sp_[a-z0-9_]+$`),
		// A name may begin with a dot: the owner chooses the public directory, and .git, .ssh and .sp are refused.
		"dir":   regexp.MustCompile(`^([A-Za-z0-9._][A-Za-z0-9._-]*(/[A-Za-z0-9._][A-Za-z0-9._-]*)*)?$`),
		"proxy": regexp.MustCompile(`^https?://(\[[0-9a-f:.]+\]|[a-z0-9.-]+)(:[0-9]+)?$`),
		"cron":  regexp.MustCompile(`^(@[a-z]+|[0-9*/,-]+( [0-9*/,-]+){4})$`),
		"php":   regexp.MustCompile(`^[0-9]\.[0-9]$`),
		"ext":   regexp.MustCompile(`^[a-z]+$`),
		"redis": regexp.MustCompile(`^[a-z]+$`),
		"prog":  regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`),
		"port":  regexp.MustCompile(`^[1-9][0-9]{0,4}$`),
		// A backtick is allowed there, and the address only gets into an argument and a file.
		"email": regexp.MustCompile("^[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-z0-9.-]+$"),
		"net":   regexp.MustCompile(`^[0-9a-f:.]+/[0-9]+$`),
		"ssh":   regexp.MustCompile(`^[a-z0-9@.-]+ [A-Za-z0-9+/=]+( [^\x00-\x1f\x7f]*)?$`),
	}
	const inputs = 50_000 // for each seed
	accepted, odd := map[string]int{}, 0
	look := func(kind, in, out string, err error) {
		if err != nil {
			return
		}
		accepted[kind]++
		if !safe[kind].MatchString(out) || kind == "dir" && strings.Contains(out, "..") {
			if odd++; odd < 20 {
				t.Errorf("%s takes %q as %q", kind, in, out)
			}
		}
	}
	randomtest.Each(t, 4, 1, func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 2))
		for range inputs {
			var b strings.Builder
			for range 1 + r.IntN(6) {
				b.WriteString(pieces[r.IntN(len(pieces))])
			}
			in := b.String()
			d, err := ParseDomain(in)
			look("domain", in, d.String(), err)
			db, err := ParseDBName(in)
			look("db", in, db.String(), err)
			u, err := ParseSiteUser(in)
			look("user", in, u.String(), err)
			p, err := ParsePublicDir(in)
			look("dir", in, p.String(), err)
			x, err := ParseProxyTarget(in)
			look("proxy", in, x.String(), err)
			c, err := ParseCronExpr(in)
			look("cron", in, c.String(), err)
			v, err := ParsePHPVersion(in)
			look("php", in, v.String(), err)
			ext, err := ParsePHPExtension(in)
			look("ext", in, ext.String(), err)
			re, err := ParseRedisName(in)
			look("redis", in, re.String(), err)
			pr, err := ParseProgramName(in)
			look("prog", in, pr.String(), err)
			po, err := ParsePort(in)
			look("port", in, po.String(), err)
			e, err := ParseEmail(in)
			look("email", in, e.String(), err)
			n, err := ParseNetwork(in)
			look("net", in, n.String(), err)
			k, err := ParseSSHKey(in)
			look("ssh", in, k.String(), err)
		}
	})
	for kind := range safe {
		if accepted[kind] == 0 {
			t.Errorf("nothing was accepted as %s, so this proves nothing about it", kind)
		}
	}
	t.Logf("%d inputs for each seed, accepted %v", inputs, accepted)
}
