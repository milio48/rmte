package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type TabSession struct {
	Title         string
	IsAI          bool
	AIProcessDone chan struct{}
	aiDoneOnce    sync.Once
	AIListenerMu  sync.Mutex
	AIListener    chan []byte
	AIDoneChan    chan struct{}
	Cmd           *exec.Cmd
	Pid           int
	ReadCloser    io.ReadCloser
	WriteCloser   io.WriteCloser
	IsPipe        bool
	Buffer        []byte
	Mutex         sync.Mutex

	// LineBuffer for Windows Pipe mode to emulate PTY backspace
	LineBuffer []byte
	Resizer    func(cols, rows int) error
	CloseFn    func() error
	closeOnce  sync.Once
	waitOnce   sync.Once
}

func (t *TabSession) waitCmd() {
	if t == nil || t.Cmd == nil {
		return
	}
	t.waitOnce.Do(func() {
		_ = t.Cmd.Wait()
	})
}

func (t *TabSession) notifyAIDone() {
	if t == nil {
		return
	}
	t.aiDoneOnce.Do(func() {
		if t.AIProcessDone != nil {
			close(t.AIProcessDone)
		}
	})
}

func (t *TabSession) Close() {
	if t == nil {
		return
	}
	t.closeOnce.Do(func() {
		if t.CloseFn != nil {
			t.CloseFn()
		} else {
			if t.Cmd != nil && t.Cmd.Process != nil {
				t.Cmd.Process.Kill()
			}
			if t.ReadCloser != nil {
				t.ReadCloser.Close()
			}
			if t.WriteCloser != nil && any(t.WriteCloser) != any(t.ReadCloser) {
				t.WriteCloser.Close()
			}
		}
		t.waitCmd()
		if t.IsAI {
			t.notifyAIDone()
		}
	})
}

type ViewersPresence struct {
	ViewerName string
	TabID      byte
	IsBot      bool
}

// File manager state for Tab 255 data channel
type PendingSave struct {
	Path       string
	TargetConn string
	TransferID uint32
	BaseHash   string
	Force      bool
	CreatedAt  time.Time
}

var pendingSaveTTL = 60 * time.Second

const dataChannelTabID byte = 255
const lobbyTabID byte = 255 // Sentinel Tab ID representing users in Menu / Lobby (unfocused)

var (
	tabs   = make(map[byte]*TabSession)
	tabsMu sync.RWMutex

	nextTabID byte = 1 // S3: incrementing counter (0 is initial tab)

	presenceMap   = make(map[string]ViewersPresence)
	presenceMutex sync.Mutex

	// Dynamic buffer limit (set by --buffer flag; thread-safe via atomic)
	maxBufferSize atomic.Int64
)

func getMaxBufferSize() int {
	return int(maxBufferSize.Load())
}

func setMaxBufferSize(bytes int) {
	maxBufferSize.Store(int64(bytes))
}

var (

	// Host sandbox restriction (--sandbox flag)
	hostSandbox bool

	// Pending file saves keyed by transfer id: when a viewer sends prepare_save,
	// we register what path the next Tab 255 binary frame with that id should write to.
	pendingSaves  = make(map[uint32]*PendingSave)
	pendingSaveMu sync.Mutex

	// Host working directory (sandbox root for file operations)
	hostWorkDir string

	// Event log file and memory history
	eventLogFile   *os.File
	eventLogMu     sync.Mutex
	eventHistory   []map[string]interface{}
	eventHistoryMu sync.RWMutex

	// Chat history (retained in memory on host, capped by HostOptions.MaxChat)
	hostChatHistory   []map[string]interface{}
	hostChatHistoryMu sync.RWMutex

	// Active host connection (WebSocket or HTTPS polling; supports seamless reconnect)
	currentHostConnMu    sync.RWMutex
	currentHostConn      botTransport
	currentHostTransport string
)

func setHostConn(c botTransport) {
	currentHostConnMu.Lock()
	currentHostConn = c
	currentHostConnMu.Unlock()
}

func getHostConn() botTransport {
	currentHostConnMu.RLock()
	defer currentHostConnMu.RUnlock()
	return currentHostConn
}

func setHostTransport(t string) {
	currentHostConnMu.Lock()
	currentHostTransport = t
	currentHostConnMu.Unlock()
}

func getHostTransport() string {
	currentHostConnMu.RLock()
	defer currentHostConnMu.RUnlock()
	return currentHostTransport
}

const DefaultMaxChat = 50

func appendHostChatHistory(ctrl map[string]interface{}) {
	maxChat := getHostOptions().MaxChat
	if maxChat <= 0 {
		return
	}
	hostChatHistoryMu.Lock()
	defer hostChatHistoryMu.Unlock()
	hostChatHistory = append(hostChatHistory, ctrl)
	if len(hostChatHistory) > maxChat {
		hostChatHistory = hostChatHistory[len(hostChatHistory)-maxChat:]
	}
}

func getHostChatHistory() []map[string]interface{} {
	hostChatHistoryMu.RLock()
	defer hostChatHistoryMu.RUnlock()
	chats := make([]map[string]interface{}, len(hostChatHistory))
	copy(chats, hostChatHistory)
	return chats
}

// HostOptions configures a host session (used by `serve` and `share`).
type HostOptions struct {
	DialURL          string // URL actually dialed (may be loopback)
	PublicURL        string // URL shown in printed links
	Pass             string
	PassGenerated    bool
	PassSource       CredentialSource
	Buffer           int
	MaxChat          int // Max chat history retained on host (default 50; 0 disables retention)
	InternalToken    string
	Mode             string        // standalone | hybrid | share
	Dir              string        // initial working directory
	ID               string        // custom session ID (optional)
	Preview          bool          // enable Embedded Web Browser Preview reverse proxy
	PreviewPorts     []int         // fixed preview allowlist (--preview-ports); empty = open on demand
	AllowExec        bool          // allow remote command execution via MCP or CLI exec
	Sandbox          bool          // restrict file manager and MCP file tools to Dir root
	MCPHTTPPlaintext bool          // opt-in plaintext Remote MCP HTTP endpoint on relay (default false)
	MCPHTTPWrite     bool          // allow file write/mkdir/rename/delete via plaintext MCP HTTP (default false)
	MCPHTTPTTL       time.Duration // token TTL for plaintext MCP HTTP (0 = session lifetime)
	Insecure         bool          // skip TLS certificate verification
	Quiet            bool          // run in background (daemon)
	Serve            *ServeConfig  // non-nil when embedded in `serve`
}

var (
	currentHostOptionsMu sync.RWMutex
	currentHostOptions   HostOptions
)

func getHostOptions() HostOptions {
	currentHostOptionsMu.RLock()
	defer currentHostOptionsMu.RUnlock()
	return currentHostOptions
}

func setHostOptions(opts HostOptions) {
	currentHostOptionsMu.Lock()
	currentHostOptions = opts
	currentHostOptionsMu.Unlock()
}

func eventLogCandidateDirsFor(exePath, resolvedExe, cacheDir string) []string {
	var dirs []string
	seen := make(map[string]struct{})
	appendUnique := func(dir string) {
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}

	if exePath != "" {
		if !isNpmInstallPath(exePath) && (resolvedExe == "" || !isNpmInstallPath(resolvedExe)) {
			appendUnique(filepath.Dir(exePath))
		}
	}
	if cacheDir != "" {
		appendUnique(filepath.Join(cacheDir, "rmte", "logs"))
	}
	// Intentionally do not fall back to shared os.TempDir() root with a
	// predictable filename (avoids local symlink pre-creation attacks on
	// multi-user systems). If both portable exe dir and UserCacheDir fail,
	// host continues running without an audit log file.
	return dirs
}

func eventLogCandidateDirs() []string {
	exePath, err := os.Executable()
	if err != nil {
		exePath = ""
	}
	resolvedExe := ""
	if exePath != "" {
		if r, err := filepath.EvalSymlinks(exePath); err == nil {
			resolvedExe = r
		}
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		cacheDir = ""
	}
	return eventLogCandidateDirsFor(exePath, resolvedExe, cacheDir)
}

func openEventLogInDirs(sessionID string, dirs []string) (*os.File, string, error) {
	normID := normalizeSessionID(sessionID)
	if err := validateSessionID(normID); err != nil {
		return nil, "", fmt.Errorf("invalid session ID for event log: %w", err)
	}
	fileName := fmt.Sprintf("rmte-%s.log", normID)
	var lastErr error
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0700); err != nil {
			lastErr = err
			continue
		}
		logPath := filepath.Join(dir, fileName)
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			lastErr = err
			continue
		}
		// Tighten pre-existing log files created with 0644 in earlier versions.
		// Ignore errors on Windows where POSIX permission bits do not apply.
		_ = f.Chmod(0600)
		return f, logPath, nil
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return nil, "", lastErr
}

func initEventLog(sessionID string) {
	f, logPath, err := openEventLogInDirs(sessionID, eventLogCandidateDirs())
	if err != nil {
		log.Printf("[EventLog] Failed to open rmte-%s.log: %v", sessionID, err)
		return
	}
	eventLogMu.Lock()
	if eventLogFile != nil {
		_ = eventLogFile.Close()
	}
	eventLogFile = f
	eventLogMu.Unlock()
	log.Printf("[EventLog] Logging events to %s", logPath)
}

func logEvent(conn botTransport, eventType, user, message string) {
	now := time.Now()
	timeStr := now.Format("2006-01-02 15:04:05")
	timeShort := now.Format("15:04:05")
	entryLine := fmt.Sprintf("[%s] [%s] [%s] %s\n", timeStr, eventType, user, message)

	eventLogMu.Lock()
	if eventLogFile != nil {
		eventLogFile.WriteString(entryLine)
	}
	eventLogMu.Unlock()

	evt := map[string]interface{}{
		"time":    timeShort,
		"date":    timeStr,
		"type":    eventType,
		"user":    user,
		"message": message,
	}

	eventHistoryMu.Lock()
	eventHistory = append(eventHistory, evt)
	if len(eventHistory) > 100 {
		eventHistory = eventHistory[len(eventHistory)-100:]
	}
	eventHistoryMu.Unlock()

	if conn == nil {
		conn = getHostConn()
	}
	if conn != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":   "control",
			"action": "event_log",
			"event":  evt,
		})
	}
}

func runHost(opts HostOptions) {
	if opts.MaxChat < 0 {
		opts.MaxChat = 0
	}
	setHostOptions(opts)
	setMaxBufferSize(opts.Buffer * 1024 * 1024)
	setPreviewPorts(opts.PreviewPorts)

	// Set working directory as sandbox root
	if opts.Dir != "" {
		hostWorkDir = opts.Dir
	} else {
		wd, err := os.Getwd()
		if err != nil {
			log.Fatal("Cannot get working directory:", err)
		}
		hostWorkDir = wd
	}
	hostWorkDir = filepath.ToSlash(hostWorkDir)
	hostSandbox = opts.Sandbox
	if hostSandbox {
		if canonicalRoot, err := filepath.EvalSymlinks(hostWorkDir); err == nil {
			hostWorkDir = filepath.ToSlash(canonicalRoot)
		}
	}

	// The session id is part of the key derivation, so the host picks it.
	// Acquire per-(binary, sessionID) lock before dialing if an explicit ID was specified.
	if opts.ID != "" {
		sessLock := mustAcquireSessionLock(opts.ID)
		defer sessLock.Release()
	}

	sessionID := opts.ID
	if sessionID == "" {
		sessionID = randomSessionID()
	}
	sessionID = normalizeSessionID(sessionID)
	keys, err := deriveSessionKeys(opts.Pass, sessionID)
	if err != nil {
		log.Fatal(err)
	}
	if err := installSessionKeys(keys); err != nil {
		log.Fatal(err)
	}
	hostAuthToken = keys.authToken

	transportMode := pollTransportWS
	if opts.Serve == nil {
		var tmErr error
		transportMode, tmErr = resolveBotTransportMode()
		if tmErr != nil {
			fatalf("%v", tmErr)
		}
	}

	mcpState := initHostMCPPlaintext(opts)
	defer resetHostMCPPlaintext()

	conn, authResp, usedTransport, err := dialAndAuthHost(opts, sessionID, hostAuthToken, getHostInstanceID(), transportMode)
	if err != nil {
		fatalf("%v", err)
	}
	defer func() {
		if c := getHostConn(); c != nil {
			_ = c.Close()
		}
	}()
	setHostTransport(usedTransport)
	if authResp.WebPath == "" {
		authResp.WebPath = "/" // older relays
	}
	if usedTransport == pollTransportHTTPS && opts.Preview {
		fmt.Printf("\n\033[33m⚠️  [Preview] Web Preview is unavailable on HTTPS polling transport; session running without preview.\033[0m\n")
		log.Printf("[Host] Web Preview disabled: connected via HTTPS polling transport")
	}

	if authResp.ClampedBuffer > 0 && authResp.ClampedBuffer < opts.Buffer {
		fmt.Printf("\n\033[33m⚠️  [Buffer] Relay clamped buffer to %d MB (requested: %d MB). Terminal scrollback and file transfers are capped accordingly.\033[0m\n", authResp.ClampedBuffer, opts.Buffer)
		opts.Buffer = authResp.ClampedBuffer
		if opts.Serve != nil {
			opts.Serve.Buffer = authResp.ClampedBuffer
		}
		setHostOptions(opts)
		setMaxBufferSize(opts.Buffer * 1024 * 1024)
	}

	var info BannerInfo
	if opts.Serve != nil {
		info = bannerFromServe(opts.Serve, authResp.SessionID)
	} else {
		info = BannerInfo{
			Mode:          "share",
			RelayURL:      opts.PublicURL,
			WebPath:       authResp.WebPath,
			Pass:          opts.Pass,
			PassGenerated: opts.PassGenerated,
			PassSource:    opts.PassSource,
			SessionID:     authResp.SessionID,
			Buffer:        opts.Buffer,
			NoWeb:         authResp.NoWeb,
			NoCLI:         authResp.NoCLI,
			Preview:       opts.Preview,
			AllowExec:     opts.AllowExec,
			Dir:           opts.Dir,
			Sandbox:       opts.Sandbox,
			Transport:     usedTransport,
		}
	}
	if opts.MCPHTTPPlaintext && mcpState.Enabled {
		setHostMCPPlaintextRelaySupported(authResp.MCPPlaintextEnabled)
		if authResp.MCPPlaintextEnabled {
			info.MCPHTTPPlaintext = true
			info.MCPHTTPWrite = opts.MCPHTTPWrite
			info.MCPHTTPID = mcpState.MCPID
			info.MCPHTTPToken = mcpState.Token
			info.MCPHTTPPath = authResp.MCPPlaintextPath
			info.MCPHTTPTTL = opts.MCPHTTPTTL
		} else {
			fmt.Printf("\n\033[33m⚠️  [MCP Plaintext] Relay did not enable /mcp-plaintext (upgrade relay to a version supporting --mcp-http-plaintext).\033[0m\n")
		}
	}
	printBanner(info)

	// Launch secondary WebSocket proxy connection for preview if enabled (WS transport only)
	var proxyCancel context.CancelFunc
	startPreviewProxy := func(resp hostAuthResp) {
		if opts.Preview && resp.PreviewEnabled && resp.ProxySecret != "" {
			proxyPath := resp.WSProxyPath
			if proxyPath == "" {
				proxyPath = "/ws-rmte-proxy"
			}
			var pctx context.Context
			pctx, proxyCancel = context.WithCancel(context.Background())
			go runHostProxy(pctx, opts, resp.SessionID, resp.ProxySecret, proxyPath)
		}
	}
	stopPreviewProxy := func() {
		if proxyCancel != nil {
			proxyCancel()
			proxyCancel = nil
		}
		resetHostProxySecret()
	}
	defer stopPreviewProxy()
	startPreviewProxy(authResp)

	// From here on every control message to viewers is sealed.
	hostCtl = newCtlChannel(getAESGCM(), authResp.SessionID, true)
	conn.setCtlChannel(hostCtl)
	announceHostEpoch(conn)

	// Initialize Event Log file on Host
	initEventLog(authResp.SessionID)
	logEvent(conn, "HOST_START", "host", fmt.Sprintf("Host session %s active in %s", authResp.SessionID, hostWorkDir))

	// Signal parent if running in background daemon mode
	markDaemonReady(authResp.SessionID)
	meta := SessionMeta{
		SessionID:   authResp.SessionID,
		Password:    opts.Pass,
		ServerRelay: opts.DialURL,
		Dir:         hostWorkDir,
		Buffer:      opts.Buffer,
		Preview:     opts.Preview,
		PID:         os.Getpid(),
		Mode:        opts.Mode,
		IsDaemon:    isDaemonChild(),
	}
	if serverCfg != nil {
		meta.Port = serverCfg.Port
		meta.Public = serverCfg.Public
		meta.PublicURL = serverCfg.PublicURL
		meta.WebPath = serverCfg.WebPath
		meta.WSPath = serverCfg.WSPath
		meta.AdminPath = serverCfg.AdminPath
		meta.AdminPass = serverCfg.AdminPass
	}
	_ = saveSessionMeta(meta)

	writeSessionPidFiles(authResp.SessionID, os.Getpid())
	defer func() {
		removeSessionPidFiles(authResp.SessionID, os.Getpid())
		removeSessionMetaIfOwnedByPID(authResp.SessionID, os.Getpid())
	}()

	setHostConn(conn)

	// Create initial tab (ID 0)
	createTab(0, conn)

	// Message loop with auto-reconnect
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			log.Printf("[Host] Relay connection interrupted: %v", err)
			_ = conn.Close()
			setHostConn(nil)
			if errors.Is(err, errPollSessionTerminated) {
				log.Printf("[Host] Session %s terminated by administrator. Stopping host.", authResp.SessionID)
				break
			}

			// Enter Reconnect Phase (120 seconds grace period)
			newConn, newAuthResp, newTransport, rerr := reconnectToRelay(opts, authResp.SessionID, transportMode, 120*time.Second)
			if rerr != nil {
				log.Printf("[Host] Reconnect timeout (120s) exceeded: %v. Terminating host session.", rerr)
				break
			}

			conn = newConn
			setHostTransport(newTransport)
			if opts.MCPHTTPPlaintext && mcpState.Enabled {
				setHostMCPPlaintextRelaySupported(newAuthResp.MCPPlaintextEnabled)
			}
			if newTransport == pollTransportHTTPS {
				stopPreviewProxy()
			} else if opts.Preview && newAuthResp.PreviewEnabled && newAuthResp.ProxySecret != "" {
				setHostProxySecret(newAuthResp.ProxySecret)
				if proxyCancel == nil {
					startPreviewProxy(newAuthResp)
				}
			}
			setHostConn(conn)

			logEvent(conn, "HOST_RECONNECT", "host", fmt.Sprintf("Host session %s reconnected to relay (transport: %s)", authResp.SessionID, newTransport))
			continue
		}

		if mt == websocket.BinaryMessage {
			// Tab 255 = Data Channel for file uploads/saves (framed with a transfer id)
			if len(data) > 0 && data[0] == dataChannelTabID {
				transferID, plaintext, err := decryptDataChannel(dirToHost, data)
				if err != nil {
					continue
				}
				handleDataChannelWrite(transferID, plaintext, conn)
				continue
			}

			tabID, plaintext, err := decryptBinary(dirToHost, data)
			if err != nil {
				continue
			}

			tabsMu.RLock()
			tab, ok := tabs[tabID]
			tabsMu.RUnlock()

			if ok {
				if tab.IsAI {
					continue
				}
				if tab.IsPipe && runtime.GOOS == "windows" {
					// Emulate PTY line buffering for Windows pipe fallback
					for _, b := range plaintext {
						if b == '\r' || b == '\n' {
							// Echo newline
							payload, _ := encryptBinary(dirToViewer, tabID, []byte("\r\n"))
							conn.WriteMessage(websocket.BinaryMessage, payload)

							// Send to process
							tab.Mutex.Lock()
							tab.LineBuffer = append(tab.LineBuffer, '\n')
							sendData := make([]byte, len(tab.LineBuffer))
							copy(sendData, tab.LineBuffer)
							tab.LineBuffer = nil
							tab.Mutex.Unlock()

							tab.WriteCloser.Write(sendData)
						} else if b == '\x03' {
							// Ctrl+C (ETX): clear line buffer, echo ^C, and terminate child process
							tab.Mutex.Lock()
							tab.LineBuffer = nil
							tab.Mutex.Unlock()

							payload, _ := encryptBinary(dirToViewer, tabID, []byte("^C\r\n"))
							conn.WriteMessage(websocket.BinaryMessage, payload)

							tab.WriteCloser.Write([]byte{3})
							go interruptTabProcess(tab)
						} else if b == '\x7f' || b == '\x08' {
							// Backspace: remove last character and erase visually
							tab.Mutex.Lock()
							hasChars := len(tab.LineBuffer) > 0
							if hasChars {
								tab.LineBuffer = tab.LineBuffer[:len(tab.LineBuffer)-1]
							}
							tab.Mutex.Unlock()

							if hasChars {
								payload, _ := encryptBinary(dirToViewer, tabID, []byte("\b \b"))
								conn.WriteMessage(websocket.BinaryMessage, payload)
							}
						} else {
							// Normal character
							tab.Mutex.Lock()
							tab.LineBuffer = append(tab.LineBuffer, b)
							tab.Mutex.Unlock()

							payload, _ := encryptBinary(dirToViewer, tabID, []byte{b})
							conn.WriteMessage(websocket.BinaryMessage, payload)
						}
					}
				} else {
					tab.WriteCloser.Write(plaintext)
					if runtime.GOOS == "windows" {
						for _, b := range plaintext {
							if b == '\x03' {
								go interruptTabProcess(tab)
								break
							}
						}
					}
				}
			}
		} else if mt == websocket.TextMessage {
			if tryHandleHostMCPPlaintext(conn, data) {
				continue
			}
			if ctrl, ok := hostAcceptControl(conn, data); ok {
				action, _ := ctrl["action"].(string)
				switch action {
				case ctlHelloAction:
					// A viewer asks for the current epoch; any sealed reply carries it.
					targetConn, _ := ctrl["target_conn"].(string)
					conn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      ctlHelloAction,
						"target_conn": targetConn,
					})
				case "preview_open":
					targetConn, _ := ctrl["target_conn"].(string)
					viewerName, _ := ctrl["viewer_name"].(string)
					portF, _ := ctrl["port"].(float64)
					port := int(portF)
					result := map[string]interface{}{
						"type":        "control",
						"action":      "preview_open_result",
						"target_conn": targetConn,
						"port":        port,
						"ok":          true,
					}
					if getHostTransport() == pollTransportHTTPS {
						result["ok"] = false
						result["message"] = "Web Preview is unavailable while the host is connected via HTTPS polling"
						logEvent(conn, "PREVIEW_DENIED", viewerName, fmt.Sprintf("Preview of port %d unavailable on HTTPS polling transport", port))
					} else if err := openPreviewPort(port); err != nil {
						result["ok"] = false
						result["message"] = err.Error()
						logEvent(conn, "PREVIEW_DENIED", viewerName, fmt.Sprintf("Preview of port %d refused: %v", port, err))
					} else {
						logEvent(conn, "PREVIEW_OPEN", viewerName, fmt.Sprintf("Port %d opened for preview", port))
					}
					conn.WriteJSON(result)
				case "get_mcp_http_info":
					targetConn, _ := ctrl["target_conn"].(string)
					conn.WriteJSON(buildHostMCPHTTPInfoPayload(targetConn))
				case "get_tabs":
					tabsMu.RLock()
					activeTabs := make([]int, 0)
					tabTitles := make(map[string]string)
					for id, tab := range tabs {
						activeTabs = append(activeTabs, int(id))
						if tab.Title != "" {
							tabTitles[strconv.Itoa(int(id))] = tab.Title
						} else {
							tabTitles[strconv.Itoa(int(id))] = fmt.Sprintf("Terminal %d", id)
						}
					}
					tabsMu.RUnlock()

					sort.Ints(activeTabs)

					conn.WriteJSON(map[string]interface{}{
						"type":   "control",
						"action": "tabs_list",
						"tabs":   activeTabs,
						"titles": tabTitles,
					})

					presenceMutex.Lock()
					presenceMsg := buildPresenceMessage(presenceMap)
					presenceMutex.Unlock()

					conn.WriteJSON(presenceMsg)
				case "request_new_tab":
					newID, ok := allocTabID()
					if !ok {
						logEvent(conn, "TAB_LIMIT", "system", "No free terminal tab id; close a tab first")
						break
					}
					title, _ := ctrl["title"].(string)
					if title == "" {
						title = fmt.Sprintf("Terminal %d", newID)
					}
					creatorID, _ := ctrl["creator_id"].(string)
					if creatorID == "" {
						creatorID, _ = ctrl["viewer_id"].(string)
					}
					if len(creatorID) > 64 {
						creatorID = creatorID[:64]
					}
					createTabWithTitle(newID, conn, title, false)
					logEvent(conn, "NEW_TAB", "system", fmt.Sprintf("Terminal Tab %d (%s) created", newID, title))
					conn.WriteJSON(buildTabCreatedMessage(newID, title, creatorID))
				case "resize":
					tabIDFloat, _ := ctrl["tab_id"].(float64)
					tabID := byte(tabIDFloat)
					colsFloat, _ := ctrl["cols"].(float64)
					rowsFloat, _ := ctrl["rows"].(float64)
					tabsMu.RLock()
					tab, ok := tabs[tabID]
					tabsMu.RUnlock()
					if ok && tab.Resizer != nil {
						tab.Resizer(int(colsFloat), int(rowsFloat))
					}
				case "req_sync":
					tabIDFloat, _ := ctrl["tab_id"].(float64)
					tabID := byte(tabIDFloat)
					targetConn, _ := ctrl["target_conn"].(string)

					tabsMu.RLock()
					tab, ok := tabs[tabID]
					tabsMu.RUnlock()
					if ok {
						tab.Mutex.Lock()
						history := make([]byte, len(tab.Buffer))
						copy(history, tab.Buffer)
						tab.Mutex.Unlock()

						payload, _ := encryptBinary(dirToViewer, tabID, history)
						encoded := base64.StdEncoding.EncodeToString(payload)
						conn.WriteJSON(map[string]interface{}{
							"type":        "control",
							"action":      "sync_data",
							"target_conn": targetConn,
							"data":        encoded,
						})
					}
				case "delete_tab":
					tabIDFloat, _ := ctrl["tab_id"].(float64)
					tabID := byte(tabIDFloat)

					tabsMu.Lock()
					tab, ok := tabs[tabID]
					if ok {
						tab.Close()
						delete(tabs, tabID)
					}
					tabsMu.Unlock()

					logEvent(conn, "DELETE_TAB", "system", fmt.Sprintf("Terminal Tab %d closed", tabID))

					// Broadcast tab_deleted to all viewers
					conn.WriteJSON(map[string]interface{}{
						"type":   "control",
						"action": "tab_deleted",
						"tab_id": tabID,
					})
				case "set_focus":
					viewerID, _ := ctrl["viewer_id"].(string)
					viewerName, _ := ctrl["viewer_name"].(string)
					tabIDFloat, _ := ctrl["tab_id"].(float64)
					tabID := byte(tabIDFloat)
					isBot, _ := ctrl["is_bot"].(bool)

					presenceMutex.Lock()
					_, _, eventName, eventUser, shouldLog := applyPresenceTransitionWithBot(presenceMap, "set_focus", viewerID, viewerName, tabID, isBot)
					presenceMsg := buildPresenceMessage(presenceMap)
					presenceMutex.Unlock()

					if shouldLog {
						logEvent(conn, eventName, eventUser, fmt.Sprintf("User %s joined", eventUser))
					}

					conn.WriteJSON(presenceMsg)
				case "get_events":
					targetConn, _ := ctrl["target_conn"].(string)
					eventHistoryMu.RLock()
					evts := make([]map[string]interface{}, len(eventHistory))
					copy(evts, eventHistory)
					eventHistoryMu.RUnlock()
					conn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      "events_history",
						"target_conn": targetConn,
						"events":      evts,
					})
				case "get_chat_history":
					targetConn, _ := ctrl["target_conn"].(string)
					chats := getHostChatHistory()
					conn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      "chat_history",
						"target_conn": targetConn,
						"history":     chats,
					})
				case "unfocus":
					viewerID, _ := ctrl["viewer_id"].(string)
					viewerName, _ := ctrl["viewer_name"].(string)
					isBot, _ := ctrl["is_bot"].(bool)

					presenceMutex.Lock()
					_, _, eventName, eventUser, shouldLog := applyPresenceTransitionWithBot(presenceMap, "unfocus", viewerID, viewerName, lobbyTabID, isBot)
					presenceMsg := buildPresenceMessage(presenceMap)
					presenceMutex.Unlock()

					if shouldLog {
						logEvent(conn, eventName, eventUser, fmt.Sprintf("User %s joined", eventUser))
					}

					conn.WriteJSON(presenceMsg)
				case "viewer_disconnected":
					viewerID, _ := ctrl["viewer_id"].(string)

					presenceMutex.Lock()
					_, _, eventName, eventUser, shouldLog := applyPresenceTransitionWithBot(presenceMap, "viewer_disconnected", viewerID, "", 0, false)
					presenceMsg := buildPresenceMessage(presenceMap)
					presenceMutex.Unlock()

					if shouldLog {
						logEvent(conn, eventName, eventUser, fmt.Sprintf("User %s disconnected", eventUser))
					}

					conn.WriteJSON(presenceMsg)
				case "chat":
					appendHostChatHistory(ctrl)
					// The relay can no longer read chat, so the host fans it out.
					bcast := make(map[string]interface{}, len(ctrl))
					for k, v := range ctrl {
						if k != "target_conn" {
							bcast[k] = v
						}
					}
					conn.WriteJSON(bcast)

				// ===== FILE MANAGER ACTIONS =====
				case "req_dir":
					reqPath, _ := ctrl["path"].(string)
					reqID, _ := ctrl["request_id"].(string)
					if len(reqID) > 64 {
						reqID = reqID[:64]
					}
					targetConn, _ := ctrl["target_conn"].(string)
					go handleReqDirWithID(reqPath, reqID, targetConn, conn)

				case "req_read_file":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					go handleReqReadFile(reqPath, targetConn, ctrlTransferID(ctrl), conn)

				case "prepare_save":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					baseHash, _ := ctrl["base_hash"].(string)
					force, _ := ctrl["force"].(bool)
					go handlePrepareSaveWithOptions(reqPath, targetConn, ctrlTransferID(ctrl), baseHash, force, conn)

				case "prepare_upload":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					go handlePrepareSaveWithOptions(reqPath, targetConn, ctrlTransferID(ctrl), "", true, conn) // Same logic as save

				case "create_file":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					go handleCreateFile(reqPath, targetConn, conn)

				case "create_dir":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					go handleCreateDir(reqPath, targetConn, conn)

				case "rename_file":
					oldPath, _ := ctrl["old_path"].(string)
					newPath, _ := ctrl["new_path"].(string)
					overwrite, _ := ctrl["overwrite"].(bool)
					targetConn, _ := ctrl["target_conn"].(string)
					go handleRenameFileWithOptions(oldPath, newPath, overwrite, targetConn, conn)

				case "delete_file":
					reqPath, _ := ctrl["path"].(string)
					targetConn, _ := ctrl["target_conn"].(string)
					go handleDeleteFile(reqPath, targetConn, conn)

				case "ai_exec":
					// Commands can run for a minute; never block the read loop
					// (keystrokes, resizes and file operations of other viewers).
					go handleAIExec(ctrl, conn)

				case "ai_exec_reset":
					targetConn, _ := ctrl["target_conn"].(string)
					go handleAIExecReset(targetConn, conn)

				case "ai_get_info":
					targetConn, _ := ctrl["target_conn"].(string)
					handleAIGetInfo(targetConn, conn)
				}
			}
		}
	}

	// Clean up active host connection, proxy secret, and tabs when host session terminates
	if c := getHostConn(); c != nil {
		_ = c.Close()
		setHostConn(nil)
	}
	resetHostProxySecret()

	tabsMu.Lock()
	for _, t := range tabs {
		t.Close()
	}
	tabsMu.Unlock()
}

func dialAndAuthHostWS(opts HostOptions, sessionID, authToken, hostInstanceID string, handshakeTimeout time.Duration) (*SafeConn, hostAuthResp, error) {
	u, err := url.Parse(opts.DialURL)
	if err != nil {
		return nil, hostAuthResp{}, fmt.Errorf("invalid dial URL: %w", err)
	}

	dialer := *websocket.DefaultDialer
	if handshakeTimeout > 0 {
		dialer.HandshakeTimeout = handshakeTimeout
	}
	rawConn, resp, err := dialer.Dial(u.String(), nil)
	if err != nil {
		if resp != nil {
			return nil, hostAuthResp{}, fmt.Errorf("%w: %v (HTTP %d)", errWSHandshake, err, resp.StatusCode)
		}
		return nil, hostAuthResp{}, fmt.Errorf("%w: %v", errWSHandshake, err)
	}

	conn := &SafeConn{Conn: rawConn}
	auth := map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       sessionID,
		"auth_token":       authToken,
		"protocol_version": protocolVersion,
		"preview":          opts.Preview,
		"buffer":           opts.Buffer,
		"host_instance_id": hostInstanceID,
	}
	if opts.InternalToken != "" {
		auth["internal_token"] = opts.InternalToken
	}
	if st := getHostMCPPlaintextState(); opts.MCPHTTPPlaintext && st.Enabled {
		auth["mcp_plaintext"] = true
		auth["mcp_id"] = st.MCPID
		auth["mcp_token_hash"] = st.TokenHash
	}

	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteJSON(auth); err != nil {
		_ = conn.Close()
		return nil, hostAuthResp{}, fmt.Errorf("%w: failed to send auth: %v", errWSHandshake, err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	var authResp hostAuthResp
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	err = conn.ReadJSON(&authResp)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, hostAuthResp{}, fmt.Errorf("%w: auth read failed: %v", errWSHandshake, err)
	}
	if authResp.Type != "auth_success" {
		_ = conn.Close()
		msg := strings.TrimSpace(authResp.Message)
		if msg == "" {
			msg = "unexpected response from relay"
		}
		return nil, hostAuthResp{}, fmt.Errorf("relay rejected host: %s", msg)
	}
	expectedID := normalizeSessionID(sessionID)
	returnedID := normalizeSessionID(authResp.SessionID)
	if returnedID == "" || returnedID != expectedID {
		_ = conn.Close()
		return nil, hostAuthResp{}, fmt.Errorf("relay returned mismatched session_id (got %q, expected %q)", authResp.SessionID, sessionID)
	}
	authResp.SessionID = expectedID
	return conn, authResp, nil
}

func dialAndAuthHost(opts HostOptions, sessionID, authToken, hostInstanceID, transportMode string) (botTransport, hostAuthResp, string, error) {
	if opts.Serve != nil {
		// Embedded host in serve mode always dials loopback WebSocket with InternalToken.
		transportMode = pollTransportWS
	}

	switch transportMode {
	case "", pollTransportAuto:
		wsConn, authResp, wsErr := dialAndAuthHostWS(opts, sessionID, authToken, hostInstanceID, 5*time.Second)
		if wsErr == nil {
			return wsConn, authResp, pollTransportWS, nil
		}
		if !errors.Is(wsErr, errWSHandshake) {
			return nil, hostAuthResp{}, "", wsErr
		}
		pollConn, pollResp, pollErr := connectHostPollClient(opts, sessionID, authToken, hostInstanceID)
		if pollErr == nil {
			fmt.Fprintln(os.Stderr, "[RMTE] WebSocket handshake failed; using HTTPS polling fallback for host")
			return pollConn, pollResp, pollTransportHTTPS, nil
		}
		if errors.Is(pollErr, errPollUnsupported) {
			return nil, hostAuthResp{}, "", fmt.Errorf("WebSocket handshake failed (%v) and relay does not support HTTPS polling (%v)", wsErr, pollErr)
		}
		return nil, hostAuthResp{}, "", fmt.Errorf("WebSocket handshake failed (%v); HTTPS polling fallback failed: %w", wsErr, pollErr)

	case pollTransportWS:
		wsConn, authResp, wsErr := dialAndAuthHostWS(opts, sessionID, authToken, hostInstanceID, 0)
		if wsErr != nil {
			return nil, hostAuthResp{}, "", wsErr
		}
		return wsConn, authResp, pollTransportWS, nil

	case pollTransportHTTPS:
		pollConn, pollResp, pollErr := connectHostPollClient(opts, sessionID, authToken, hostInstanceID)
		if pollErr != nil {
			return nil, hostAuthResp{}, "", pollErr
		}
		return pollConn, pollResp, pollTransportHTTPS, nil

	default:
		return nil, hostAuthResp{}, "", fmt.Errorf("invalid transport mode %q (use ws, https, or auto)", transportMode)
	}
}

func isTerminalHostReconnectError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "active host") ||
		strings.Contains(lower, "already in use") ||
		strings.Contains(lower, "too many failed attempts") ||
		strings.Contains(lower, "standalone mode") ||
		strings.Contains(lower, "banned") ||
		strings.Contains(lower, "mismatched session_id")
}

func reconnectToRelay(opts HostOptions, sessionID, transportMode string, timeout time.Duration) (botTransport, hostAuthResp, string, error) {
	fmt.Printf("\n⚠️  [Host] Connection to relay lost. Keeping terminal alive, reconnecting (timeout %v)...\n", timeout)
	log.Printf("[Host] Connection to relay lost. Keeping terminal alive, reconnecting (timeout %v)...", timeout)

	deadline := time.Now().Add(timeout)
	attempt := 0

	for time.Now().Before(deadline) {
		attempt++
		if attempt > 1 {
			time.Sleep(2 * time.Second)
		}

		conn, authResp, usedTransport, err := dialAndAuthHost(opts, sessionID, hostAuthToken, getHostInstanceID(), transportMode)
		if err != nil {
			if isTerminalHostReconnectError(err) {
				return nil, hostAuthResp{}, "", fmt.Errorf("relay rejected reconnect: %w", err)
			}
			continue
		}

		if authResp.ClampedBuffer > 0 && authResp.ClampedBuffer < opts.Buffer {
			opts.Buffer = authResp.ClampedBuffer
			if opts.Serve != nil {
				opts.Serve.Buffer = authResp.ClampedBuffer
			}
			setHostOptions(opts)
			setMaxBufferSize(opts.Buffer * 1024 * 1024)
		}

		fmt.Printf("✅ [Host] Reconnected to relay successfully via %s! Session %s resumed.\n\n", usedTransport, sessionID)
		log.Printf("[Host] Reconnected to relay successfully via %s! Session %s resumed.", usedTransport, sessionID)
		conn.setCtlChannel(hostCtl)
		announceHostEpoch(conn)
		return conn, authResp, usedTransport, nil
	}

	return nil, hostAuthResp{}, "", fmt.Errorf("could not reconnect within %v", timeout)
}

// ===== FILE MANAGER HANDLERS =====

// ctrlTransferID extracts the client-chosen transfer id from a control message.
func ctrlTransferID(ctrl map[string]interface{}) uint32 {
	if v, ok := ctrl["transfer_id"].(float64); ok {
		return uint32(v)
	}
	return 0
}

func isSubPath(base, target string) (bool, error) {
	normBase := filepath.Clean(base)
	normTarget := filepath.Clean(target)
	if runtime.GOOS == "windows" {
		normBase = strings.ToLower(normBase)
		normTarget = strings.ToLower(normTarget)
	}

	rel, err := filepath.Rel(normBase, normTarget)
	if err != nil {
		// FAIL-DENY: Different drive on Windows or path calculation error
		return false, err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false, nil
	}
	return true, nil
}

func evalSymlinksForTarget(path string) (string, error) {
	if realPath, err := filepath.EvalSymlinks(path); err == nil {
		return realPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	var trailing []string
	cur := path
	for {
		dir := filepath.Dir(cur)
		base := filepath.Base(cur)
		trailing = append([]string{base}, trailing...)
		if dir == cur {
			break
		}
		if realDir, err := filepath.EvalSymlinks(dir); err == nil {
			resolved := realDir
			for _, comp := range trailing {
				resolved = filepath.Join(resolved, comp)
			}
			return resolved, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		cur = dir
	}
	return filepath.Clean(path), nil
}

// sanitizePath resolves the requested path relative to the host working directory.
func sanitizePath(reqPath string) (string, error) {
	cleaned := filepath.Clean(reqPath)

	var absPath string
	if filepath.IsAbs(cleaned) {
		absPath = cleaned
	} else {
		absPath = filepath.Join(hostWorkDir, cleaned)
	}

	absPath, err := filepath.Abs(absPath)
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}

	if hostSandbox {
		resolvedTarget, err := evalSymlinksForTarget(absPath)
		if err != nil {
			return "", fmt.Errorf("invalid path: %w", err)
		}
		allowed, err := isSubPath(hostWorkDir, resolvedTarget)
		if err != nil || !allowed {
			return "", fmt.Errorf("access denied: path escapes sandbox root (%s)", hostWorkDir)
		}
		return resolvedTarget, nil
	}

	return absPath, nil
}

// isInternalRmteFile returns true for internal runtime artifacts (rmte-*.meta, rmte-*.pid, rmte-*.log, rmte-*.json, rmte-*.tmp, rmte-*.bak)
// It performs case-insensitive matching to protect against case-folding filesystem attacks (e.g. Windows).
func isInternalRmteFile(pathOrName string) bool {
	base := strings.ToLower(filepath.Base(pathOrName))
	if strings.HasPrefix(base, "rmte-") {
		if strings.HasSuffix(base, ".meta") || strings.HasSuffix(base, ".pid") || strings.HasSuffix(base, ".log") ||
			strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".bak") {
			return true
		}
	}
	return false
}

func buildTabCreatedMessage(tabID byte, title, creatorID string) map[string]interface{} {
	msg := map[string]interface{}{
		"type":   "control",
		"action": "tab_created",
		"tab_id": tabID,
		"title":  title,
	}
	if creatorID != "" {
		msg["creator_id"] = creatorID
	}
	return msg
}

func handleReqDir(reqPath, targetConn string, conn botTransport) {
	handleReqDirWithID(reqPath, "", targetConn, conn)
}

func handleReqDirWithID(reqPath, reqID, targetConn string, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		errMsg := map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"message":     err.Error(),
		}
		if reqID != "" {
			errMsg["request_id"] = reqID
		}
		conn.WriteJSON(errMsg)
		return
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		errMsg := map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("cannot read directory: %v", err),
		}
		if reqID != "" {
			errMsg["request_id"] = reqID
		}
		conn.WriteJSON(errMsg)
		return
	}

	type FileEntry struct {
		Name  string `json:"name"`
		IsDir bool   `json:"is_dir"`
		Size  int64  `json:"size"`
	}

	var files []FileEntry
	for _, e := range entries {
		if isInternalRmteFile(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		isDir := e.IsDir()
		size := info.Size()
		if e.Type()&os.ModeSymlink != 0 {
			if targetInfo, statErr := os.Stat(filepath.Join(absPath, e.Name())); statErr == nil {
				isDir = targetInfo.IsDir()
				size = targetInfo.Size()
			}
		}
		if isDir {
			// Directory sizes are platform-dependent (0 on Windows, nonzero on Linux);
			// report 0 so directory listings are deterministic across platforms.
			size = 0
		}
		files = append(files, FileEntry{
			Name:  e.Name(),
			IsDir: isDir,
			Size:  size,
		})
	}

	// Sort: directories first, then files alphabetically
	sort.Slice(files, func(i, j int) bool {
		if files[i].IsDir != files[j].IsDir {
			return files[i].IsDir
		}
		return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
	})

	resp := map[string]interface{}{
		"type":        "control",
		"action":      "dir_data",
		"target_conn": targetConn,
		"path":        filepath.ToSlash(absPath),
		"files":       files,
	}
	if reqID != "" {
		resp["request_id"] = reqID
	}
	conn.WriteJSON(resp)
}

func handleReqReadFile(reqPath, targetConn string, transferID uint32, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     err.Error(),
		})
		return
	}

	if isInternalRmteFile(absPath) {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     "access to internal RMTE runtime files is restricted",
		})
		return
	}

	info, err := os.Stat(absPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     fmt.Sprintf("file not found: %v", err),
		})
		return
	}

	if info.IsDir() {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     "cannot read a directory as file",
		})
		return
	}

	bufLimit := getMaxBufferSize()
	if info.Size() > int64(bufLimit) {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     fmt.Sprintf("file too large: %d bytes (limit: %d bytes)", info.Size(), bufLimit),
		})
		return
	}

	fileData, err := os.ReadFile(absPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     fmt.Sprintf("read error: %v", err),
		})
		return
	}

	fileHash := sha256Hex(fileData)

	// Signal: file read starting
	conn.WriteJSON(map[string]interface{}{
		"type":        "control",
		"action":      "read_file_start",
		"target_conn": targetConn,
		"transfer_id": transferID,
		"path":        filepath.ToSlash(absPath),
		"hash":        fileHash,
	})

	logEvent(conn, "OPEN_FILE", targetConn, fmt.Sprintf("Opened %s (%d bytes)", filepath.ToSlash(absPath), len(fileData)))

	// Send file content as encrypted binary on Tab 255
	payload, err := encryptDataChannel(dirToViewer, transferID, fileData)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     "encryption error",
		})
		return
	}

	conn.WriteMessage(websocket.BinaryMessage, payload)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func checkSaveConflict(absPath, baseHash string, force bool) (string, string) {
	if force || baseHash == "" {
		return "", ""
	}
	diskBytes, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "ENOENT_CONFLICT", "file was deleted on host since it was opened"
		}
		return "IO_ERROR", fmt.Sprintf("cannot inspect target file: %v", err)
	}
	if sha256Hex(diskBytes) != baseHash {
		return "CONFLICT", "file was modified externally on host since it was opened"
	}
	return "", ""
}

func handlePrepareSave(reqPath, targetConn string, transferID uint32, conn botTransport) {
	handlePrepareSaveWithOptions(reqPath, targetConn, transferID, "", false, conn)
}

func handlePrepareSaveWithOptions(reqPath, targetConn string, transferID uint32, baseHash string, force bool, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     err.Error(),
		})
		return
	}

	if isInternalRmteFile(absPath) {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     "modifying internal RMTE runtime files is restricted",
		})
		return
	}

	if conflictCode, conflictMsg := checkSaveConflict(absPath, baseHash, force); conflictCode != "" {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"code":        conflictCode,
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     conflictMsg,
		})
		return
	}

	ttl := pendingSaveTTL
	now := time.Now()
	ps := &PendingSave{
		Path:       absPath,
		TargetConn: targetConn,
		TransferID: transferID,
		BaseHash:   baseHash,
		Force:      force,
		CreatedAt:  now,
	}

	pendingSaveMu.Lock()
	if existing := pendingSaves[transferID]; existing != nil && existing.TargetConn != targetConn && now.Sub(existing.CreatedAt) < ttl {
		pendingSaveMu.Unlock()
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": targetConn,
			"transfer_id": transferID,
			"message":     "transfer_id already in flight; retry",
		})
		return
	}
	pendingSaves[transferID] = ps
	pendingSaveMu.Unlock()

	if ttl > 0 {
		time.AfterFunc(ttl, func() {
			pendingSaveMu.Lock()
			if pendingSaves[transferID] == ps {
				delete(pendingSaves, transferID)
			}
			pendingSaveMu.Unlock()
		})
	}

	conn.WriteJSON(map[string]interface{}{
		"type":        "control",
		"action":      "ready_for_data",
		"target_conn": targetConn,
		"transfer_id": transferID,
		"path":        filepath.ToSlash(absPath),
	})
}

func handleDataChannelWrite(transferID uint32, plaintext []byte, conn botTransport) {
	pendingSaveMu.Lock()
	ps := pendingSaves[transferID]
	delete(pendingSaves, transferID)
	pendingSaveMu.Unlock()

	if ps == nil {
		log.Printf("[FileManager] Received Tab 255 data for unknown transfer %d", transferID)
		return
	}

	bufLimit := getMaxBufferSize()
	if len(plaintext) > bufLimit {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": ps.TargetConn,
			"transfer_id": ps.TransferID,
			"message":     fmt.Sprintf("file too large: %d bytes (limit: %d bytes)", len(plaintext), bufLimit),
		})
		return
	}

	absPath, err := sanitizePath(ps.Path)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": ps.TargetConn,
			"transfer_id": ps.TransferID,
			"message":     err.Error(),
		})
		return
	}

	if conflictCode, conflictMsg := checkSaveConflict(absPath, ps.BaseHash, ps.Force); conflictCode != "" {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"code":        conflictCode,
			"target_conn": ps.TargetConn,
			"transfer_id": ps.TransferID,
			"message":     conflictMsg,
		})
		return
	}

	// Ensure parent directory exists
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": ps.TargetConn,
			"transfer_id": ps.TransferID,
			"message":     fmt.Sprintf("cannot create directory: %v", err),
		})
		return
	}

	if err := os.WriteFile(absPath, plaintext, 0644); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type":        "control",
			"action":      "fm_error",
			"target_conn": ps.TargetConn,
			"transfer_id": ps.TransferID,
			"message":     fmt.Sprintf("write error: %v", err),
		})
		return
	}

	savedHash := sha256Hex(plaintext)
	conn.WriteJSON(map[string]interface{}{
		"type":        "control",
		"action":      "file_saved",
		"target_conn": ps.TargetConn,
		"transfer_id": ps.TransferID,
		"path":        ps.Path,
		"status":      "success",
		"size":        len(plaintext),
		"hash":        savedHash,
	})
	log.Printf("[FileManager] Saved %s (%d bytes)", ps.Path, len(plaintext))
	logEvent(conn, "SAVE_FILE", ps.TargetConn, fmt.Sprintf("Saved %s (%d bytes)", filepath.ToSlash(ps.Path), len(plaintext)))
}

// hostAuthToken is this host's relay auth token, reused on reconnect.
var hostAuthToken string

var (
	hostInstanceIDOnce sync.Once
	hostInstanceIDVal  string
)

// getHostInstanceID returns a stable random identifier for this host process.
func getHostInstanceID() string {
	hostInstanceIDOnce.Do(func() {
		b := make([]byte, 8)
		if _, err := io.ReadFull(rand.Reader, b); err != nil {
			panic("rmte: crypto/rand failed: " + err.Error())
		}
		hostInstanceIDVal = hex.EncodeToString(b)
	})
	return hostInstanceIDVal
}

// randomSessionID returns an 8-hex-character session id.
func randomSessionID() string {
	b := make([]byte, 4)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		panic("rmte: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// ===== TERMINAL TAB MANAGEMENT =====

// reservedTabIDs holds ids handed out by allocTabID whose tab is still being
// created, so concurrent allocations never collide. Guarded by tabsMu.
var reservedTabIDs = map[byte]bool{}

// allocTabID returns a free terminal tab id. It never returns
// dataChannelTabID / lobbyTabID (255) and never an id that is in use, so a
// long-running host can no longer wrap around onto existing tabs.
func allocTabID() (byte, bool) {
	tabsMu.Lock()
	defer tabsMu.Unlock()
	for i := 0; i < 256; i++ {
		id := nextTabID
		nextTabID++
		if id == dataChannelTabID || id == lobbyTabID {
			continue
		}
		if _, used := tabs[id]; used || reservedTabIDs[id] {
			continue
		}
		reservedTabIDs[id] = true
		return id, true
	}
	return 0, false
}

// releaseTabID ends the reservation once the tab exists (or failed to start).
func releaseTabID(id byte) {
	tabsMu.Lock()
	delete(reservedTabIDs, id)
	tabsMu.Unlock()
}

func createTab(id byte, ws botTransport) {
	createTabWithTitle(id, ws, fmt.Sprintf("Terminal %d", id), false)
}

const (
	tabStreamCoalesceWindow     = 16 * time.Millisecond
	tabStreamCoalesceMaxBytes   = 32 * 1024
	tabStreamCoalesceMaxPending = 512 * 1024
)

// byteCoalescer batches rapid consecutive byte chunks into fewer encrypted
// WebSocket frames (up to maxBytes or window duration) while bounding pending
// memory via maxPending backpressure and flushing synchronously on Close.
type byteCoalescer struct {
	window     time.Duration
	maxBytes   int
	maxPending int
	emit       func([]byte)

	pushMu    sync.Mutex
	mu        sync.Mutex
	spaceCond *sync.Cond
	buf       []byte
	pending   int
	closed    bool
	wake      chan struct{}
	done      chan struct{}
}

func newByteCoalescer(window time.Duration, maxBytes int, emit func([]byte)) *byteCoalescer {
	return newByteCoalescerWithMaxPending(window, maxBytes, tabStreamCoalesceMaxPending, emit)
}

func newByteCoalescerWithMaxPending(window time.Duration, maxBytes, maxPending int, emit func([]byte)) *byteCoalescer {
	if window <= 0 {
		window = tabStreamCoalesceWindow
	}
	if maxBytes <= 0 {
		maxBytes = tabStreamCoalesceMaxBytes
	}
	if maxPending <= 0 {
		maxPending = tabStreamCoalesceMaxPending
	}
	if maxPending < maxBytes*2 {
		maxPending = maxBytes * 2
	}
	c := &byteCoalescer{
		window:     window,
		maxBytes:   maxBytes,
		maxPending: maxPending,
		emit:       emit,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	c.spaceCond = sync.NewCond(&c.mu)
	go c.run()
	return c
}

func (c *byteCoalescer) Push(p []byte) {
	c.pushMu.Lock()
	defer c.pushMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(p) > 0 {
		for !c.closed && c.pending >= c.maxPending {
			c.spaceCond.Wait()
		}
		if c.closed {
			return
		}
		n := c.maxPending - c.pending
		if n > len(p) {
			n = len(p)
		}
		c.buf = append(c.buf, p[:n]...)
		c.pending += n
		p = p[n:]
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *byteCoalescer) Close() {
	c.mu.Lock()
	already := c.closed
	c.closed = true
	c.spaceCond.Broadcast()
	c.mu.Unlock()
	if !already {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	<-c.done
}

func (c *byteCoalescer) run() {
	defer close(c.done)
	var timer *time.Timer
	var timerCh <-chan time.Time
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerCh = nil
		}
	}
	flush := func() bool {
		c.mu.Lock()
		chunk := c.buf
		batchSize := len(chunk)
		c.buf = nil
		closed := c.closed
		c.mu.Unlock()
		for len(chunk) > 0 {
			n := len(chunk)
			if n > c.maxBytes {
				n = c.maxBytes
			}
			c.emit(chunk[:n])
			chunk = chunk[n:]
		}
		chunk = nil
		c.mu.Lock()
		c.pending -= batchSize
		c.spaceCond.Broadcast()
		c.mu.Unlock()
		return closed
	}
	for {
		c.mu.Lock()
		bufLen := len(c.buf)
		closed := c.closed
		c.mu.Unlock()

		if closed || bufLen >= c.maxBytes {
			stopTimer()
			if flush() {
				return
			}
			continue
		}
		if bufLen > 0 && timer == nil {
			timer = time.NewTimer(c.window)
			timerCh = timer.C
		}
		select {
		case <-c.wake:
		case <-timerCh:
			stopTimer()
			if flush() {
				return
			}
		}
	}
}

func streamTabOutput(id byte, tab *TabSession, onExit func()) {
	go func() {
		if onExit != nil {
			defer onExit()
		}
		coalescer := newByteCoalescer(tabStreamCoalesceWindow, tabStreamCoalesceMaxBytes, func(chunk []byte) {
			payload, err := encryptBinary(dirToViewer, id, chunk)
			if err != nil {
				return
			}
			if c := getHostConn(); c != nil {
				_ = c.WriteMessage(websocket.BinaryMessage, payload)
			}
		})

		buf := make([]byte, 4096)
		for {
			n, err := tab.ReadCloser.Read(buf)
			if err != nil {
				break
			}
			data := buf[:n]

			tab.Mutex.Lock()
			tab.Buffer = append(tab.Buffer, data...)
			if bufLimit := getMaxBufferSize(); len(tab.Buffer) > bufLimit {
				tab.Buffer = tab.Buffer[len(tab.Buffer)-bufLimit:]
			}
			tab.Mutex.Unlock()

			if tab.IsAI {
				tab.AIListenerMu.Lock()
				listener := tab.AIListener
				doneChan := tab.AIDoneChan
				tab.AIListenerMu.Unlock()

				if listener != nil {
					select {
					case listener <- append([]byte(nil), data...):
					case <-doneChan:
					case <-tab.AIProcessDone:
					}
				}
			}

			coalescer.Push(data)
		}
		coalescer.Close()
		tab.waitCmd()
		if tab.IsAI {
			tab.notifyAIDone()
		}
		tab.Close()
	}()
}

func createTabWithTitle(id byte, ws botTransport, title string, isAI bool) {
	defer releaseTabID(id)
	tab, err := startPlatformTabWithTitle(id, ws, title, isAI)
	if err != nil || tab == nil {
		return
	}

	tab.Title = title
	tab.IsAI = isAI
	if isAI {
		tab.AIProcessDone = make(chan struct{})
	}

	tabsMu.Lock()
	tabs[id] = tab
	tabsMu.Unlock()

	streamTabOutput(id, tab, nil)
}

func runWithPipes(id byte, c *exec.Cmd, ws botTransport) {
	runWithPipesWithTitle(id, c, ws, fmt.Sprintf("Terminal %d", id), false)
}

func runWithPipesWithTitle(id byte, c *exec.Cmd, ws botTransport, title string, isAI bool) {
	stdin, _ := c.StdinPipe()

	// Create a pipe to merge stdout and stderr
	pr, pw := io.Pipe()
	c.Stdout = pw
	c.Stderr = pw

	if err := c.Start(); err != nil {
		log.Printf("Failed to start process with pipes: %v", err)
		return
	}

	tab := &TabSession{
		Title:       title,
		IsAI:        isAI,
		Cmd:         c,
		ReadCloser:  pr,
		WriteCloser: stdin,
		IsPipe:      true,
		CloseFn: func() error {
			pr.Close()
			pw.Close()
			stdin.Close()
			if c.Process != nil {
				c.Process.Kill()
			}
			return nil
		},
	}
	if isAI {
		tab.AIProcessDone = make(chan struct{})
	}

	tabsMu.Lock()
	tabs[id] = tab
	tabsMu.Unlock()

	streamTabOutput(id, tab, func() { _ = pw.Close() })
}

// ===== EXTENDED FILE MANAGER HANDLERS =====

func handleCreateFile(reqPath, targetConn string, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": err.Error(),
		})
		return
	}

	if isInternalRmteFile(absPath) {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "creating internal RMTE runtime files is restricted",
		})
		return
	}

	// Ensure parent directory exists
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("cannot create parent dir: %v", err),
		})
		return
	}

	// Create empty file (fail if exists)
	if _, err := os.Stat(absPath); err == nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "file already exists",
		})
		return
	}

	if err := os.WriteFile(absPath, []byte{}, 0644); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("create error: %v", err),
		})
		return
	}

	log.Printf("[FileManager] Created file %s", absPath)
	logEvent(conn, "NEW_FILE", targetConn, fmt.Sprintf("Created file %s", filepath.ToSlash(absPath)))
	conn.WriteJSON(map[string]interface{}{
		"type": "control", "action": "file_created",
		"target_conn": targetConn, "path": filepath.ToSlash(absPath),
	})
}

func handleCreateDir(reqPath, targetConn string, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": err.Error(),
		})
		return
	}

	if isInternalRmteFile(absPath) {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "creating internal RMTE runtime files is restricted",
		})
		return
	}

	if err := os.MkdirAll(absPath, 0755); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("create dir error: %v", err),
		})
		return
	}

	log.Printf("[FileManager] Created directory %s", absPath)
	logEvent(conn, "NEW_DIR", targetConn, fmt.Sprintf("Created directory %s", filepath.ToSlash(absPath)))
	conn.WriteJSON(map[string]interface{}{
		"type": "control", "action": "dir_created",
		"target_conn": targetConn, "path": filepath.ToSlash(absPath),
	})
}

func handleRenameFile(oldPath, newPath, targetConn string, conn botTransport) {
	handleRenameFileWithOptions(oldPath, newPath, false, targetConn, conn)
}

var errRenameDestExists = errors.New("destination already exists")

// prepareRenamePaths checks source existence, blocks overwriting a distinct
// destination unless overwrite is true (still permitting Windows case-only
// renames), and ensures the parent directory for absNew exists.
func prepareRenamePaths(absOld, absNew string, overwrite bool) error {
	oldInfo, err := os.Stat(absOld)
	if err != nil {
		return fmt.Errorf("source not found: %w", err)
	}
	if newInfo, err := os.Lstat(absNew); err == nil {
		// Allow case-only renames on case-insensitive filesystems (os.SameFile == true),
		// but refuse silently clobbering a distinct existing destination unless overwrite is requested.
		if !os.SameFile(oldInfo, newInfo) && !overwrite {
			return fmt.Errorf("%w: %s", errRenameDestExists, filepath.Base(absNew))
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("cannot check destination: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absNew), 0755); err != nil {
		return fmt.Errorf("cannot create target dir: %w", err)
	}
	return nil
}

func handleRenameFileWithOptions(oldPath, newPath string, overwrite bool, targetConn string, conn botTransport) {
	absOld, err := sanitizePath(oldPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "source: " + err.Error(),
		})
		return
	}

	absNew, err := sanitizePath(newPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "destination: " + err.Error(),
		})
		return
	}

	if isInternalRmteFile(absOld) || isInternalRmteFile(absNew) {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "modifying internal RMTE runtime files is restricted",
		})
		return
	}

	if err := prepareRenamePaths(absOld, absNew, overwrite); err != nil {
		errMsg := map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": err.Error(),
		}
		if errors.Is(err, errRenameDestExists) {
			errMsg["code"] = "EEXIST"
		}
		conn.WriteJSON(errMsg)
		return
	}

	if err := os.Rename(absOld, absNew); err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("rename error: %v", err),
		})
		return
	}

	log.Printf("[FileManager] Renamed %s → %s", absOld, absNew)
	logEvent(conn, "RENAME_FILE", targetConn, fmt.Sprintf("Renamed %s → %s", filepath.ToSlash(absOld), filepath.ToSlash(absNew)))
	conn.WriteJSON(map[string]interface{}{
		"type": "control", "action": "file_renamed",
		"target_conn": targetConn,
		"old_path":    filepath.ToSlash(absOld), "new_path": filepath.ToSlash(absNew),
	})
}

func handleDeleteFile(reqPath, targetConn string, conn botTransport) {
	absPath, err := sanitizePath(reqPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": err.Error(),
		})
		return
	}

	if isInternalRmteFile(absPath) {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "deleting internal RMTE runtime files is restricted",
		})
		return
	}

	info, err := os.Stat(absPath)
	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn, "message": "not found",
		})
		return
	}

	if info.IsDir() {
		err = os.RemoveAll(absPath)
	} else {
		err = os.Remove(absPath)
	}

	if err != nil {
		conn.WriteJSON(map[string]interface{}{
			"type": "control", "action": "fm_error",
			"target_conn": targetConn,
			"message":     fmt.Sprintf("delete error: %v", err),
		})
		return
	}

	log.Printf("[FileManager] Deleted %s", absPath)
	logEvent(conn, "DELETE_FILE", targetConn, fmt.Sprintf("Deleted %s", filepath.ToSlash(absPath)))
	conn.WriteJSON(map[string]interface{}{
		"type": "control", "action": "file_deleted",
		"target_conn": targetConn, "path": filepath.ToSlash(absPath),
	})
}

// buildShareLink converts a WebSocket relay URL to a browser-accessible sharable link.
// e.g. ws://host:8048/ws-rmte + "/web/" → http://host:8048/web/?server=ws://host:8048/ws-rmte&session=abc123#pass=secret
// The password is placed in the URL fragment (#pass=...), which browsers never send
// to the server, so it never shows up in relay/proxy access logs. Empty pass omits it.
func buildShareLink(serverURL, webPath, sessionID, pass string) string {
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return fmt.Sprintf("(could not generate link: %v)", err)
	}

	// Determine HTTP scheme from WS scheme
	var scheme string
	switch parsed.Scheme {
	case "wss":
		scheme = "https"
	default:
		scheme = "http"
	}

	if webPath == "" {
		webPath = "/"
	}
	baseURL := fmt.Sprintf("%s://%s%s", scheme, parsed.Host, webPath)

	// Encode query params
	params := url.Values{}
	params.Set("server", serverURL)
	params.Set("session", sessionID)

	link := baseURL + "?" + params.Encode()
	if pass != "" {
		link += "#" + url.Values{"pass": {pass}}.Encode()
	}
	return link
}

func buildTabsPresence(pMap map[string]ViewersPresence) map[string][]string {
	tabsPresence := make(map[string][]string)
	for _, p := range pMap {
		tabKey := fmt.Sprintf("%d", p.TabID)
		tabsPresence[tabKey] = append(tabsPresence[tabKey], p.ViewerName)
	}
	return tabsPresence
}

type PresenceViewer struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	TabID byte   `json:"tab_id"`
	IsBot bool   `json:"is_bot,omitempty"`
}

func buildPresenceViewers(pMap map[string]ViewersPresence) []PresenceViewer {
	viewers := make([]PresenceViewer, 0, len(pMap))
	for id, p := range pMap {
		viewers = append(viewers, PresenceViewer{
			ID:    id,
			Name:  p.ViewerName,
			TabID: p.TabID,
			IsBot: p.IsBot,
		})
	}
	sort.Slice(viewers, func(i, j int) bool {
		return viewers[i].ID < viewers[j].ID
	})
	return viewers
}

func buildPresenceMessage(pMap map[string]ViewersPresence) map[string]interface{} {
	return map[string]interface{}{
		"type":        "control",
		"action":      "presence",
		"tabs":        buildTabsPresence(pMap),
		"bot_viewers": buildBotViewers(pMap),
		"viewers":     buildPresenceViewers(pMap),
	}
}

func buildBotViewers(pMap map[string]ViewersPresence) []string {
	seen := make(map[string]bool)
	bots := make([]string, 0)
	for _, p := range pMap {
		if p.IsBot && !seen[p.ViewerName] {
			seen[p.ViewerName] = true
			bots = append(bots, p.ViewerName)
		}
	}
	sort.Strings(bots)
	return bots
}

func applyPresenceTransitionWithBot(
	pMap map[string]ViewersPresence,
	action, viewerID, viewerName string,
	tabID byte,
	isBot bool,
) (tabsPresence map[string][]string, botViewers []string, eventName string, eventUser string, shouldLog bool) {
	if viewerID == "" {
		return buildTabsPresence(pMap), buildBotViewers(pMap), "", "", false
	}
	if viewerName == "" {
		viewerName = viewerID
	}

	switch action {
	case "set_focus":
		prev, existed := pMap[viewerID]
		botFlag := isBot
		if existed && !isBot {
			botFlag = prev.IsBot
		}
		pMap[viewerID] = ViewersPresence{
			ViewerName: viewerName,
			TabID:      tabID,
			IsBot:      botFlag,
		}
		if !existed && viewerID != "" {
			eventName = "CONNECT"
			eventUser = viewerName
			shouldLog = true
		}
	case "unfocus":
		if p, ok := pMap[viewerID]; ok {
			p.TabID = lobbyTabID
			if isBot {
				p.IsBot = true
			}
			pMap[viewerID] = p
		} else if viewerID != "" {
			pMap[viewerID] = ViewersPresence{
				ViewerName: viewerName,
				TabID:      lobbyTabID,
				IsBot:      isBot,
			}
			eventName = "CONNECT"
			eventUser = viewerName
			shouldLog = true
		}
	case "viewer_disconnected":
		prev, existed := pMap[viewerID]
		delete(pMap, viewerID)
		if existed {
			eventName = "DISCONNECT"
			eventUser = prev.ViewerName
			shouldLog = true
		}
	}

	return buildTabsPresence(pMap), buildBotViewers(pMap), eventName, eventUser, shouldLog
}

func applyPresenceTransition(
	pMap map[string]ViewersPresence,
	action, viewerID, viewerName string,
	tabID byte,
) (tabsPresence map[string][]string, eventName string, eventUser string, shouldLog bool) {
	tabs, _, eventName, eventUser, shouldLog := applyPresenceTransitionWithBot(pMap, action, viewerID, viewerName, tabID, false)
	return tabs, eventName, eventUser, shouldLog
}
