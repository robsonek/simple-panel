//go:build vm

package vm

import (
	"crypto/tls"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/agent"
	"github.com/robsonek/simple-panel/internal/api"
)

// An uploaded certificate carries its own private key. The stored file is root-only, in a
// root-only directory, and the key leaks into no process or the journal. nginx serves the
// uploaded certificate, and a hostile or wrong upload is refused with a reason and changes
// nothing. A switch to self-signed and back keeps the key root-only.
func TestUploadedCertificateKeyStaysRootOnly(t *testing.T) {
	stop := watchProcesses()
	webServer(t)
	spec := phpSpec(t, "cert.test", "8.4")
	mustApply(t, spec)
	put(t, spec, "public/index.php", `<?php echo "site ", PHP_VERSION;`)

	dir := t.TempDir()
	keyPath, certPath := dir+"/key.pem", dir+"/cert.pem"
	output(t, "/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
		"-keyout", keyPath, "-out", certPath, "-days", "40", "-subj", "/CN=cert.test",
		"-addext", "subjectAltName=DNS:cert.test")
	certPEM := string(output(t, "/usr/bin/cat", certPath))
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := call[api.TLSUploaded](t, api.OpTLSUpload, api.TLSUpload{Domain: spec.Domain, Certificate: certPEM, Key: string(keyBytes)})
	if err != nil || res.Refusal != "" {
		t.Fatalf("upload a good certificate: %v, %q (%s)", err, res.Refusal, res.Field)
	}

	// The stored certificate file holds the key and is root-only, in a root-only directory.
	custom := "/etc/simple-panel/tls/cert.test/custom.pem"
	checkOwner(t, custom, 0, 0, 0o600)
	checkOwner(t, "/etc/simple-panel/tls/cert.test", 0, 0, fs.ModeDir|0o700)
	for _, who := range []string{spec.User.String(), "simple-panel", "www-data", "nobody"} {
		if out := asUser(credential(t, who), "cat "+custom+" 2>&1"); !strings.Contains(out, "Permission denied") {
			t.Errorf("%s can read the stored certificate and key: %.80q", who, out)
		}
	}

	// The private key leaks into no process and into no line of the journal.
	processes := stop()
	if strings.Contains(processes, strings.TrimSpace(string(keyBytes))) {
		t.Error("a process had the private key in its arguments or environment")
	}
	exec.Command("/usr/bin/journalctl", "--sync").Run()
	journal, _ := exec.Command("/usr/bin/journalctl", "--no-pager", "--all", "--output=cat").CombinedOutput()
	for _, line := range strings.Split(strings.TrimSpace(string(keyBytes)), "\n") {
		if len(line) > 40 && strings.Contains(string(journal), line) {
			t.Error("the journal has part of the private key")
			break
		}
	}

	// The site serves the uploaded certificate.
	conn, err := tls.Dial("tcp", "127.0.0.1:443", &tls.Config{ServerName: "cert.test", InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("https://cert.test: %v", err)
	}
	got := agent.Fingerprint(conn.ConnectionState().PeerCertificates[0])
	conn.Close()
	if got != res.Certificate.Fingerprint {
		t.Errorf("nginx serves %s, not the uploaded certificate %s", got, res.Certificate.Fingerprint)
	}

	// Hostile or wrong uploads are refused with a reason, never a crash, and change nothing.
	otherDir := t.TempDir()
	output(t, "/usr/bin/openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
		"-keyout", otherDir+"/k.pem", "-out", otherDir+"/c.pem", "-days", "40", "-subj", "/CN=elsewhere.test",
		"-addext", "subjectAltName=DNS:elsewhere.test")
	for _, bad := range []struct {
		what, cert, key string
	}{
		{"a certificate for another domain", string(output(t, "/usr/bin/cat", otherDir+"/c.pem")), string(output(t, "/usr/bin/cat", otherDir+"/k.pem"))},
		{"a key that does not match", certPEM, string(output(t, "/usr/bin/cat", otherDir+"/k.pem"))},
		{"not a certificate at all", "-----BEGIN CERTIFICATE-----\nnope\n-----END CERTIFICATE-----\n", string(keyBytes)},
		{"an empty upload", "", ""},
	} {
		res, err := call[api.TLSUploaded](t, api.OpTLSCheck, api.TLSUpload{Domain: spec.Domain, Certificate: bad.cert, Key: bad.key})
		if err != nil || res.Refusal == "" {
			t.Errorf("%s: err=%v refusal=%q, want a plain refusal", bad.what, err, res.Refusal)
		}
	}
	checkOwner(t, custom, 0, 0, 0o600)

	// A switch to self-signed and back to the uploaded one keeps the key root-only.
	spec.TLS.Mode = api.TLSSelfSigned
	mustApply(t, spec)
	spec.TLS.Mode = api.TLSCustom
	mustApply(t, spec)
	checkOwner(t, custom, 0, 0, 0o600)
}
