//go:build windows

package runtime

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	procLockFile   = kernel32.NewProc("LockFileEx")
	procUnlockFile = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2
)

// Lock 是单实例文件锁句柄。
type Lock struct {
	file *os.File
	path string
}

// AcquireLock 以非阻塞方式独占锁住文件，防止同一数据目录启动多个实例。
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		_, _ = f.Write([]byte("1"))
	}
	var ov syscall.Overlapped
	r1, _, callErr := procLockFile.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r1 == 0 {
		_ = f.Close()
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return nil, callErr
		}
		return nil, errors.New("another instance is already using this data directory")
	}
	return &Lock{file: f, path: path}, nil
}

// Release 释放文件锁并关闭文件。
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	var ov syscall.Overlapped
	_, _, _ = procUnlockFile.Call(
		l.file.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)),
	)
	err := l.file.Close()
	l.file = nil
	return err
}
