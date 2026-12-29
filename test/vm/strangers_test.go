//go:build vm

package vm

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// checkForms looks at large and slow forms. nginx passes them on as they come, and the panel looks for the session first.
// b has signed in.
func checkForms(t *testing.T, b *browser) {
	t.Helper()
	const stored = "/var/cache/nginx/client_temp"
	before, err := os.Stat(stored)
	if err != nil {
		t.Fatal(err)
	}
	if a := b.post(t, "/sites/999999/access", url.Values{"blocked": {strings.Repeat("x", 300<<10)}}); a.status != 404 {
		t.Errorf("a large form with a session: %d", a.status)
	}
	stranger := newBrowser(clientIP(8))
	stranger.gate = b.gate
	if a := stranger.post(t, "/sites/999999/access", url.Values{"blocked": {strings.Repeat("x", 300<<10)}}); a.status != 303 || a.header.Get("Location") != "/login" {
		t.Errorf("a large form without a session: %d", a.status)
	}
	if a := stranger.post(t, "/login", url.Values{"login": {strings.Repeat("x", 100<<10)}}); a.status != 413 {
		t.Errorf("a large form for the sign-in: %d", a.status)
	}
	if after, err := os.Stat(stored); err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("nginx has written a form to a file: %v", err)
	}

	// Each slow form keeps a connection of the panel open, and 26 addresses can have a thousand.
	limits, err := os.ReadFile("/proc/" + property(t, serveUnit, "MainPID") + "/limits")
	if err != nil {
		t.Fatal(err)
	}
	var soft int
	for line := range strings.Lines(string(limits)) {
		if rest, ok := strings.CutPrefix(line, "Max open files"); ok {
			fmt.Sscan(rest, &soft)
		}
	}
	if t.Logf("the panel can have %d files open", soft); soft < 1<<16 {
		t.Error("that is too few")
	}

	conn, err := dialOutside(context.Background(), clientIP(8), "tcp", serverIP+":8443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := tls.Client(conn, &tls.Config{InsecureSkipVerify: true})
	fmt.Fprintf(client, "POST /sites HTTP/1.1\r\nHost: %s:8443\r\nAuthorization: Basic %s\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 60000\r\nConnection: close\r\n\r\na=",
		serverIP, base64.StdEncoding.EncodeToString([]byte(b.gate)))
	began := time.Now()
	if err := client.SetReadDeadline(began.Add(40 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(client)
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("a form that never ends keeps its request for %s: %v", took, err)
	}
}
