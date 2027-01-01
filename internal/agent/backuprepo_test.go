package agent

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/api"
)

func sftpConfig() RemoteConfig {
	return RemoteConfig{SFTP: &SFTPConfig{User: "backup", Host: "storage.example", Port: 2222, Path: "panel/server1"}}
}

func TestRepositoryAddresses(t *testing.T) {
	address := func(c RemoteConfig) string { return (&repository{place: api.BackupRemote, remote: &c}).address() }
	absolute, v6, bare := sftpConfig(), sftpConfig(), s3Config()
	absolute.SFTP.Path, v6.SFTP.Host = "/srv/panel", "2001:db8::1"
	bare.S3.Prefix, bare.S3.Endpoint = "", "https://s3.example/"
	for _, test := range []struct{ got, want string }{
		{address(s3Config()), "s3:https://s3.example/bucket/server1"},
		{address(bare), "s3:https://s3.example/bucket"},
		{address(sftpConfig()), "sftp://backup@storage.example:2222/panel/server1"},
		{address(absolute), "sftp://backup@storage.example:2222//srv/panel"},
		{address(v6), "sftp://backup@[2001:db8::1]:2222/panel/server1"},
	} {
		if test.got != test.want {
			t.Errorf("address %s, want %s", test.got, test.want)
		}
	}
}

func TestRemoteConfigIsChecked(t *testing.T) {
	if err := s3Config().Check(); err != nil {
		t.Error(err)
	}
	if err := sftpConfig().Check(); err != nil {
		t.Error(err)
	}
	both := s3Config()
	both.SFTP = sftpConfig().SFTP
	for name, c := range map[string]RemoteConfig{"nothing": {}, "both": both} {
		if c.Check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for name, change := range map[string]func(*S3Config){
		"no scheme":            func(c *S3Config) { c.Endpoint = "s3.example" },
		"another scheme":       func(c *S3Config) { c.Endpoint = "file:///etc" },
		"the bucket within it": func(c *S3Config) { c.Endpoint = "https://s3.example/bucket" },
		"a user within it":     func(c *S3Config) { c.Endpoint = "https://a:b@s3.example" },
		"no bucket":            func(c *S3Config) { c.Bucket = "" },
		"dots in the prefix":   func(c *S3Config) { c.Prefix = "a//b" },
		"no key":               func(c *S3Config) { c.AccessKey = "" },
		"a key with a space":   func(c *S3Config) { c.SecretKey = "pass word" },
	} {
		c := s3Config()
		change(c.S3)
		if err := c.Check(); err == nil || strings.Contains(err.Error(), "pass word") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*SFTPConfig){
		"an option as the host": func(c *SFTPConfig) { c.Host = "-oProxyCommand=x" },
		"an option as the user": func(c *SFTPConfig) { c.User = "-oProxyCommand=x" },
		"a space in the path":   func(c *SFTPConfig) { c.Path = "a b" },
		"no port":               func(c *SFTPConfig) { c.Port = 0 },
	} {
		c := sftpConfig()
		change(c.SFTP)
		if c.Check() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestSetUpRemote(t *testing.T) {
	s, r, _ := backupServer(t)
	address := s.remote(t)
	s.backUp(t)
	key := r.repos[address].password
	if key != strings.TrimSpace(s.read(localKeyPath)) {
		t.Error("a new remote repository has another recovery key than this server")
	}

	// A new server, which has a key of its own.
	next, other, _ := makeBackupServer(t)
	other.repos[address] = r.repos[address]
	_, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet)
	if !errors.Is(err, ErrOtherRecoveryKey) {
		t.Errorf("without the key: %v", err)
	}
	wrong := s3Config()
	wrong.S3.Prefix = "nothing"
	if _, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: wrong, RecoveryKey: key}, quiet); !errors.Is(err, ErrNoRepository) {
		t.Errorf("at the wrong place: %v", err)
	}
	if list := next.backups(t, ""); len(list.Places) != 1 {
		t.Errorf("a repository that cannot be used was stored: %+v", list.Places)
	}
	result, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: key}, quiet)
	if err != nil || result.Created || len(result.Sites) != 1 || result.Sites[0].Domain != "a.test" {
		t.Errorf("result %+v, %v", result, err)
	}
	if list := next.backups(t, "a.test"); len(list.Places) != 2 || len(list.Snapshots) != 1 || list.Snapshots[0].Place != api.BackupRemote {
		t.Errorf("list %+v", list)
	}

	// Setting it up again, for example with new S3 keys, needs no key: it is known.
	if _, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config()}, quiet); err != nil {
		t.Errorf("again: %v", err)
	}

	// What does not work leaves the settings that do.
	other.fail["cat s3:https://s3.example/other"] = "Fatal: access denied"
	broken := s3Config()
	broken.S3.Bucket, broken.S3.Prefix = "other", ""
	if _, err := next.SetUpRemote(t.Context(), RemoteOptions{Config: broken}, quiet); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Errorf("without access: %v", err)
	}
	if !strings.Contains(next.read(remotePath), `"Bucket": "bucket"`) || strings.TrimSpace(next.read(remoteKeyPath)) != key {
		t.Error("the settings that work are gone")
	}
}

// Whoever can write into a place chooses the hosts of its snapshots, and root reads the list.
func TestOnlySitesAreFoundInARemotePlace(t *testing.T) {
	s, r, _ := backupServer(t)
	r.repos[remoteAddress] = &fakeRepo{password: "old key", snapshots: []fakeSnapshot{
		madeAt(panelHost, "", s.now()), madeAt("shop.test", "", s.now()), madeAt("\x1b]0;title\a\x1b[2Jevil", "", s.now()), madeAt("a.test\nb.test", "", s.now()),
	}}
	result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: s3Config(), RecoveryKey: "old key"}, quiet)
	if err != nil || len(result.Sites) != 1 || result.Sites[0].Domain != "shop.test" {
		t.Errorf("%+v, %v", result, err)
	}
}

func TestAppendOnlyStaysUntilSomebodySaysOtherwise(t *testing.T) {
	s, _, _ := backupServer(t)
	set := func(appendOnly, keep bool) bool {
		t.Helper()
		config := s3Config()
		config.AppendOnly = appendOnly
		result, err := s.SetUpRemote(t.Context(), RemoteOptions{Config: config, KeepAppendOnly: keep, Create: true}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if kept := s.backups(t, "").Places[1].KeepsAll; kept != result.AppendOnly {
			t.Errorf("stored %v, reported %v", kept, result.AppendOnly)
		}
		return result.AppendOnly
	}
	if set(false, true) || !set(true, false) || !set(false, true) || set(false, false) {
		t.Error("append-only does not follow what was said")
	}
}

// The key for SFTP has to be a file. A site must not be able to guess where it is, see
// resticCommand.
func TestSFTPKeyIsHiddenInTheSandbox(t *testing.T) {
	s, _, _ := backupServer(t)
	config := sftpConfig()
	r := &repository{place: api.BackupRemote, password: "x", remote: &config, key: sftpKeyPath, knownHosts: sftpHostsPath}
	where := func() string {
		args := s.resticCommand(r, nil, "snapshots").Args
		i := slices.Index(args, s.at(sftpKeyPath))
		if i < 0 || args[i-1] != "--ro-bind" {
			t.Fatalf("no key: %q", args)
		}
		if !strings.Contains(strings.Join(args, " "), "-i "+args[i+1]+" ") {
			t.Errorf("ssh does not know the key: %q", args)
		}
		return args[i+1]
	}
	first, second := where(), where()
	if first == second || len(first) < 26 {
		t.Errorf("the key is at %s and then at %s", first, second)
	}
}

func TestReasonsOfRestic(t *testing.T) {
	r := &repository{place: api.BackupRemote, password: "topsecret"}
	for said, want := range map[string]string{
		"Fatal: repository does not exist: no config\nIs there a repository at the following location?\ns3:x": "the remote repository: no answer: repository does not exist: no config",
		"Stat(<config/>) returned error, retrying after 1.49s: Stat: The signature does not match.":           "the remote repository: no answer: The signature does not match.",
		"Load(<index/12>, 0, 0) returned error, retrying after 1.49s: topsecret":                              "the remote repository: no answer: [hidden]",
		"": "the remote repository: no answer",
	} {
		if got := r.explain(errors.New("no answer"), said).Error(); got != want {
			t.Errorf("%q: %q, want %q", said, got, want)
		}
	}
}
