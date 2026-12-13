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

	pollMaxBatchBytes  = 16 * 1024 * 1024
	pollWaitMaxSeconds = 25
	pollSweepInterval  = 15 * time.Second
)

var pollConnExpiry = 90 * time.Second

type pollState int

const (
	pollStateActive pollState = iota
	pollStateDraining
	pollStateAborted
)

type pollFrame struct {
	seq     uint64
	msgType int
	data    []byte
}

// pollConn is a relay-side virtual connection backed by an in-memory sequenced
// mailbox for viewers using HTTPS long-polling instead of WebSocket.
//
// Locking rule: pollConn.mu is strictly a leaf lock. Methods on pollConn NEVER
// acquire sessionMu or s.Mutex; when an overflow forces unregistering, it is
// dispatched asynchronously so Session.Viewers callers cannot deadlock.
type pollConn struct {
	connID    string
	sessionID string
	viewerID  string
	tokenHash [32]byte

	mu          sync.Mutex
	state       pollState
	queue       []pollFrame
	queuedBytes int64
	lastSeq     uint64
	lastAck     uint64
	lastSendSeq uint64
	lastSeen    time.Time
	wakeCh      chan struct{}

	unregOnce sync.Once
}

var (
	pollRegMu       sync.RWMutex
	pollRegistry    = make(map[string]*pollConn)
	pollSweeperOnce sync.Once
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

func deletePollConnFromRegistry(connID string) {
	pollRegMu.Lock()
	delete(pollRegistry, connID)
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
	pc.signalLocked()
}

func (pc *pollConn) abort() {
	pc.mu.Lock()
	pc.abortLocked()
	pc.mu.Unlock()
}

func (pc *pollConn) WriteMessage(messageType int, data []byte) error {
	// Terminal stream frames are interactive TTY bytes unnecessary for exec/MCP
	// polling clients; only Tab 255 encrypted file frames are delivered.
	if messageType == websocket.BinaryMessage && (len(data) == 0 || data[0] != dataChannelTabID) {
		return nil
	}

	cp := append([]byte(nil), data...)
	limitBytes := relayFrameReadLimit()

	pc.mu.Lock()
	if pc.state != pollStateActive {
		pc.mu.Unlock()
		return websocket.ErrCloseSent
	}
	if len(pc.queue) >= relayWriteQueueDepth || pc.queuedBytes+int64(len(cp)) > limitBytes {
		pc.abortLocked()
		pc.mu.Unlock()
		go unregisterPollConn(pc, true)
		return errSlowConsumer
	}
	pc.lastSeq++
	pc.queue = append(pc.queue, pollFrame{
		seq:     pc.lastSeq,
		msgType: messageType,
		data:    cp,
	})
	pc.queuedBytes += int64(len(cp))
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

// Close transitions the connection to draining so already-enqueued messages
// (such as session_closed) remain readable on /poll until fetched or expired.
func (pc *pollConn) Close() error {
	pc.mu.Lock()
	if pc.state == pollStateActive {
		pc.state = pollStateDraining
		pc.signalLocked()
	}
	pc.mu.Unlock()
	return nil
}

// unregisterPollConn removes pc from the poll registry and Session.Viewers,
// and optionally emits viewer_disconnected to the session host. Callers must
// NEVER hold sessionMu or s.Mutex.
func unregisterPollConn(pc *pollConn, notifyHost bool) {
	if pc == nil {
		return
	}
	pc.unregOnce.Do(func() {
		deletePollConnFromRegistry(pc.connID)

		sessionMu.RLock()
		s := sessions[pc.sessionID]
		sessionMu.RUnlock()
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

		if notifyHost && !hasOtherConn {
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

	for _, pc := range candidates {
		pc.mu.Lock()
		expired := now.Sub(pc.lastSeen) > pollConnExpiry
		emptyDrained := pc.state == pollStateAborted || (pc.state == pollStateDraining && len(pc.queue) == 0 && now.Sub(pc.lastSeen) > pollSweepInterval)
		shouldNotify := pc.state != pollStateDraining && pc.state != pollStateAborted
		if expired {
			pc.abortLocked()
		}
		pc.mu.Unlock()

		if expired || emptyDrained {
			unregisterPollConn(pc, shouldNotify)
		}
	}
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
		writePollJSONError(w, http.StatusUnauthorized, "missing X-RMTE-Conn header")
		return nil, false
	}

	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 7 || !strings.EqualFold(authz[:7], "Bearer ") {
		writePollJSONError(w, http.StatusUnauthorized, "missing or invalid Authorization bearer token")
		return nil, false
	}
	token := strings.TrimSpace(authz[7:])
	if token == "" {
		writePollJSONError(w, http.StatusUnauthorized, "empty bearer token")
		return nil, false
	}

	pc := getPollConn(connID)
	if pc == nil {
		writePollJSONError(w, http.StatusUnauthorized, "invalid or expired poll connection")
		return nil, false
	}

	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(sum[:], pc.tokenHash[:]) != 1 {
		writePollJSONError(w, http.StatusUnauthorized, "invalid poll token")
		return nil, false
	}
	return pc, true
}

func handlePollAuth(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, relayPreAuthReadLimit)
	rawBody, err := io.ReadAll(r.Body)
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
		Client          string `json:"client"`
	}

	if err := json.Unmarshal(rawBody, &auth); err != nil {
		writePollJSONError(w, http.StatusBadRequest, "invalid auth JSON payload")
		return
	}
	if auth.Type != "auth" || auth.Role != "viewer" {
		writePollJSONError(w, http.StatusBadRequest, "invalid poll auth request")
		return
	}

	if serverCfg != nil && serverCfg.NoCLI && auth.Client == "cli" {
		writePollJSONError(w, http.StatusForbidden, "CLI clients are disabled on this relay")
		return
	}

	sessionID := auth.SessionID
	viewerID := auth.ViewerID

	sessionMu.RLock()
	s, ok := sessions[sessionID]
	sessionMu.RUnlock()
	if !ok {
		writePollJSONError(w, http.StatusForbidden, "session not found")
		return
	}

	if s.AuthToken != "" && subtle.ConstantTimeCompare([]byte(auth.AuthToken), []byte(s.AuthToken)) != 1 {
		writePollJSONError(w, http.StatusForbidden, "invalid password")
		fmt.Printf("Viewer %s rejected (HTTPS poll): invalid auth token for session %s\n", viewerID, sessionID)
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

	startPollSweeper()
	registerPollConn(pc)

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
			deletePollConnFromRegistry(connID)
			writePollJSONError(w, http.StatusForbidden, "session full")
			return
		}
	}
	if s.Viewers[viewerID] == nil {
		s.Viewers[viewerID] = make(map[string]relayConn)
	}
	s.Viewers[viewerID][connID] = pc
	hostConnectedNow := s.Host != nil
	s.Mutex.Unlock()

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

	seqStr := strings.TrimSpace(r.Header.Get("X-RMTE-Seq"))
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil || seq == 0 {
		writePollJSONError(w, http.StatusBadRequest, "invalid or missing X-RMTE-Seq")
		return
	}

	xType := strings.ToLower(strings.TrimSpace(r.Header.Get("X-RMTE-Type")))
	if xType == "" {
		xType = "text"
	}
	if xType != "text" && xType != "binary" {
		writePollJSONError(w, http.StatusBadRequest, "invalid X-RMTE-Type")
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

	pc.mu.Lock()
	if pc.state != pollStateActive {
		pc.mu.Unlock()
		writePollJSONError(w, http.StatusGone, "poll connection closed")
		return
	}
	pc.lastSeen = time.Now()
	if seq <= pc.lastSendSeq {
		pc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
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
	pc.lastSendSeq = seq
	pc.mu.Unlock()

	sessionMu.RLock()
	s := sessions[pc.sessionID]
	sessionMu.RUnlock()

	if s != nil {
		msgLen := uint64(len(body))
		atomic.AddUint64(&s.BytesRx, msgLen)

		if xType == "binary" {
			if len(body) > 0 && body[0] == 255 {
				atomic.AddUint64(&s.FileBytes, msgLen)
			}
			s.Mutex.RLock()
			hostConn := s.Host
			s.Mutex.RUnlock()
			if hostConn != nil {
				_ = hostConn.WriteMessage(websocket.BinaryMessage, body)
				atomic.AddUint64(&s.BytesTx, msgLen)
			}
		} else {
			var ctrl map[string]interface{}
			if err := json.Unmarshal(body, &ctrl); err == nil {
				if msgType, _ := ctrl["type"].(string); msgType == ctlEnvelopeType {
					ctrl["target_conn"] = pc.connID
					s.Mutex.RLock()
					hostConn := s.Host
					s.Mutex.RUnlock()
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

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":  true,
		"seq": seq,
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
		pc.queuedBytes -= int64(len(pc.queue[drop].data))
		drop++
	}
	if drop > 0 {
		if drop == len(pc.queue) {
			pc.queue = nil
			pc.queuedBytes = 0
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

	waitSec := 0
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
	pc.mu.Lock()
	for {
		pc.lastSeen = time.Now()
		trimPollQueueLocked(pc, after)

		if pc.state == pollStateAborted {
			pc.mu.Unlock()
			unregisterPollConn(pc, false)
			writePollJSONError(w, http.StatusGone, "poll connection closed")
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
			pc.mu.Unlock()
			unregisterPollConn(pc, false)
			writePollJSONError(w, http.StatusGone, "session closed")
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
	unregisterPollConn(pc, true)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
