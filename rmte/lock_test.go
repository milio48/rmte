package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSessionLockAcquireReleaseAndConflict(t *testing.T) {
	dir := t.TempDir()
	exeA := filepath.Join(dir, "rmte-a")
	exeB := filepath.Join(dir, "rmte-b")
	if err := os.WriteFile(exeA, []byte("a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exeB, []byte("b"), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. First acquire succeeds
	lock1, pid, err := acquireSessionLock(exeA, "mysess")
	if err != nil {
		t.Fatalf("first acquireSessionLock failed: %v (pid=%d)", err, pid)
	}
	if lock1 == nil {
		t.Fatalf("expected non-nil lock")
	}

	// 2. Second acquire with same (exeA, "mysess") fails with errSessionAlreadyLocked and reports our PID
	lock2, existingPID, err := acquireSessionLock(exeA, "mysess")
	if !errors.Is(err, errSessionAlreadyLocked) {
		if lock2 != nil {
			lock2.Release()
		}
		t.Fatalf("expected errSessionAlreadyLocked, got %v", err)
	}
	if existingPID != os.Getpid() {
		t.Fatalf("expected existingPID=%d, got %d", os.Getpid(), existingPID)
	}

	// 3. probeSessionLock detects the active lock
	probePID, active := probeSessionLock(exeA, "mysess")
	if !active || probePID != os.Getpid() {
		t.Fatalf("expected probeSessionLock=(%d, true), got (%d, %v)", os.Getpid(), probePID, active)
	}

	// 4. Different session ID with same binary is allowed
	lockOtherSess, _, err := acquireSessionLock(exeA, "other")
	if err != nil {
		t.Fatalf("acquireSessionLock for different session failed: %v", err)
	}
	lockOtherSess.Release()

	// 5. Same session ID with different binary path is allowed
	lockOtherBin, _, err := acquireSessionLock(exeB, "mysess")
	if err != nil {
		t.Fatalf("acquireSessionLock for different binary failed: %v", err)
	}
	lockOtherBin.Release()

	// 6. After release, probe reports inactive and re-acquire succeeds
	lock1.Release()
	if _, active := probeSessionLock(exeA, "mysess"); active {
		t.Fatalf("expected probeSessionLock=false after Release")
	}
	lock3, _, err := acquireSessionLock(exeA, "mysess")
	if err != nil {
		t.Fatalf("re-acquire after Release failed: %v", err)
	}
	lock3.Release()
}

func TestRemoveFileIfOwnedByPID(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "rmte-test.pid")

	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(999999)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Different PID must NOT remove the file
	removeFileIfOwnedByPID(pidFile, 123456)
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("expected file to remain when owned by another PID: %v", err)
	}

	// Matching PID MUST remove the file
	removeFileIfOwnedByPID(pidFile, 999999)
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("expected file to be removed when owned by matching PID, stat err=%v", err)
	}
}
