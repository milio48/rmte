package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const daemonEnvVar = "_RMTE_DAEMON_CHILD"

var errProcessNotFound = errors.New("process does not exist")

func writeSessionPidFiles(sessionID string, pid int) {
	if sessionID == "" || pid <= 0 {
		return
	}
	normID := normalizeSessionID(sessionID)
	if err := validateSessionID(normID); err != nil {
		log.Printf("[Daemon] Refusing to write PID file for invalid session ID %q: %v", sessionID, err)
		return
	}
	payload := []byte(strconv.Itoa(pid))
	_ = os.WriteFile(fmt.Sprintf("rmte-%s.pid", normID), payload, 0644)
	globalDir := os.TempDir()
	_ = os.WriteFile(filepath.Join(globalDir, fmt.Sprintf("rmte-%s.pid", normID)), payload, 0644)
}

func removeSessionPidFiles(sessionID string, pid int) {
	if sessionID == "" {
		return
	}
	normID := normalizeSessionID(sessionID)
	if err := validateSessionID(normID); err != nil {
		log.Printf("[Daemon] Refusing to remove PID file for invalid session ID %q: %v", sessionID, err)
		return
	}
	removeFileIfOwnedByPID(fmt.Sprintf("rmte-%s.pid", normID), pid)
	removeFileIfOwnedByPID(filepath.Join(os.TempDir(), fmt.Sprintf("rmte-%s.pid", normID)), pid)
}

func candidatePidPaths(target string) []string {
	var candidates []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			candidates = append(candidates, clean)
		}
	}

	norm := normalizeSessionID(target)
	pidNames := []string{target}
	if !strings.HasSuffix(strings.ToLower(target), ".pid") {
		pidNames = []string{
			fmt.Sprintf("rmte-%s.pid", target),
			fmt.Sprintf("rmte-%s.pid", norm),
			target,
		}
	}

	for _, name := range pidNames {
		add(name)
	}

	var dirs []string
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		dirs = append(dirs, filepath.Dir(exePath))
	}
	dirs = append(dirs, os.TempDir())
	for _, dir := range dirs {
		for _, name := range pidNames {
			if !filepath.IsAbs(name) {
				add(filepath.Join(dir, name))
			}
		}
	}
	return candidates
}

func isDaemonChild() bool {
	return os.Getenv(daemonEnvVar) == "1"
}

// markDaemonReady is called by the background child process once its startup banner
// is fully printed and it is listening. It signals the parent process to display the PID
// and exit.
func markDaemonReady(sessionID string) {
	if !isDaemonChild() {
		return
	}

	if sessionID != "" {
		writeSessionPidFiles(sessionID, os.Getpid())
	}

	fmt.Println("__RMTE_READY__")
	_ = os.Stdout.Sync()

	// Redirect stdout and stderr to devnull
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err == nil {
		os.Stdout = devNull
		os.Stderr = devNull
	}
}

// runAsDaemon launches the current rmte command as a detached background process,
// streams its initial startup output to the user's terminal, displays the background PID,
// and exits immediately.
func runAsDaemon() {
	exe, err := os.Executable()
	if err != nil {
		fatalf("Error determining executable path: %v", err)
	}

	// Create a temporary file to capture startup banner output without handle coupling
	tmpFile, err := os.CreateTemp("", "rmte-startup-*.log")
	if err != nil {
		fatalf("Error creating temporary log file: %v", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	// Prepare child process args (pass all original arguments)
	cmd := exec.Command(exe, origArgs[1:]...)
	cmd.Env = append(os.Environ(), daemonEnvVar+"=1")
	cmd.Stdout = tmpFile
	cmd.Stderr = tmpFile
	setDetachedSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		fatalf("Error starting background process: %v", err)
	}
	// Close parent's write handle to tmpFile so we only read
	_ = tmpFile.Close()

	// Open read handle for parent
	r, err := os.Open(tmpPath)
	if err != nil {
		fatalf("Error opening startup log: %v", err)
	}
	defer r.Close()

	reader := bufio.NewReader(r)
	ready := false
	startTime := time.Now()

	for time.Since(startTime) < 15*time.Second {
		line, err := reader.ReadString('\n')
		if err == nil {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "__RMTE_READY__" {
				ready = true
				break
			}
			if trimmed == "__RMTE_EXIT_OK__" {
				os.Exit(0)
			}
			fmt.Println(trimmed)
			continue
		}
		if err == io.EOF {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		break
	}

	if !ready {
		fatalf("Error: background process failed to start within timeout")
	}

	pid := cmd.Process.Pid
	fmt.Printf("\nBackground Process:\n")
	fmt.Printf("  PID:             %d\n", pid)
	fmt.Printf("  Status:          ✅ Running in background\n")
	fmt.Printf("  Stop command:    rmte stop %d\n\n", pid)

	os.Exit(0)
}

func stopByTarget(target string) (int, string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return 0, "", fmt.Errorf("session ID or PID is required")
	}

	// Case 1: Target is a numeric PID
	if pid, err := strconv.Atoi(target); err == nil && pid > 0 {
		if err := killPid(pid); err != nil {
			return pid, "", err
		}
		for _, pattern := range []string{"rmte-*.pid", filepath.Join(os.TempDir(), "rmte-*.pid")} {
			if matches, err := filepath.Glob(pattern); err == nil {
				for _, pf := range matches {
					if d, err := os.ReadFile(pf); err == nil && strings.TrimSpace(string(d)) == strconv.Itoa(pid) {
						_ = os.Remove(pf)
						sID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(pf), "rmte-"), ".pid")
						removeSessionMeta(sID)
					}
				}
			}
		}
		return pid, "", nil
	}

	// Case 2: Target is a session ID (cwd-independent via lock + global PID dirs)
	normTarget := normalizeSessionID(target)
	if exePath, err := os.Executable(); err == nil && exePath != "" && normTarget != "" {
		if lockPID, active := probeSessionLock(exePath, normTarget); active && lockPID > 0 {
			if err := killPid(lockPID); err != nil {
				return lockPID, normTarget, err
			}
			removeSessionPidFiles(target, lockPID)
			removeSessionMetaIfOwnedByPID(target, lockPID)
			removeSessionMetaIfOwnedByPID(normTarget, lockPID)
			return lockPID, normTarget, nil
		}
	}

	var foundPath string
	var pidStr string
	for _, cand := range candidatePidPaths(target) {
		if data, err := os.ReadFile(cand); err == nil {
			foundPath = cand
			pidStr = strings.TrimSpace(string(data))
			break
		}
	}

	if foundPath == "" {
		return 0, normTarget, fmt.Errorf("could not find active lock or PID file for session %q", target)
	}

	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0, normTarget, fmt.Errorf("invalid PID %q in file %s", pidStr, foundPath)
	}

	if err := killPid(pid); err != nil {
		if errors.Is(err, errProcessNotFound) {
			_ = os.Remove(foundPath)
			removeSessionPidFiles(target, pid)
			sID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(foundPath), "rmte-"), ".pid")
			removeSessionMetaIfOwnedByPID(sID, pid)
		}
		return pid, normTarget, err
	}

	_ = os.Remove(foundPath)
	removeSessionPidFiles(target, pid)
	sID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(foundPath), "rmte-"), ".pid")
	removeSessionMeta(sID)
	return pid, sID, nil
}

func cmdStop() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: rmte stop <session_id | pid>")
		os.Exit(1)
	}

	target := strings.TrimSpace(os.Args[1])
	if target == "" {
		fmt.Println("Usage: rmte stop <session_id | pid>")
		os.Exit(1)
	}

	pid, sessionID, err := stopByTarget(target)
	if err != nil {
		if pid > 0 {
			fatalf("Error stopping process %d: %v", pid, err)
		}
		fatalf("Error: %v", err)
	}

	if sessionID == "" {
		fmt.Printf("✅ RMTE background process (PID %d) stopped.\n", pid)
		return
	}
	fmt.Printf("✅ RMTE session %q (PID %d) stopped.\n", target, pid)
}
