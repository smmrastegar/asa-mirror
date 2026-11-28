package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// lockLoad allows one load at a time (web page and command line share it).
func lockLoad() (func(), error) {
	os.MkdirAll(stateDir, 0o700)
	f, err := os.OpenFile(filepath.Join(stateDir, "load.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another load is running")
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func freeBytes(p string) uint64 {
	var s syscall.Statfs_t
	if syscall.Statfs(p, &s) != nil {
		return 0
	}
	return s.Bavail * uint64(s.Bsize)
}
