//go:build !windows

package runtime

import (
	"errors"
	"os"
	"syscall"
)

// Lock 是单实例文件锁句柄。
type Lock struct {
	file *os.File
	path string
}

// AcquireLock 以非阻塞方式独占锁住文件。
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another instance is already using this data directory")
	}
	return &Lock{file: f, path: path}, nil
}

// Release 释放文件锁并关闭文件。
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}
