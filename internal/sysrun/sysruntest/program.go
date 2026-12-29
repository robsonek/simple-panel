package sysruntest

import (
	"io/fs"
	"os"
	"syscall"
)

// WriteProgram is os.WriteFile for a file that is started afterwards. With that one, the start can fail with "text file
// busy": if another goroutine starts a process while the file is open for writing, the new process has the open file as
// well until it becomes its program, and the kernel starts nothing that somebody can still write to. So no process
// begins here while the file is open.
func WriteProgram(path string, data []byte, mode fs.FileMode) error {
	return WithoutForks(func() error { return os.WriteFile(path, data, mode) })
}

// WithoutForks does something while this process starts no other one. It must not start one itself.
func WithoutForks(do func() error) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return do()
}
