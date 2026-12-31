package setup

import (
	"net/netip"
	"reflect"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/ident"
)

// See the test of this name in internal/agent. The setup knows more of its record than the agent does.
func TestTheRecordsOfVersion080AreRead(t *testing.T) {
	want := &record{
		Answers: Answers{
			Domain: must(ident.ParseDomain("panel.example.com")), AdminUser: "admin",
			AdminKey: must(ident.ParseSSHKey(testKey)),
		},
		EmergencyPassword: true, SSHConfirmed: true, NoGate: true, Finished: true,
		Ungated:    agent.Ungated{netip.MustParsePrefix("203.0.113.0/24")},
		Unfinished: []string{"fail2ban"}, ShownKey: "0123456789abcdef",
	}
	s := &Setup{root: "../agent/testdata/0.8.0"}
	if err := s.loadFinished(); err != nil || !reflect.DeepEqual(s.record, want) {
		t.Errorf("%v: %+v, want %+v", err, s.record, want)
	}
}
