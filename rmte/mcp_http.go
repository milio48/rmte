package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	mcpPlaintextStaticPath     = "/mcp-plaintext"
	mcpPlaintextPathPrefix     = "/mcp-plaintext/"
	mcpPlaintextTokenPrefix    = "rmte_mcp_"
	mcpPlaintextMaxReqBytes    = 1 << 20 // 1 MB
	mcpPlaintextMaxRespBytes   = 4 << 20 // 4 MB
	mcpPlaintextDefaultTimeout = 65 * time.Second
	mcpPlaintextDefaultTTL     = 4 * time.Hour
	mcpPlaintextMaxPending     = 32

	mcpPlaintextReqType  = "mcp_plaintext_req"
	mcpPlaintextRespType = "mcp_plaintext_resp"
)

type mcpPlaintextReply struct {
	Status int
	Body   []byte
}

// Relay-side index mapping public mcp_id -> *Session.
var (
	mcpPlaintextMu    sync.RWMutex
	mcpPlaintextIndex = make(map[string]*Session)
)

func isMCPPlaintextIDTakenByOther(mcpID string, self *Session) bool {
	if mcpID == "" {
		return false
	}
	mcpPlaintextMu.RLock()
	cur, exists := mcpPlaintextIndex[mcpID]
	mcpPlaintextMu.RUnlock()
	return exists && cur != self
}

func registerMCPPlaintextSession(mcpID string, s *Session) {
	if mcpID == "" || s == nil {
		return
	}
	mcpPlaintextMu.Lock()
	mcpPlaintextIndex[mcpID] = s
	mcpPlaintextMu.Unlock()
}

func unregisterMCPPlaintextSession(s *Session) {
	if s == nil {
		return
	}
	s.Mutex.Lock()
	mcpID := s.MCPID
	pending := s.MCPPending
	s.MCPPending = nil
	s.MCPPlaintextEnabled = false
	s.MCPID = ""
	s.MCPTokenHash = ""
	s.Mutex.Unlock()

	if mcpID != "" {
		mcpPlaintextMu.Lock()
		if cur := mcpPlaintextIndex[mcpID]; cur == s {
			delete(mcpPlaintextIndex, mcpID)
		}
		mcpPlaintextMu.Unlock()
	}
	for _, ch := range pending {
		select {
		case ch <- mcpPlaintextReply{Status: http.StatusGone, Body: []byte(`{"error":"session closed"}`)}:
		default:
		}
	}
}

func lookupMCPPlaintextSession(mcpID string) *Session {
	mcpPlaintextMu.RLock()
	s := mcpPlaintextIndex[mcpID]
	mcpPlaintextMu.RUnlock()
	return s
}

func deliverMCPPlaintextResponse(s *Session, reqID string, status int, body []byte) {
	if s == nil || reqID == "" {
		return
	}
	s.Mutex.Lock()
	var ch chan mcpPlaintextReply
	if s.MCPPending != nil {
		ch = s.MCPPending[reqID]
		delete(s.MCPPending, reqID)
	}
	s.Mutex.Unlock()

	if ch != nil {
		select {
		case ch <- mcpPlaintextReply{Status: status, Body: body}:
		default:
		}
	}
}

// parseMCPPlaintextPath extracts (mcpID, pathToken) from /mcp-plaintext/<id>[/<token>].
func parseMCPPlaintextPath(urlPath string) (string, string, bool) {
	rest := strings.TrimPrefix(urlPath, mcpPlaintextPathPrefix)
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 1 && parts[0] != "" {
		return parts[0], "", true
	}
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		return parts[0], parts[1], true
	}
	return "", "", false
}

func writeMCPHTTPError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeMCPJSONRPC(w http.ResponseWriter, status int, resp mcpResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

// parseCompositeMCPToken parses "rmte_mcp_<mcp_id>.<mcp_token>" (or "<mcp_id>.<mcp_token>").
func parseCompositeMCPToken(raw string) (string, string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, mcpPlaintextTokenPrefix)
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return "", "", false
	}
	mcpID := strings.TrimSpace(s[:dot])
	token := strings.TrimSpace(s[dot+1:])
	if len(mcpID) < 8 || len(mcpID) > 64 || len(token) < 16 || strings.ContainsAny(mcpID, "/ \t\r\n") {
		return "", "", false
	}
	return mcpID, token, true
}

// buildStaticPlaintextMCPTools returns the static tool catalog for the single
// /mcp-plaintext endpoint, injecting a required mcp_token argument into each tool.
func buildStaticPlaintextMCPTools() []mcpTool {
	all := getMCPToolsList()
	out := make([]mcpTool, 0, len(all))
	for _, tool := range all {
		if tool.Name == "rmte_upload_file" || tool.Name == "rmte_download_file" {
			continue
		}
		schemaCopy := map[string]interface{}{"type": "object"}
		propsCopy := map[string]interface{}{
			"mcp_token": map[string]interface{}{
				"type":        "string",
				"description": "Composite RMTE session token (rmte_mcp_<id>.<token>) printed by the host.",
			},
		}
		reqCopy := []string{"mcp_token"}
		if origSchema, ok := tool.InputSchema.(map[string]interface{}); ok {
			if origProps, ok := origSchema["properties"].(map[string]interface{}); ok {
				for k, v := range origProps {
					propsCopy[k] = v
				}
			}
			if origReq, ok := origSchema["required"].([]string); ok {
				for _, r := range origReq {
					if r != "mcp_token" {
						reqCopy = append(reqCopy, r)
					}
				}
			}
		}
		schemaCopy["properties"] = propsCopy
		schemaCopy["required"] = reqCopy
		tool.InputSchema = schemaCopy
		out = append(out, tool)
	}
	return out
}

// handleMCPPlaintextHTTP serves opt-in Streamable HTTP MCP JSON-RPC requests
// for sessions that explicitly enabled --mcp-http-plaintext.
// WARNING: TLS terminates at this relay (and any upstream CDN/proxy), so
// requests and responses on this channel are plaintext to the relay operator.
func handleMCPPlaintextHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Origin")
	// Tighten CORS: server-to-server MCP connectors send no Origin header.
	// Browser origins are allowed only when explicitly permitted by checkWSOrigin
	// (relay's own origin or --ws-origins); never emit wildcard '*'.
	origin := r.Header.Get("Origin")
	originAllowed := origin != "" && checkWSOrigin(r)
	if originAllowed {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Mcp-Session-Id")
		w.Header().Set("Access-Control-Allow-Methods", "POST, DELETE, OPTIONS")
	}

	if r.Method == http.MethodOptions {
		if origin != "" && !originAllowed {
			writeMCPHTTPError(w, http.StatusForbidden, "origin not allowed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	clientIP := getClientIP(r)
	if isIPBanned(clientIP) {
		writeMCPHTTPError(w, http.StatusForbidden, "IP address is banned on this relay")
		return
	}

	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		writeMCPHTTPError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}

	// Static single-URL mode: POST /mcp-plaintext (or /mcp-plaintext/) routes
	// tools/call dynamically via params.arguments.mcp_token so one connector can
	// serve multiple concurrent RMTE host sessions across chats.
	if r.URL.Path == mcpPlaintextStaticPath || r.URL.Path == mcpPlaintextPathPrefix {
		handleStaticMCPPlaintextHTTP(w, r, clientIP)
		return
	}

	mcpID, pathToken, ok := parseMCPPlaintextPath(r.URL.Path)
	if !ok {
		writeMCPHTTPError(w, http.StatusNotFound, "invalid MCP endpoint path")
		return
	}

	// Rate-limit failed token probes on a dedicated MCP limiter so sprays
	// cannot exhaust the global E2EE session auth quota.
	if allowed, _ := mcpAuthAllowed(clientIP, mcpID, time.Now()); !allowed {
		writeMCPHTTPError(w, http.StatusTooManyRequests, errMsgTooManyAuthAttempts)
		return
	}

	// Prefer Authorization: Bearer <token> so secret never enters proxy URL logs;
	// fall back to path token only if Authorization header is absent.
	presentedToken := ""
	if authHdr := strings.TrimSpace(r.Header.Get("Authorization")); len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
		presentedToken = strings.TrimSpace(authHdr[7:])
	} else if pathToken != "" {
		presentedToken = pathToken
	}

	s := lookupMCPPlaintextSession(mcpID)
	var tokenHash string
	var hostConn relayConn
	var enabled bool
	if s != nil {
		s.Mutex.RLock()
		enabled = s.MCPPlaintextEnabled
		tokenHash = s.MCPTokenHash
		hostConn = s.Host
		s.Mutex.RUnlock()
	}

	sum := sha256.Sum256([]byte(presentedToken))
	presentedHash := hex.EncodeToString(sum[:])
	if !enabled || presentedToken == "" || tokenHash == "" || subtle.ConstantTimeCompare([]byte(presentedHash), []byte(tokenHash)) != 1 {
		mcpAuthFailed(clientIP, mcpID, time.Now())
		writeMCPHTTPError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	mcpAuthSucceeded(clientIP, mcpID)

	if hostConn == nil {
		writeMCPHTTPError(w, http.StatusServiceUnavailable, "host is currently disconnected")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, mcpPlaintextMaxReqBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeMCPHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MB limit")
			return
		}
		writeMCPHTTPError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	forwardMCPPlaintextToHost(w, r, s, presentedToken, body)
}

func handleStaticMCPPlaintextHTTP(w http.ResponseWriter, r *http.Request, clientIP string) {
	r.Body = http.MaxBytesReader(w, r.Body, mcpPlaintextMaxReqBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeMCPHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MB limit")
			return
		}
		writeMCPHTTPError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var req mcpRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeMCPJSONRPC(w, http.StatusBadRequest, mcpResponse{
			JSONRPC: "2.0",
			ID:      nil,
			Error:   &mcpError{Code: -32700, Message: "Parse error: " + err.Error()},
		})
		return
	}

	if strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]interface{}{"name": "rmte-mcp-plaintext", "version": appVersion},
				"instructions":    "RMTE single-endpoint plaintext MCP relay. Pass the session's composite mcp_token (rmte_mcp_<id>.<token>) from the user's chat in arguments.mcp_token on every tools/call. Each host independently enforces read-only/write/exec flags and workspace path jail.",
			},
		})
		return

	case "ping":
		writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]interface{}{},
		})
		return

	case "tools/list":
		writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"tools": buildStaticPlaintextMCPTools(),
			},
		})
		return

	case "tools/call":
		var params struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &mcpError{Code: -32602, Message: "Invalid params: " + err.Error()},
			})
			return
		}
		rawTokenArg, _ := params.Arguments["mcp_token"].(string)
		mcpID, presentedToken, ok := parseCompositeMCPToken(rawTokenArg)
		if !ok {
			writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText("missing or invalid mcp_token (expected rmte_mcp_<id>.<token>)", true),
			})
			return
		}

		if allowed, _ := mcpAuthAllowed(clientIP, mcpID, time.Now()); !allowed {
			writeMCPHTTPError(w, http.StatusTooManyRequests, errMsgTooManyAuthAttempts)
			return
		}

		s := lookupMCPPlaintextSession(mcpID)
		var tokenHash string
		var hostConn relayConn
		var enabled bool
		if s != nil {
			s.Mutex.RLock()
			enabled = s.MCPPlaintextEnabled
			tokenHash = s.MCPTokenHash
			hostConn = s.Host
			s.Mutex.RUnlock()
		}

		sum := sha256.Sum256([]byte(presentedToken))
		presentedHash := hex.EncodeToString(sum[:])
		if !enabled || tokenHash == "" || subtle.ConstantTimeCompare([]byte(presentedHash), []byte(tokenHash)) != 1 {
			mcpAuthFailed(clientIP, mcpID, time.Now())
			writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText("unauthorized or expired mcp_token", true),
			})
			return
		}
		mcpAuthSucceeded(clientIP, mcpID)

		if hostConn == nil {
			writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText("host is currently disconnected", true),
			})
			return
		}

		// Strip mcp_token from arguments before forwarding to host.
		cleanArgs := make(map[string]interface{}, len(params.Arguments))
		for k, v := range params.Arguments {
			if k != "mcp_token" {
				cleanArgs[k] = v
			}
		}
		cleanParams, _ := json.Marshal(map[string]interface{}{
			"name":      params.Name,
			"arguments": cleanArgs,
		})
		cleanReq, err := json.Marshal(mcpRequest{
			JSONRPC: "2.0",
			ID:      req.ID,
			Method:  req.Method,
			Params:  cleanParams,
		})
		if err != nil {
			writeMCPHTTPError(w, http.StatusInternalServerError, "failed to re-encode request")
			return
		}
		forwardMCPPlaintextToHost(w, r, s, presentedToken, cleanReq)
		return

	default:
		writeMCPJSONRPC(w, http.StatusOK, mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpError{Code: -32601, Message: "Method not found: " + req.Method},
		})
	}
}

func forwardMCPPlaintextToHost(w http.ResponseWriter, r *http.Request, s *Session, presentedToken string, body []byte) {
	reqID := nextConnID()
	replyCh := make(chan mcpPlaintextReply, 1)

	s.Mutex.Lock()
	if !s.MCPPlaintextEnabled || s.Host == nil {
		s.Mutex.Unlock()
		writeMCPHTTPError(w, http.StatusServiceUnavailable, "host is unavailable")
		return
	}
	if s.MCPPending == nil {
		s.MCPPending = make(map[string]chan mcpPlaintextReply)
	}
	if len(s.MCPPending) >= mcpPlaintextMaxPending {
		s.Mutex.Unlock()
		writeMCPHTTPError(w, http.StatusTooManyRequests, "too many concurrent MCP requests")
		return
	}
	s.MCPPending[reqID] = replyCh
	hostConn := s.Host
	s.Mutex.Unlock()

	cleanupPending := func() {
		s.Mutex.Lock()
		if s.MCPPending != nil {
			delete(s.MCPPending, reqID)
		}
		s.Mutex.Unlock()
	}

	frameBytes, err := json.Marshal(map[string]interface{}{
		"type":   mcpPlaintextReqType,
		"req_id": reqID,
		"token":  presentedToken,
		"body":   string(body),
	})
	if err != nil {
		cleanupPending()
		writeMCPHTTPError(w, http.StatusInternalServerError, "failed to encode relay frame")
		return
	}
	if err := hostConn.WriteMessage(websocket.TextMessage, frameBytes); err != nil {
		cleanupPending()
		writeMCPHTTPError(w, http.StatusBadGateway, "failed to forward MCP request to host")
		return
	}

	timer := time.NewTimer(mcpPlaintextDefaultTimeout)
	defer timer.Stop()

	select {
	case reply := <-replyCh:
		if reply.Status == 0 {
			reply.Status = http.StatusOK
		}
		if reply.Status == http.StatusAccepted || len(reply.Body) == 0 {
			w.WriteHeader(reply.Status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.Status)
		_, _ = w.Write(reply.Body)
	case <-r.Context().Done():
		cleanupPending()
	case <-timer.C:
		cleanupPending()
		writeMCPHTTPError(w, http.StatusGatewayTimeout, "MCP request timed out waiting for host")
	}
}

// ===== HOST-SIDE PLAINTEXT MCP EXECUTOR =====

type hostMCPPlaintextState struct {
	Enabled          bool
	RelayUnsupported bool
	AllowWrite       bool
	AllowExec        bool
	MCPID            string
	Token            string
	TokenHash        string
	ExpiresAt        time.Time
	Revoked          bool
}

var (
	hostMCPMu    sync.RWMutex
	hostMCPState hostMCPPlaintextState
)

func initHostMCPPlaintext(opts HostOptions) hostMCPPlaintextState {
	hostMCPMu.Lock()
	defer hostMCPMu.Unlock()

	if !opts.MCPHTTPPlaintext {
		hostMCPState = hostMCPPlaintextState{}
		return hostMCPState
	}

	idBytes := make([]byte, 8)
	tokBytes := make([]byte, 32)
	_, _ = rand.Read(idBytes)
	_, _ = rand.Read(tokBytes)

	mcpID := hex.EncodeToString(idBytes)
	token := hex.EncodeToString(tokBytes)
	sum := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(sum[:])

	var expiresAt time.Time
	if opts.MCPHTTPTTL > 0 {
		expiresAt = time.Now().Add(opts.MCPHTTPTTL)
	}

	hostMCPState = hostMCPPlaintextState{
		Enabled:    true,
		AllowWrite: opts.MCPHTTPWrite,
		AllowExec:  opts.AllowExec,
		MCPID:      mcpID,
		Token:      token,
		TokenHash:  tokenHash,
		ExpiresAt:  expiresAt,
	}
	return hostMCPState
}

func getHostMCPPlaintextState() hostMCPPlaintextState {
	hostMCPMu.RLock()
	defer hostMCPMu.RUnlock()
	return hostMCPState
}

func setHostMCPPlaintextRelaySupported(supported bool) {
	hostMCPMu.Lock()
	hostMCPState.RelayUnsupported = !supported
	hostMCPMu.Unlock()
}

func buildHostMCPHTTPInfoPayload(targetConn string) map[string]interface{} {
	st := getHostMCPPlaintextState()
	now := time.Now()
	expired := st.Enabled && !st.ExpiresAt.IsZero() && !now.Before(st.ExpiresAt)
	relaySupported := !st.RelayUnsupported
	active := st.Enabled && relaySupported && !st.Revoked && !expired

	res := map[string]interface{}{
		"type":            "control",
		"action":          "mcp_http_info",
		"enabled":         active,
		"configured":      st.Enabled,
		"relay_supported": relaySupported,
		"revoked":         st.Revoked,
		"expired":         expired,
	}
	if targetConn != "" {
		res["target_conn"] = targetConn
	}
	if active {
		res["mcp_id"] = st.MCPID
		res["token"] = st.Token
		res["composite_token"] = mcpPlaintextTokenPrefix + st.MCPID + "." + st.Token
		res["allow_write"] = st.AllowWrite
		res["allow_exec"] = st.AllowExec
		if !st.ExpiresAt.IsZero() {
			res["expires_at"] = st.ExpiresAt.UTC().Format(time.RFC3339)
			rem := int(time.Until(st.ExpiresAt).Seconds())
			if rem < 0 {
				rem = 0
			}
			res["ttl_seconds"] = rem
		} else {
			res["expires_at"] = ""
			res["ttl_seconds"] = 0
		}
	}
	return res
}

func revokeHostMCPPlaintext() {
	hostMCPMu.Lock()
	hostMCPState.Revoked = true
	hostMCPState.Token = ""
	hostMCPState.TokenHash = ""
	hostMCPMu.Unlock()
}

func resetHostMCPPlaintext() {
	hostMCPMu.Lock()
	hostMCPState = hostMCPPlaintextState{}
	hostMCPMu.Unlock()
}

func resolveConfinedWorkDir(workDir string) (string, error) {
	if workDir == "" {
		return "", fmt.Errorf("workspace directory not initialized")
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("invalid workspace root")
	}
	resolved, err := evalSymlinksForTarget(absWorkDir)
	if err != nil {
		return "", fmt.Errorf("invalid workspace root: %w", err)
	}
	return resolved, nil
}

func isSameLocalPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// sanitizePathConfined always confines a path to hostWorkDir (even if global
// --sandbox is false) and rejects internal rmte runtime files.
func sanitizePathConfined(reqPath string) (string, error) {
	return sanitizePathConfinedTo(hostWorkDir, reqPath)
}

func sanitizePathConfinedTo(workDir, reqPath string) (string, error) {
	resolvedRoot, err := resolveConfinedWorkDir(workDir)
	if err != nil {
		return "", err
	}
	cleaned := filepath.Clean(reqPath)
	if cleaned == "." || cleaned == "" {
		cleaned = ""
	}
	var absPath string
	if filepath.IsAbs(cleaned) {
		absPath = cleaned
	} else {
		absPath = filepath.Join(resolvedRoot, cleaned)
	}
	absPath, err = filepath.Abs(absPath)
	if err != nil {
		return "", fmt.Errorf("invalid path")
	}
	resolvedTarget, err := evalSymlinksForTarget(absPath)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	allowed, err := isSubPath(resolvedRoot, resolvedTarget)
	if err != nil || !allowed {
		return "", fmt.Errorf("access denied: path escapes workspace root (%s)", resolvedRoot)
	}
	if isInternalRmteFile(resolvedTarget) {
		return "", fmt.Errorf("access denied: internal RMTE runtime file")
	}
	return resolvedTarget, nil
}

func allowedPlaintextMCPTools(st hostMCPPlaintextState) []mcpTool {
	all := getMCPToolsList()
	allowed := map[string]bool{
		"rmte_get_info":   true,
		"rmte_list_files": true,
		"rmte_read_file":  true,
	}
	if st.AllowWrite {
		allowed["rmte_write_file"] = true
		allowed["rmte_mkdir"] = true
		allowed["rmte_rename_file"] = true
		allowed["rmte_delete_file"] = true
	}
	if st.AllowExec {
		allowed["rmte_exec"] = true
		allowed["rmte_reset_ai_tab"] = true
	}
	out := make([]mcpTool, 0, len(allowed))
	for _, tool := range all {
		if allowed[tool.Name] {
			out = append(out, tool)
		}
	}
	return out
}

func isPlaintextMCPToolAllowed(st hostMCPPlaintextState, name string) bool {
	switch name {
	case "rmte_get_info", "rmte_list_files", "rmte_read_file":
		return true
	case "rmte_write_file", "rmte_mkdir", "rmte_rename_file", "rmte_delete_file":
		return st.AllowWrite
	case "rmte_exec", "rmte_reset_ai_tab":
		return st.AllowExec
	default:
		return false
	}
}

func sendMCPPlaintextReply(conn botTransport, reqID string, status int, body []byte) {
	if conn == nil {
		return
	}
	if len(body) > mcpPlaintextMaxRespBytes {
		status = http.StatusInternalServerError
		body = []byte(`{"error":"MCP response exceeds 4 MB safety limit"}`)
	}
	frame, err := json.Marshal(map[string]interface{}{
		"type":   mcpPlaintextRespType,
		"req_id": reqID,
		"status": status,
		"body":   string(body),
	})
	if err != nil {
		return
	}
	// Send as raw TextMessage (not WriteJSON) so it stays on the separate
	// relay-visible MCP channel and never uses hostCtl's E2EE session key.
	_ = conn.WriteMessage(websocket.TextMessage, frame)
}

// tryHandleHostMCPPlaintext checks whether a text frame from the relay is an
// incoming mcp_plaintext_req. Returns true if consumed (including fail-closed drops).
func tryHandleHostMCPPlaintext(conn botTransport, raw []byte) bool {
	return tryHandleHostMCPPlaintextWithState(conn, raw, getHostMCPPlaintextState(), hostWorkDir)
}

func tryHandleHostMCPPlaintextWithState(conn botTransport, raw []byte, st hostMCPPlaintextState, workDir string) bool {
	if !strings.Contains(string(raw), mcpPlaintextReqType) {
		return false
	}
	var env struct {
		Type  string `json:"type"`
		ReqID string `json:"req_id"`
		Token string `json:"token"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != mcpPlaintextReqType {
		return false
	}

	if !st.Enabled {
		// Fail-closed: a relay cannot activate MCP plaintext on a host that did not opt in.
		log.Printf("[Security] Dropped unexpected mcp_plaintext_req (MCP HTTP plaintext is disabled)")
		return true
	}

	go func() {
		if st.Revoked || st.Token == "" || subtle.ConstantTimeCompare([]byte(env.Token), []byte(st.Token)) != 1 {
			sendMCPPlaintextReply(conn, env.ReqID, http.StatusUnauthorized, []byte(`{"error":"unauthorized or revoked MCP token"}`))
			return
		}
		if !st.ExpiresAt.IsZero() && time.Now().After(st.ExpiresAt) {
			sendMCPPlaintextReply(conn, env.ReqID, http.StatusUnauthorized, []byte(`{"error":"MCP token expired"}`))
			return
		}
		status, respBody := executeHostMCPPlaintextJSONRPCWithDir(conn, st, workDir, []byte(env.Body))
		sendMCPPlaintextReply(conn, env.ReqID, status, respBody)
	}()
	return true
}

func executeHostMCPPlaintextJSONRPC(conn botTransport, st hostMCPPlaintextState, body []byte) (int, []byte) {
	return executeHostMCPPlaintextJSONRPCWithDir(conn, st, hostWorkDir, body)
}

func executeHostMCPPlaintextJSONRPCWithDir(conn botTransport, st hostMCPPlaintextState, workDir string, body []byte) (int, []byte) {
	var req mcpRequest
	if err := json.Unmarshal(body, &req); err != nil {
		b, _ := json.Marshal(mcpResponse{
			JSONRPC: "2.0",
			ID:      nil,
			Error:   &mcpError{Code: -32700, Message: "Parse error: " + err.Error()},
		})
		return http.StatusBadRequest, b
	}

	// JSON-RPC notifications have no ID and expect 202 Accepted with empty body.
	if strings.HasPrefix(req.Method, "notifications/") {
		return http.StatusAccepted, nil
	}

	var resp mcpResponse
	resp.JSONRPC = "2.0"
	resp.ID = req.ID

	switch req.Method {
	case "initialize":
		modeDesc := "read-only"
		if st.AllowWrite && st.AllowExec {
			modeDesc = "read/write + exec"
		} else if st.AllowWrite {
			modeDesc = "read/write"
		} else if st.AllowExec {
			modeDesc = "read + exec"
		}
		resp.Result = map[string]interface{}{
			"protocolVersion": "2025-03-26",
			"capabilities": map[string]interface{}{
				"tools": map[string]interface{}{},
			},
			"serverInfo": map[string]interface{}{
				"name":    "rmte-mcp-plaintext",
				"version": appVersion,
			},
			"instructions": fmt.Sprintf("RMTE Relay-Plaintext MCP (%s). Workspace files are confined to the host working directory.", modeDesc),
		}

	case "ping":
		resp.Result = map[string]interface{}{}

	case "tools/list":
		resp.Result = map[string]interface{}{
			"tools": allowedPlaintextMCPTools(st),
		}

	case "tools/call":
		var params struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = &mcpError{Code: -32602, Message: "Invalid params: " + err.Error()}
			break
		}
		if !isPlaintextMCPToolAllowed(st, params.Name) {
			logEvent(conn, "MCP_PLAINTEXT_DENIED", "via-relay-mcp", fmt.Sprintf("Denied tool %s (not enabled)", params.Name))
			resp.Result = mcpToolText(fmt.Sprintf("Tool %q is not enabled on this MCP plaintext endpoint.", params.Name), true)
			break
		}
		delete(params.Arguments, "mcp_token")
		resp.Result = runHostPlaintextMCPToolWithDir(conn, st, workDir, params.Name, params.Arguments)

	default:
		resp.Error = &mcpError{Code: -32601, Message: "Method not found: " + req.Method}
	}

	out, _ := json.Marshal(resp)
	return http.StatusOK, out
}

func runHostPlaintextMCPTool(conn botTransport, name string, args map[string]interface{}) mcpToolResult {
	return runHostPlaintextMCPToolWithDir(conn, getHostMCPPlaintextState(), hostWorkDir, name, args)
}

func runHostPlaintextMCPToolWithDir(conn botTransport, st hostMCPPlaintextState, workDir, name string, args map[string]interface{}) mcpToolResult {
	if args == nil {
		args = map[string]interface{}{}
	}
	logEvent(conn, "MCP_PLAINTEXT", "via-relay-mcp", fmt.Sprintf("Tool call: %s", name))

	switch name {
	case "rmte_get_info":
		hostname, _ := os.Hostname()
		wd := workDir
		if wd == "" {
			wd, _ = os.Getwd()
		}
		tabsMu.RLock()
		tabList := make([]map[string]interface{}, 0, len(tabs))
		for id, tab := range tabs {
			tabList = append(tabList, map[string]interface{}{
				"id":    int(id),
				"title": tab.Title,
				"is_ai": tab.IsAI,
			})
		}
		tabsMu.RUnlock()
		info := map[string]interface{}{
			"os":               runtime.GOOS,
			"arch":             runtime.GOARCH,
			"hostname":         hostname,
			"work_dir":         wd,
			"pid":              os.Getpid(),
			"version":          appVersion,
			"host_instance_id": getHostInstanceID(),
			"allow_exec":       st.AllowExec,
			"allow_write":      st.AllowWrite,
			"mcp_plaintext":    true,
			"tabs":             tabList,
		}
		b, _ := json.MarshalIndent(info, "", "  ")
		return mcpToolText(string(b), false)

	case "rmte_list_files":
		reqPath, _ := args["path"].(string)
		if reqPath == "" {
			reqPath = "."
		}
		absPath, err := sanitizePathConfinedTo(workDir, reqPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		entries, err := os.ReadDir(absPath)
		if err != nil {
			return mcpToolText(fmt.Sprintf("Failed to read directory: %v", err), true)
		}
		items := make([]map[string]interface{}, 0, len(entries))
		for _, e := range entries {
			if isInternalRmteFile(e.Name()) {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			items = append(items, map[string]interface{}{
				"name":   e.Name(),
				"is_dir": e.IsDir(),
				"size":   fi.Size(),
			})
		}
		sort.Slice(items, func(i, j int) bool {
			return items[i]["name"].(string) < items[j]["name"].(string)
		})
		b, _ := json.MarshalIndent(map[string]interface{}{
			"path":  absPath,
			"items": items,
		}, "", "  ")
		return mcpToolText(string(b), false)

	case "rmte_read_file":
		reqPath, _ := args["path"].(string)
		if reqPath == "" {
			return mcpToolText("path is required", true)
		}
		absPath, err := sanitizePathConfinedTo(workDir, reqPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		fi, err := os.Stat(absPath)
		if err != nil {
			return mcpToolText(fmt.Sprintf("Failed to stat file: %v", err), true)
		}
		if fi.IsDir() {
			return mcpToolText("path is a directory", true)
		}
		if fi.Size() > mcpPlaintextMaxRespBytes/2 {
			return mcpToolText(fmt.Sprintf("file too large for MCP plaintext read (%d bytes, limit %d)", fi.Size(), mcpPlaintextMaxRespBytes/2), true)
		}
		data, err := os.ReadFile(absPath)
		if err != nil {
			return mcpToolText(fmt.Sprintf("Failed to read file: %v", err), true)
		}
		return mcpToolText(string(data), false)

	case "rmte_write_file":
		reqPath, _ := args["path"].(string)
		content, hasContent := args["content"].(string)
		if reqPath == "" || !hasContent {
			return mcpToolText("path and content are required", true)
		}
		absPath, err := sanitizePathConfinedTo(workDir, reqPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0755); err != nil {
			return mcpToolText(fmt.Sprintf("Failed to create parent directory: %v", err), true)
		}
		if err := os.WriteFile(absPath, []byte(content), 0644); err != nil {
			return mcpToolText(fmt.Sprintf("Failed to write file: %v", err), true)
		}
		return mcpToolText(fmt.Sprintf("Wrote %d bytes to %s", len(content), absPath), false)

	case "rmte_mkdir":
		reqPath, _ := args["path"].(string)
		if reqPath == "" {
			return mcpToolText("path is required", true)
		}
		absPath, err := sanitizePathConfinedTo(workDir, reqPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		if err := os.MkdirAll(absPath, 0755); err != nil {
			return mcpToolText(fmt.Sprintf("Failed to create directory: %v", err), true)
		}
		return mcpToolText("Created directory: "+absPath, false)

	case "rmte_rename_file":
		oldPath, _ := args["old_path"].(string)
		newPath, _ := args["new_path"].(string)
		if oldPath == "" || newPath == "" {
			return mcpToolText("old_path and new_path are required", true)
		}
		absOld, err := sanitizePathConfinedTo(workDir, oldPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		absNew, err := sanitizePathConfinedTo(workDir, newPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		if err := prepareRenamePaths(absOld, absNew, false); err != nil {
			return mcpToolText(err.Error(), true)
		}
		if err := os.Rename(absOld, absNew); err != nil {
			return mcpToolText(fmt.Sprintf("Failed to rename: %v", err), true)
		}
		return mcpToolText(fmt.Sprintf("Renamed %s -> %s", absOld, absNew), false)

	case "rmte_delete_file":
		reqPath, _ := args["path"].(string)
		if reqPath == "" {
			return mcpToolText("path is required", true)
		}
		resolvedRoot, err := resolveConfinedWorkDir(workDir)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		absPath, err := sanitizePathConfinedTo(workDir, reqPath)
		if err != nil {
			return mcpToolText(err.Error(), true)
		}
		if isSameLocalPath(absPath, resolvedRoot) {
			return mcpToolText("cannot delete workspace root", true)
		}
		if err := os.RemoveAll(absPath); err != nil {
			return mcpToolText(fmt.Sprintf("Failed to delete: %v", err), true)
		}
		return mcpToolText("Deleted: "+absPath, false)

	case "rmte_reset_ai_tab":
		handleAIExecReset("via-relay-mcp", conn)
		return mcpToolText("Reset [AI] tab", false)

	case "rmte_exec":
		cmdStr, _ := args["command"].(string)
		if strings.TrimSpace(cmdStr) == "" {
			return mcpToolText("command is required", true)
		}
		timeoutSec := 60
		if ts, ok := args["timeout_seconds"].(float64); ok && int(ts) > 0 {
			timeoutSec = int(ts)
			if timeoutSec > 60 {
				timeoutSec = 60
			}
		}
		logEvent(conn, "SECURITY_AI_EXEC", "via-relay-mcp", fmt.Sprintf("MCP plaintext exec: %s", cmdStr))

		aiExecMutex.Lock()
		defer aiExecMutex.Unlock()

		_, tab, err := ensureAITab(conn)
		if err != nil {
			return mcpToolText(fmt.Sprintf("Failed to initialize [AI] tab: %v", err), true)
		}
		var stdout string
		var exitCode int
		if runtime.GOOS == "windows" {
			stdout, exitCode, err = executeAICommandWindows(tab, cmdStr, timeoutSec)
		} else {
			stdout, exitCode, err = executeAICommand(tab, cmdStr, timeoutSec)
		}
		if err != nil {
			return mcpToolText(fmt.Sprintf("%s\n[exit_code=%d, error=%v]", stdout, exitCode, err), true)
		}
		return mcpToolText(fmt.Sprintf("%s\n[exit_code=%d]", stdout, exitCode), exitCode != 0)

	default:
		return mcpToolText("Unknown tool: "+name, true)
	}
}
