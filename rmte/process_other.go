//go:build !windows

package main

import "syscall"

// interruptTabProcess is a no-op on Unix/Linux/macOS because pty.Start
// creates a real PTY where writing \x03 to the master delivers SIGINT to the
// foreground process group.
func interruptTabProcess(tab *TabSession) {
}

// killTabProcessGroup terminates the tab's entire process group (-pgid) on Unix.
func killTabProcessGroup(tab *TabSession) {
	if tab == nil || tab.Cmd == nil || tab.Cmd.Process == nil {
		return
	}
	pid := tab.Cmd.Process.Pid
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	_ = tab.Cmd.Process.Kill()
}

