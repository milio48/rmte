package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

var errSessionAlreadyLocked = errors.New("session is already locked by another running process")

type sessionLock struct {
	file *os.File
	path string
}

func canonicalExePath(exePath string) string {
	if exePath == "" {
		if p, err := os.Executable(); err == nil {
			exePath = p
		}
	}
	if abs, err := filepath.Abs(exePath); err == nil {
		exePath = abs
	}
	if realPath, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = realPath
	}
	cleaned := filepath.Clean(exePath)
	if runtime.GOOS == "windows" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func sessionLockPath(exePath, sessionID string) (primary string, fallback string) {
	cleanExe := canonicalExePath(exePath)
	sum := sha256.Sum256([]byte(cleanExe))
	exeHash := hex.EncodeToString(sum[:4])
	normID := normalizeSessionID(sessionID)
	name := fmt.Sprintf(".rmte-%s-%s.lock", exeHash, normID)
	primary = filepath.Join(filepath.Dir(cleanExe), name)
	fallback = filepath.Join(os.TempDir(), name)
	return primary, fallback
}

func openLockFile(exePath, sessionID string) (*os.File, string, error) {
	primary, fallback := sessionLockPath(exePath, sessionID)
	f, err := os.OpenFile(primary, os.O_CREATE|os.O_RDWR, 0600)
	if err == nil {
		return f, primary, nil
	}
	f, errFallback := os.OpenFile(fallback, os.O_CREATE|os.O_RDWR, 0600)
	if errFallback != nil {
		return nil, "", err
	}
	return f, fallback, nil
}

func readLockPID(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// acquireSessionLock acquires an exclusive OS advisory lock scoped to
// (canonical_exe_path, session_id). If another live process holds the lock,
// it returns (nil, existingPID, errSessionAlreadyLocked).
func acquireSessionLock(exePath, sessionID string) (*sessionLock, int, error) {
	normID := normalizeSessionID(sessionID)
	if normID == "" {
		return nil, 0, nil
	}

	f, lockPath, err := openLockFile(exePath, normID)
	if err != nil {
		return nil, 0, err
	}

	locked, err := tryLockFileExclusive(f)
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !locked {
		existingPID := readLockPID(lockPath)
		_ = f.Close()
		return nil, existingPID, errSessionAlreadyLocked
	}

	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	_ = f.Sync()

	return &sessionLock{file: f, path: lockPath}, 0, nil
}

// probeSessionLock checks whether another process currently holds the lock for
// (exePath, sessionID) without holding it afterward.
func probeSessionLock(exePath, sessionID string) (int, bool) {
	lock, pid, err := acquireSessionLock(exePath, sessionID)
	if errors.Is(err, errSessionAlreadyLocked) {
		return pid, true
	}
	if lock != nil {
		lock.Release()
	}
	return 0, false
}

// Release releases the OS advisory lock and closes the lock file.
func (l *sessionLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = unlockFileExclusive(l.file)
	_ = l.file.Close()
	l.file = nil
}

// removeFileIfOwnedByPID removes a PID file only if its contents match pid.
func removeFileIfOwnedByPID(path string, pid int) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	filePID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || filePID != pid {
		return
	}
	_ = os.Remove(path)
}

// removeSessionMetaIfOwnedByPID removes a session's metadata file only if its
// recorded PID matches pid.
func removeSessionMetaIfOwnedByPID(sessionID string, pid int) {
	if sessionID == "" {
		return
	}
	meta, err := loadSessionMeta(sessionID)
	if err != nil || meta == nil || meta.PID != pid {
		return
	}
	removeSessionMeta(sessionID)
}

func acquireCurrentExeLock(sessionID string) (*sessionLock, int, error) {
	exePath, err := os.Executable()
	if err != nil {
		return nil, 0, err
	}
	return acquireSessionLock(exePath, sessionID)
}

func exitIfSessionAlreadyRunning(sessionID string) {
	normID := normalizeSessionID(sessionID)
	if normID == "" {
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	if pid, active := probeSessionLock(exePath, normID); active {
		fmt.Printf("RMTE session %q is already running (PID %d) for this binary; exiting.\n", normID, pid)
		os.Exit(0)
	}
}

func mustAcquireSessionLock(sessionID string) *sessionLock {
	normID := normalizeSessionID(sessionID)
	if normID == "" {
		return nil
	}
	lock, pid, err := acquireCurrentExeLock(normID)
	if errors.Is(err, errSessionAlreadyLocked) {
		fmt.Printf("RMTE session %q is already running (PID %d) for this binary; exiting.\n", normID, pid)
		if isDaemonChild() {
			fmt.Println("__RMTE_EXIT_OK__")
			_ = os.Stdout.Sync()
		}
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not acquire session lock for %q: %v\n", normID, err)
		return nil
	}
	return lock
}

