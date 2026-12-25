package sysrun

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// os/exec can copy between a program and any Reader or Writer by itself, but
// then waits for a blocked Read or Write even after a cancellation. So Run hands
// it only files, namely one end of a pipe, and does the copying here, where it
// can be abandoned.

// inMemory reports whether no Read or Write of stream ever blocks. Copying from
// or to it ends as soon as the pipe is closed.
func inMemory(stream any) bool {
	switch stream.(type) {
	case *bytes.Reader, *strings.Reader, *bytes.Buffer, *headBuffer, *tailBuffer:
		return true
	}
	return false
}

// streams are the pipes of one program. A stream that is a file is handed to the
// program directly and has none.
type streams struct {
	stdin          *input
	stdout, stderr *output
}

// connect sets the streams of cmd. A nil stderr goes where stdout goes. After
// cmd was started, start and finish must follow; if that failed, close.
func connect(cmd *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) (_ *streams, err error) {
	s := &streams{}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	if f, ok := stdin.(*os.File); ok {
		cmd.Stdin = f
	} else if stdin != nil {
		if s.stdin, err = newInput(stdin); err != nil {
			return nil, err
		}
		cmd.Stdin = s.stdin.read
	}
	if f, ok := stdout.(*os.File); ok {
		cmd.Stdout = f
	} else {
		if s.stdout, err = newOutput(stdout); err != nil {
			return nil, err
		}
		cmd.Stdout = s.stdout.write
	}
	if stderr == nil {
		cmd.Stderr = cmd.Stdout
		return s, nil
	}
	if s.stderr, err = newOutput(stderr); err != nil {
		return nil, err
	}
	cmd.Stderr = s.stderr.write
	return s, nil
}

func (s *streams) close() {
	if s.stdin != nil {
		s.stdin.read.Close()
		s.stdin.write.Close()
	}
	for _, out := range []*output{s.stdout, s.stderr} {
		if out != nil {
			out.read.Close()
			out.write.Close()
		}
	}
}

func (s *streams) start() {
	if s.stdin != nil {
		s.stdin.start()
	}
	if s.stdout != nil {
		s.stdout.start()
	}
	if s.stderr != nil {
		s.stderr.start()
	}
}

// finish ends the copying after the program has ended. The output gets
// waitDelay to arrive, or cancelDelay once ctx is done.
func (s *streams) finish(ctx context.Context) (stdinErr, stdoutErr, stderrErr error) {
	if s.stdin != nil {
		stdinErr = s.stdin.finish()
	}
	limit, stop := context.WithTimeout(context.Background(), waitDelay)
	defer stop()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(cancelDelay, stop) })()
	if s.stdout != nil {
		stdoutErr = s.stdout.finish(limit)
	}
	if s.stderr != nil {
		stderrErr = s.stderr.finish(limit)
	}
	return stdinErr, stdoutErr, stderrErr
}

// input feeds a Reader to the stdin of a program.
type input struct {
	src         io.Reader
	readErr     error // of src; valid once done is closed
	read, write *os.File
	done        chan struct{}
}

func newInput(src io.Reader) (*input, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return &input{src: src, read: r, write: w, done: make(chan struct{})}, nil
}

// Read passes on src and remembers its error. Errors of the pipe are of no
// interest: they only mean that the program does not want any more input.
func (in *input) Read(p []byte) (int, error) {
	n, err := in.src.Read(p)
	if err != nil && err != io.EOF {
		in.readErr = err
	}
	return n, err
}

func (in *input) start() {
	in.read.Close() // the program has its own copy
	go func() {
		_, _ = io.Copy(in.write, in) // see Read
		// The program sees the end of its input only after done is closed, so an
		// error of src is known by the time the program can react to it.
		close(in.done)
		in.write.Close()
	}()
}

// finish stops the copying after the program has ended and returns the error of
// src, if that is what ended the input. A blocked Read of src is left behind.
func (in *input) finish() error {
	select {
	case <-in.done:
		return in.readErr
	default:
	}
	in.write.Close()
	if inMemory(in.src) {
		<-in.done
	}
	return nil
}

// output passes what a program writes to one of its output streams to a Writer.
type output struct {
	dst         io.Writer
	err         error // valid once done is closed
	read, write *os.File
	done        chan struct{}
}

func newOutput(dst io.Writer) (*output, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return &output{dst: dst, read: r, write: w, done: make(chan struct{})}, nil
}

func (out *output) start() {
	out.write.Close() // the program has its own copy
	go func() {
		_, out.err = io.Copy(out.dst, out.read)
		out.read.Close() // after an error of dst, the program must not block
		close(out.done)
	}()
}

// finish waits until everything was copied and returns the error of dst. When
// ctx is done first it gives up and returns exec.ErrWaitDelay; then a blocked
// Write of dst is left behind, unless dst is in memory.
func (out *output) finish(ctx context.Context) error {
	select {
	case <-out.done:
		return out.err
	case <-ctx.Done():
	}
	select {
	case <-out.done: // just in time
		return out.err
	default:
	}
	out.read.Close()
	if inMemory(out.dst) {
		<-out.done
	}
	return exec.ErrWaitDelay
}
