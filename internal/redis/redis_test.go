package redis

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// talk is a connection to an instance that gives these answers, whatever it is asked.
type talk struct {
	io.Reader
	asked bytes.Buffer
}

func (t *talk) Write(p []byte) (int, error) { return t.asked.Write(p) }

func TestAsk(t *testing.T) {
	// The answers of Redis 8.12, the longest one shortened.
	conn := &talk{Reader: strings.NewReader("+PONG\r\n" +
		"*4\r\n$9\r\nmaxmemory\r\n$8\r\n67108864\r\n$4\r\nsave\r\n$0\r\n\r\n" +
		"-ERR CONFIG SET failed (possibly related to argument 'dir') - can't set protected config\r\n" +
		"$35\r\n# Memory\r\nused_memory:930504\r\na:b\r\n\r\n" +
		":300000\r\n" + "$-1\r\n" + "*0\r\n")}
	commands := [][]string{{"PING"}, {"CONFIG", "GET", "maxmemory", "save"}, {"CONFIG", "SET", "dir", "/tmp"}, {"INFO"}, {"DBSIZE"}, {"GET", "ż"}, {"CONFIG", "GET", "x"}}
	got, err := Ask(conn, commands)
	want := []Reply{{Values: []string{"PONG"}}, {Values: []string{"maxmemory", "67108864", "save", ""}},
		{Error: "ERR CONFIG SET failed (possibly related to argument 'dir') - can't set protected config"},
		{Values: []string{"# Memory\r\nused_memory:930504\r\na:b\r\n"}}, {Values: []string{"300000"}}, {Values: []string{""}}, {}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%q, %v\nwant %q", got, err, want)
	}
	if asked := conn.asked.String(); !strings.HasPrefix(asked, "*1\r\n$4\r\nPING\r\n*4\r\n$6\r\nCONFIG\r\n") || !strings.Contains(asked, "$3\r\nGET\r\n$2\r\nż\r\n") {
		t.Errorf("asked %q", asked)
	}
	if got[0].Text() != "PONG" || got[1].Text() != "" || got[2].Text() != "" {
		t.Errorf("%q", got)
	}
}

func TestNonsenseIsNoAnswer(t *testing.T) {
	for name, answer := range map[string]string{
		"nothing":              "",
		"a web server":         "HTTP/1.1 400 Bad Request\r\n\r\n",
		"no end":               "+PONG",
		"another end":          "+PONG\n",
		"an empty line":        "\r\n",
		"a size that is none":  "$x\r\nabc\r\n",
		"a value cut off":      "$10\r\nabc\r\n",
		"a value without end":  "$3\r\nabcdef\r\n",
		"an enormous value":    "$99999999999\r\n",
		"a list that is none":  "*x\r\n",
		"an enormous list":     "*2000000000\r\n",
		"a list in a list":     "*1\r\n*1\r\n+a\r\n",
		"a list cut off":       "*2\r\n+a\r\n",
		"an error in a list":   "*1\r\n-ERR\r\n",
		"a kind of the future": "%1\r\n+a\r\n+b\r\n",
	} {
		if got, err := Ask(&talk{Reader: strings.NewReader(answer)}, [][]string{{"PING"}}); err == nil {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// endless gives the same again and again.
type endless struct {
	text string
	at   int
}

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, e.text[e.at:])
	e.at = (e.at + n) % len(e.text)
	return n, nil
}

func TestALongAnswerIsGivenUp(t *testing.T) {
	for name, conn := range map[string]io.Reader{
		"a line without end": &endless{text: "+aaaaaaaa"},
		"many values":        io.MultiReader(strings.NewReader("*200\r\n"), &endless{text: "$8192\r\n" + strings.Repeat("a", 8192) + "\r\n"}),
	} {
		if _, err := Ask(&talk{Reader: conn}, [][]string{{"PING"}}); err == nil || !strings.Contains(err.Error(), "too long") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Also if each answer is short enough.
	if _, err := Ask(&talk{Reader: &endless{text: "$65536\r\n" + strings.Repeat("a", 65536) + "\r\n"}}, make([][]string, 5)); err == nil {
		t.Error("many answers: no error")
	}
}

func TestCommand(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sp") // short enough for a socket
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(conn, "+PONG\r\n-ERR no\r\n")
			go func() {
				time.Sleep(time.Second)
				conn.Close()
			}()
		}
	}()
	run := func(uid int, stdin string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		return Main(uid, args, strings.NewReader(stdin), &out, &errOut), out.String(), errOut.String()
	}
	status, out, _ := run(1000, `[["PING"],["X"]]`, socket)
	var replies []Reply
	if err := json.Unmarshal([]byte(out), &replies); err != nil || status != 0 || len(replies) != 2 || replies[0].Text() != "PONG" || replies[1].Error != "ERR no" {
		t.Errorf("%d, %q, %v", status, out, err)
	}
	for name, tt := range map[string]struct {
		uid    int
		stdin  string
		args   []string
		status int
	}{
		"root":            {0, `[["PING"]]`, []string{socket}, 1},
		"no socket":       {1000, `[["PING"]]`, nil, 2},
		"two sockets":     {1000, `[["PING"]]`, []string{socket, socket}, 2},
		"no commands":     {1000, `[]`, []string{socket}, 2},
		"no JSON":         {1000, `PING`, []string{socket}, 2},
		"many commands":   {1000, `[["a"]` + strings.Repeat(`,["a"]`, maxCommands) + `]`, []string{socket}, 2},
		"nobody is there": {1000, `[["PING"]]`, []string{socket + "2"}, 1},
		"too few answers": {1000, `[["PING"],["X"],["Y"]]`, []string{socket}, 1},
	} {
		if status, out, errOut := run(tt.uid, tt.stdin, tt.args...); status != tt.status || out != "" || errOut == "" {
			t.Errorf("%s: status %d, %q, %q", name, status, out, errOut)
		}
	}
}
