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
	"strconv"
	"strings"
	"sync"
	"time"
)

const aiExecMaxCaptureBytes = 1024 * 1024

// boundedCapture stores up to limit bytes in memory while tracking whether
// subsequent output overflowed the cap.
type boundedCapture struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (bc *boundedCapture) Write(p []byte) {
	if bc.buf.Len() < bc.limit {
		avail := bc.limit - bc.buf.Len()
		if len(p) <= avail {
			bc.buf.Write(p)
			return
		}
		bc.buf.Write(p[:avail])
	}
	if len(p) > 0 {
		bc.truncated = true
	}
}

func (bc *boundedCapture) FormatOutput(clean string) string {
	if bc.truncated {
		return clean + "\n[Output truncated by RMTE buffer limit]"
	}
	return clean
}

// posixExecCapture keeps possible sentinel bytes out of the output buffer, even
// when a marker straddles the capture limit or the timeout grace period.
type posixExecCapture struct {
	capture                boundedCapture
	startMarker, endPrefix []byte
	pending                []byte
	started, finished      bool
	startNewline           int
	exitCode               int
}

func newPOSIXExecCapture(startMarker, endPrefix []byte) *posixExecCapture {
	return &posixExecCapture{
		capture:     boundedCapture{limit: aiExecMaxCaptureBytes},
		startMarker: startMarker,
		endPrefix:   endPrefix,
	}
}

func (p *posixExecCapture) Write(chunk []byte) {
	// Scan every byte before retaining a suffix. Fixed-size batches also bound
	// scratch memory when a caller supplies a very large chunk.
	for len(chunk) > 0 && !p.finished {
		n := min(len(chunk), 4096)
		p.pending = append(p.pending, chunk[:n]...)
		chunk = chunk[n:]
		p.scan()
	}
}

func (p *posixExecCapture) scan() {
	if !p.started {
		idx := bytes.Index(p.pending, p.startMarker)
		if idx < 0 {
			p.retain(len(p.startMarker) - 1)
			return
		}
		p.pending = p.pending[idx+len(p.startMarker):]
		p.started = true
		p.startNewline = 1
	}
	for p.startNewline != 0 && len(p.pending) > 0 {
		ch := p.pending[0]
		if p.startNewline == 1 && ch == '\r' {
			p.pending = p.pending[1:]
			p.startNewline = 2
			continue
		}
		if ch == '\n' {
			p.pending = p.pending[1:]
		}
		p.startNewline = 0
	}
	for len(p.pending) > 0 {
		idx := bytes.Index(p.pending, p.endPrefix)
		if idx < 0 {
			n := max(0, len(p.pending)-(len(p.endPrefix)-1))
			p.capture.Write(p.pending[:n])
			p.retain(len(p.pending) - n)
			return
		}
		p.capture.Write(p.pending[:idx])
		p.pending = p.pending[idx:]
		after := p.pending[len(p.endPrefix):]
		n := 0
		for n < len(after) && n < 20 && after[n] >= '0' && after[n] <= '9' {
			n++
		}
		if n < 20 && (n == len(after) || (n > 0 && len(after) == n+1 && after[n] == '_')) {
			p.retain(len(p.pending))
			return
		}
		if n > 0 && len(after) >= n+2 && after[n] == '_' && after[n+1] == '_' {
			if code, err := strconv.Atoi(string(after[:n])); err == nil {
				p.exitCode = code
				p.finished = true
				p.pending = nil
				return
			}
		}
		// An invalid suffix is ordinary output; retry in case another marker follows.
		p.capture.Write(p.pending[:1])
		p.pending = p.pending[1:]
	}
}

func (p *posixExecCapture) retain(n int) {
	n = min(n, len(p.pending))
	copy(p.pending, p.pending[len(p.pending)-n:])
	p.pending = p.pending[:n]
}

func (p *posixExecCapture) output() string {
	if p.started && !p.finished {
		p.capture.Write(p.pending)
		p.pending = nil
	}
	return p.capture.FormatOutput(cleanAIPromptOutput(stripANSI(p.capture.buf.Bytes())))
}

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

func ensureAITab(conn botTransport) (byte, *TabSession, error) {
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

	capture := newPOSIXExecCapture(startMarker, endPrefix)
	exitCode := 0
	finished := false

	for !finished {
		select {
		case chunk, ok := <-outChan:
			if !ok {
				finished = true
				break
			}

			capture.Write(chunk)
			finished = capture.finished
			if finished {
				exitCode = capture.exitCode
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
					capture.Write(chunk)
					shellRecovered = capture.finished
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

			cleanOutput := capture.output()
			return cleanOutput + fmt.Sprintf("\n[RMTE Error: Command timed out after %ds (exit 124). For background jobs/servers, set background: true or use 'nohup ... &']", timeoutSec), 124, nil
		}
	}

	cleanOutput := capture.output()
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

func sendAIExecResult(conn botTransport, targetConn, requestID string, resp map[string]interface{}) {
	resp["type"] = "control"
	resp["action"] = "ai_exec_result"
	resp["target_conn"] = targetConn
	if requestID != "" {
		resp["request_id"] = requestID
	}
	conn.WriteJSON(resp)
}

func handleAIExec(ctrl map[string]interface{}, conn botTransport) {
	targetConn, _ := ctrl["target_conn"].(string)
	requestID, _ := ctrl["request_id"].(string)
	opts := getHostOptions()
	if !opts.AllowExec {
		log.Printf("[Security] Rejected ai_exec request from %s: host execution is disabled (start with --allow-exec)", targetConn)
		sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
			"error":     "Remote command execution is disabled on this host. Start host with --allow-exec to enable.",
			"exit_code": 1,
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
		sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
			"error":     "command parameter is required",
			"exit_code": 1,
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
			sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
				"error":     "No free terminal tab id; close a tab first",
				"exit_code": 1,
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

		sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
			"stdout":    fmt.Sprintf("[RMTE] Started background process in Tab %d (%s):\n%s", newID, title, command),
			"exit_code": 0,
		})
		return
	}

	tabMode, _ := ctrl["tab"].(string)
	if strings.EqualFold(strings.TrimSpace(tabMode), "new") {
		select {
		case ephemeralExecSlots <- struct{}{}:
			defer func() { <-ephemeralExecSlots }()
		default:
			sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
				"error":     "Too many concurrent ephemeral exec tabs; retry shortly",
				"exit_code": 1,
			})
			return
		}
		newID, ok := allocTabID()
		if !ok {
			sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
				"error":     "No free terminal tab id; close a tab first",
				"exit_code": 1,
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
			sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
				"error":     "Failed to initialize ephemeral execution tab",
				"exit_code": 1,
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
		runOnAITabAndReply(ephemeralTab, command, timeoutSec, targetConn, requestID, conn)
		return
	}

	// Synchronous execution in persistent [AI] tab
	aiExecMutex.Lock()
	defer aiExecMutex.Unlock()

	tabID, tab, err := ensureAITab(conn)
	if err != nil {
		sendAIExecResult(conn, targetConn, requestID, map[string]interface{}{
			"error":     fmt.Sprintf("Failed to initialize [AI] tab: %v", err),
			"exit_code": 1,
		})
		return
	}
	_ = tabID

	runOnAITabAndReply(tab, command, timeoutSec, targetConn, requestID, conn)
}

func runOnAITabAndReply(tab *TabSession, command string, timeoutSec int, targetConn, requestID string, conn botTransport) {
	var stdout string
	var exitCode int
	var err error
	if runtime.GOOS == "windows" {
		stdout, exitCode, err = executeAICommandWindows(tab, command, timeoutSec)
	} else {
		stdout, exitCode, err = executeAICommand(tab, command, timeoutSec)
	}
	resp := map[string]interface{}{
		"stdout":    stdout,
		"exit_code": exitCode,
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	sendAIExecResult(conn, targetConn, requestID, resp)
}

func handleAIExecReset(targetConn string, conn botTransport) {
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

func handleAIGetInfo(targetConn string, conn botTransport) {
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
