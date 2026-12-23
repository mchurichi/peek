//go:build !windows

package follow

import (
	"fmt"
	"os"
	"syscall"
)

func openFile(path string) (*os.File, error) {
	// A FIFO that replaces a regular file during discovery must not block all inputs.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func fileID(f *os.File, info os.FileInfo) (string, error) {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}
