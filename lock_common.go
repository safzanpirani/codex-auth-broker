package main

import (
	"errors"
	"os"
)

var errResetStateLocked = errors.New("reset state is locked by another scheduler")

func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}
