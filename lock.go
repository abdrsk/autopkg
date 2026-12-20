package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// fileLock is an advisory flock(2) lock. The kernel drops it if we crash.
type fileLock struct{ f *os.File }

var errLockBusy = fmt.Errorf("another autopkg operation is running")

// acquire takes an exclusive lock, polling for up to wait (0 = try once).
func acquire(path string, wait time.Duration) (*fileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &fileLock{f}, nil
		}
		if err == syscall.EINTR {
			continue // a signal arrived; just ask again
		}
		if err != syscall.EWOULDBLOCK {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errLockBusy
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (l *fileLock) release() {
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}
