package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func callMCPTool(t *testing.T, bot *BotClient, tools []mcpTool, id int, name string, args map[string]interface{}) mcpToolResult {
	t.Helper()
	params, err := json.Marshal(map[string]interface{}{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		t.Fatalf("marshal %s params: %v", name, err)
	}
	resp := handleMCPRequest(mcpRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  "tools/call",
		Params:  params,
	}, bot, tools)
	if resp == nil || resp.Error != nil {
		t.Fatalf("%s returned JSON-RPC error: %+v", name, resp)
	}
	res, ok := resp.Result.(mcpToolResult)
	if !ok {
		t.Fatalf("%s returned unexpected result type %T", name, resp.Result)
	}
	return res
}

func TestMCPEndToEndRelayHostBotRoundTrip(t *testing.T) {
	origCfg := serverCfg
	origHostWorkDir := hostWorkDir
	origHostSandbox := hostSandbox
	origHostCtl := hostCtl
	origHostConn := getHostConn()
	origOpts := getHostOptions()
	origBuf := getMaxBufferSize()
	t.Cleanup(func() {
		serverCfg = origCfg
		hostWorkDir = origHostWorkDir
		hostSandbox = origHostSandbox
		hostCtl = origHostCtl
		setHostConn(origHostConn)
		setHostOptions(origOpts)
		setMaxBufferSize(origBuf)
		sessionMu.Lock()
		sessions = make(map[string]*Session)
		sessionMu.Unlock()
	})

	workDir := t.TempDir()
	if canonical, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = canonical
	}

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

	relaySrv := httptest.NewServer(http.HandlerFunc(handleWS))
	defer relaySrv.Close()
	wsURL := "ws" + strings.TrimPrefix(relaySrv.URL, "http")

	sessionID := "e2emcp"
	password := "integration-pass-123"
	keys, err := deriveSessionKeys(password, sessionID)
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	hostWorkDir = filepath.ToSlash(workDir)
	hostSandbox = true
	setMaxBufferSize(2 * 1024 * 1024)
	setHostOptions(HostOptions{
		AllowExec: true,
		Sandbox:   true,
		Buffer:    2,
		MaxChat:   10,
	})

	rawHost, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("host dial: %v", err)
	}
	defer rawHost.Close()

	hostConn := &SafeConn{Conn: rawHost}
	if err := hostConn.WriteJSON(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       sessionID,
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
		"buffer":           2,
		"host_instance_id": getHostInstanceID(),
	}); err != nil {
		t.Fatalf("host auth write: %v", err)
	}
	var hostAuthResp map[string]interface{}
	if err := hostConn.ReadJSON(&hostAuthResp); err != nil || hostAuthResp["type"] != "auth_success" {
		t.Fatalf("host auth failed: err=%v resp=%+v", err, hostAuthResp)
	}

	hostCtl = newCtlChannel(aesGCM, sessionID, true)
	hostConn.ctl = hostCtl
	setHostConn(hostConn)
	announceHostEpoch(hostConn)

	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for {
			mt, data, err := hostConn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.BinaryMessage {
				if len(data) > 0 && data[0] == dataChannelTabID {
					tid, plaintext, derr := decryptDataChannel(dirToHost, data)
					if derr == nil {
						handleDataChannelWrite(tid, plaintext, hostConn)
					}
				}
				continue
			}
			if mt == websocket.TextMessage {
				ctrl, ok := hostAcceptControl(hostConn, data)
				if !ok {
					continue
				}
				action, _ := ctrl["action"].(string)
				targetConn, _ := ctrl["target_conn"].(string)
				switch action {
				case ctlHelloAction:
					_ = hostConn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      ctlHelloAction,
						"target_conn": targetConn,
					})
				case "req_dir":
					reqPath, _ := ctrl["path"].(string)
					go handleReqDir(reqPath, targetConn, hostConn)
				case "req_read_file":
					reqPath, _ := ctrl["path"].(string)
					go handleReqReadFile(reqPath, targetConn, ctrlTransferID(ctrl), hostConn)
				case "prepare_save", "prepare_upload":
					reqPath, _ := ctrl["path"].(string)
					go handlePrepareSave(reqPath, targetConn, ctrlTransferID(ctrl), hostConn)
				case "create_dir":
					reqPath, _ := ctrl["path"].(string)
					go handleCreateDir(reqPath, targetConn, hostConn)
				case "rename_file":
					oldPath, _ := ctrl["old_path"].(string)
					newPath, _ := ctrl["new_path"].(string)
					go handleRenameFile(oldPath, newPath, targetConn, hostConn)
				case "delete_file":
					reqPath, _ := ctrl["path"].(string)
					go handleDeleteFile(reqPath, targetConn, hostConn)
				case "ai_exec":
					go handleAIExec(ctrl, hostConn)
				case "ai_exec_reset":
					go handleAIExecReset(targetConn, hostConn)
				case "ai_get_info":
					handleAIGetInfo(targetConn, hostConn)
				}
			}
		}
	}()
	defer func() {
		_ = rawHost.Close()
		<-hostDone
		handleAIExecReset("", nil)
	}()

	bot, err := newBotClient(wsURL, sessionID, password, "e2e-mcp-bot", false)
	if err != nil {
		t.Fatalf("newBotClient: %v", err)
	}
	defer bot.Close()

	tools := getMCPToolsList()

	// 1. rmte_get_info verifies host_instance_id
	infoRes := callMCPTool(t, bot, tools, 1, "rmte_get_info", map[string]interface{}{})
	if infoRes.IsError || !strings.Contains(infoRes.Content[0].Text, getHostInstanceID()) {
		t.Fatalf("rmte_get_info unexpected: %+v", infoRes)
	}

	// 2. rmte_mkdir creates nested directory
	mkdirRes := callMCPTool(t, bot, tools, 2, "rmte_mkdir", map[string]interface{}{"path": "nested/sub"})
	if mkdirRes.IsError {
		t.Fatalf("rmte_mkdir failed: %+v", mkdirRes)
	}

	// 3. rmte_write_file writes text file over Tab 255
	wantText := "line 1\nline 2 from MCP\n"
	writeRes := callMCPTool(t, bot, tools, 3, "rmte_write_file", map[string]interface{}{
		"path":    "nested/sub/hello.txt",
		"content": wantText,
	})
	if writeRes.IsError {
		t.Fatalf("rmte_write_file failed: %+v", writeRes)
	}

	// 4. rmte_upload_file & rmte_download_file round-trip binary bytes
	localDir := t.TempDir()
	localSrc := filepath.Join(localDir, "src.bin")
	wantBin := []byte{0x00, 0x01, 0x7f, 0x80, 0xff, 'r', 'm', 't', 'e'}
	if err := os.WriteFile(localSrc, wantBin, 0644); err != nil {
		t.Fatal(err)
	}
	upRes := callMCPTool(t, bot, tools, 4, "rmte_upload_file", map[string]interface{}{
		"local_path":  localSrc,
		"remote_path": "nested/sub/data.bin",
	})
	if upRes.IsError {
		t.Fatalf("rmte_upload_file failed: %+v", upRes)
	}
	localDst := filepath.Join(localDir, "dst.bin")
	dlRes := callMCPTool(t, bot, tools, 5, "rmte_download_file", map[string]interface{}{
		"remote_path": "nested/sub/data.bin",
		"local_path":  localDst,
	})
	if dlRes.IsError {
		t.Fatalf("rmte_download_file failed: %+v", dlRes)
	}
	gotBin, err := os.ReadFile(localDst)
	if err != nil || !bytes.Equal(gotBin, wantBin) {
		t.Fatalf("downloaded bytes mismatch: err=%v got=%v want=%v", err, gotBin, wantBin)
	}

	// 5. rmte_list_files on nested directory and symlinked directory
	listRes := callMCPTool(t, bot, tools, 6, "rmte_list_files", map[string]interface{}{"path": "nested/sub"})
	if listRes.IsError || !strings.Contains(listRes.Content[0].Text, "hello.txt") || !strings.Contains(listRes.Content[0].Text, "data.bin") {
		t.Fatalf("rmte_list_files nested/sub unexpected: %+v", listRes)
	}

	symlinkPath := filepath.Join(workDir, "public_html")
	if err := os.Symlink(filepath.Join(workDir, "nested", "sub"), symlinkPath); err == nil {
		// Also create a broken symlink inside nested/sub to ensure listing doesn't fail
		_ = os.Symlink(filepath.Join(workDir, "nonexistent_target"), filepath.Join(workDir, "nested", "sub", "broken_link"))

		symListRes := callMCPTool(t, bot, tools, 7, "rmte_list_files", map[string]interface{}{"path": "public_html"})
		if symListRes.IsError || !strings.Contains(symListRes.Content[0].Text, "hello.txt") {
			t.Fatalf("rmte_list_files symlinked public_html failed: %+v", symListRes)
		}
		rootListRes := callMCPTool(t, bot, tools, 8, "rmte_list_files", map[string]interface{}{"path": "."})
		if rootListRes.IsError || !strings.Contains(rootListRes.Content[0].Text, "DIR     0           public_html") {
			t.Fatalf("expected symlinked public_html to appear as DIR in root listing: %+v", rootListRes)
		}
	}

	// 6. rmte_read_file reads back text file
	readRes := callMCPTool(t, bot, tools, 9, "rmte_read_file", map[string]interface{}{"path": "nested/sub/hello.txt"})
	if readRes.IsError || readRes.Content[0].Text != wantText {
		t.Fatalf("rmte_read_file mismatch: %+v", readRes)
	}

	// 7. rmte_rename_file & rmte_delete_file
	renRes := callMCPTool(t, bot, tools, 10, "rmte_rename_file", map[string]interface{}{
		"old_path": "nested/sub/hello.txt",
		"new_path": "nested/sub/renamed.txt",
	})
	if renRes.IsError {
		t.Fatalf("rmte_rename_file failed: %+v", renRes)
	}
	readRenamed := callMCPTool(t, bot, tools, 11, "rmte_read_file", map[string]interface{}{"path": "nested/sub/renamed.txt"})
	if readRenamed.IsError || readRenamed.Content[0].Text != wantText {
		t.Fatalf("rmte_read_file renamed mismatch: %+v", readRenamed)
	}
	delRes := callMCPTool(t, bot, tools, 12, "rmte_delete_file", map[string]interface{}{"path": "nested/sub/renamed.txt"})
	if delRes.IsError {
		t.Fatalf("rmte_delete_file failed: %+v", delRes)
	}
	// Missing file should return fast fm_error with transfer_id and stage, not time out
	startMissing := time.Now()
	missingRes := callMCPTool(t, bot, tools, 13, "rmte_read_file", map[string]interface{}{"path": "nested/sub/renamed.txt"})
	if !missingRes.IsError || time.Since(startMissing) > 5*time.Second || !strings.Contains(missingRes.Content[0].Text, "stage=") {
		t.Fatalf("expected fast stage-annotated error for deleted file, got (%v): %+v", time.Since(startMissing), missingRes)
	}

	// 8. rmte_exec normal, tab: "new", timeout recovery, and rmte_reset_ai_tab
	execRes := callMCPTool(t, bot, tools, 14, "rmte_exec", map[string]interface{}{"command": "echo RMTE_INT_OK"})
	if execRes.IsError || !strings.Contains(execRes.Content[0].Text, "RMTE_INT_OK") {
		t.Fatalf("rmte_exec failed: %+v", execRes)
	}
	tabNewRes := callMCPTool(t, bot, tools, 15, "rmte_exec", map[string]interface{}{"command": "echo RMTE_TAB_NEW", "tab": "new"})
	if tabNewRes.IsError || !strings.Contains(tabNewRes.Content[0].Text, "RMTE_TAB_NEW") {
		t.Fatalf("rmte_exec tab=new failed: %+v", tabNewRes)
	}

	hangCmd := "sleep 10"
	if runtime.GOOS == "windows" {
		hangCmd = "Start-Sleep -Seconds 10"
	}
	hangRes := callMCPTool(t, bot, tools, 16, "rmte_exec", map[string]interface{}{
		"command":         hangCmd,
		"timeout_seconds": 1,
	})
	if !hangRes.IsError || !strings.Contains(hangRes.Content[0].Text, "124") {
		t.Fatalf("expected timeout exit 124 for hung command, got: %+v", hangRes)
	}

	// Verify AI tab recovered for subsequent command
	afterHangRes := callMCPTool(t, bot, tools, 17, "rmte_exec", map[string]interface{}{"command": "echo RMTE_AFTER_HANG"})
	if afterHangRes.IsError || !strings.Contains(afterHangRes.Content[0].Text, "RMTE_AFTER_HANG") {
		t.Fatalf("expected AI tab recovery after timeout, got: %+v", afterHangRes)
	}

	// Reset AI tab explicitly and run one more command
	resetRes := callMCPTool(t, bot, tools, 18, "rmte_reset_ai_tab", map[string]interface{}{})
	if resetRes.IsError {
		t.Fatalf("rmte_reset_ai_tab failed: %+v", resetRes)
	}
	afterResetRes := callMCPTool(t, bot, tools, 19, "rmte_exec", map[string]interface{}{"command": "echo RMTE_AFTER_RESET"})
	if afterResetRes.IsError || !strings.Contains(afterResetRes.Content[0].Text, "RMTE_AFTER_RESET") {
		t.Fatalf("expected AI tab to work after reset, got: %+v", afterResetRes)
	}
}

func TestBotFileTransferStageDiagnosticsOnTimeout(t *testing.T) {
	if err := setupCrypto("stage-diag-secret"); err != nil {
		t.Fatal(err)
	}

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		var authMsg map[string]interface{}
		if err := raw.ReadJSON(&authMsg); err != nil {
			return
		}
		_ = raw.WriteJSON(map[string]interface{}{
			"type":       "auth_success",
			"session_id": "stagebox",
		})

		conn := &SafeConn{Conn: raw, ctl: newCtlChannel(aesGCM, "stagebox", true)}
		announceHostEpoch(conn)

		for {
			_, data, err := raw.ReadMessage()
			if err != nil {
				return
			}
			msg, ok := hostAcceptControl(conn, data)
			if !ok {
				continue
			}
			switch msg["action"] {
			case "req_read_file":
				// Send read_file_start, intentionally drop the Tab-255 binary payload
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "read_file_start",
					"target_conn": "bot",
					"transfer_id": ctrlTransferID(msg),
					"path":        msg["path"],
				})
			case "prepare_save":
				// Intentionally drop ready_for_data
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	bot, err := newBotClient(wsURL, "stagebox", "stage-diag-secret", "bot", false)
	if err != nil {
		t.Fatalf("newBotClient failed: %v", err)
	}
	defer bot.Close()

	bot.readTimeout = 150 * time.Millisecond
	bot.writeReadyTimeout = 150 * time.Millisecond

	// 1. ReadFile times out AFTER read_file_start -> stage must be read_file_start_received
	_, err = bot.ReadFile("tes.txt")
	if err == nil || !strings.Contains(err.Error(), "transfer_id=") || strings.Contains(err.Error(), "transfer_id=0") || !strings.Contains(err.Error(), "stage=read_file_start_received") {
		t.Fatalf("expected non-zero transfer_id and stage=read_file_start_received, got: %v", err)
	}

	// 2. WriteFile times out waiting for ready_for_data -> stage must be prepare_save_sent
	err = bot.WriteFile("probe.txt", []byte("hi"))
	if err == nil || !strings.Contains(err.Error(), "transfer_id=") || strings.Contains(err.Error(), "transfer_id=0") || !strings.Contains(err.Error(), "stage=prepare_save_sent") {
		t.Fatalf("expected non-zero transfer_id and stage=prepare_save_sent, got: %v", err)
	}
}
