package ident

import (
	"strings"
	"testing"
)

func TestParseProxyTarget(t *testing.T) {
	runParse(t, ParseProxyTarget, []parseCase{
		{"http://127.0.0.1:3000", "http://127.0.0.1:3000", true},
		{"http://localhost", "http://localhost:80", true},
		{"HTTPS://LocalHost", "https://localhost:443", true},
		{"https://Żółw.PL.:8443", "https://xn--w-uga1v8h.pl:8443", true},
		{"http://[::1]:8080", "http://[::1]:8080", true},
		{"https://[2001:DB8::1]", "https://[2001:db8::1]:443", true},
		{"http://10.0.0.5", "http://10.0.0.5:80", true},
		{"", "", false},
		{"127.0.0.1:3000", "", false},
		{"ftp://example.com", "", false},
		{"unix:/run/x.sock", "", false},
		{"http://", "", false},
		{"http://:80", "", false},
		{"http://example.com/", "", false},
		{"http://example.com/path", "", false},
		{"http://example.com?q=1", "", false},
		{"http://example.com#f", "", false},
		{"http://user:pass@example.com", "", false},
		{"http://user@127.0.0.1", "", false},
		{"http://example.com:", "", false},
		{"http://example.com:0", "", false},
		{"http://example.com:65536", "", false},
		{"http://example.com:80:80", "", false},
		{"http://intranet", "", false},
		{"http://::1", "", false},
		{"http://[::1", "", false},
		{"http://[::1]x", "", false},
		{"http://[127.0.0.1]", "", false},
		{"http://[example.com]", "", false},
		{"http://[fe80::1%25eth0]", "", false},
		{"http://169.254.169.254", "", false},
		{"http://169.254.0.1:80", "", false},
		{"http://[fe80::1]", "", false},
		{"http://[febf::1]", "", false},
		{"http://[::ffff:169.254.169.254]", "", false},
		{"http://[fd00:ec2::254]", "", false},
		{"https://[FD00:0EC2:0::254]:8443", "", false},
		{"http://[fd00:ec2::253]", "http://[fd00:ec2::253]:80", true},
		{"http://[::ffff:a9fe:a9fe]", "", false},
		{"http://[ff02::1]", "", false},
		{"http://2852039166", "", false},
		{"http://0xa9fea9fe", "", false},
		{"http://0251.0376.1.1", "", false},
		{"http://0xa9.0xfe.0xa9.0xfe", "", false},
		{"http://169.254.43518", "", false},
		{"http://１６９.２５４.１６９.２５４", "", false},
		{"http://169。254。169。254", "", false},
		{"http://exa mple.com", "", false},
		{" http://example.com", "", false},
		{"http://example.com ", "", false},
		{"http://example.com\nx", "", false},
		{"http://$host", "", false},
		{"http://example.com;", "", false},
	})
}

func TestProxyTargetErrorsDoNotRepeatPasswords(t *testing.T) {
	for _, in := range []string{
		"http://admin:hunter2@example.com",
		"http://admin:hunter2@example.com/path",
		"http://admin:hunter2@exa mple.com",
		"admin:hunter2@example.com",
		"ftp://admin:hunter2@example.com",
		"http://admin:hunter2/x@example.com",
	} {
		_, err := ParseProxyTarget(in)
		if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "passwords") {
			t.Errorf("parse(%q): error = %v", in, err)
		}
	}
}
