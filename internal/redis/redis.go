// Package redis asks an instance of Redis, or of another server that speaks its protocol, a few
// questions over its socket. A site can have put anything there: an instance that it has changed, or a
// program of its own. So an answer has a limit, everything in it is only text, and nothing here runs as
// root: the agent starts "simple-panel ask-redis" with the rights of the site, see Command.
package redis

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// Command is the subcommand of the panel that calls Main.
	Command = "ask-redis"

	// MaxAnswers is how much an instance may answer in all. Its longest answer is that to INFO,
	// which has about 8 KB.
	MaxAnswers = 256 << 10

	// maxCommands and maxValues are how many commands and values of one answer there can be.
	maxCommands = 32
	maxValues   = 256

	// patience is how long an instance has for all of its answers. Whoever waits for less ends the
	// program.
	patience = 10 * time.Second
)

// Reply is the answer to a command: one value or several, or an error.
type Reply struct {
	Values []string `json:",omitempty"`
	Error  string   `json:",omitempty"`
}

// Text returns the only value, or "".
func (r Reply) Text() string {
	if len(r.Values) != 1 {
		return ""
	}
	return r.Values[0]
}

// Ask sends commands one after the other, and returns an answer for each. An error of the instance about
// a command is in its Reply, and the next one is asked nevertheless.
func Ask(conn io.ReadWriter, commands [][]string) ([]Reply, error) {
	limited := &io.LimitedReader{R: conn, N: MaxAnswers}
	in := bufio.NewReader(limited)
	var replies []Reply
	for _, command := range commands {
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(command))
		for _, word := range command {
			fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(word), word)
		}
		if _, err := io.WriteString(conn, b.String()); err != nil {
			return nil, err
		}
		reply, err := read(in)
		if err != nil && limited.N <= 0 {
			err = errors.New("the answer is too long")
		}
		if err != nil {
			return nil, err
		}
		replies = append(replies, reply)
	}
	return replies, nil
}

var errStrange = errors.New("that is no answer of Redis")

// read reads one answer.
func read(in *bufio.Reader) (Reply, error) {
	kind, line, err := readLine(in)
	if err != nil {
		return Reply{}, err
	}
	if kind == '-' {
		return Reply{Error: line}, nil
	}
	if kind != '*' {
		value, err := readValue(in, kind, line)
		return Reply{Values: []string{value}}, err
	}
	n, err := strconv.Atoi(line)
	if err != nil || n > maxValues {
		return Reply{}, errStrange
	}
	var reply Reply
	for range n {
		kind, line, err := readLine(in)
		if err != nil {
			return Reply{}, err
		}
		value, err := readValue(in, kind, line)
		if err != nil {
			return Reply{}, err
		}
		reply.Values = append(reply.Values, value)
	}
	return reply, nil
}

// readLine reads the first line of a value.
func readLine(in *bufio.Reader) (kind byte, line string, err error) {
	line, err = in.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line, ok := strings.CutSuffix(line, "\r\n")
	if !ok || line == "" {
		return 0, "", errStrange
	}
	return line[0], line[1:], nil
}

// readValue returns a value whose first line was read. There are no lists in a list for what is asked
// here.
func readValue(in *bufio.Reader, kind byte, line string) (string, error) {
	switch kind {
	case '+', ':':
		return line, nil
	case '$':
		size, err := strconv.Atoi(line)
		if err != nil || size > MaxAnswers {
			return "", errStrange
		}
		if size < 0 {
			return "", nil // there is no such value
		}
		data := make([]byte, size+len("\r\n"))
		if _, err := io.ReadFull(in, data); err != nil {
			return "", err
		}
		value, ok := strings.CutSuffix(string(data), "\r\n")
		if !ok {
			return "", errStrange
		}
		return value, nil
	}
	return "", errStrange
}

// Main is the subcommand. It reads commands as a list of lists from stdin, asks the instance at the socket
// that is its only argument, and writes the list of replies to stdout. It returns the exit status.
func Main(uid int, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(status int, err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", Command, err)
		return status
	}
	if uid == 0 {
		return fail(1, errors.New("refusing to run as root"))
	}
	if len(args) != 1 {
		return fail(2, errors.New("usage: simple-panel "+Command+" SOCKET  (commands on stdin)"))
	}
	var commands [][]string
	if err := json.NewDecoder(io.LimitReader(stdin, MaxAnswers)).Decode(&commands); err != nil {
		return fail(2, err)
	}
	if len(commands) == 0 || len(commands) > maxCommands {
		return fail(2, fmt.Errorf("from 1 to %d commands", maxCommands))
	}
	conn, err := net.DialTimeout("unix", args[0], patience)
	if err != nil {
		return fail(1, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(patience)); err != nil {
		return fail(1, err)
	}
	replies, err := Ask(conn, commands)
	if err == nil {
		err = json.NewEncoder(stdout).Encode(replies)
	}
	if err != nil {
		return fail(1, err)
	}
	return 0
}
