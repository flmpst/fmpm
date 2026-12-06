package tx

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// FileLock wraps a POSIX flock(2) exclusive lock; the kernel automatically releases it if the process crashes.
type FileLock struct {
	file *os.File
}

func AcquireLock(lockPath string) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another fmpm transaction is already running (%s)", lockPath)
	}
	return &FileLock{file: f}, nil
}

func (l *FileLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
