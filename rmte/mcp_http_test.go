package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func startMCPPlaintextTestRelay(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	resetPollTestGlobals(t)
	serverCfg = &ServeConfig{
		Mode:       modeHybrid,
		Port:       0,
		WebPath:    "/",
		WSPath:     "/ws-rmte",
		MaxViewers: 50,
	}
	sessionMu.Lock()
	sessions = make(map[string]*Session)
	sessionMu.Unlock()
	mcpPlaintextMu.Lock()
	mcpPlaintextIndex = make(map[string]*Session)
	mcpPlaintextMu.Unlock()

	var wg sync.WaitGroup
	mux := http.NewServeMux()
	mux.HandleFunc(serverCfg.WSPath, func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		handleWS(w, r)
	})
	mux.HandleFunc(relayPollPrefixForWS(serverCfg.WSPath), handlePollHTTP)
	mux.HandleFunc(mcpPlaintextStaticPath, handleMCPPlaintextHTTP)
	mux.HandleFunc(mcpPlaintextPathPrefix, handleMCPPlaintextHTTP)

	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		sessionMu.RLock()
		for _, s := range sessions {
			s.Mutex.RLock()
			if s.Host != nil {
				_ = s.Host.Close()
			}
			s.Mutex.RUnlock()
		}
		sessionMu.RUnlock()
		srv.Close()
		wg.Wait()
	})
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + serverCfg.WSPath
	return srv, wsURL
}

func startMockMCPHost(t *testing.T, wsURL, transportMode string, opts HostOptions) (hostMCPPlaintextState, hostAuthResp, func()) {
	t.Helper()
	hostWorkDir = filepath.ToSlash(opts.Dir)
	hostSandbox = opts.Sandbox // intentionally keep false in tests to prove MCP path jail is always forced
	setHostOptions(opts)

	keys, err := deriveSessionKeys(opts.Pass, opts.ID)
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	st := initHostMCPPlaintext(opts)
	opts.DialURL = wsURL
	opts.PublicURL = wsURL
	conn, authResp, _, err := dialAndAuthHost(opts, opts.ID, keys.authToken, "inst-"+opts.ID, transportMode)
	if err != nil {
		t.Fatalf("dialAndAuthHost (%s): %v", transportMode, err)
	}
	hostCtl = newCtlChannel(getAESGCM(), authResp.SessionID, true)
	conn.setCtlChannel(hostCtl)
	setHostConn(conn)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage {
				if tryHandleHostMCPPlaintext(conn, data) {
					continue
				}
			}
		}
	}()

	stop := func() {
		_ = conn.Close()
		<-done
		resetHostMCPPlaintext()
	}
	return st, authResp, stop
}

func doMCPHTTPPost(t *testing.T, url, bearer string, payload interface{}) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, body
}

func TestMCPPlaintextCLIValidation(t *testing.T) {
	if _, err := parseShareOptions([]string{"--mcp-http-write"}); err == nil {
		t.Fatal("expected error when --mcp-http-write is set without --mcp-http-plaintext")
	}
	if _, err := parseShareOptions([]string{"--mcp-http-plaintext", "--mcp-http-ttl=-1m"}); err == nil {
		t.Fatal("expected error for negative --mcp-http-ttl")
	}
	opts, err := parseShareOptions([]string{"--mcp-http-plaintext", "--mcp-http-write", "--mcp-http-ttl=2h"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !opts.MCPHTTPPlaintext || !opts.MCPHTTPWrite || opts.MCPHTTPTTL != 2*time.Hour {
		t.Fatalf("unexpected parsed options: %+v", opts)
	}
}

func TestMCPPlaintextFailClosedWhenDisabled(t *testing.T) {
	resetHostMCPPlaintext()
	forged, _ := json.Marshal(map[string]interface{}{
		"type":   mcpPlaintextReqType,
		"req_id": "forged-1",
		"token":  "any",
		"body":   `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	})
	if consumed := tryHandleHostMCPPlaintext(nil, forged); !consumed {
		t.Fatal("expected disabled host to consume and drop forged mcp_plaintext_req fail-closed")
	}
}

func TestMCPPlaintextEndToEndWSReadOnlyAndSecurity(t *testing.T) {
	srv, wsURL := startMCPPlaintextTestRelay(t)

	root := t.TempDir()
	wsDir := filepath.Join(root, "workspace")
	if err := os.MkdirAll(wsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hello from workspace"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "rmte-secret.log"), []byte("internal log"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("outside secret"), 0644); err != nil {
		t.Fatal(err)
	}

	st, authResp, stop := startMockMCPHost(t, wsURL, pollTransportWS, HostOptions{
		ID:               "mcpws1",
		Pass:             "secretpass123",
		Buffer:           1,
		Dir:              wsDir,
		Sandbox:          false, // prove MCP plaintext still jails to wsDir
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     false,
		AllowExec:        false,
		MCPHTTPTTL:       time.Hour,
	})
	defer stop()

	if !authResp.MCPPlaintextEnabled || authResp.MCPPlaintextPath != mcpPlaintextPathPrefix+st.MCPID {
		t.Fatalf("unexpected authResp MCP fields: enabled=%v path=%q", authResp.MCPPlaintextEnabled, authResp.MCPPlaintextPath)
	}

	// Verify relay only stores hash, not raw token.
	sess := lookupMCPPlaintextSession(st.MCPID)
	if sess == nil || sess.MCPTokenHash != st.TokenHash || sess.MCPTokenHash == st.Token {
		t.Fatalf("relay session should store only sha256 hash of token")
	}

	bearerURL := srv.URL + authResp.MCPPlaintextPath

	// 1. Initialize via Authorization: Bearer
	status, body := doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]interface{}{},
	})
	if status != http.StatusOK {
		t.Fatalf("initialize status=%d body=%s", status, string(body))
	}
	if !strings.Contains(string(body), "rmte-mcp-plaintext") {
		t.Fatalf("unexpected initialize body: %s", string(body))
	}

	// 2. Notification returns 202 Accepted
	status, _ = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if status != http.StatusAccepted {
		t.Fatalf("expected 202 for notification, got %d", status)
	}

	// 3. tools/list returns strictly 3 read-only tools
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	if status != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%s", status, string(body))
	}
	var listResp struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 3 {
		t.Fatalf("expected 3 read-only tools, got %d: %+v", len(listResp.Result.Tools), listResp.Result.Tools)
	}

	// 4. Read workspace file via compat URL-token fallback (no Authorization header)
	compatURL := bearerURL + "/" + st.Token
	status, body = doMCPHTTPPost(t, compatURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"path": "hello.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "hello from workspace") {
		t.Fatalf("compat read failed: status=%d body=%s", status, string(body))
	}

	// 5. Path traversal escape is blocked even though global Sandbox=false
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"path": "../outside.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "access denied") {
		t.Fatalf("expected access denied for path traversal, got status=%d body=%s", status, string(body))
	}

	// 6. Internal rmte-*.log file is blocked
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"path": "rmte-secret.log"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "internal RMTE runtime file") {
		t.Fatalf("expected internal rmte file denial, got status=%d body=%s", status, string(body))
	}

	// 7. Write tool and exec tool are rejected in read-only mode
	for _, toolName := range []string{"rmte_write_file", "rmte_exec"} {
		status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      6,
			"method":  "tools/call",
			"params": map[string]interface{}{
				"name":      toolName,
				"arguments": map[string]interface{}{"path": "x.txt", "content": "x", "command": "echo hi"},
			},
		})
		if status != http.StatusOK || !strings.Contains(string(body), "not enabled") {
			t.Fatalf("expected tool %s to be denied, got status=%d body=%s", toolName, status, string(body))
		}
	}

	// 8. Wrong token returns 401 and eventually triggers 429 rate-limit
	var saw429 bool
	for i := 0; i < 8; i++ {
		stCode, _ := doMCPHTTPPost(t, bearerURL, "wrong-token", map[string]interface{}{
			"jsonrpc": "2.0", "id": 99, "method": "tools/list",
		})
		if stCode == http.StatusTooManyRequests {
			saw429 = true
			break
		}
		if stCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 or 429 on wrong token, got %d", stCode)
		}
	}
	if !saw429 {
		t.Fatal("expected repeated invalid MCP token probes to trigger HTTP 429")
	}
	resetMCPAuthLimiter()

	// 9. Host-side revoke immediately invalidates the previously valid token
	revokeHostMCPPlaintext()
	status, _ = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0", "id": 7, "method": "tools/list",
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 after host revoke, got %d", status)
	}
}

func TestMCPPlaintextEndToEndHTTPSPollingHostWithWrite(t *testing.T) {
	srv, wsURL := startMCPPlaintextTestRelay(t)
	wsDir := t.TempDir()

	st, authResp, stop := startMockMCPHost(t, wsURL, pollTransportHTTPS, HostOptions{
		ID:               "mcppoll1",
		Pass:             "pollpass123",
		Buffer:           1,
		Dir:              wsDir,
		Sandbox:          false,
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     true,
		AllowExec:        false,
		MCPHTTPTTL:       time.Hour,
	})
	defer stop()

	if !authResp.MCPPlaintextEnabled {
		t.Fatal("expected MCPPlaintextEnabled=true on HTTPS polling host")
	}

	bearerURL := srv.URL + authResp.MCPPlaintextPath

	// Write a file inside workspace
	status, body := doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name": "rmte_write_file",
			"arguments": map[string]interface{}{
				"path":    "notes/test.txt",
				"content": "written via polling host",
			},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "Wrote ") {
		t.Fatalf("write via polling host failed: status=%d body=%s", status, string(body))
	}

	// Read it back
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"path": "notes/test.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "written via polling host") {
		t.Fatalf("readback via polling host failed: status=%d body=%s", status, string(body))
	}

	// terminateSession must unregister mcp_id so further requests return 401
	if !terminateSession("mcppoll1") {
		t.Fatal("expected terminateSession to succeed")
	}
	status, _ = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0", "id": 3, "method": "tools/list",
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 after terminateSession, got %d", status)
	}
}

func startIsolatedMockMCPHost(t *testing.T, wsURL, transportMode string, opts HostOptions) (*hostMCPPlaintextState, hostAuthResp, func()) {
	t.Helper()

	keys, err := deriveSessionKeys(opts.Pass, opts.ID)
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	st := initHostMCPPlaintext(opts)
	localState := st
	var localMu sync.RWMutex
	workDir := filepath.ToSlash(opts.Dir)

	opts.DialURL = wsURL
	opts.PublicURL = wsURL
	conn, authResp, _, err := dialAndAuthHost(opts, opts.ID, keys.authToken, "inst-"+opts.ID, transportMode)
	if err != nil {
		t.Fatalf("dialAndAuthHost (%s): %v", transportMode, err)
	}
	ctl := newCtlChannel(getAESGCM(), authResp.SessionID, true)
	conn.setCtlChannel(ctl)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage {
				localMu.RLock()
				cur := localState
				localMu.RUnlock()
				if tryHandleHostMCPPlaintextWithState(conn, data, cur, workDir) {
					continue
				}
			}
		}
	}()

	stop := func() {
		_ = conn.Close()
		<-done
	}
	return &localState, authResp, stop
}

func TestMCPPlaintextStaticSingleEndpointMultiHost(t *testing.T) {
	srv, wsURL := startMCPPlaintextTestRelay(t)

	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirA, "a.txt"), []byte("only-in-host-A"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "b.txt"), []byte("only-in-host-B"), 0644); err != nil {
		t.Fatal(err)
	}

	// Host A: WebSocket, read-only
	stA, _, stopA := startIsolatedMockMCPHost(t, wsURL, pollTransportWS, HostOptions{
		ID:               "statica1",
		Pass:             "pass-host-a",
		Buffer:           1,
		Dir:              dirA,
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     false,
		AllowExec:        false,
		MCPHTTPTTL:       time.Hour,
	})
	defer stopA()

	// Host B: HTTPS polling, read + write
	stB, _, stopB := startIsolatedMockMCPHost(t, wsURL, pollTransportHTTPS, HostOptions{
		ID:               "staticb1",
		Pass:             "pass-host-b",
		Buffer:           1,
		Dir:              dirB,
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     true,
		AllowExec:        false,
		MCPHTTPTTL:       time.Hour,
	})
	defer stopB()

	staticURL := srv.URL + mcpPlaintextStaticPath
	tokenA := mcpPlaintextTokenPrefix + stA.MCPID + "." + stA.Token
	tokenB := mcpPlaintextTokenPrefix + stB.MCPID + "." + stB.Token

	// 1. initialize without any token works directly on static endpoint
	status, body := doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]interface{}{},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "mcp_token") {
		t.Fatalf("static initialize failed: status=%d body=%s", status, string(body))
	}

	// 2. notifications/initialized returns 202 Accepted
	status, _ = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if status != http.StatusAccepted {
		t.Fatalf("expected 202 for static notification, got %d", status)
	}

	// 3. tools/list without token returns static catalog with mcp_token required on every tool
	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	if status != http.StatusOK {
		t.Fatalf("static tools/list failed: status=%d body=%s", status, string(body))
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string                 `json:"name"`
				InputSchema map[string]interface{} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &listResp); err != nil {
		t.Fatalf("unmarshal static tools/list: %v", err)
	}
	if len(listResp.Result.Tools) == 0 {
		t.Fatal("expected non-empty static tools list")
	}
	for _, tool := range listResp.Result.Tools {
		if tool.Name == "rmte_upload_file" || tool.Name == "rmte_download_file" {
			t.Fatalf("excluded tool %q should not appear in static list", tool.Name)
		}
		props, _ := tool.InputSchema["properties"].(map[string]interface{})
		if _, has := props["mcp_token"]; !has {
			t.Fatalf("tool %q missing mcp_token property in static schema", tool.Name)
		}
	}

	// 4. Route to Host A (WS read-only): read a.txt succeeds, read b.txt fails, write fails
	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"mcp_token": tokenA, "path": "a.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "only-in-host-A") {
		t.Fatalf("Host A read failed: status=%d body=%s", status, string(body))
	}

	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_write_file",
			"arguments": map[string]interface{}{"mcp_token": tokenA, "path": "nope.txt", "content": "x"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "not enabled") {
		t.Fatalf("expected Host A to reject write in read-only mode: status=%d body=%s", status, string(body))
	}

	// 5. Route to Host B (HTTPS polling read+write) via the SAME static URL
	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"mcp_token": tokenB, "path": "b.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "only-in-host-B") {
		t.Fatalf("Host B read failed: status=%d body=%s", status, string(body))
	}

	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_write_file",
			"arguments": map[string]interface{}{"mcp_token": tokenB, "path": "created.txt", "content": "via-static-mcp"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "Wrote ") {
		t.Fatalf("Host B write failed: status=%d body=%s", status, string(body))
	}

	// 6. Missing or invalid mcp_token returns clean JSON-RPC tool error (isError: true)
	status, body = doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_read_file",
			"arguments": map[string]interface{}{"path": "a.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "missing or invalid mcp_token") {
		t.Fatalf("expected missing mcp_token tool error: status=%d body=%s", status, string(body))
	}

	// 7. Wrong token triggers rate-limit (429) on repeated probes
	var saw429 bool
	badToken := mcpPlaintextTokenPrefix + stA.MCPID + ".00000000000000000000000000000000"
	for i := 0; i < 8; i++ {
		code, _ := doMCPHTTPPost(t, staticURL, "", map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      100 + i,
			"method":  "tools/call",
			"params": map[string]interface{}{
				"name":      "rmte_get_info",
				"arguments": map[string]interface{}{"mcp_token": badToken},
			},
		})
		if code == http.StatusTooManyRequests {
			saw429 = true
			break
		}
	}
	if !saw429 {
		t.Fatal("expected repeated invalid composite mcp_token probes to trigger HTTP 429")
	}
}

func TestMCPPlaintextCollisionRejected(t *testing.T) {
	_, wsURL := startMCPPlaintextTestRelay(t)
	dir1 := t.TempDir()

	st1, _, stop1 := startIsolatedMockMCPHost(t, wsURL, pollTransportWS, HostOptions{
		ID:               "colhost1",
		Pass:             "pass-col-1",
		Buffer:           1,
		Dir:              dir1,
		MCPHTTPPlaintext: true,
		MCPHTTPTTL:       time.Hour,
	})
	defer stop1()

	// Attempt to register a second distinct session using Host 1's exact mcp_id.
	// Relay must reject with HTTP 409 / error and preserve Host 1's routing.
	hostMCPMu.Lock()
	hostMCPState = hostMCPPlaintextState{
		Enabled:   true,
		MCPID:     st1.MCPID,
		Token:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		TokenHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	hostMCPMu.Unlock()
	defer resetHostMCPPlaintext()

	keys2, err := deriveSessionKeys("pass-col-2", "colhost2")
	if err != nil {
		t.Fatal(err)
	}
	opts2 := HostOptions{
		DialURL:          wsURL,
		PublicURL:        wsURL,
		ID:               "colhost2",
		Pass:             "pass-col-2",
		Buffer:           1,
		MCPHTTPPlaintext: true,
	}
	if _, _, _, err := dialAndAuthHost(opts2, "colhost2", keys2.authToken, "inst-col2", pollTransportWS); err == nil {
		t.Fatal("expected WS host with colliding mcp_id to be rejected")
	}
	if _, _, _, err := dialAndAuthHost(opts2, "colhost2", keys2.authToken, "inst-col2", pollTransportHTTPS); err == nil {
		t.Fatal("expected HTTPS poll host with colliding mcp_id to be rejected")
	}

	// Host 1 must still own st1.MCPID in mcpPlaintextIndex.
	cur := lookupMCPPlaintextSession(st1.MCPID)
	if cur == nil || cur.ID != "colhost1" {
		t.Fatalf("expected colhost1 to keep ownership of mcp_id, got %+v", cur)
	}
}

func TestMCPPlaintextCORSTightened(t *testing.T) {
	srv, _ := startMCPPlaintextTestRelay(t)
	staticURL := srv.URL + mcpPlaintextStaticPath

	// Disallowed cross-origin preflight must return 403 and no wildcard ACAO.
	req, _ := http.NewRequest(http.MethodOptions, staticURL, nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed CORS preflight, got %d", resp.StatusCode)
	}
	if acao := resp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("expected empty Access-Control-Allow-Origin for disallowed origin, got %q", acao)
	}

	// Disallowed cross-origin POST must not emit Access-Control-Allow-Origin: *.
	postReq, _ := http.NewRequest(http.MethodPost, staticURL, bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Origin", "https://evil.example")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if acao := postResp.Header.Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("expected no Access-Control-Allow-Origin for disallowed POST origin, got %q", acao)
	}

	// Same-origin preflight (matching srv.URL) is permitted with reflected origin (never '*').
	okReq, _ := http.NewRequest(http.MethodOptions, staticURL, nil)
	okReq.Header.Set("Origin", srv.URL)
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 for same-origin preflight, got %d", okResp.StatusCode)
	}
	if acao := okResp.Header.Get("Access-Control-Allow-Origin"); acao != srv.URL {
		t.Fatalf("expected reflected origin %q, got %q", srv.URL, acao)
	}
}

func TestMCPPlaintextHostInfoControlPayload(t *testing.T) {
	resetHostMCPPlaintext()
	t.Cleanup(resetHostMCPPlaintext)

	// Disabled state
	p := buildHostMCPHTTPInfoPayload("conn-1")
	if p["action"] != "mcp_http_info" || p["enabled"] != false || p["configured"] != false {
		t.Fatalf("expected disabled payload, got %#v", p)
	}
	if _, hasToken := p["token"]; hasToken {
		t.Fatalf("disabled payload must not contain token")
	}

	// Enabled read-only + write + exec
	st := initHostMCPPlaintext(HostOptions{
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     true,
		AllowExec:        true,
		MCPHTTPTTL:       2 * time.Hour,
	})
	p = buildHostMCPHTTPInfoPayload("conn-2")
	if p["enabled"] != true || p["target_conn"] != "conn-2" {
		t.Fatalf("expected enabled payload for conn-2, got %#v", p)
	}
	if p["mcp_id"] != st.MCPID || p["token"] != st.Token {
		t.Fatalf("expected matching mcp_id/token, got %#v", p)
	}
	wantComposite := mcpPlaintextTokenPrefix + st.MCPID + "." + st.Token
	if p["composite_token"] != wantComposite {
		t.Fatalf("expected composite_token=%q, got %#v", wantComposite, p["composite_token"])
	}
	if p["allow_write"] != true || p["allow_exec"] != true {
		t.Fatalf("expected allow_write and allow_exec true, got %#v", p)
	}
	if p["relay_supported"] != true {
		t.Fatalf("expected relay_supported=true, got %#v", p)
	}

	// Unsupported relay must strip token and mark enabled=false, relay_supported=false
	setHostMCPPlaintextRelaySupported(false)
	p = buildHostMCPHTTPInfoPayload("conn-2b")
	if p["enabled"] != false || p["configured"] != true || p["relay_supported"] != false {
		t.Fatalf("expected relay_supported=false payload, got %#v", p)
	}
	if _, hasToken := p["token"]; hasToken {
		t.Fatalf("unsupported relay payload must not expose token")
	}
	if _, hasComposite := p["composite_token"]; hasComposite {
		t.Fatalf("unsupported relay payload must not expose composite_token")
	}
	setHostMCPPlaintextRelaySupported(true)

	// Revoked state must strip token
	revokeHostMCPPlaintext()
	p = buildHostMCPHTTPInfoPayload("conn-3")
	if p["enabled"] != false || p["revoked"] != true {
		t.Fatalf("expected revoked payload, got %#v", p)
	}
	if _, hasToken := p["token"]; hasToken {
		t.Fatalf("revoked payload must not contain token")
	}
}

func TestMCPPlaintextWriteGuardsRenameDeleteRootAndEmptyList(t *testing.T) {
	srv, wsURL := startMCPPlaintextTestRelay(t)
	root := t.TempDir()
	wsDir := filepath.Join(root, "workspace")
	emptyDir := filepath.Join(wsDir, "empty")
	if err := os.MkdirAll(emptyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "src.txt"), []byte("source-content"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "dest.txt"), []byte("existing-dest"), 0644); err != nil {
		t.Fatal(err)
	}

	st, authResp, stop := startMockMCPHost(t, wsURL, pollTransportWS, HostOptions{
		ID:               "guard1",
		Pass:             "guardpass123",
		Buffer:           1,
		Dir:              wsDir,
		MCPHTTPPlaintext: true,
		MCPHTTPWrite:     true,
		MCPHTTPTTL:       time.Hour,
	})
	defer stop()

	bearerURL := srv.URL + authResp.MCPPlaintextPath

	// 1. Empty directory returns "items": [] (not null)
	status, body := doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_list_files",
			"arguments": map[string]interface{}{"path": "empty"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), `\"items\": []`) {
		t.Fatalf("expected empty items array [], got status=%d body=%s", status, string(body))
	}

	// 2. Rename onto existing destination MUST fail (no silent overwrite)
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_rename_file",
			"arguments": map[string]interface{}{"old_path": "src.txt", "new_path": "dest.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "destination already exists") {
		t.Fatalf("expected destination already exists error, got status=%d body=%s", status, string(body))
	}
	destBytes, err := os.ReadFile(filepath.Join(wsDir, "dest.txt"))
	if err != nil || string(destBytes) != "existing-dest" {
		t.Fatalf("existing destination was clobbered: err=%v content=%q", err, string(destBytes))
	}

	// 3. Rename to unused path succeeds
	status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_rename_file",
			"arguments": map[string]interface{}{"old_path": "src.txt", "new_path": "moved.txt"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "Renamed ") {
		t.Fatalf("expected rename to free target to succeed, got status=%d body=%s", status, string(body))
	}

	// 4. Delete workspace root ("." or parent-resolving ".") MUST be refused
	for _, rootArg := range []string{".", "empty/.."} {
		status, body = doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params": map[string]interface{}{
				"name":      "rmte_delete_file",
				"arguments": map[string]interface{}{"path": rootArg},
			},
		})
		if status != http.StatusOK || !strings.Contains(string(body), "cannot delete workspace root") {
			t.Fatalf("expected root deletion refusal for %q, got status=%d body=%s", rootArg, status, string(body))
		}
	}

	// 5. Symlinked workDir must also block root deletion (and still allow reads)
	symRoot := filepath.Join(root, "ws-link")
	if err := os.Symlink(wsDir, symRoot); err == nil {
		res := runHostPlaintextMCPToolWithDir(nil, st, symRoot, "rmte_delete_file", map[string]interface{}{"path": "."})
		if !res.IsError || !strings.Contains(res.Content[0].Text, "cannot delete workspace root") {
			t.Fatalf("expected symlinked root delete refusal, got %+v", res)
		}
		readRes := runHostPlaintextMCPToolWithDir(nil, st, symRoot, "rmte_read_file", map[string]interface{}{"path": "dest.txt"})
		if readRes.IsError || !strings.Contains(readRes.Content[0].Text, "existing-dest") {
			t.Fatalf("expected read inside symlinked workDir to work, got %+v", readRes)
		}
	}
}

func TestMCPPlaintextExecEndToEndWithAllowExec(t *testing.T) {
	srv, wsURL := startMCPPlaintextTestRelay(t)
	wsDir := t.TempDir()
	setMaxBufferSize(2 * 1024 * 1024)
	t.Cleanup(func() { handleAIExecReset("", nil) })

	st, authResp, stop := startMockMCPHost(t, wsURL, pollTransportWS, HostOptions{
		ID:               "execmcp1",
		Pass:             "execpass123",
		Buffer:           2,
		Dir:              wsDir,
		MCPHTTPPlaintext: true,
		AllowExec:        true,
		MCPHTTPTTL:       time.Hour,
	})
	defer stop()

	bearerURL := srv.URL + authResp.MCPPlaintextPath
	status, body := doMCPHTTPPost(t, bearerURL, st.Token, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]interface{}{
			"name":      "rmte_exec",
			"arguments": map[string]interface{}{"command": "echo mcp_http_exec_ok"},
		},
	})
	if status != http.StatusOK || !strings.Contains(string(body), "mcp_http_exec_ok") || !strings.Contains(string(body), "[exit_code=0]") {
		t.Fatalf("expected real rmte_exec output + exit_code=0, got status=%d body=%s", status, string(body))
	}
}

func TestMCPPlaintextLimiterIsolatedFromSessionAuth(t *testing.T) {
	resetSessionAuthLimiter()
	resetMCPAuthLimiter()
	t.Cleanup(func() {
		resetSessionAuthLimiter()
		resetMCPAuthLimiter()
	})

	now := time.Unix(1700000000, 0)
	// Exhaust global MCP limiter cap (60/min across rotating IPs) and per-IP cap (30/min).
	for i := 0; i < sessionAuthIPPerMin; i++ {
		mcpAuthFailed("9.9.9.9", fmt.Sprintf("mcpid-%d", i), now)
	}
	for i := 0; i < sessionAuthGlobalPerMin-sessionAuthIPPerMin; i++ {
		mcpAuthFailed(fmt.Sprintf("10.20.0.%d", i+1), "mcpid-x", now)
	}
	if ok, _ := mcpAuthAllowed("8.8.8.8", "mcpid-any", now); ok {
		t.Fatal("expected mcpAuthLimiter global cap to block new MCP probe")
	}

	// Regular E2EE session auth limiter MUST remain completely unaffected.
	if ok, _ := sessionAuthAllowed("9.9.9.9", "real-sess", now); !ok {
		t.Fatal("MCP HTTP probes from 9.9.9.9 must not throttle E2EE session auth for 9.9.9.9")
	}
	if ok, _ := sessionAuthAllowed("8.8.8.8", "real-sess", now); !ok {
		t.Fatal("global MCP HTTP probes must not exhaust global E2EE session auth quota")
	}
}
