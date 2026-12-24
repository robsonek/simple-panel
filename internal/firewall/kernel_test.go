package firewall

import "testing"

func TestKernelOpens(t *testing.T) {
	const chain = "-N ufw-user-input\n-A ufw-user-input "
	for rule, want := range map[string][2]bool{ // for everybody, for some
		"-p tcp -m tcp --dport 22 -j ACCEPT":                                            {true, true},
		"-p tcp -m tcp --dport 22 -m comment --comment \"'dapp_OpenSSH'\" -j ACCEPT":    {true, true},
		"-p tcp -m multiport --dports 20:30,80 -j ACCEPT":                               {true, true},
		"-p tcp -m tcp --dport 22 -j ufw-user-limit-accept":                             {true, true},
		"-p tcp -m tcp --dport 22 -j ufw6-user-limit-accept":                            {true, true},
		"-s 192.0.2.0/24 -j ACCEPT":                                                     {false, true},
		"-s 192.0.2.0/24 -p tcp -m tcp --dport 22 -j ACCEPT":                            {false, true},
		"-i eth0 -p tcp -m tcp --dport 22 -j ACCEPT":                                    {false, true},
		"-p tcp -m tcp --dport 22 -j DROP":                                              {},
		"-p tcp -m tcp --dport 22 -j ufw-user-logging-input":                            {},
		"-p tcp -m tcp --dport 22 -m conntrack --ctstate NEW -m recent --set -j RETURN": {},
		"-p udp -m udp --dport 22 -j ACCEPT":                                            {},
		"-p tcp -m tcp --dport 2222 -j ACCEPT":                                          {},
	} {
		for i, everybody := range []bool{true, false} {
			if got := kernelOpens(chain+rule+"\n", 22, "tcp", everybody); got != want[i] {
				t.Errorf("%s: %v for everybody %v", rule, got, everybody)
			}
		}
	}
}
