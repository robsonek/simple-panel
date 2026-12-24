package sysrun

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary act as the child program: with "helper" as its
// first argument it runs one of the modes below instead of the tests.
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "helper" {
		os.Exit(helper(os.Args[2], os.Args[3:]))
	}
	os.Exit(m.Run())
}

func helper(mode string, args []string) int {
	switch mode {
	case "args":
		for _, a := range args {
			fmt.Printf("%q\n", a)
		}
	case "env":
		for _, e := range os.Environ() {
			fmt.Println(e)
		}
	case "pid":
		fmt.Println(os.Getpid())
	case "cwd":
		dir, err := os.Getwd()
		if err != nil {
			return 1
		}
		fmt.Println(dir)
	case "echo-stdin-and-fail":
		io.Copy(os.Stderr, os.Stdin)
		return 3
	case "print-and-fail":
		fmt.Println("x")
		return 3
	case "cat":
		io.Copy(os.Stdout, os.Stdin)
	case "flood": // flood STDOUT_BYTES STDERR_BYTES
		for i, f := range []*os.File{os.Stdout, os.Stderr} {
			n, _ := strconv.Atoi(args[i])
			io.WriteString(f, strings.Repeat("x", n))
			io.WriteString(f, "END")
		}
	case "spawn-and-sleep", "spawn-and-exit": // prints the PID of a child that sleeps
		child := exec.Command(os.Args[0], "helper", "sleep")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			return 1
		}
		fmt.Println(child.Process.Pid)
		if mode == "spawn-and-sleep" {
			time.Sleep(time.Minute)
		}
	case "kill-self":
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(time.Minute)
	case "sleep":
		time.Sleep(time.Minute)
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		return 99
	}
	return 0
}

// helperCmd returns a Cmd that runs this test binary in the given mode.
func helperCmd(t *testing.T, mode string, args ...string) Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Cmd{Path: exe, Args: append([]string{"helper", mode}, args...)}
}
