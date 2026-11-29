//go:build linux || darwin

package main

import (
	"errors"
	"syscall"
)

func lockFile(path string) (func(), error) {
	return flockFile(path, syscall.LOCK_EX)
}

func tryLockResetState(path string) (func(), error) {
	unlock, err := flockFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errResetStateLocked
	}
	return unlock, err
}

func flockFile(path string, mode int) (func(), error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
