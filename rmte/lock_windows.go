//go:build windows

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

const winLockOffset = 0x40000000

func tryLockFileExclusive(f *os.File) (bool, error) {
	var ol windows.Overlapped
	ol.Offset = winLockOffset
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&ol,
	)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}

func unlockFileExclusive(f *os.File) error {
	var ol windows.Overlapped
	ol.Offset = winLockOffset
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}
