package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ephemeralExecSlots caps concurrent tab:"new" executions so one bot
// cannot exhaust tab ids or host resources; the persistent [AI] tab is
// already serialised by aiExecMutex.
var ephemeralExecSlots = make(chan struct{}, 4)

var (
	aiTabMu               sync.Mutex
	aiExecMutex           sync.Mutex
	aiTabID               byte = 0
	aiTabActive           bool
	aiAnsiRegex           = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\].*?(\x07|\x1b\\)|\x1b[()][A-Z0-9]|\r`)
	aiShellPromptPrefix   = regexp.MustCompile(`^(?:(?:sh|ash|dash|bash|zsh)(?:-[0-9.]+)?[$#%>]\s+)+`)
	aiShellPromptOnlyLine = regexp.MustCompile(`^(?:\s*(?:sh|ash|dash|bash|zsh)(?:-[0-9.]+)?[$#%>]\s*)+$`)
)

func stripANSI(in []byte) string {
	return aiAnsiRegex.ReplaceAllString(string(in), "")
}

func cleanAIPromptOutput(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	// Strip leading prompt-only lines and leading shell prompt prefix on first content line
	for len(lines) > 0 && aiShellPromptOnlyLine.MatchString(lines[0]) {
		lines = lines[1:]
	}
	if len(lines) > 0 {
		lines[0] = aiShellPromptPrefix.ReplaceAllString(lines[0], "")
	}
	// Strip trailing empty/prompt-only lines ONLY when trailing prompt noise is present
	trimmedPrompt := false
	for len(lines) > 0 {
		last := lines[len(lines)-1]
		if last == "" && trimmedPrompt {
			lines = lines[:len(lines)-1]
			continue
		}
		if aiShellPromptOnlyLine.MatchString(last) {
			lines = lines[:len(lines)-1]
			trimmedPrompt = true
			continue
		}
		// Check one trailing empty element before a prompt-only line
		if last == "" && len(lines) >= 2 && aiShellPromptOnlyLine.MatchString(lines[len(lines)-2]) {
			lines = lines[:len(lines)-1]
			continue
		}
		break
	}
	return strings.Join(lines, "\n")
}

func ensureAITab(conn *SafeConn) (byte, *TabSession, error) {
	aiTabMu.Lock()
	if aiTabActive {
		tabsMu.RLock()
		tab := tabs[aiTabID]
		tabsMu.RUnlock()
		isAlive := false
		if tab != nil {
			if runtime.GOOS == "windows" {
				isAlive = tab.IsAI && tab.WriteCloser != nil
			} else {
				if tab.Cmd != nil && tab.Cmd.Process != nil && tab.Cmd.ProcessState == nil {
					isAlive = true
				}
			}
		}
		if isAlive {
			id := aiTabID
			aiTabMu.Unlock()
			return id, tab, nil
		}
		// Shell process has exited or is dead, clean up old tab entry
		if tab != nil {
			tab.Close()
			tabsMu.Lock()
			delete(tabs, aiTabID)
			tabsMu.Unlock()
		}
		aiTabActive = false
	}

	newID, ok := allocTabID()
	if !ok {
		aiTabMu.Unlock()
		return 0, nil, fmt.Errorf("no free terminal tab id")
	}

	createTabWithTitle(newID, conn, "[AI]", true)
	if conn != nil {
		_ = conn.WriteJSON(buildTabCreatedMessage(newID, "[AI]", "ai"))
	}

	tabsMu.RLock()
	tab := tabs[newID]
	tabsMu.RUnlock()
	if tab == nil {
		aiTabMu.Unlock()
		return 0, nil, fmt.Errorf("failed to create [AI] tab")
	}

	aiTabID = newID
	aiTabActive = true
	aiTabMu.Unlock()

	// Readiness probe: suppress interactive prompts and wait for __RMTE_READY__ (POSIX only)
	initPOSIXAIShell(tab)

	logEvent(conn, "AI_TAB_INIT", "host", fmt.Sprintf("Initialized [AI] Tab %d", newID))
	return newID, tab, nil
}

func initPOSIXAIShell(tab *TabSession) {
	if runtime.GOOS == "windows" || tab == nil || tab.WriteCloser == nil {
		return
	}
	readyChan := make(chan []byte, 10)
	doneChan := make(chan struct{})

	tab.AIListenerMu.Lock()
	tab.AIListener = readyChan
	tab.AIDoneChan = doneChan
	tab.AIListenerMu.Unlock()

	_, _ = tab.WriteCloser.Write([]byte("export PS1='' PS2='' PROMPT_COMMAND=''; PS1=''; PS2=''; PROMPT=''; RPROMPT=''\nprintf \"__RMTE_READY__\\n\"\n"))
	readyTimeout := time.After(3 * time.Second)
	ready := false
	for !ready {
		select {
		case chunk := <-readyChan:
			if bytes.Contains(chunk, []byte("__RMTE_READY__")) {
				ready = true
			}
		case <-readyTimeout:
			ready = true // proceed without deadlock
		case <-tab.AIProcessDone:
			ready = true
		}
	}

	tab.AIListenerMu.Lock()
	tab.AIListener = nil
	tab.AIDoneChan = nil
	tab.AIListenerMu.Unlock()
	close(doneChan)
}

func executeAICommand(tab *TabSession, command string, timeoutSec int) (string, int, error) {
	if tab == nil || tab.WriteCloser == nil {
		return "", 1, fmt.Errorf("AI tab not available")
	}

	outChan := make(chan []byte, 1000)
	doneChan := make(chan struct{})

	tab.AIListenerMu.Lock()
	tab.AIListener = outChan
	tab.AIDoneChan = doneChan
	tab.AIListenerMu.Unlock()

	defer func() {
		tab.AIListenerMu.Lock()
		tab.AIListener = nil
		tab.AIDoneChan = nil
		tab.AIListenerMu.Unlock()
		close(doneChan)
	}()

	// Generate unique random nonce to avoid sentinel collision
	nonceBytes := make([]byte, 8)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)

	startMarker := []byte(fmt.Sprintf("__RMTE_OUT_START_%s__", nonce))
	endPrefix := []byte(fmt.Sprintf("__RMTE_OUT_END_%s_", nonce))

	// POSIX wrapper:
	// printf "\n__RMTE_OUT_START_%s__\n" "<nonce>"
	// <command>
	// __rmte_ec=$?
	// printf "\n__RMTE_OUT_END_%s_%d__\n" "<nonce>" "$__rmte_ec"
	wrapper := fmt.Sprintf("printf \"\\n__RMTE_OUT_START_%%s__\\n\" \"%s\"\n%s\n__rmte_ec=$?\nprintf \"\\n__RMTE_OUT_END_%%s_%%d__\\n\" \"%s\" \"$__rmte_ec\"\n", nonce, command, nonce)

	if _, err := tab.WriteCloser.Write([]byte(wrapper)); err != nil {
		return "", 1, fmt.Errorf("failed to write to AI tab: %w", err)
	}

	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	timeoutTimer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timeoutTimer.Stop()

	var rawBuf bytes.Buffer
	started := false
	exitCode := 0
	finished := false

	for !finished {
		select {
		case chunk, ok := <-outChan:
			if !ok {
				finished = true
				break
			}
			rawBuf.Write(chunk)
			b := rawBuf.Bytes()

			if !started {
				if idx := bytes.Index(b, startMarker); idx >= 0 {
					started = true
					// Truncate before startMarker + length
					afterStart := b[idx+len(startMarker):]
					// Strip leading newline if present
					if len(afterStart) > 0 && afterStart[0] == '\r' {
						afterStart = afterStart[1:]
					}
					if len(afterStart) > 0 && afterStart[0] == '\n' {
						afterStart = afterStart[1:]
					}
					rawBuf.Reset()
					rawBuf.Write(afterStart)
					b = rawBuf.Bytes()
				}
			}

			if started {
				if endIdx := bytes.Index(b, endPrefix); endIdx >= 0 {
					// Output is everything before endIdx
					outputBytes := b[:endIdx]
					// Extract exit code string
					afterEnd := b[endIdx+len(endPrefix):]
					ecStr := ""
					for i, ch := range afterEnd {
						if ch == '_' || ch == '\r' || ch == '\n' {
							ecStr = string(afterEnd[:i])
							break
						}
					}
					if ecStr != "" {
						_, _ = fmt.Sscanf(ecStr, "%d", &exitCode)
					}
					rawBuf.Reset()
					rawBuf.Write(outputBytes)
					finished = true
				}
			}

		case <-tab.AIProcessDone:
			// Shell exited before printing END (e.g. exit 1 or process killed)
			exitCode = 1
			if tab.Cmd != nil && tab.Cmd.ProcessState != nil {
				exitCode = tab.Cmd.ProcessState.ExitCode()
			}
			finished = true

		case <-timeoutTimer.C:
			// Command timed out: send Ctrl+C (SIGINT) to PTY slave
			_, _ = tab.WriteCloser.Write([]byte{3})

			// Give the shell up to 1.5s grace period to receive SIGINT, interrupt the child,
			// and output the end sentinel without destroying the healthy shell session
			graceTimer := time.NewTimer(1500 * time.Millisecond)
			shellRecovered := false

			for !shellRecovered {
				select {
				case chunk, ok := <-outChan:
					if !ok {
						shellRecovered = true
						break
					}
					rawBuf.Write(chunk)
					b := rawBuf.Bytes()
					if endIdx := bytes.Index(b, endPrefix); endIdx >= 0 {
						// The shell successfully recovered and completed wrapper!
						rawBuf.Reset()
						rawBuf.Write(b[:endIdx])
						shellRecovered = true
					}
				case <-tab.AIProcessDone:
					shellRecovered = true
				case <-graceTimer.C:
					// Shell did not respond to SIGINT within grace period.
					// Try one more SIGINT + newline. If still completely unresponsive, kill tab process.
					_, _ = tab.WriteCloser.Write([]byte{3, '\n'})
					time.Sleep(300 * time.Millisecond)
					select {
					case <-tab.AIProcessDone:
					default:
						// Process is hopelessly hung (ignoring SIGINT); kill process group to protect future commands
						killTabProcessGroup(tab)
						tab.Close()
						aiTabMu.Lock()
						tabsMu.Lock()
						if tabs[aiTabID] == tab {
							delete(tabs, aiTabID)
							aiTabActive = false
						}
						tabsMu.Unlock()
						aiTabMu.Unlock()
					}
					shellRecovered = true
				}
			}
			graceTimer.Stop()

			cleanOutput := cleanAIPromptOutput(stripANSI(rawBuf.Bytes()))
			if len(cleanOutput) > 1024*1024 {
				cleanOutput = cleanOutput[:1024*1024] + "\n[Output truncated by RMTE buffer limit]"
			}
			return cleanOutput + fmt.Sprintf("\n[RMTE Error: Command timed out after %ds (exit 124). For background jobs/servers, set background: true or use 'nohup ... &']", timeoutSec), 124, nil
		}
	}

	cleanOutput := cleanAIPromptOutput(stripANSI(rawBuf.Bytes()))
	if len(cleanOutput) > 1024*1024 {
		cleanOutput = cleanOutput[:1024*1024] + "\n[Output truncated by RMTE buffer limit]"
	}
	return cleanOutput, exitCode, nil
}

func isSafeBareExecArg(arg string) bool {
	if arg == "" {
		return false
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '.', '/', ':', '=', ',', '@', '+', '-':
			continue
		default:
			return false
		}
	}
	return true
}

func formatPOSIXExecArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if isSafeBareExecArg(a) {
			parts[i] = a
		} else {
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

func formatPowerShellExecArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		if isSafeBareExecArg(a) {
			parts[i] = a
		} else {
			quoted := "'" + strings.ReplaceAll(a, "'", "''") + "'"
			if i == 0 {
				quoted = "& " + quoted
			}
			parts[i] = quoted
		}
	}
	return strings.Join(parts, " ")
}

func backgroundCommandPayload(goos string, isPipe bool, command string) []byte {
	eol := "\n"
	if goos == "windows" && !isPipe {
		eol = "\r\n"
	}
	return []byte(strings.TrimRight(command, "\r\n") + eol)
}

func writeBackgroundCommand(tab *TabSession, command string) {
	if tab == nil || tab.WriteCloser == nil {
		return
	}
	if runtime.GOOS == "windows" && !tab.IsPipe {
		// ConPTY spawns cmd.exe asynchronously; wait for initial banner/prompt output
		// before typing the command with CRLF so cmd submits the line reliably.
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			tab.Mutex.Lock()
			hasOutput := len(tab.Buffer) > 0
			tab.Mutex.Unlock()
			if hasOutput {
				time.Sleep(250 * time.Millisecond)
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	} else {
		time.Sleep(50 * time.Millisecond)
	}
	_, _ = tab.WriteCloser.Write(backgroundCommandPayload(runtime.GOOS, tab.IsPipe, command))
}

func handleAIExec(ctrl map[string]interface{}, conn *SafeConn) {
	targetConn, _ := ctrl["target_conn"].(string)
	opts := getHostOptions()
	if !opts.AllowExec {
		log.Printf("[Security] Rejected ai_exec request from %s: host execution is disabled (start with --allow-exec)", targetConn)
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "ai_exec_result",
			"target_conn": targetConn,
			"error":       "Remote command execution is disabled on this host. Start host with --allow-exec to enable.",
			"exit_code":   1,
		})
		return
	}

	command, _ := ctrl["command"].(string)
	if rawArgs, ok := ctrl["args"].([]interface{}); ok && len(rawArgs) > 1 {
		argList := make([]string, 0, len(rawArgs))
		for _, item := range rawArgs {
			if s, ok := item.(string); ok {
				argList = append(argList, s)
			}
		}
		if len(argList) > 1 {
			if runtime.GOOS == "windows" {
				command = formatPowerShellExecArgs(argList)
			} else {
				command = formatPOSIXExecArgs(argList)
			}
		}
	}
	if command == "" {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "ai_exec_result",
			"target_conn": targetConn,
			"error":       "command parameter is required",
			"exit_code":   1,
		})
		return
	}

	background, _ := ctrl["background"].(bool)
	timeoutSec := 60
	if to, ok := ctrl["timeout_seconds"].(float64); ok && to > 0 {
		timeoutSec = int(to)
	}

	logEvent(conn, "SECURITY_AI_EXEC", targetConn, fmt.Sprintf("AI Exec: %s (bg: %v)", command, background))

	if background {
		newID, ok := allocTabID()
		if !ok {
			conn.WriteJSON(map[string]interface{}{
				"type":        "control",
				"action":      "ai_exec_result",
				"target_conn": targetConn,
				"error":       "No free terminal tab id; close a tab first",
				"exit_code":   1,
			})
			return
		}

		tabName := "DevServer"
		if tn, ok := ctrl["tab_name"].(string); ok && tn != "" {
			tabName = tn
		}
		title := fmt.Sprintf("[%s]", tabName)
		createTabWithTitle(newID, conn, title, false)

		tabsMu.RLock()
		bgTab := tabs[newID]
		tabsMu.RUnlock()
		writeBackgroundCommand(bgTab, command)

		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "ai_exec_result",
			"target_conn": targetConn,
			"stdout":      fmt.Sprintf("[RMTE] Started background process in Tab %d (%s):\n%s", newID, title, command),
			"exit_code":   0,
		})
		return
	}

	tabMode, _ := ctrl["tab"].(string)
	if strings.EqualFold(strings.TrimSpace(tabMode), "new") {
		select {
		case ephemeralExecSlots <- struct{}{}:
			defer func() { <-ephemeralExecSlots }()
		default:
			conn.WriteJSON(map[string]interface{}{
				"type":        "control",
				"action":      "ai_exec_result",
				"target_conn": targetConn,
				"error":       "Too many concurrent ephemeral exec tabs; retry shortly",
				"exit_code":   1,
			})
			return
		}
		newID, ok := allocTabID()
		if !ok {
			conn.WriteJSON(map[string]interface{}{
				"type":        "control",
				"action":      "ai_exec_result",
				"target_conn": targetConn,
				"error":       "No free terminal tab id; close a tab first",
				"exit_code":   1,
			})
			return
		}
		tabTitle := "[AI-New]"
		if tn, ok := ctrl["tab_name"].(string); ok && tn != "" {
			tabTitle = fmt.Sprintf("[%s]", tn)
		}
		createTabWithTitle(newID, conn, tabTitle, true)
		tabsMu.RLock()
		ephemeralTab := tabs[newID]
		tabsMu.RUnlock()
		if ephemeralTab == nil {
			conn.WriteJSON(map[string]interface{}{
				"type":        "control",
				"action":      "ai_exec_result",
				"target_conn": targetConn,
				"error":       "Failed to initialize ephemeral execution tab",
				"exit_code":   1,
			})
			return
		}
		defer func() {
			killTabProcessGroup(ephemeralTab)
			ephemeralTab.Close()
			tabsMu.Lock()
			delete(tabs, newID)
			tabsMu.Unlock()
		}()

		initPOSIXAIShell(ephemeralTab)
		runOnAITabAndReply(ephemeralTab, command, timeoutSec, targetConn, conn)
		return
	}

	// Synchronous execution in persistent [AI] tab
	aiExecMutex.Lock()
	defer aiExecMutex.Unlock()

	tabID, tab, err := ensureAITab(conn)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "ai_exec_result",
			"target_conn": targetConn,
			"error":       fmt.Sprintf("Failed to initialize [AI] tab: %v", err),
			"exit_code":   1,
		})
		return
	}
	_ = tabID

	runOnAITabAndReply(tab, command, timeoutSec, targetConn, conn)
}

func runOnAITabAndReply(tab *TabSession, command string, timeoutSec int, targetConn string, conn *SafeConn) {
	var stdout string
	var exitCode int
	var err error
	if runtime.GOOS == "windows" {
		stdout, exitCode, err = executeAICommandWindows(tab, command, timeoutSec)
	} else {
		stdout, exitCode, err = executeAICommand(tab, command, timeoutSec)
	}
	resp := map[string]interface{}{
		"type":        "control",
		"action":      "ai_exec_result",
		"target_conn": targetConn,
		"stdout":      stdout,
		"exit_code":   exitCode,
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	conn.WriteJSON(resp)
}

func handleAIExecReset(targetConn string, conn *SafeConn) {
	var oldTab *TabSession
	var oldTabID byte
	aiTabMu.Lock()
	if aiTabActive {
		tabsMu.Lock()
		oldTab = tabs[aiTabID]
		oldTabID = aiTabID
		delete(tabs, aiTabID)
		tabsMu.Unlock()
		aiTabActive = false
	}
	aiTabMu.Unlock()

	if oldTab != nil {
		killTabProcessGroup(oldTab)
		oldTab.Close()
		logEvent(conn, "AI_TAB_RESET", targetConn, fmt.Sprintf("Reset [AI] Tab %d", oldTabID))
		if conn != nil {
			_ = conn.WriteJSON(map[string]interface{}{
				"type":   "control",
				"action": "tab_deleted",
				"tab_id": oldTabID,
			})
		}
	}

	if conn != nil {
		_ = conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "ai_exec_reset_result",
			"target_conn": targetConn,
			"ok":          true,
		})
	}
}

func handleAIGetInfo(targetConn string, conn *SafeConn) {
	hostname, _ := os.Hostname()
	wd, _ := os.Getwd()
	if hostWorkDir != "" {
		wd = hostWorkDir
	}

	tabsMu.RLock()
	activeList := make([]map[string]interface{}, 0)
	for id, t := range tabs {
		title := t.Title
		if title == "" {
			title = fmt.Sprintf("Terminal %d", id)
		}
		activeList = append(activeList, map[string]interface{}{
			"id":    id,
			"title": title,
			"is_ai": t.IsAI,
		})
	}
	tabsMu.RUnlock()

	opts := getHostOptions()
	info := map[string]interface{}{
		"os":               runtime.GOOS,
		"arch":             runtime.GOARCH,
		"hostname":         hostname,
		"work_dir":         wd,
		"pid":              os.Getpid(),
		"host_instance_id": getHostInstanceID(),
		"preview":          opts.Preview,
		"tabs":             activeList,
		"allow_exec":       opts.AllowExec,
		"version":          appVersion,
	}

	conn.WriteJSON(map[string]interface{}{
		"type":        "control",
		"action":      "ai_get_info_result",
		"target_conn": targetConn,
		"info":        info,
	})
}
