package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/xtaci/smux/v2"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: checkWSOrigin,
}

// sameLoopbackHost treats localhost, 127.0.0.1 and [::1] on the same port as
// one origin, so local setups work whichever alias the browser used.
func sameLoopbackHost(a, b string) bool {
	ha, pa, errA := net.SplitHostPort(a)
	hb, pb, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil || pa != pb {
		return false
	}
	isLoop := func(h string) bool {
		if strings.EqualFold(h, "localhost") {
			return true
		}
		ip := net.ParseIP(h)
		return ip != nil && ip.IsLoopback()
	}
	return isLoop(ha) && isLoop(hb)
}

// checkWSOrigin blocks cross-site WebSocket connections from browsers: a
// browser always sends Origin, which must be this relay's own host or one
// listed in --ws-origins. Non-browser clients (rmte CLI, MCP, host) send no
// Origin and are authenticated by token instead.
func checkWSOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) || sameLoopbackHost(u.Host, r.Host) {
		return true
	}
	if serverCfg != nil {
		for _, allowed := range strings.Split(serverCfg.WSOrigins, ",") {
			allowed = strings.TrimRight(strings.TrimSpace(allowed), "/")
			if allowed != "" && strings.EqualFold(allowed, u.Scheme+"://"+u.Host) {
				return true
			}
		}
	}
	return false
}

// relayConn is the relay-side abstraction over a connected peer transport
// (*SafeConn for WebSocket, *pollConn for HTTPS long-polling).
type relayConn interface {
	WriteMessage(messageType int, data []byte) error
	WriteJSON(v interface{}) error
	Close() error
}

type Session struct {
	ID        string
	Host      relayConn
	Viewers   map[string]map[string]relayConn // viewerID -> connID -> Conn
	AuthToken string                          // S4: password-derived token for access control
	Mutex     sync.RWMutex

	// Preview Proxy fields
	PreviewEnabled bool
	PreviewGen     uint64
	ProxySecret    string
	SmuxSession    *smux.Session
	SmuxMu         sync.RWMutex

	// Opt-in Plaintext Remote MCP HTTP fields (off by default)
	MCPPlaintextEnabled bool
	MCPID               string
	MCPTokenHash        string
	MCPPending          map[string]chan mcpPlaintextReply

	// Reconnect grace period fields
	ReconnectTimer *time.Timer

	// Metrics & Admin monitoring
	HostIP         string
	HostInstanceID string
	CreatedAt      time.Time
	BytesRx        uint64
	BytesTx        uint64
	FileBytes      uint64
}

const maxViewersPerSession = 50

const (
	// relayDefaultMaxBufferMB caps host buffers (and so frame sizes) when
	// --max-buffer is 0, instead of accepting frames of unbounded size.
	relayDefaultMaxBufferMB = 256
	relayPreAuthReadLimit   = 64 * 1024
	relayWriteQueueDepth    = 1024
	relayWriteTimeout       = 15 * time.Second
)

var relayPreAuthTimeout = 15 * time.Second

// relayMaxBufferMB is the largest host buffer this relay accepts, in MB.
func relayMaxBufferMB() int {
	if serverCfg != nil && serverCfg.MaxBuffer > 0 {
		return serverCfg.MaxBuffer
	}
	return relayDefaultMaxBufferMB
}

// relayFrameReadLimit bounds a single websocket frame. A full terminal buffer
// can be base64-encoded twice (sync_data inside a sealed control envelope),
// so allow twice the buffer plus headroom.
func relayFrameReadLimit() int64 {
	return int64(2*relayMaxBufferMB()+1) * 1024 * 1024
}

const defaultHostReconnectGracePeriod = 120 * time.Second

var (
	hostReconnectGraceNS atomic.Int64
	sessions             = make(map[string]*Session)
	sessionMu            sync.RWMutex

	// serverCfg is the active relay configuration (set by runServer)
	serverCfg *ServeConfig

	// nextConnSeq guarantees unique connection IDs even when wall-clock granularity
	// returns identical UnixNano values on rapid consecutive connections (e.g. Windows).
	nextConnSeq atomic.Uint64
)

func getHostReconnectGracePeriod() time.Duration {
	if ns := hostReconnectGraceNS.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return defaultHostReconnectGracePeriod
}

func setHostReconnectGracePeriod(d time.Duration) {
	hostReconnectGraceNS.Store(int64(d))
}

// nextConnID returns a process-unique relay connection ID.
func nextConnID() string {
	return fmt.Sprintf("c-%d-%d", time.Now().UnixNano(), nextConnSeq.Add(1))
}

func runServer(cfg *ServeConfig) {
	serverCfg = cfg

	proxies, err := parseTrustedProxies(cfg.TrustedProxy)
	if err != nil {
		log.Fatalf("--trusted-proxies: %v", err)
	}
	setTrustedProxies(proxies)

	// Initialize persistent admin storage (loads banned IPs and history)
	initAdminStorage(cfg.ID)

	mux := http.NewServeMux()
	mux.HandleFunc(cfg.WSPath, handleWS)
	mux.HandleFunc(cfg.WSPath+"-proxy", handleWSProxy)
	mux.HandleFunc(relayPollPrefixForWS(cfg.WSPath), handlePollHTTP)
	mux.HandleFunc("/p/", handlePreviewHTTP)
	mux.HandleFunc(mcpPlaintextStaticPath, handleMCPPlaintextHTTP)
	mux.HandleFunc(mcpPlaintextPathPrefix, handleMCPPlaintextHTTP)
	if !cfg.NoWeb {
		setupWebHandler(mux, cfg.WebPath, cfg.WSPath)
	}
	if cfg.AdminPass != "" {
		setupAdminHandler(mux, cfg.AdminPath, cfg.AdminPass)
	}
	startPollSweeper()

	bindHost := "127.0.0.1"
	if cfg.Public {
		bindHost = "0.0.0.0"
	}
	addr := fmt.Sprintf("%s:%d", bindHost, cfg.Port)
	fmt.Printf("Relay Server started on %s\n", addr)
	if cfg.AdminPass != "" {
		fmt.Printf("Relay Admin Dashboard enabled at %s\n", cfg.AdminPath)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Capture termination signals (SIGINT, SIGTERM) for graceful shutdown & disk flush
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		// Save current state snapshot before exiting
		saveAdminState()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
		os.Exit(0)
	}()

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}

func handleWS(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	if isIPBanned(clientIP) {
		http.Error(w, "Forbidden: IP address is banned on this relay", http.StatusForbidden)
		return
	}

	rawConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn := &SafeConn{Conn: rawConn}
	defer conn.Close()

	// Handshake messages are small and must arrive promptly; the write queue
	// and full frame limit are only allocated after authentication succeeds.
	conn.SetReadLimit(relayPreAuthReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(relayPreAuthTimeout))

	var role string
	var sessionID string
	var viewerID string
	var connID = nextConnID()

	// Wait for auth message
	_, msg, err := conn.ReadMessage()
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(relayWriteTimeout))

	var auth struct {
		Type            string `json:"type"`
		Role            string `json:"role"`
		SessionID       string `json:"session_id"`
		ViewerID        string `json:"viewer_id"`
		AuthToken       string `json:"auth_token"`
		ProtocolVersion string `json:"protocol_version"`
		InternalToken   string `json:"internal_token"`
		Client          string `json:"client"` // "web" | "cli" (self-declared)
		Preview         bool   `json:"preview"`
		Buffer          int    `json:"buffer"`
		HostInstanceID  string `json:"host_instance_id"`
		MCPPlaintext    bool   `json:"mcp_plaintext"`
		MCPID           string `json:"mcp_id"`
		MCPTokenHash    string `json:"mcp_token_hash"`
	}

	if err := json.Unmarshal(msg, &auth); err != nil || auth.Type != "auth" {
		return
	}

	role = auth.Role
	sessionID = auth.SessionID
	viewerID = auth.ViewerID
	conn.SetReadLimit(relayFrameReadLimit())

	if role == "host" {
		_, resolvedID, resp, _, errMsg := registerOrResumeHost(conn, clientIP, r.RemoteAddr, hostAuthRequest{
			SessionID:       auth.SessionID,
			AuthToken:       auth.AuthToken,
			ProtocolVersion: auth.ProtocolVersion,
			InternalToken:   auth.InternalToken,
			Preview:         auth.Preview,
			Buffer:          auth.Buffer,
			HostInstanceID:  auth.HostInstanceID,
			IsPoll:          false,
			MCPPlaintext:    auth.MCPPlaintext,
			MCPID:           auth.MCPID,
			MCPTokenHash:    auth.MCPTokenHash,
		}, func(_ *Session, _ string) {
			// Start write queue before sharing conn in Session.Host.
			conn.startWriteQueue(relayWriteQueueDepth, relayWriteTimeout)
		})
		if errMsg != "" {
			conn.WriteJSON(map[string]string{"type": "error", "message": errMsg})
			return
		}
		sessionID = resolvedID
		conn.WriteJSON(resp)

		fmt.Printf("Host connected. Session: %s (Protocol: %s)\n", sessionID, auth.ProtocolVersion)

		defer detachHostToGrace(sessionID, conn)
	} else {
		// Soft restriction: clients self-declare their type, so this can be spoofed
		if serverCfg != nil && serverCfg.NoCLI && auth.Client == "cli" {
			conn.WriteJSON(map[string]string{"type": "error", "message": "CLI clients are disabled on this relay"})
			return
		}

		normSessionID := normalizeSessionAuthID(sessionID)
		if ok, wait := sessionAuthAllowed(clientIP, normSessionID, time.Now()); !ok {
			conn.WriteJSON(map[string]string{"type": "error", "message": errMsgTooManyAuthAttempts})
			fmt.Printf("Viewer %s throttled from %s for session %q (retry in %v)\n", viewerID, clientIP, normSessionID, wait.Round(time.Second))
			return
		}

		sessionMu.RLock()
		s, ok := sessions[sessionID]
		sessionMu.RUnlock()

		if !ok {
			if validateSessionID(normSessionID) == nil {
				sessionAuthFailed(clientIP, normSessionID, time.Now())
			}
			conn.WriteJSON(map[string]string{"type": "error", "message": errMsgInvalidSessionOrPass})
			fmt.Printf("Viewer %s rejected from %s: session %q not found\n", viewerID, clientIP, sessionID)
			return
		}

		// S4: Validate auth token
		if s.AuthToken != "" && subtle.ConstantTimeCompare([]byte(auth.AuthToken), []byte(s.AuthToken)) != 1 {
			sessionAuthFailed(clientIP, normSessionID, time.Now())
			conn.WriteJSON(map[string]string{"type": "error", "message": errMsgInvalidSessionOrPass})
			fmt.Printf("Viewer %s rejected from %s: invalid auth token for session %s\n", viewerID, clientIP, sessionID)
			return
		}

		// P7: Atomically check viewer limit and register connection under s.Mutex.Lock()
		// so concurrent viewers cannot bypass MaxViewers.
		maxViewers := maxViewersPerSession
		if serverCfg != nil {
			maxViewers = serverCfg.MaxViewers
		}
		s.Mutex.Lock()
		if maxViewers > 0 {
			totalConns := 0
			for _, conns := range s.Viewers {
				totalConns += len(conns)
			}
			if totalConns >= maxViewers {
				s.Mutex.Unlock()
				conn.WriteJSON(map[string]string{"type": "error", "message": "session full"})
				return
			}
		}
		// Start write queue and enqueue auth_success BEFORE exposing conn in s.Viewers,
		// so concurrent host broadcasts cannot arrive ahead of auth_success.
		conn.startWriteQueue(relayWriteQueueDepth, relayWriteTimeout)
		hostConnectedNow := s.Host != nil
		_ = conn.WriteJSON(map[string]interface{}{
			"type":           "auth_success",
			"viewer_id":      viewerID,
			"conn_id":        connID,
			"host_connected": hostConnectedNow,
		})
		if s.Viewers[viewerID] == nil {
			s.Viewers[viewerID] = make(map[string]relayConn)
		}
		s.Viewers[viewerID][connID] = conn
		s.Mutex.Unlock()
		sessionAuthSucceeded(clientIP, normSessionID)
		fmt.Printf("Viewer %s connected to session %s (Conn: %s, Protocol: %s)\n", viewerID, sessionID, connID, auth.ProtocolVersion)

		defer func() {
			s.Mutex.Lock()
			delete(s.Viewers[viewerID], connID)
			hasOtherConn := false
			if len(s.Viewers[viewerID]) == 0 {
				delete(s.Viewers, viewerID)
			} else {
				hasOtherConn = true
			}
			s.Mutex.Unlock()
			fmt.Printf("Viewer %s disconnected from session %s\n", viewerID, sessionID)

			if !hasOtherConn {
				s.Mutex.RLock()
				hostConn := s.Host
				s.Mutex.RUnlock()
				if hostConn != nil {
					hostConn.WriteJSON(map[string]interface{}{
						"type":      "control",
						"action":    "viewer_disconnected",
						"viewer_id": viewerID,
					})
				}
			}
		}()
	}

	// Heartbeat goroutine
	hbDone := make(chan struct{})
	defer close(hbDone)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-hbDone:
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, []byte{}, time.Now().Add(10*time.Second)); err != nil {
					return
				}
			}
		}
	}()

	conn.SetReadDeadline(time.Now().Add(35 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(35 * time.Second))
		return nil
	})

	// Message loop
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			break
		}

		sessionMu.RLock()
		s, ok := sessions[sessionID]
		sessionMu.RUnlock()

		if !ok {
			break
		}

		if role == "host" {
			_ = routeHostFrameIfActive(s, conn, mt, data)
			continue
		}

		msgLen := uint64(len(data))
		atomic.AddUint64(&s.BytesRx, msgLen)

		if mt == websocket.BinaryMessage {
			if len(data) > 0 && data[0] == 255 {
				atomic.AddUint64(&s.FileBytes, msgLen)
			}
			// Send to host
			s.Mutex.RLock()
			hostConn := s.Host
			s.Mutex.RUnlock()
			if hostConn != nil {
				hostConn.WriteMessage(websocket.BinaryMessage, data)
				atomic.AddUint64(&s.BytesTx, msgLen)
			}
		} else if mt == websocket.TextMessage {
			// Handle control messages
			var ctrl map[string]interface{}
			if err := json.Unmarshal(data, &ctrl); err == nil {
				action, _ := ctrl["action"].(string)
				if msgType, _ := ctrl["type"].(string); msgType == ctlEnvelopeType {
					// Sealed viewer->host message: stamp the sender's connID so the
					// host can address its reply. The relay cannot read the payload.
					ctrl["target_conn"] = connID
					s.Mutex.RLock()
					hostConn := s.Host
					s.Mutex.RUnlock()
					if hostConn != nil {
						newData, _ := json.Marshal(ctrl)
						hostConn.WriteMessage(websocket.TextMessage, newData)
					}
				} else if action == "ping" {
					conn.WriteJSON(map[string]interface{}{
						"type":   "control",
						"action": "pong",
						"t":      ctrl["t"],
					})
				}
				// Anything else is dropped: viewer->host control must be sealed.
			}
		}
	}
}

// validateSessionID verifies that a session ID contains only lowercase
// alphanumeric characters (a-z, 0-9) and does not exceed 10 characters.
func validateSessionID(id string) error {
	if len(id) == 0 {
		return fmt.Errorf("session ID cannot be empty")
	}
	if len(id) > 10 {
		return fmt.Errorf("session ID %q exceeds maximum length of 10 characters", id)
	}
	for _, ch := range id {
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')) {
			return fmt.Errorf("session ID %q must only contain lowercase alphanumeric characters (a-z, 0-9)", id)
		}
	}
	return nil
}

type hostAuthRequest struct {
	SessionID       string
	AuthToken       string
	ProtocolVersion string
	InternalToken   string
	Preview         bool
	Buffer          int
	HostInstanceID  string
	IsPoll          bool
	MCPPlaintext    bool
	MCPID           string
	MCPTokenHash    string
}

// registerOrResumeHost validates and registers (or resumes) a host connection
// on the relay. Used by both WebSocket (handleWS) and HTTPS polling (handlePollAuth)
// so standalone, capacity, duplicate-host, and grace-resume rules stay unified.
func registerOrResumeHost(
	conn relayConn,
	clientIP, remoteAddr string,
	req hostAuthRequest,
	onAccept func(s *Session, sessionID string),
) (*Session, string, map[string]interface{}, int, string) {
	isEmbeddedLocalHost := !req.IsPoll && serverCfg != nil && serverCfg.InternalToken != "" &&
		subtle.ConstantTimeCompare([]byte(req.InternalToken), []byte(serverCfg.InternalToken)) == 1

	// Standalone mode: only the embedded local WebSocket host (holding InternalToken) may register.
	// Polling never accepts internal_token.
	if serverCfg != nil && serverCfg.Mode == modeStandalone && !isEmbeddedLocalHost {
		fmt.Printf("External host rejected (standalone mode) from %s\n", remoteAddr)
		return nil, "", nil, http.StatusForbidden, "relay disabled: server is running in standalone mode"
	}

	previewReq := req.Preview
	if req.IsPoll {
		// Phase 1: Web Preview over HTTPS polling is disabled.
		previewReq = false
	}
	mcpReq := req.MCPPlaintext && len(req.MCPID) >= 8 && len(req.MCPID) <= 64 && len(req.MCPTokenHash) == 64
	var prevMCPID string

	var sessionID string
	sessionMu.Lock()
	if req.SessionID != "" {
		reqID := strings.ToLower(strings.TrimSpace(req.SessionID))
		if err := validateSessionID(reqID); err != nil {
			sessionMu.Unlock()
			fmt.Printf("Host rejected from %s: invalid session_id %q: %v\n", remoteAddr, req.SessionID, err)
			return nil, "", nil, http.StatusBadRequest, "invalid session_id: " + err.Error()
		}
		if !isEmbeddedLocalHost {
			if ok, wait := sessionAuthAllowed(clientIP, reqID, time.Now()); !ok {
				sessionMu.Unlock()
				fmt.Printf("Host throttled from %s for session %q (retry in %v)\n", clientIP, reqID, wait.Round(time.Second))
				return nil, "", nil, http.StatusTooManyRequests, errMsgTooManyAuthAttempts
			}
		}
		if existingSess, exists := sessions[reqID]; exists {
			// Every password holder is trusted, so the password-derived
			// token also lets a (restarted) host resume its session.
			if existingSess.AuthToken != "" && subtle.ConstantTimeCompare([]byte(existingSess.AuthToken), []byte(req.AuthToken)) == 1 {
				existingSess.Mutex.Lock()
				if existingSess.Host != nil && (req.HostInstanceID != "" || existingSess.HostInstanceID != "") && req.HostInstanceID != existingSess.HostInstanceID {
					existingSess.Mutex.Unlock()
					sessionMu.Unlock()
					fmt.Printf("Host rejected from %s: session ID %q already has an active host\n", remoteAddr, reqID)
					return nil, "", nil, http.StatusForbidden, fmt.Sprintf("session ID %q already has an active host", reqID)
				}
				fmt.Printf("Host reconnecting for active session %s from %s. Replacing stale connection.\n", reqID, remoteAddr)
				if existingSess.ReconnectTimer != nil {
					existingSess.ReconnectTimer.Stop()
					existingSess.ReconnectTimer = nil
				}
				if existingSess.Host != nil {
					_ = existingSess.Host.Close()
				}
				if req.IsPoll {
					// If the session previously had Web Preview active over WS, tear it down cleanly.
					existingSess.PreviewEnabled = false
					existingSess.PreviewGen++
					existingSess.SmuxMu.Lock()
					if existingSess.SmuxSession != nil {
						_ = existingSess.SmuxSession.Close()
						existingSess.SmuxSession = nil
					}
					existingSess.SmuxMu.Unlock()
				}
				if onAccept != nil {
					onAccept(existingSess, reqID)
				}
				if mcpReq && isMCPPlaintextIDTakenByOther(req.MCPID, existingSess) {
					existingSess.Mutex.Unlock()
					sessionMu.Unlock()
					fmt.Printf("Host rejected from %s: mcp_id %q is already in use\n", remoteAddr, req.MCPID)
					return nil, "", nil, http.StatusConflict, "mcp_id is already in use by another session"
				}
				existingSess.Host = conn
				existingSess.HostIP = clientIP
				existingSess.HostInstanceID = req.HostInstanceID
				prevMCPID = existingSess.MCPID
				if mcpReq {
					existingSess.MCPPlaintextEnabled = true
					existingSess.MCPID = req.MCPID
					existingSess.MCPTokenHash = req.MCPTokenHash
				} else {
					existingSess.MCPPlaintextEnabled = false
					existingSess.MCPID = ""
					existingSess.MCPTokenHash = ""
				}

				// Notify viewers that host reconnected
				hostUpMsg, _ := json.Marshal(map[string]interface{}{
					"type":    "control",
					"action":  "host_status",
					"status":  "connected",
					"message": "Host reconnected successfully",
				})
				for _, conns := range existingSess.Viewers {
					for _, vConn := range conns {
						_ = vConn.WriteMessage(websocket.TextMessage, hostUpMsg)
					}
				}
				existingSess.Mutex.Unlock()

				sessionID = reqID
			} else {
				sessionMu.Unlock()
				if !isEmbeddedLocalHost {
					sessionAuthFailed(clientIP, reqID, time.Now())
				}
				fmt.Printf("Host rejected from %s: session ID %q is already in use\n", remoteAddr, reqID)
				return nil, "", nil, http.StatusForbidden, fmt.Sprintf("session ID %q is already in use", reqID)
			}
		} else {
			sessionID = reqID
		}
	} else {
		for {
			randBytes := make([]byte, 4)
			rand.Read(randBytes)
			cand := hex.EncodeToString(randBytes)
			if _, exists := sessions[cand]; !exists {
				sessionID = cand
				break
			}
		}
	}

	s, isResume := sessions[sessionID]
	var proxySecret string
	if previewReq {
		if isResume {
			s.Mutex.Lock()
			proxySecret = s.ProxySecret
			if proxySecret == "" {
				proxySecret = generatePassword(32)
			}
			s.PreviewEnabled = true
			s.PreviewGen++
			s.ProxySecret = proxySecret
			s.Mutex.Unlock()
		} else {
			proxySecret = generatePassword(32)
		}
	}

	if !isResume {
		if serverCfg != nil && serverCfg.MaxSessions > 0 && len(sessions) >= serverCfg.MaxSessions {
			sessionMu.Unlock()
			fmt.Printf("Host rejected from %s: relay session capacity reached (%d/%d)\n", remoteAddr, len(sessions), serverCfg.MaxSessions)
			return nil, "", nil, http.StatusForbidden, fmt.Sprintf("relay session capacity reached (limit: %d sessions)", serverCfg.MaxSessions)
		}
		if mcpReq && isMCPPlaintextIDTakenByOther(req.MCPID, nil) {
			sessionMu.Unlock()
			fmt.Printf("Host rejected from %s: mcp_id %q is already in use\n", remoteAddr, req.MCPID)
			return nil, "", nil, http.StatusConflict, "mcp_id is already in use by another session"
		}

		s = &Session{
			ID:                  sessionID,
			Host:                conn,
			Viewers:             make(map[string]map[string]relayConn),
			AuthToken:           req.AuthToken,
			PreviewEnabled:      previewReq,
			PreviewGen:          1,
			ProxySecret:         proxySecret,
			MCPPlaintextEnabled: mcpReq,
			HostIP:              clientIP,
			HostInstanceID:      req.HostInstanceID,
			CreatedAt:           time.Now(),
		}
		if mcpReq {
			s.MCPID = req.MCPID
			s.MCPTokenHash = req.MCPTokenHash
		}
		if onAccept != nil {
			onAccept(s, sessionID)
		}
		sessions[sessionID] = s
	}
	// Update mcpPlaintextIndex while still holding sessionMu so concurrent
	// host registrations cannot race to claim the same mcp_id.
	if prevMCPID != "" && (!mcpReq || prevMCPID != req.MCPID) {
		mcpPlaintextMu.Lock()
		if cur := mcpPlaintextIndex[prevMCPID]; cur == s {
			delete(mcpPlaintextIndex, prevMCPID)
		}
		mcpPlaintextMu.Unlock()
	}
	if mcpReq {
		registerMCPPlaintextSession(req.MCPID, s)
	}
	hostInstanceID := s.HostInstanceID
	sessionMu.Unlock()
	if !isEmbeddedLocalHost {
		sessionAuthSucceeded(clientIP, sessionID)
	}

	clampedBuffer := 0
	if maxBuf := relayMaxBufferMB(); req.Buffer > maxBuf {
		clampedBuffer = maxBuf
	}

	resp := map[string]interface{}{
		"type":           "auth_success",
		"session_id":     sessionID,
		"clamped_buffer": clampedBuffer,
	}
	if hostInstanceID != "" {
		resp["host_instance_id"] = hostInstanceID
	}
	if serverCfg != nil {
		resp["web_path"] = serverCfg.WebPath
		resp["ws_path"] = serverCfg.WSPath
		resp["no_web"] = serverCfg.NoWeb
		resp["no_cli"] = serverCfg.NoCLI
	}
	if previewReq {
		resp["preview_enabled"] = true
		resp["proxy_secret"] = proxySecret
		if serverCfg != nil {
			resp["ws_proxy_path"] = serverCfg.WSPath + "-proxy"
		}
		resp["capabilities"] = []string{"preview_v1"}
	} else if req.IsPoll {
		resp["preview_enabled"] = false
	}
	if mcpReq {
		resp["mcp_plaintext_enabled"] = true
		resp["mcp_plaintext_path"] = mcpPlaintextPathPrefix + req.MCPID
	}

	return s, sessionID, resp, http.StatusOK, ""
}

// detachHostToGrace marks a session's host offline and starts the reconnect
// grace timer, unless sess.Host has already been replaced by a fresher connection.
func detachHostToGrace(sessionID string, conn relayConn) {
	sessionMu.Lock()
	sess, ok := sessions[sessionID]
	if !ok {
		sessionMu.Unlock()
		return
	}

	sess.Mutex.Lock()
	if sess.Host != conn {
		// Connection has already been replaced by a fresher host connection
		sess.Mutex.Unlock()
		sessionMu.Unlock()
		return
	}

	// Host disconnected, mark host offline and initiate grace period
	sess.Host = nil
	grace := getHostReconnectGracePeriod()
	fmt.Printf("Host disconnected for session %s. Grace period active (%v)...\n", sessionID, grace)

	// Notify viewers that host disconnected temporarily
	hostDownMsg, _ := json.Marshal(map[string]interface{}{
		"type":    "control",
		"action":  "host_status",
		"status":  "disconnected",
		"message": "Host connection lost. Waiting for host to reconnect...",
	})
	for _, conns := range sess.Viewers {
		for _, vConn := range conns {
			_ = vConn.WriteMessage(websocket.TextMessage, hostDownMsg)
		}
	}

	if sess.ReconnectTimer != nil {
		sess.ReconnectTimer.Stop()
	}

	sess.ReconnectTimer = time.AfterFunc(grace, func() {
		sessionMu.Lock()
		curSess, exists := sessions[sessionID]
		if !exists || curSess != sess {
			sessionMu.Unlock()
			return
		}

		sess.Mutex.Lock()
		closed := false
		if sess.Host == nil {
			recordClosedSessionLocked(sess, "Host reconnect timeout expired")
			closed = true
			sess.SmuxMu.Lock()
			if sess.SmuxSession != nil {
				sess.SmuxSession.Close()
			}
			sess.SmuxMu.Unlock()

			closeMsg, _ := json.Marshal(map[string]interface{}{
				"type":    "control",
				"action":  "session_closed",
				"message": "Host disconnected permanently (reconnect timeout expired)",
			})
			for _, conns := range sess.Viewers {
				for _, vConn := range conns {
					_ = vConn.WriteMessage(websocket.TextMessage, closeMsg)
					_ = vConn.Close()
				}
			}
			delete(sessions, sessionID)
			fmt.Printf("Host reconnect timeout (%v) expired. Session %s closed.\n", grace, sessionID)
		}
		sess.Mutex.Unlock()
		sessionMu.Unlock()

		if closed {
			unregisterMCPPlaintextSession(sess)
			saveAdminState()
		}
	})
	sess.Mutex.Unlock()
	sessionMu.Unlock()
}

// routeHostFrame distributes a single frame sent by the host (via WebSocket or
// HTTPS polling) to the session's viewers and updates byte metrics.
func routeHostFrame(s *Session, mt int, data []byte) {
	_ = routeHostFrameIfActive(s, nil, mt, data)
}

// routeHostFrameIfActive distributes a host frame to s.Viewers while verifying
// atomically under s.Mutex.RLock() that expectedHost (when non-nil) is still s.Host.
// Returns false if expectedHost has been superseded or cleared.
func routeHostFrameIfActive(s *Session, expectedHost relayConn, mt int, data []byte) bool {
	msgLen := uint64(len(data))

	if mt == websocket.BinaryMessage {
		// Broadcast to all viewers
		s.Mutex.RLock()
		if expectedHost != nil && s.Host != expectedHost {
			s.Mutex.RUnlock()
			return false
		}
		vCount := 0
		for _, conns := range s.Viewers {
			for _, vConn := range conns {
				_ = vConn.WriteMessage(websocket.BinaryMessage, data)
				vCount++
			}
		}
		s.Mutex.RUnlock()

		atomic.AddUint64(&s.BytesRx, msgLen)
		if len(data) > 0 && data[0] == 255 {
			atomic.AddUint64(&s.FileBytes, msgLen)
		}
		if vCount > 0 {
			atomic.AddUint64(&s.BytesTx, msgLen*uint64(vCount))
		}
		return true
	}

	if mt == websocket.TextMessage {
		var ctrl map[string]interface{}
		unmarshalErr := json.Unmarshal(data, &ctrl)
		s.Mutex.RLock()
		if expectedHost != nil && s.Host != expectedHost {
			s.Mutex.RUnlock()
			return false
		}
		if unmarshalErr == nil {
			if msgType, _ := ctrl["type"].(string); msgType == mcpPlaintextRespType {
				s.Mutex.RUnlock()
				reqID, _ := ctrl["req_id"].(string)
				statusF, _ := ctrl["status"].(float64)
				bodyStr, _ := ctrl["body"].(string)
				deliverMCPPlaintextResponse(s, reqID, int(statusF), []byte(bodyStr))
				atomic.AddUint64(&s.BytesRx, msgLen)
				return true
			}
			targetConn, hasTarget := ctrl["target_conn"].(string)
			if hasTarget && targetConn != "" {
				for _, conns := range s.Viewers {
					if vConn, exists := conns[targetConn]; exists {
						_ = vConn.WriteMessage(websocket.TextMessage, data)
						break
					}
				}
			} else {
				for _, conns := range s.Viewers {
					for _, vConn := range conns {
						_ = vConn.WriteMessage(websocket.TextMessage, data)
					}
				}
			}
		}
		s.Mutex.RUnlock()
		atomic.AddUint64(&s.BytesRx, msgLen)
		return true
	}

	s.Mutex.RLock()
	active := expectedHost == nil || s.Host == expectedHost
	s.Mutex.RUnlock()
	if !active {
		return false
	}
	atomic.AddUint64(&s.BytesRx, msgLen)
	return true
}
