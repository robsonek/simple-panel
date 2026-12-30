package firewall_test

import (
	"fmt"
	"testing"

	"github.com/robsonek/simple-panel/internal/firewall/firewalltest"
)

func TestWhatTheRulesSayAboutSSH(t *testing.T) {
	const made = " comment 'simple-panel: SSH'\n"
	for rules, want := range map[string]string{
		"":                       "false false []",
		"ufw allow 22/tcp\n":     "true false []",
		"ufw allow 20:30/tcp\n":  "true false []",
		"ufw allow 80,443/tcp\n": "false false []",
		"ufw allow from 192.0.2.7 to any port 22 proto tcp" + made + "ufw allow from 192.0.2.0/24 to any port 22\n":              "false false [192.0.2.7/32 allow 192.0.2.0/24 allow]",
		"ufw limit from 192.0.2.7 to any port 22 proto tcp\nufw allow from 192.0.2.7 to any port 2222 proto tcp\n":               "false false [192.0.2.7/32 limit]",
		"ufw allow from 192.0.2.7 to any port 22 proto tcp\nufw allow 2222/tcp\n":                                                "true false []",
		"ufw allow from 192.0.2.7 to any port 22 proto tcp\nufw deny from 192.0.2.8 to any port 22\nufw allow from 10.0.0.0/8\n": "false false [192.0.2.7/32 allow]",
		"ufw allow from 192.0.2.7 to any port 22 proto tcp\nufw deny 22/tcp\nufw allow 20:30/tcp\n":                              "false false [192.0.2.7/32 allow]",
		"ufw allow in on wg0 to any port 22\nufw allow in on wg1\nufw allow from 192.0.2.7 to any port 2222 proto tcp\n":         "false true [192.0.2.7/32 allow]",
		"ufw allow to 203.0.113.5 port 22 proto tcp\n":                                                                           "false true []",
		"ufw allow in on wg0\nufw allow from 10.0.0.0/8\nufw allow out 22/tcp\n":                                                 "false false []",
	} {
		access := firewalltest.Parse(t, rules, nil).SSHAt("22/tcp", "2222/tcp")
		got := []string{}
		for _, sender := range access.List {
			got = append(got, sender.From.String()+" "+sender.Action)
		}
		if text := fmt.Sprint(access.Everybody, access.Unclear, got); text != want {
			t.Errorf("%q: %s, want %s", rules, text, want)
		}
	}
}
