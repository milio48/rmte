package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	pollMsgText   byte = 1
	pollMsgBinary byte = 2

	pollMaxBatchBytes      = 16 * 1024 * 1024
	pollMaxSendBatchFrames = 256
	pollMaxConcurrentSends = 4
	pollViewerMaxBytes     = 32 * 1024 * 1024
	pollHostMaxFrames      = 4096
	pollHostMaxBytes       = 64 * 1024 * 1024
	pollWaitMaxSeconds     = 25
	pollSweepInterval      = 15 * time.Second
)

var (
	pollConnExpiryNs     atomic.Int64
	pollHostConnExpiryNs atomic.Int64
	pollUnregWG          sync.WaitGroup
)

func init() {
	pollConnExpiryNs.Store(int64(90 * time.Second))
	pollHostConnExpiryNs.Store(int64(60 * time.Second))
}

func getPollConnExpiry() time.Duration {
	return time.Duration(pollConnExpiryNs.Load())
}

func setPollConnExpiry(d time.Duration) {
	pollConnExpiryNs.Store(int64(d))
}

func getPollHostConnExpiry() time.Duration {
	return time.Duration(pollHostConnExpiryNs.Load())
}

func setPollHostConnExpiry(d time.Duration) {
	pollHostConnExpiryNs.Store(int64(d))
}

func pollMailboxLimits(role string) (maxFrames int, maxBytes int64, frameCap int64) {
	frameCap = relayFrameReadLimit()
	if role == "host" {
		maxFrames = pollHostMaxFrames
		maxBytes = pollHostMaxBytes
	} else {
		maxFrames = relayWriteQueueDepth
		maxBytes = pollViewerMaxBytes
	}
	if frameCap > 0 && frameCap < maxBytes {
		maxBytes = frameCap
	}
	return maxFrames, maxBytes, frameCap
}

type pollState int

const (
	pollStateActive pollState = iota
	pollStateDraining
	pollStateAborted
)

type pollFrame struct {
	seq       uint64
	msgType   int
	data      []byte
	oversized bool
}

// pollConn is a relay-side virtual connection backed by an in-memory sequenced
// mailbox for viewers using HTTPS long-polling instead of WebSocket.
//
// Locking rule: pollConn.mu is strictly a leaf lock. Methods on pollConn NEVER
// acquire sessionMu or s.Mutex; when an overflow forces unregistering, it is
// dispatched asynchronously so Session.Viewers callers cannot deadlock.
type pollConn struct {
	connID    string
	role      string // "viewer" | "host"
	sessionID string
	viewerID  string
	session   *Session
	tokenHash [32]byte

	sendMu      sync.Mutex // serializes /send validation + host forwarding + seq commit
	activeSends atomic.Int32

	mu                 sync.Mutex
	state              pollState
	suppressDisconnect bool   // set only on graceful server-initiated Close()
	closeReason        string // optional reason surfaced on 410 Gone
	queue              []pollFrame
	queuedBytes        int64
	oversizedBytes     int64
	lastSeq            uint64
	lastAck            uint64
	lastSendSeq        uint64
	lastSeen           time.Time
	wakeCh             chan struct{}

	unregOnce sync.Once
}

const pollClosedReasonTTL = 3 * time.Minute

type pollClosedEntry struct {
	tokenHash [32]byte
	reason    string
	expiresAt time.Time
}

var (
	pollRegMu         sync.RWMutex
	pollRegistry      = make(map[string]*pollConn)
	pollClosedReasons = make(map[string]pollClosedEntry)
	pollSweeperOnce   sync.Once
)

func relayPollPrefixForWS(wsPath string) string {
	ws := strings.TrimRight(strings.TrimSpace(wsPath), "/")
	if ws == "" {
		ws = defaultWSPath
	}
	if !strings.HasPrefix(ws, "/") {
		ws = "/" + ws
	}
	return ws + "-poll/"
}

// validateWebPathNotShadowingPoll ensures webPath neither equals the WS/poll
// paths nor sits underneath the polling prefix (which would shadow poll routes),
// while still allowing broader UI prefixes like webPath=/app/ with wsPath=/app/ws.
func validateWebPathNotShadowingPoll(webPath, wsPath string) bool {
	wp := normalizeWebPath(webPath)
	ws := normalizePath(wsPath)
	pollPrefix := relayPollPrefixForWS(ws)
	if ws+"/" == wp || wp == pollPrefix || strings.HasPrefix(wp, pollPrefix) {
		return false
	}
	return true
}

func relayPollPrefix() string {
	wsPath := defaultWSPath
	if serverCfg != nil && serverCfg.WSPath != "" {
		wsPath = serverCfg.WSPath
	}
	return relayPollPrefixForWS(wsPath)
}

func newPollConn(connID, sessionID, viewerID string, tokenHash [32]byte) *pollConn {
	return &pollConn{
		connID:    connID,
		role:      "viewer",
		sessionID: sessionID,
		viewerID:  viewerID,
		tokenHash: tokenHash,
		state:     pollStateActive,
		lastSeen:  time.Now(),
		wakeCh:    make(chan struct{}),
	}
}

func registerPollConn(pc *pollConn) {
	pollRegMu.Lock()
	pollRegistry[pc.connID] = pc
	pollRegMu.Unlock()
}

func getPollConn(connID string) *pollConn {
	pollRegMu.RLock()
	pc := pollRegistry[connID]
	pollRegMu.RUnlock()
	return pc
}

func deletePollConnFromRegistry(connID string, tokenHash [32]byte, closeReason string) {
	now := time.Now()
	pollRegMu.Lock()
	delete(pollRegistry, connID)
	if closeReason != "" {
		for id, entry := range pollClosedReasons {
			if !now.Before(entry.expiresAt) {
				delete(pollClosedReasons, id)
			}
		}
		if len(pollClosedReasons) >= 4096 {
			pollClosedReasons = make(map[string]pollClosedEntry)
		}
		pollClosedReasons[connID] = pollClosedEntry{
			tokenHash: tokenHash,
			reason:    closeReason,
			expiresAt: now.Add(pollClosedReasonTTL),
		}
	}
	pollRegMu.Unlock()
}

func (pc *pollConn) signalLocked() {
	if pc.wakeCh != nil {
		close(pc.wakeCh)
	}
	pc.wakeCh = make(chan struct{})
}

func (pc *pollConn) abortLocked() {
	if pc.state == pollStateAborted {
		return
	}
	pc.state = pollStateAborted
	pc.queue = nil
	pc.queuedBytes = 0
	pc.oversizedBytes = 0
	pc.signalLocked()
}

func (pc *pollConn) abort() {
	pc.mu.Lock()
	pc.abortLocked()
	pc.mu.Unlock()
}

func (pc *pollConn) WriteMessage(messageType int, data []byte) error {
	// Terminal stream frames are interactive TTY bytes unnecessary for exec/MCP
	// polling viewers; only Tab 255 encrypted file frames are delivered.
	// Host polling connections MUST receive all viewer binary frames (terminal input + Tab 255).
	if pc.role != "host" && messageType == websocket.BinaryMessage && (len(data) == 0 || data[0] != dataChannelTabID) {
		return nil
	}

	cp := append([]byte(nil), data...)
	maxFrames, limitBytes, frameCap := pollMailboxLimits(pc.role)

	pc.mu.Lock()
	if pc.state != pollStateActive {
		pc.mu.Unlock()
		return websocket.ErrCloseSent
	}
	tooManyFrames := len(pc.queue) >= maxFrames
	incomingLen := int64(len(cp))
	overFrameCap := frameCap > 0 && incomingLen > frameCap
	normalBytes := pc.queuedBytes - pc.oversizedBytes
	isOversized := incomingLen > limitBytes
	// Preserve single-frame large file transfers up to relayFrameReadLimit() without
	// letting subsequent small control frames abort the mailbox while awaiting ACK,
	// while still capping ordinary backlog and refusing a second oversized frame.
	overBacklog := false
	if overFrameCap {
		overBacklog = true
	} else if isOversized {
		overBacklog = pc.oversizedBytes > 0 || normalBytes > limitBytes/2
	} else {
		overBacklog = normalBytes+incomingLen > limitBytes
	}
	if tooManyFrames || overBacklog {
		pc.abortLocked()
		pc.mu.Unlock()
		pollUnregWG.Add(1)
		go func() {
			defer pollUnregWG.Done()
			unregisterPollConn(pc)
		}()
		return errSlowConsumer
	}
	pc.lastSeq++
	pc.queue = append(pc.queue, pollFrame{
		seq:       pc.lastSeq,
		msgType:   messageType,
		data:      cp,
		oversized: isOversized,
	})
	pc.queuedBytes += incomingLen
	if isOversized {
		pc.oversizedBytes += incomingLen
	}
	pc.signalLocked()
	pc.mu.Unlock()
	return nil
}

func (pc *pollConn) WriteJSON(v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return pc.WriteMessage(websocket.TextMessage, data)
}

// closeWithReason shuts down the poll connection cleanly from server/admin paths.
// Hosts abort immediately so queued viewer commands are never delivered after
// close/replacement; viewers drain so session_closed can still be fetched.
func (pc *pollConn) closeWithReason(reason string) {
	pc.mu.Lock()
	pc.suppressDisconnect = true
	if reason != "" {
		pc.closeReason = reason
	}
	if pc.role == "host" {
		pc.abortLocked()
	} else if pc.state == pollStateActive {
		pc.state = pollStateDraining
		pc.signalLocked()
	}
	pc.mu.Unlock()
}

// Close transitions the connection to draining for viewers or aborts it for hosts.
func (pc *pollConn) Close() error {
	pc.closeWithReason("")
	return nil
}

// unregisterPollConn removes pc from the poll registry and Session.Viewers,
// and emits viewer_disconnected to the session host unless cleanup stems from
// a graceful server/admin Close(). Callers must NEVER hold sessionMu or s.Mutex.
func unregisterPollConn(pc *pollConn) {
	if pc == nil {
		return
	}
	pc.unregOnce.Do(func() {
		pc.mu.Lock()
		suppress := pc.suppressDisconnect
		closeReason := pc.closeReason
		sessID := pc.sessionID
		role := pc.role
		s := pc.session
		pc.mu.Unlock()

		deletePollConnFromRegistry(pc.connID, pc.tokenHash, closeReason)

		if role == "host" {
			if !suppress && sessID != "" {
				detachHostToGrace(sessID, pc)
			}
			return
		}
		if s == nil {
			sessionMu.RLock()
			s = sessions[pc.sessionID]
			sessionMu.RUnlock()
		}
		if s == nil {
			return
		}

		s.Mutex.Lock()
		removed := false
		hasOtherConn := false
		if conns := s.Viewers[pc.viewerID]; conns != nil {
			if cur, exists := conns[pc.connID]; exists && cur == relayConn(pc) {
				delete(conns, pc.connID)
				removed = true
			}
			if len(conns) == 0 {
				delete(s.Viewers, pc.viewerID)
			} else {
				hasOtherConn = true
			}
		}
		s.Mutex.Unlock()

		if !removed {
			return
		}
		fmt.Printf("Viewer %s disconnected from session %s (Conn: %s, HTTPS poll)\n", pc.viewerID, pc.sessionID, pc.connID)

		if !suppress && !hasOtherConn {
			sessionMu.RLock()
			curSess := sessions[pc.sessionID]
			sessionMu.RUnlock()
			if curSess != s {
				return
			}
			s.Mutex.RLock()
			hostConn := s.Host
			s.Mutex.RUnlock()
			if hostConn != nil {
				_ = hostConn.WriteJSON(map[string]interface{}{
					"type":      "control",
					"action":    "viewer_disconnected",
					"viewer_id": pc.viewerID,
				})
			}
		}
	})
}

func startPollSweeper() {
	pollSweeperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(pollSweepInterval)
			defer ticker.Stop()
			for now := range ticker.C {
				sweepExpiredPollConns(now)
			}
		}()
	})
}

func sweepExpiredPollConns(now time.Time) {
	pollRegMu.RLock()
	candidates := make([]*pollConn, 0, len(pollRegistry))
	for _, pc := range pollRegistry {
		candidates = append(candidates, pc)
	}
	pollRegMu.RUnlock()

	viewerExpiry := getPollConnExpiry()
	hostExpiry := getPollHostConnExpiry()
	for _, pc := range candidates {
		expiry := viewerExpiry
		if pc.role == "host" {
			expiry = hostExpiry
		}
		pc.mu.Lock()
		expired := now.Sub(pc.lastSeen) > expiry
		emptyDrained := pc.state == pollStateAborted || (pc.state == pollStateDraining && len(pc.queue) == 0 && now.Sub(pc.lastSeen) > pollSweepInterval)
		if expired {
			pc.abortLocked()
		}
		pc.mu.Unlock()

		if expired || emptyDrained {
			unregisterPollConn(pc)
		}
	}

	pollRegMu.Lock()
	for id, entry := range pollClosedReasons {
		if !now.Before(entry.expiresAt) {
			delete(pollClosedReasons, id)
		}
	}
	pollRegMu.Unlock()
}

func writePollJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"type":    "error",
		"message": msg,
	})
}

func handlePollHTTP(w http.ResponseWriter, r *http.Request) {
	clientIP := getClientIP(r)
	if isIPBanned(clientIP) {
		writePollJSONError(w, http.StatusForbidden, "IP address is banned on this relay")
		return
	}

	prefix := relayPollPrefix()
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	endpoint := strings.TrimPrefix(r.URL.Path, prefix)

	switch endpoint {
	case "auth":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		handlePollAuth(w, r)
	case "send":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		handlePollSend(w, r)
	case "poll":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		handlePollFetch(w, r)
	case "close":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		handlePollClose(w, r)
	default:
		http.NotFound(w, r)
	}
}

func authenticatePollRequest(w http.ResponseWriter, r *http.Request) (*pollConn, bool) {
	connID := strings.TrimSpace(r.Header.Get("X-RMTE-Conn"))
	if connID == "" {
		writePollJSONError(w, http.StatusForbidden, "missing X-RMTE-Conn header")
		return nil, false
	}

	token := strings.TrimSpace(r.Header.Get("X-RMTE-Poll-Token"))
	if token == "" {
		authz := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(authz) >= 7 && strings.EqualFold(authz[:7], "Bearer ") {
			token = strings.TrimSpace(authz[7:])
		}
	}
	if token == "" {
		writePollJSONError(w, http.StatusForbidden, "missing poll token")
		return nil, false
	}

	sum := sha256.Sum256([]byte(token))
	pc := getPollConn(connID)
	if pc == nil {
		pollRegMu.RLock()
		closedEntry, hasClosed := pollClosedReasons[connID]
		pollRegMu.RUnlock()
		if hasClosed && time.Now().Before(closedEntry.expiresAt) {
			if subtle.ConstantTimeCompare(sum[:], closedEntry.tokenHash[:]) != 1 {
				writePollJSONError(w, http.StatusForbidden, "invalid poll token")
				return nil, false
			}
			writePollJSONError(w, http.StatusGone, closedEntry.reason)
			return nil, false
		}
		writePollJSONError(w, http.StatusGone, "invalid or expired poll connection")
		return nil, false
	}

	if subtle.ConstantTimeCompare(sum[:], pc.tokenHash[:]) != 1 {
		writePollJSONError(w, http.StatusForbidden, "invalid poll token")
		return nil, false
	}
	return pc, true
}

func handlePollAuth(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(relayPreAuthTimeout))
	r.Body = http.MaxBytesReader(w, r.Body, relayPreAuthReadLimit)
	rawBody, err := io.ReadAll(r.Body)
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writePollJSONError(w, http.StatusRequestEntityTooLarge, "auth payload too large")
			return
		}
		writePollJSONError(w, http.StatusBadRequest, "failed to read auth payload")
		return
	}

	var auth struct {
		Type            string `json:"type"`
		Role            string `json:"role"`
		SessionID       string `json:"session_id"`
		ViewerID        string `json:"viewer_id"`
		AuthToken       string `json:"auth_token"`
		ProtocolVersion string `json:"protocol_version"`
		InternalToken   string `json:"internal_token"`
		Client          string `json:"client"`
		Preview         bool   `json:"preview"`
		Buffer          int    `json:"buffer"`
		HostInstanceID  string `json:"host_instance_id"`
		Transport       string `json:"transport"`
		MCPPlaintext    bool   `json:"mcp_plaintext"`
		MCPID           string `json:"mcp_id"`
		MCPTokenHash    string `json:"mcp_token_hash"`
	}

	if err := json.Unmarshal(rawBody, &auth); err != nil {
		writePollJSONError(w, http.StatusBadRequest, "invalid auth JSON payload")
		return
	}
	if auth.Type != "auth" || (auth.Role != "viewer" && auth.Role != "host") {
		writePollJSONError(w, http.StatusBadRequest, "invalid poll auth request")
		return
	}

	if auth.Role == "host" {
		tokenBytes := make([]byte, 32)
		if _, err := rand.Read(tokenBytes); err != nil {
			writePollJSONError(w, http.StatusInternalServerError, "failed to allocate poll token")
			return
		}
		pollToken := hex.EncodeToString(tokenBytes)
		tokenHash := sha256.Sum256([]byte(pollToken))
		connID := nextConnID()
		pc := newPollConn(connID, "", "", tokenHash)
		pc.role = "host"

		// Register in pollRegistry BEFORE exposing pc in Session.Host.
		startPollSweeper()
		registerPollConn(pc)

		clientIP := getClientIP(r)
		_, sessionID, resp, errStatus, errMsg := registerOrResumeHost(pc, clientIP, r.RemoteAddr, hostAuthRequest{
			SessionID:       auth.SessionID,
			AuthToken:       auth.AuthToken,
			ProtocolVersion: auth.ProtocolVersion,
			InternalToken:   auth.InternalToken,
			Preview:         auth.Preview,
			Buffer:          auth.Buffer,
			HostInstanceID:  auth.HostInstanceID,
			IsPoll:          true,
			MCPPlaintext:    auth.MCPPlaintext,
			MCPID:           auth.MCPID,
			MCPTokenHash:    auth.MCPTokenHash,
		}, func(s *Session, sid string) {
			pc.mu.Lock()
			pc.session = s
			pc.sessionID = sid
			pc.mu.Unlock()
		})
		if errMsg != "" {
			deletePollConnFromRegistry(connID, [32]byte{}, "")
			writePollJSONError(w, errStatus, errMsg)
			return
		}

		resp["conn_id"] = connID
		resp["poll_token"] = pollToken
		resp["wait_max_seconds"] = pollWaitMaxSeconds
		fmt.Printf("Host connected via HTTPS poll. Session: %s (Conn: %s, Protocol: %s)\n", sessionID, connID, auth.ProtocolVersion)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	// Viewer polling is exclusively used by headless/automated CLI clients;
	// a relay configured with --no-cli must reject viewer poll auth requests.
	if serverCfg != nil && serverCfg.NoCLI {
		writePollJSONError(w, http.StatusForbidden, "CLI clients are disabled on this relay")
		return
	}

	clientIP := getClientIP(r)
	sessionID := auth.SessionID
	normSessionID := normalizeSessionAuthID(sessionID)
	viewerID := auth.ViewerID

	if ok, wait := sessionAuthAllowed(clientIP, normSessionID, time.Now()); !ok {
		writePollJSONError(w, http.StatusTooManyRequests, errMsgTooManyAuthAttempts)
		fmt.Printf("Viewer %s throttled (HTTPS poll) from %s for session %q (retry in %v)\n", viewerID, clientIP, normSessionID, wait.Round(time.Second))
		return
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		writePollJSONError(w, http.StatusInternalServerError, "failed to allocate poll token")
		return
	}
	pollToken := hex.EncodeToString(tokenBytes)
	tokenHash := sha256.Sum256([]byte(pollToken))
	connID := nextConnID()
	pc := newPollConn(connID, sessionID, viewerID, tokenHash)

	maxViewers := maxViewersPerSession
	if serverCfg != nil {
		maxViewers = serverCfg.MaxViewers
	}

	// Register in pollRegistry BEFORE exposing pc in s.Viewers so any concurrent
	// overflow/unregister can never run before pollRegistry contains pc.connID.
	startPollSweeper()
	registerPollConn(pc)

	// Hold sessionMu.RLock across s.Mutex.Lock registration so terminateSession /
	// grace expiry cannot delete s from sessions between lookup and insert.
	sessionMu.RLock()
	s, ok := sessions[sessionID]
	if !ok {
		sessionMu.RUnlock()
		deletePollConnFromRegistry(connID, [32]byte{}, "")
		if validateSessionID(normSessionID) == nil {
			sessionAuthFailed(clientIP, normSessionID, time.Now())
		}
		writePollJSONError(w, http.StatusForbidden, errMsgInvalidSessionOrPass)
		fmt.Printf("Viewer %s rejected (HTTPS poll) from %s: session %q not found\n", viewerID, clientIP, sessionID)
		return
	}
	if s.AuthToken != "" && subtle.ConstantTimeCompare([]byte(auth.AuthToken), []byte(s.AuthToken)) != 1 {
		sessionMu.RUnlock()
		deletePollConnFromRegistry(connID, [32]byte{}, "")
		sessionAuthFailed(clientIP, normSessionID, time.Now())
		writePollJSONError(w, http.StatusForbidden, errMsgInvalidSessionOrPass)
		fmt.Printf("Viewer %s rejected (HTTPS poll) from %s: invalid auth token for session %s\n", viewerID, clientIP, sessionID)
		return
	}

	s.Mutex.Lock()
	if maxViewers > 0 {
		totalConns := 0
		for _, conns := range s.Viewers {
			totalConns += len(conns)
		}
		if totalConns >= maxViewers {
			s.Mutex.Unlock()
			sessionMu.RUnlock()
			deletePollConnFromRegistry(connID, [32]byte{}, "")
			writePollJSONError(w, http.StatusForbidden, "session full")
			return
		}
	}
	pc.session = s
	if s.Viewers[viewerID] == nil {
		s.Viewers[viewerID] = make(map[string]relayConn)
	}
	s.Viewers[viewerID][connID] = pc
	hostConnectedNow := s.Host != nil
	s.Mutex.Unlock()
	sessionMu.RUnlock()
	sessionAuthSucceeded(clientIP, normSessionID)

	fmt.Printf("Viewer %s connected via HTTPS poll to session %s (Conn: %s, Protocol: %s)\n", viewerID, sessionID, connID, auth.ProtocolVersion)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"type":             "auth_success",
		"viewer_id":        viewerID,
		"conn_id":          connID,
		"host_connected":   hostConnectedNow,
		"poll_token":       pollToken,
		"wait_max_seconds": pollWaitMaxSeconds,
	})
}

func handlePollSend(w http.ResponseWriter, r *http.Request) {
	pc, ok := authenticatePollRequest(w, r)
	if !ok {
		return
	}

	if pc.activeSends.Add(1) > pollMaxConcurrentSends {
		pc.activeSends.Add(-1)
		writePollJSONError(w, http.StatusTooManyRequests, "too many concurrent sends on poll connection")
		return
	}
	defer pc.activeSends.Add(-1)

	seqStr := strings.TrimSpace(r.Header.Get("X-RMTE-Seq"))
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil || seq == 0 {
		writePollJSONError(w, http.StatusBadRequest, "invalid or missing X-RMTE-Seq")
		return
	}

	isBatch := strings.TrimSpace(r.Header.Get("X-RMTE-Batch")) == "1"
	var frames []parsedPollFrame

	if isBatch {
		r.Body = http.MaxBytesReader(w, r.Body, relayFrameReadLimit()+4096)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writePollJSONError(w, http.StatusRequestEntityTooLarge, "payload too large")
				return
			}
			writePollJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		parsed, err := parsePollBatchWithLimit(body, pollMaxSendBatchFrames)
		if err != nil || len(parsed) == 0 {
			if err != nil && strings.Contains(err.Error(), "exceeds maximum") {
				writePollJSONError(w, http.StatusBadRequest, "batch exceeds maximum frame count")
				return
			}
			writePollJSONError(w, http.StatusBadRequest, "invalid batch payload")
			return
		}
		frames = parsed
	} else {
		xType := strings.ToLower(strings.TrimSpace(r.Header.Get("X-RMTE-Frame-Type")))
		if xType == "" {
			xType = strings.ToLower(strings.TrimSpace(r.Header.Get("X-RMTE-Type")))
		}
		if xType == "" {
			xType = "text"
		}
		if xType != "text" && xType != "binary" {
			writePollJSONError(w, http.StatusBadRequest, "invalid X-RMTE-Frame-Type")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, relayFrameReadLimit())
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writePollJSONError(w, http.StatusRequestEntityTooLarge, "payload too large")
				return
			}
			writePollJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		mt := websocket.TextMessage
		if xType == "binary" {
			mt = websocket.BinaryMessage
		}
		frames = []parsedPollFrame{{msgType: mt, data: body}}
	}

	// Serialize per-connection send forwarding + lastSendSeq commit so a retried
	// request N can never return a spurious dedupe ACK before original N forwards.
	pc.sendMu.Lock()
	defer pc.sendMu.Unlock()

	pc.mu.Lock()
	if pc.state != pollStateActive {
		reason := pc.closeReason
		pc.mu.Unlock()
		if reason == "" {
			reason = "poll connection closed"
		}
		writePollJSONError(w, http.StatusGone, reason)
		return
	}
	pc.lastSeen = time.Now()
	if seq <= pc.lastSendSeq {
		pc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"ack_seq": seq,
			"ok":      true,
			"seq":     seq,
			"deduped": true,
		})
		return
	}
	if seq > pc.lastSendSeq+1 {
		pc.mu.Unlock()
		writePollJSONError(w, http.StatusConflict, "out-of-order X-RMTE-Seq")
		return
	}
	owningSess := pc.session
	sessID := pc.sessionID
	role := pc.role
	pc.mu.Unlock()

	sessionMu.RLock()
	curSess := sessions[sessID]
	sessionMu.RUnlock()
	if owningSess == nil || curSess != owningSess {
		pc.mu.Lock()
		reason := pc.closeReason
		pc.mu.Unlock()
		if reason == "" {
			reason = "session closed"
		}
		pc.abort()
		unregisterPollConn(pc)
		writePollJSONError(w, http.StatusGone, reason)
		return
	}

	if role == "host" {
		for _, f := range frames {
			if !routeHostFrameIfActive(owningSess, relayConn(pc), f.msgType, f.data) {
				pc.mu.Lock()
				reason := pc.closeReason
				pc.mu.Unlock()
				if reason == "" {
					reason = "host connection superseded"
				}
				pc.abort()
				unregisterPollConn(pc)
				writePollJSONError(w, http.StatusGone, reason)
				return
			}
		}
	} else {
		for _, f := range frames {
			body := f.data
			msgLen := uint64(len(body))
			atomic.AddUint64(&owningSess.BytesRx, msgLen)

			if f.msgType == websocket.BinaryMessage {
				if len(body) > 0 && body[0] == 255 {
					atomic.AddUint64(&owningSess.FileBytes, msgLen)
				}
				owningSess.Mutex.RLock()
				hostConn := owningSess.Host
				owningSess.Mutex.RUnlock()
				if hostConn != nil {
					_ = hostConn.WriteMessage(websocket.BinaryMessage, body)
					atomic.AddUint64(&owningSess.BytesTx, msgLen)
				}
			} else {
				var ctrl map[string]interface{}
				if err := json.Unmarshal(body, &ctrl); err == nil {
					if msgType, _ := ctrl["type"].(string); msgType == ctlEnvelopeType {
						ctrl["target_conn"] = pc.connID
						owningSess.Mutex.RLock()
						hostConn := owningSess.Host
						owningSess.Mutex.RUnlock()
						if hostConn != nil {
							newData, _ := json.Marshal(ctrl)
							_ = hostConn.WriteMessage(websocket.TextMessage, newData)
						}
					} else if action, _ := ctrl["action"].(string); action == "ping" {
						_ = pc.WriteJSON(map[string]interface{}{
							"type":   "control",
							"action": "pong",
							"t":      ctrl["t"],
						})
					}
				}
			}
		}
	}

	pc.mu.Lock()
	if pc.state != pollStateActive {
		reason := pc.closeReason
		pc.mu.Unlock()
		if reason == "" {
			reason = "poll connection closed"
		}
		writePollJSONError(w, http.StatusGone, reason)
		return
	}
	pc.lastSendSeq = seq
	pc.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ack_seq": seq,
		"ok":      true,
		"seq":     seq,
	})
}

func trimPollQueueLocked(pc *pollConn, after uint64) {
	if after == 0 {
		return
	}
	if after > pc.lastAck {
		pc.lastAck = after
	}
	drop := 0
	for drop < len(pc.queue) && pc.queue[drop].seq <= after {
		fLen := int64(len(pc.queue[drop].data))
		pc.queuedBytes -= fLen
		if pc.queue[drop].oversized {
			pc.oversizedBytes -= fLen
		}
		drop++
	}
	if drop > 0 {
		if drop == len(pc.queue) {
			pc.queue = nil
			pc.queuedBytes = 0
			pc.oversizedBytes = 0
		} else {
			remaining := make([]pollFrame, len(pc.queue)-drop)
			copy(remaining, pc.queue[drop:])
			pc.queue = remaining
		}
	}
}

func handlePollFetch(w http.ResponseWriter, r *http.Request) {
	pc, ok := authenticatePollRequest(w, r)
	if !ok {
		return
	}

	var after uint64
	if afterStr := strings.TrimSpace(r.URL.Query().Get("after")); afterStr != "" {
		v, err := strconv.ParseUint(afterStr, 10, 64)
		if err != nil {
			writePollJSONError(w, http.StatusBadRequest, "invalid after query parameter")
			return
		}
		after = v
	}

	waitSec := 20
	if waitStr := strings.TrimSpace(r.URL.Query().Get("wait")); waitStr != "" {
		v, err := strconv.Atoi(waitStr)
		if err != nil {
			writePollJSONError(w, http.StatusBadRequest, "invalid wait query parameter")
			return
		}
		if v < 0 {
			v = 0
		} else if v > pollWaitMaxSeconds {
			v = pollWaitMaxSeconds
		}
		waitSec = v
	}

	var deadline time.Time
	var timer *time.Timer
	var timerCh <-chan time.Time
	if waitSec > 0 {
		deadline = time.Now().Add(time.Duration(waitSec) * time.Second)
		timer = time.NewTimer(time.Duration(waitSec) * time.Second)
		defer timer.Stop()
		timerCh = timer.C
	}

	var batch []pollFrame
	var role string
	var owningSess *Session
	pc.mu.Lock()
	role = pc.role
	owningSess = pc.session
	for {
		pc.lastSeen = time.Now()
		trimPollQueueLocked(pc, after)

		if pc.state == pollStateAborted {
			reason := pc.closeReason
			pc.mu.Unlock()
			unregisterPollConn(pc)
			if reason == "" {
				reason = "poll connection closed"
			}
			writePollJSONError(w, http.StatusGone, reason)
			return
		}

		if len(pc.queue) > 0 {
			totalBytes := 0
			for i, f := range pc.queue {
				recLen := 1 + 8 + 4 + len(f.data)
				if i > 0 && totalBytes+recLen > pollMaxBatchBytes {
					break
				}
				batch = append(batch, f)
				totalBytes += recLen
			}
			pc.mu.Unlock()
			break
		}

		if pc.state == pollStateDraining {
			reason := pc.closeReason
			pc.mu.Unlock()
			unregisterPollConn(pc)
			if reason == "" {
				reason = "session closed"
			}
			writePollJSONError(w, http.StatusGone, reason)
			return
		}

		if waitSec == 0 || !time.Now().Before(deadline) {
			pc.mu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		wake := pc.wakeCh
		pc.mu.Unlock()

		select {
		case <-wake:
		case <-timerCh:
		case <-r.Context().Done():
			return
		}

		pc.mu.Lock()
	}

	if role == "host" && owningSess != nil {
		owningSess.Mutex.RLock()
		isActiveHost := owningSess.Host == relayConn(pc)
		owningSess.Mutex.RUnlock()
		if !isActiveHost {
			pc.mu.Lock()
			reason := pc.closeReason
			pc.mu.Unlock()
			if reason == "" {
				reason = "host connection superseded"
			}
			pc.abort()
			unregisterPollConn(pc)
			writePollJSONError(w, http.StatusGone, reason)
			return
		}
	}

	var buf bytes.Buffer
	var maxSeq uint64
	var hdr [13]byte
	for _, f := range batch {
		msgCode := pollMsgText
		if f.msgType == websocket.BinaryMessage {
			msgCode = pollMsgBinary
		}
		hdr[0] = msgCode
		binary.BigEndian.PutUint64(hdr[1:9], f.seq)
		binary.BigEndian.PutUint32(hdr[9:13], uint32(len(f.data)))
		buf.Write(hdr[:])
		buf.Write(f.data)
		if f.seq > maxSeq {
			maxSeq = f.seq
		}
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-RMTE-Ack-Max", strconv.FormatUint(maxSeq, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func handlePollClose(w http.ResponseWriter, r *http.Request) {
	pc, ok := authenticatePollRequest(w, r)
	if !ok {
		return
	}
	pc.abort()
	unregisterPollConn(pc)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
