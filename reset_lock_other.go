//go:build !linux && !darwin && !windows

package main

import "errors"

func tryLockResetState(string) (func(), error) {
	return nil, errors.New("the reset scheduler requires OS support for exclusive state locking")
}
