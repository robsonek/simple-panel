package web

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/robsonek/simple-panel/internal/web/texts"
)

// TestPasskeysInARealBrowser goes through everything with passkeys in Chrome, whose authenticator is one
// in software. It only runs with "make browser-test", which starts the browser.
func TestPasskeysInARealBrowser(t *testing.T) {
	c := connectChrome(t)
	p := newPanel(t)
	p.account("admin")
	ln, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("SP_BROWSER_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	const text = "first\nsecond \"&<\n\nż"
	var kept []string
	keep := func(w http.ResponseWriter, r *http.Request) error {
		kept = append(kept, r.PostForm.Get("text"))
		http.Redirect(w, r, "/account?changed", http.StatusSeeOther)
		return nil
	}
	p.handle("POST /test/question", keep, destructive("Keep the text"))
	p.handle("POST /test/form", keep, destructive("Keep the text"), inForm(func(w http.ResponseWriter, _ *http.Request, status int, _ texts.Text) error {
		w.WriteHeader(status)
		return nil
	}))
	server := httptest.NewUnstartedServer(p)
	server.Listener.Close()
	server.Listener = ln
	server.StartTLS() // with a certificate that is made for tests
	defer server.Close()
	c.call("WebAuthn.enable", nil)
	var device struct{ AuthenticatorID string }
	c.decode(c.call("WebAuthn.addVirtualAuthenticator", map[string]any{"options": map[string]any{
		"protocol": "ctap2", "transport": "internal", "hasResidentKey": true, "hasUserVerification": true, "isUserVerified": true, "automaticPresenceSimulation": true,
	}}), &device)

	// Sign in with a code. Nobody has a passkey yet.
	c.open(panelOrigin + "/login")
	c.wait(`document.querySelector("[data-passkey]") === null`)
	c.fill("login", "admin")
	c.fill("password", goodPassword)
	c.fill("code", p.code())
	c.click(`form[action="/login"] button`)
	c.wait(`location.pathname === "/"`)

	// Add one.
	c.open(panelOrigin + "/account#add-passkey") // which unfolds the form
	c.fill("name", "Chrome")
	c.eval(fmt.Sprintf(`(() => {
		const { current, code } = document.querySelector("form[action='/account/passkeys']").elements;
		current.value = %q;
		code.value = %q;
	})()`, goodPassword, p.code()))
	c.click(`form[action="/account/passkeys"] button`)
	c.click(`button[data-passkey=create]`)
	c.wait(`location.search.startsWith("?said=") && document.body.innerText.includes("Chrome")`)

	// A site below the domain gets a signature from the browser, and it is worth nothing. This is the
	// reason why the panel compares the whole address.
	signIn := func() {
		c.open(panelOrigin + "/account")
		c.click(`main form[action="/logout"] button`)
		c.wait(`location.pathname === "/login"`)
	}
	signIn()
	options := c.eval(`fetch("/login/passkey/begin", { method: "POST" }).then((answer) => answer.text())`)
	c.open("https://shop.panel.example.com:8443/login")
	c.wait(`document.querySelector("[name=login]") !== null`)
	stolen := c.eval(fmt.Sprintf(`(async () => {
		const bytes = (text) => Uint8Array.from(atob(text.replaceAll("-", "+").replaceAll("_", "/")), (char) => char.charCodeAt(0));
		const text = (buffer) => btoa(String.fromCharCode(...new Uint8Array(buffer))).replaceAll("+", "-").replaceAll("/", "_").replaceAll("=", "");
		const { publicKey } = JSON.parse(%q);
		publicKey.challenge = bytes(publicKey.challenge);
		const { rawId, type, response: r } = await navigator.credentials.get({ publicKey });
		return JSON.stringify({ id: text(rawId), rawId: text(rawId), type, response: { clientDataJSON: text(r.clientDataJSON),
			authenticatorData: text(r.authenticatorData), signature: text(r.signature), userHandle: text(r.userHandle) } });
	})()`, options))
	p.at(panelHost)
	p.cookie = nil
	if res := p.post("/login/passkey", passkeyField, stolen); p.cookie != nil || !strings.Contains(res.text(), "does not accept this passkey") {
		t.Errorf("a signature from a site below the domain: %d %s", res.StatusCode, res.text())
	}
	if !strings.Contains(p.failures.String(), "login failed") {
		t.Error("it is no failed login")
	}

	// At the address of the server there is no button.
	c.open(server.URL + "/login")
	c.wait(`document.querySelector("[data-passkey]") === null && document.body.innerText.includes("Passkeys only work at the domain")`)

	// Whatever goes wrong, the page says so in words, stays as it is, and the button works again.
	c.open(panelOrigin + "/login")
	fails := func(says string) {
		t.Helper()
		c.click(`button[data-passkey=login]`)
		c.wait(fmt.Sprintf(`document.querySelector("[data-passkey-error]").textContent.includes(%q) && !document.querySelector("button[data-passkey]").disabled && location.pathname === "/login"`, says))
	}
	verified := func(yes bool) {
		c.call("WebAuthn.setUserVerified", map[string]any{"authenticatorId": device.AuthenticatorID, "isUserVerified": yes})
	}
	verified(false) // another finger
	fails("No passkey was used: it was cancelled")
	verified(true)
	c.call("Network.enable", nil)
	c.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/passkey/begin"}})
	fails("The panel did not answer")
	c.call("Network.setBlockedURLs", map[string]any{"urls": []string{}})
	p.fillChallenges()
	fails("Too many passkeys are being used at the moment")
	p.time = p.time.Add(5 * time.Minute)

	// Sign in with it.
	c.click(`button[data-passkey=login]`)
	c.wait(`location.pathname === "/"`)
	if lines := p.audited(); !strings.HasSuffix(lines[len(lines)-1], "ok, with the passkey Chrome") {
		t.Errorf("audit log: %q", lines)
	}

	// Confirm with it what a page has asked, and a form that has no question. Line ends come in two ways.
	for _, path := range []string{"/test/question", "/test/form"} {
		c.open(panelOrigin + "/account")
		c.eval(fmt.Sprintf(`(() => {
			const form = document.querySelector("form[action='/account/password']").cloneNode();
			form.id = "test";
			form.setAttribute("action", %q);
			form.innerHTML = '<textarea name="text"></textarea><input name="confirm_code" required><input type="hidden" name="confirm_passkey">' +
				'<button type="button" data-passkey="confirm">x</button><p data-passkey-error></p>';
			document.getElementById("main").prepend(form);
			form.elements.text.value = %q;
		})()`, path, text))
		c.click(`#test button`)
		if path == "/test/question" {
			// Nobody has read a question yet, so it comes first.
			c.click(`form[action="/test/question"]:not(#test) button[data-passkey]`)
		}
		c.wait(`location.search === "?changed"`)
	}
	if want := strings.ReplaceAll(text, "\n", "\r\n"); len(kept) != 2 || kept[0] != want || kept[1] != want {
		t.Errorf("kept %q, want %q twice", kept, want)
	}

	// Back at a question that was confirmed: nothing is done a second time.
	c.eval("history.go(-1)")
	time.Sleep(500 * time.Millisecond)
	if len(kept) != 2 {
		t.Errorf("the way back does it again: %q", kept)
	}

	// The panel has nothing to sign. What was typed stays, it is no attempt, and a click later it works.
	c.open(panelOrigin + "/account")
	c.fill("current", goodPassword)
	c.fill("password", "another good password")
	c.fill("password2", "another good password")
	change := func() {
		c.eval(`document.querySelector("[name=current]").form.querySelector("[data-passkey]").click()`)
	}
	says := func(text string) {
		t.Helper()
		c.wait(fmt.Sprintf(`(() => {
			const form = document.querySelector("[name=current]").form;
			return form.querySelector("[data-passkey-error]").textContent.includes(%q) && form.elements.current.value !== "" && !form.elements.code.disabled;
		})()`, text))
	}
	p.fillChallenges()
	change()
	says("Too many passkeys are being used at the moment")
	p.time = p.time.Add(5 * time.Minute)
	verified(false)
	change()
	says("No passkey was used: it was cancelled")
	verified(true)
	c.eval(`document.querySelector("[name=current]").form.elements.password2.value = "different"`)
	change()
	says("The passwords do not match.")
	c.eval(`document.querySelector("[name=current]").form.elements.password2.value = "another good password"`)

	// A new password, and then the passkey removes itself.
	change()
	c.wait(`location.search.startsWith("?said=") && document.querySelector("[name=current]").value === ""`)
	c.click(`form[action$="/remove"] button`)
	c.click(`button[data-passkey=confirm]`)
	c.wait(`location.pathname === "/account" && location.search.startsWith("?said=")`)
	for _, line := range p.audited() {
		if (strings.Contains(line, "| confirm |") || strings.Contains(line, "password.change")) && !strings.HasSuffix(line, "| ok, with the passkey Chrome") {
			t.Errorf("something was refused: %s", line)
		}
	}
}

// chrome is a browser with one page. A test talks to it over two pipes, one message after the other.
type chrome struct {
	t       *testing.T
	to      io.Writer
	from    chan []byte
	session string
	last    int
}

func connectChrome(t *testing.T) *chrome {
	t.Helper()
	dir := os.Getenv("SP_BROWSER")
	if dir == "" {
		t.Skip("no browser, see scripts/browser-test.sh")
	}
	to, err := os.OpenFile(filepath.Join(dir, "to"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	from, err := os.OpenFile(filepath.Join(dir, "from"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := &chrome{t: t, to: to, from: make(chan []byte, 1000)}
	go func() { // until the program ends
		for r := bufio.NewReader(from); ; {
			message, err := r.ReadBytes(0)
			if err != nil {
				return
			}
			c.from <- message[:len(message)-1]
		}
	}()

	var targets struct {
		TargetInfos []struct{ TargetID, Type string }
	}
	for range 50 {
		c.decode(c.call("Target.getTargets", nil), &targets)
		for _, target := range targets.TargetInfos {
			if target.Type == "page" {
				var attached struct{ SessionID string }
				c.decode(c.call("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}), &attached)
				c.session = attached.SessionID
				return c
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("Chrome has no page")
	return nil
}

func (c *chrome) decode(data []byte, v any) {
	c.t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		c.t.Fatalf("%s: %v", data, err)
	}
}

// try sends a command and waits for its answer.
func (c *chrome) try(method string, params any) (json.RawMessage, error) {
	c.last++
	message := map[string]any{"id": c.last, "method": method}
	if params != nil {
		message["params"] = params
	}
	if c.session != "" {
		message["sessionId"] = c.session
	}
	data, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	if _, err := c.to.Write(append(data, 0)); err != nil {
		return nil, err
	}
	for late := time.After(20 * time.Second); ; {
		var data []byte
		select {
		case data = <-c.from:
		case <-late:
			return nil, errors.New(method + ": Chrome does not answer")
		}
		var answer struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		if err := json.Unmarshal(data, &answer); err != nil {
			return nil, err
		}
		switch {
		case answer.ID != c.last: // an event
		case answer.Error != nil:
			return nil, errors.New(answer.Error.Message)
		default:
			return answer.Result, nil
		}
	}
}

func (c *chrome) call(method string, params any) json.RawMessage {
	c.t.Helper()
	result, err := c.try(method, params)
	if err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
	return result
}

// value runs a script as if somebody had clicked, and returns its result as text.
func (c *chrome) value(script string) (string, error) {
	data, err := c.try("Runtime.evaluate", map[string]any{"expression": script, "awaitPromise": true, "returnByValue": true, "userGesture": true})
	if err != nil {
		return "", err
	}
	var result struct {
		Result           struct{ Value any }
		ExceptionDetails *struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if e := result.ExceptionDetails; e != nil {
		return "", errors.New(e.Text + " " + e.Exception.Description)
	}
	return fmt.Sprint(result.Result.Value), nil
}

func (c *chrome) eval(script string) string {
	c.t.Helper()
	value, err := c.value(script)
	if err != nil {
		c.t.Fatalf("%s: %v", script, err)
	}
	return value
}

// wait waits until the page has loaded and a condition holds.
func (c *chrome) wait(condition string) {
	c.t.Helper()
	var got string
	var err error
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		// In between, there can be no page.
		if got, err = c.value(`document.readyState === "complete" && (` + condition + `)`); err == nil && got == "true" {
			return
		}
	}
	text, _ := c.value("location.href + '\\n' + document.body.innerText")
	c.t.Fatalf("never %s (%q, %v) at %s", condition, got, err, text)
}

func (c *chrome) open(address string) {
	c.t.Helper()
	c.eval("document.documentElement.dataset.previous = 'yes'")
	c.call("Page.navigate", map[string]any{"url": address})
	c.wait(`document.documentElement.dataset.previous === undefined`)
}

func (c *chrome) fill(name, value string) {
	c.t.Helper()
	c.wait(fmt.Sprintf(`document.querySelector("[name=%s]") !== null`, name))
	c.eval(fmt.Sprintf(`document.querySelector("[name=%s]:not([type=hidden])").value = %q`, name, value))
}

// click clicks what is there and can be seen.
func (c *chrome) click(selector string) {
	c.t.Helper()
	c.wait(fmt.Sprintf(`document.querySelector(%q)?.checkVisibility()`, selector))
	c.eval(fmt.Sprintf(`document.querySelector(%q).click()`, selector))
}
