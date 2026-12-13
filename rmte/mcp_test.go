package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMCPInitialize(t *testing.T) {
	tools := getMCPToolsList()
	req := mcpRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp == nil {
		t.Fatalf("expected response, got nil")
	}
	if resp.ID != 1 {
		t.Errorf("expected ID 1, got %v", resp.ID)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}

	resMap, ok := resp.Result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got: %T", resp.Result)
	}

	if resMap["protocolVersion"] != "2025-03-26" {
		t.Errorf("expected protocolVersion 2025-03-26, got %v", resMap["protocolVersion"])
	}

	instr, ok := resMap["instructions"].(string)
	if !ok || len(instr) == 0 {
		t.Errorf("expected instructions to be non-empty string, got %v", resMap["instructions"])
	}

	sInfo, ok := resMap["serverInfo"].(map[string]interface{})
	if !ok || sInfo["name"] != "rmte-mcp" {
		t.Errorf("expected serverInfo.name rmte-mcp, got %v", sInfo)
	}
}

func TestMCPToolAnnotationsSchema(t *testing.T) {
	tools := getMCPToolsList()
	data, err := json.Marshal(tools)
	if err != nil {
		t.Fatalf("failed to marshal tools: %v", err)
	}

	var rawTools []map[string]interface{}
	if err := json.Unmarshal(data, &rawTools); err != nil {
		t.Fatalf("failed to unmarshal tools JSON: %v", err)
	}

	toolMap := make(map[string]map[string]interface{})
	for _, tool := range rawTools {
		name, _ := tool["name"].(string)
		toolMap[name] = tool

		// Verification 1: title must NOT be at root level of Tool
		if _, hasRootTitle := tool["title"]; hasRootTitle {
			t.Errorf("tool %q has 'title' at root level, must only be inside 'annotations'", name)
		}

		// Verification 2: annotations object must exist
		ann, ok := tool["annotations"].(map[string]interface{})
		if !ok || ann == nil {
			t.Errorf("tool %q missing 'annotations' object", name)
			continue
		}

		// Verification 3: title must be inside annotations
		if title, ok := ann["title"].(string); !ok || title == "" {
			t.Errorf("tool %q missing or empty annotations.title", name)
		}

		// Verification 4: readOnlyHint, destructiveHint, openWorldHint must be explicitly present in JSON
		if _, ok := ann["readOnlyHint"].(bool); !ok {
			t.Errorf("tool %q missing readOnlyHint in JSON (must not be omitted)", name)
		}
		if _, ok := ann["destructiveHint"].(bool); !ok {
			t.Errorf("tool %q missing destructiveHint in JSON (must not be omitted)", name)
		}
		if _, ok := ann["openWorldHint"].(bool); !ok {
			t.Errorf("tool %q missing openWorldHint in JSON (must not be omitted)", name)
		}
	}

	// Verify specific semantics
	// rmte_read_file: readOnly=true, destructive=false, openWorld=false, idempotent=true
	if rf, ok := toolMap["rmte_read_file"]; ok {
		ann := rf["annotations"].(map[string]interface{})
		if ann["destructiveHint"] != false {
			t.Errorf("rmte_read_file destructiveHint expected false, got %v", ann["destructiveHint"])
		}
		if ann["readOnlyHint"] != true {
			t.Errorf("rmte_read_file readOnlyHint expected true, got %v", ann["readOnlyHint"])
		}
		if ann["openWorldHint"] != false {
			t.Errorf("rmte_read_file openWorldHint expected false, got %v", ann["openWorldHint"])
		}
		if ann["idempotentHint"] != true {
			t.Errorf("rmte_read_file idempotentHint expected true, got %v", ann["idempotentHint"])
		}
	}

	// rmte_exec: readOnly=false, destructive=true, openWorld=true, idempotent=false
	if exec, ok := toolMap["rmte_exec"]; ok {
		ann := exec["annotations"].(map[string]interface{})
		if ann["destructiveHint"] != true {
			t.Errorf("rmte_exec destructiveHint expected true, got %v", ann["destructiveHint"])
		}
		if ann["readOnlyHint"] != false {
			t.Errorf("rmte_exec readOnlyHint expected false, got %v", ann["readOnlyHint"])
		}
		if ann["openWorldHint"] != true {
			t.Errorf("rmte_exec openWorldHint expected true, got %v", ann["openWorldHint"])
		}
		if ann["idempotentHint"] != false {
			t.Errorf("rmte_exec idempotentHint expected false, got %v", ann["idempotentHint"])
		}
	}

	// rmte_write_file: openWorld=false, idempotent=true, destructive=true
	if wf, ok := toolMap["rmte_write_file"]; ok {
		ann := wf["annotations"].(map[string]interface{})
		if ann["openWorldHint"] != false {
			t.Errorf("rmte_write_file openWorldHint expected false, got %v", ann["openWorldHint"])
		}
		if ann["idempotentHint"] != true {
			t.Errorf("rmte_write_file idempotentHint expected true, got %v", ann["idempotentHint"])
		}
	}

	// rmte_download_file: openWorld=true (writes locally), readOnly=true (on remote)
	if df, ok := toolMap["rmte_download_file"]; ok {
		ann := df["annotations"].(map[string]interface{})
		if ann["openWorldHint"] != true {
			t.Errorf("rmte_download_file openWorldHint expected true, got %v", ann["openWorldHint"])
		}
		if ann["readOnlyHint"] != true {
			t.Errorf("rmte_download_file readOnlyHint expected true, got %v", ann["readOnlyHint"])
		}
	}
}

func TestMCPPing(t *testing.T) {
	tools := getMCPToolsList()
	req := mcpRequest{
		JSONRPC: "2.0",
		ID:      "ping-123",
		Method:  "ping",
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp == nil {
		t.Fatalf("expected response, got nil")
	}
	if resp.ID != "ping-123" {
		t.Errorf("expected ID ping-123, got %v", resp.ID)
	}
}

func TestMCPToolsList(t *testing.T) {
	tools := getMCPToolsList()
	req := mcpRequest{
		JSONRPC: "2.0",
		ID:      2,
		Method:  "tools/list",
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp == nil {
		t.Fatalf("expected response, got nil")
	}

	resMap, ok := resp.Result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got: %T", resp.Result)
	}

	toolList, ok := resMap["tools"].([]mcpTool)
	if !ok {
		t.Fatalf("expected []mcpTool, got: %T", resMap["tools"])
	}

	expectedTools := map[string]bool{
		"rmte_exec":          false,
		"rmte_read_file":     false,
		"rmte_write_file":    false,
		"rmte_upload_file":   false,
		"rmte_download_file": false,
		"rmte_list_files":    false,
		"rmte_get_info":      false,
		"rmte_mkdir":         false,
		"rmte_delete_file":   false,
		"rmte_rename_file":   false,
		"rmte_reset_ai_tab":  false,
	}

	for _, tool := range toolList {
		if _, exists := expectedTools[tool.Name]; exists {
			expectedTools[tool.Name] = true
		} else {
			t.Errorf("unexpected tool in tools/list: %s", tool.Name)
		}
	}

	for name, found := range expectedTools {
		if !found {
			t.Errorf("missing tool in tools/list: %s", name)
		}
	}
}

func TestMCPUnknownMethod(t *testing.T) {
	tools := getMCPToolsList()
	req := mcpRequest{
		JSONRPC: "2.0",
		ID:      99,
		Method:  "resources/list",
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp == nil {
		t.Fatalf("expected response for unknown method with ID, got nil")
	}
	if resp.Error == nil || resp.Error.Code != -32601 {
		t.Fatalf("expected error -32601, got: %v", resp.Error)
	}
}

func TestMCPNotificationInitialized(t *testing.T) {
	tools := getMCPToolsList()
	req := mcpRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp != nil {
		t.Fatalf("expected nil response for notification, got: %v", resp)
	}
}

func TestMCPToolCallMock(t *testing.T) {
	tools := getMCPToolsList()

	// Test calling rmte_exec with mock bot (nil)
	paramsJSON, _ := json.Marshal(map[string]interface{}{
		"name": "rmte_exec",
		"arguments": map[string]interface{}{
			"command": "uptime",
		},
	})

	req := mcpRequest{
		JSONRPC: "2.0",
		ID:      5,
		Method:  "tools/call",
		Params:  paramsJSON,
	}

	resp := handleMCPRequest(req, nil, tools)
	if resp == nil {
		t.Fatalf("expected response, got nil")
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}

	tResult, ok := resp.Result.(mcpToolResult)
	if !ok {
		t.Fatalf("expected mcpToolResult, got: %T", resp.Result)
	}
	if len(tResult.Content) == 0 || !strings.Contains(tResult.Content[0].Text, "Mock") {
		t.Fatalf("expected mock result content, got: %+v", tResult)
	}

	// Verify mock dispatch for newly added tools
	for _, tc := range []struct {
		name string
		args map[string]interface{}
	}{
		{"rmte_mkdir", map[string]interface{}{"path": "a/b"}},
		{"rmte_delete_file", map[string]interface{}{"path": "a/b"}},
		{"rmte_rename_file", map[string]interface{}{"old_path": "a", "new_path": "b"}},
		{"rmte_reset_ai_tab", map[string]interface{}{}},
	} {
		p, _ := json.Marshal(map[string]interface{}{"name": tc.name, "arguments": tc.args})
		r := handleMCPRequest(mcpRequest{JSONRPC: "2.0", ID: 6, Method: "tools/call", Params: p}, nil, tools)
		if r == nil || r.Error != nil {
			t.Fatalf("%s mock call failed: %+v", tc.name, r)
		}
		tr, ok := r.Result.(mcpToolResult)
		if !ok || tr.IsError || len(tr.Content) == 0 || !strings.Contains(tr.Content[0].Text, "Mock") {
			t.Fatalf("%s mock result unexpected: %+v", tc.name, r.Result)
		}
	}
}

func TestReadMCPLine(t *testing.T) {
	// Test stream with:
	// 1. Valid line (80 bytes)
	// 2. Oversized line (150 bytes, exceeds 100 limit, includes "id": 42)
	// 3. Subsequent valid line (50 bytes)
	line1 := strings.Repeat("A", 80) + "\n"
	line2Oversized := `{"jsonrpc":"2.0","id":42,"data":"` + strings.Repeat("B", 120) + "\"}\n"
	line3 := strings.Repeat("C", 50) + "\n"
	input := line1 + line2Oversized + line3

	r := bufio.NewReader(strings.NewReader(input))

	// 1. Read line 1
	got, tooLarge, reqID, err := readMCPLine(r, 100)
	if err != nil || tooLarge || reqID != nil || string(got) != strings.Repeat("A", 80) {
		t.Fatalf("line1 failed: got=%s tooLarge=%v reqID=%v err=%v", string(got), tooLarge, reqID, err)
	}

	// 2. Read oversized line 2: should return tooLarge=true, extract reqID=42, and drain until newline
	_, tooLarge, reqID, err = readMCPLine(r, 100)
	if err != nil || !tooLarge {
		t.Fatalf("line2 expected tooLarge=true, got tooLarge=%v err=%v", tooLarge, err)
	}
	if reqID != int64(42) {
		t.Fatalf("line2 expected reqID=42, got %v (%T)", reqID, reqID)
	}

	// 3. Read line 3: should recover cleanly without error
	got, tooLarge, reqID, err = readMCPLine(r, 100)
	if err != nil || tooLarge || reqID != nil || string(got) != strings.Repeat("C", 50) {
		t.Fatalf("line3 failed to recover after oversized line: got=%s tooLarge=%v reqID=%v err=%v", string(got), tooLarge, reqID, err)
	}
}

func TestMCPToolCallWithRealBot(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			"session_id": "test-mcp-real",
		})

		conn := &SafeConn{Conn: raw, ctl: newCtlChannel(aesGCM, "test-mcp-real", true)}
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
			action, _ := msg["action"].(string)
			switch action {
			case "unfocus", ctlHelloAction:
			case "ai_exec":
				cmd, _ := msg["command"].(string)
				resp := map[string]interface{}{
					"type":        "control",
					"action":      "ai_exec_result",
					"target_conn": "test-bot",
					"stdout":      "real-exec: " + cmd,
					"exit_code":   0,
				}
				if rid, _ := msg["request_id"].(string); rid != "" {
					resp["request_id"] = rid
				}
				_ = conn.WriteJSON(resp)
			case "ai_get_info":
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "ai_get_info_result",
					"target_conn": "test-bot",
					"info": map[string]interface{}{
						"os":         "darwin",
						"arch":       "arm64",
						"allow_exec": true,
					},
				})
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	bot, err := newBotClient(wsURL, "test-mcp-real", "password123", "test-bot", false)
	if err != nil {
		t.Fatalf("newBotClient failed: %v", err)
	}
	defer bot.Close()

	tools := getMCPToolsList()

	// 1. Test MCP tools/call rmte_exec with real bot
	callParams, _ := json.Marshal(map[string]interface{}{
		"name": "rmte_exec",
		"arguments": map[string]interface{}{
			"command": "git status",
		},
	})
	resp := handleMCPRequest(mcpRequest{
		JSONRPC: "2.0",
		ID:      101,
		Method:  "tools/call",
		Params:  callParams,
	}, bot, tools)

	if resp == nil || resp.Error != nil {
		t.Fatalf("rmte_exec tools/call unexpected resp: %+v", resp)
	}
	resTool, ok := resp.Result.(mcpToolResult)
	if !ok || resTool.IsError || len(resTool.Content) == 0 {
		t.Fatalf("rmte_exec tools/call expected success, got: %+v", resp.Result)
	}
	if !strings.Contains(resTool.Content[0].Text, "real-exec: git status") {
		t.Fatalf("rmte_exec unexpected content: %s", resTool.Content[0].Text)
	}

	// 2. Test MCP tools/call rmte_get_info with real bot
	callInfoParams, _ := json.Marshal(map[string]interface{}{
		"name":      "rmte_get_info",
		"arguments": map[string]interface{}{},
	})
	respInfo := handleMCPRequest(mcpRequest{
		JSONRPC: "2.0",
		ID:      102,
		Method:  "tools/call",
		Params:  callInfoParams,
	}, bot, tools)

	if respInfo == nil || respInfo.Error != nil {
		t.Fatalf("rmte_get_info tools/call unexpected resp: %+v", respInfo)
	}
	resInfoTool, ok := respInfo.Result.(mcpToolResult)
	if !ok || resInfoTool.IsError || len(resInfoTool.Content) == 0 {
		t.Fatalf("rmte_get_info tools/call expected success, got: %+v", respInfo.Result)
	}
	if !strings.Contains(resInfoTool.Content[0].Text, "darwin") {
		t.Fatalf("rmte_get_info unexpected content: %s", resInfoTool.Content[0].Text)
	}
}

func TestMCPMissingRequiredStringArgs(t *testing.T) {
	tools := getMCPToolsList()
	cases := []struct {
		name    string
		args    map[string]interface{}
		wantKey string
	}{
		{"rmte_read_file", map[string]interface{}{"filepath": "README.md"}, "path"},
		{"rmte_read_file", map[string]interface{}{"path": "   "}, "path"},
		{"rmte_write_file", map[string]interface{}{"content": "abc"}, "path"},
		{"rmte_upload_file", map[string]interface{}{"remote_path": "a"}, "local_path"},
		{"rmte_upload_file", map[string]interface{}{"local_path": "a"}, "remote_path"},
		{"rmte_download_file", map[string]interface{}{"local_path": "a"}, "remote_path"},
		{"rmte_download_file", map[string]interface{}{"remote_path": "a"}, "local_path"},
		{"rmte_mkdir", map[string]interface{}{"dir": "sub"}, "path"},
		{"rmte_delete_file", map[string]interface{}{"filepath": "a"}, "path"},
		{"rmte_rename_file", map[string]interface{}{"new_path": "b"}, "old_path"},
		{"rmte_rename_file", map[string]interface{}{"old_path": "a"}, "new_path"},
	}
	for _, tc := range cases {
		params, _ := json.Marshal(map[string]interface{}{"name": tc.name, "arguments": tc.args})
		resp := handleMCPRequest(mcpRequest{
			JSONRPC: "2.0",
			ID:      200,
			Method:  "tools/call",
			Params:  params,
		}, nil, tools)
		if resp == nil || resp.Error != nil {
			t.Fatalf("%s(%v) unexpected JSON-RPC error: %+v", tc.name, tc.args, resp)
		}
		tr, ok := resp.Result.(mcpToolResult)
		if !ok || !tr.IsError || len(tr.Content) == 0 {
			t.Fatalf("%s(%v) expected isError=true tool result, got %+v", tc.name, tc.args, resp.Result)
		}
		wantSub := tc.wantKey + " parameter is required"
		if !strings.Contains(tr.Content[0].Text, wantSub) {
			t.Fatalf("%s(%v) expected %q in text, got %q", tc.name, tc.args, wantSub, tr.Content[0].Text)
		}
	}
}

func TestMCPWriteFileContentAndExecArgValidation(t *testing.T) {
	tools := getMCPToolsList()
	call := func(name string, args map[string]interface{}) mcpToolResult {
		params, _ := json.Marshal(map[string]interface{}{"name": name, "arguments": args})
		resp := handleMCPRequest(mcpRequest{
			JSONRPC: "2.0",
			ID:      300,
			Method:  "tools/call",
			Params:  params,
		}, nil, tools)
		if resp == nil || resp.Error != nil {
			t.Fatalf("%s(%v) unexpected RPC error: %+v", name, args, resp)
		}
		tr, ok := resp.Result.(mcpToolResult)
		if !ok || len(tr.Content) == 0 {
			t.Fatalf("%s(%v) unexpected tool result: %+v", name, args, resp.Result)
		}
		return tr
	}

	// Missing, nil, or non-string content must fail; explicit empty string "" succeeds.
	for _, bad := range []map[string]interface{}{
		{"path": "a.txt"},
		{"path": "a.txt", "content": nil},
		{"path": "a.txt", "content": 123},
	} {
		tr := call("rmte_write_file", bad)
		if !tr.IsError {
			t.Fatalf("expected error for rmte_write_file(%v), got %+v", bad, tr)
		}
	}
	okEmpty := call("rmte_write_file", map[string]interface{}{"path": "a.txt", "content": ""})
	if okEmpty.IsError {
		t.Fatalf("explicit empty content should succeed, got %+v", okEmpty)
	}

	// Exec & list arg type/enum validation
	for _, tc := range []struct {
		name string
		args map[string]interface{}
	}{
		{"rmte_exec", map[string]interface{}{"command": "   "}},
		{"rmte_exec", map[string]interface{}{"command": "echo", "background": "true"}},
		{"rmte_exec", map[string]interface{}{"command": "echo", "tab": "neww"}},
		{"rmte_exec", map[string]interface{}{"command": "echo", "timeout_seconds": 0}},
		{"rmte_exec", map[string]interface{}{"command": "echo", "timeout_seconds": 1.5}},
		{"rmte_list_files", map[string]interface{}{"path": 42}},
	} {
		tr := call(tc.name, tc.args)
		if !tr.IsError {
			t.Fatalf("expected error for %s(%v), got %+v", tc.name, tc.args, tr)
		}
	}
}

func TestBotClientIgnoresStaleExecResultAndTransferFMError(t *testing.T) {
	if err := setupCrypto("stale-test-pass"); err != nil {
		t.Fatalf("setupCrypto failed: %v", err)
	}

	upgrader := websocket.Upgrader{}
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()
		var auth map[string]interface{}
		if err := raw.ReadJSON(&auth); err != nil {
			return
		}
		_ = raw.WriteJSON(map[string]interface{}{"type": "auth_success", "viewer_id": "v1"})

		conn := &SafeConn{Conn: raw, ctl: newCtlChannel(aesGCM, "stale-sess", true)}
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
			case "ai_exec":
				reqID, _ := msg["request_id"].(string)
				n := callNum.Add(1)
				if n == 1 {
					// Deliberately stay silent so call 1 times out, holding stale reqID.
					go func(staleID string) {
						time.Sleep(150 * time.Millisecond)
						_ = conn.WriteJSON(map[string]interface{}{
							"type":        "control",
							"action":      "ai_exec_result",
							"target_conn": "bot",
							"request_id":  staleID,
							"stdout":      "STALE-1",
							"exit_code":   0,
						})
					}(reqID)
				} else {
					time.Sleep(220 * time.Millisecond)
					_ = conn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      "ai_exec_result",
						"target_conn": "bot",
						"request_id":  reqID,
						"stdout":      "FRESH-2",
						"exit_code":   0,
					})
				}
			case "req_dir":
				reqID, _ := msg["request_id"].(string)
				// Unrelated transfer fm_error must NOT poison pendingDir
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "fm_error",
					"transfer_id": 999,
					"message":     "unrelated file transfer failed",
				})
				_ = conn.WriteJSON(map[string]interface{}{
					"type":       "control",
					"action":     "dir_data",
					"request_id": reqID,
					"path":       ".",
					"files": []interface{}{
						map[string]interface{}{"name": "ok.txt", "is_dir": false, "size": 1},
					},
				})
			}
		}
	}))
	defer srv.Close()

	bot, err := newBotClient("ws"+strings.TrimPrefix(srv.URL, "http"), "stale-sess", "stale-test-pass", "bot", false)
	if err != nil {
		t.Fatalf("newBotClient failed: %v", err)
	}
	defer bot.Close()

	// Ensure host ctl_hello epoch is established before Call 1's 0ms timeout, so Call 1
	// is never queued in ctl.queue behind Call 2 during flush.
	epochDeadline := time.Now().Add(2 * time.Second)
	for {
		bot.conn.ctlChannel().mu.Lock()
		hasEpoch := bot.conn.ctlChannel().epoch != ""
		bot.conn.ctlChannel().mu.Unlock()
		if hasEpoch {
			break
		}
		if time.Now().After(epochDeadline) {
			t.Fatal("timed out waiting for host epoch before Call 1")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Call 1 triggers local deadline in ~50ms? BotClient adds 15s waitDuration, so simulate timeout with goroutine?
	// No: send a direct ai_exec with mismatched request_id right before Call 2? Better: use real BotClient timeout by lowering nothing — just verify wait!
	// Wait: BotClient waitDuration = (timeoutSec+15)*Second -> 16s! Let's instead inject stale response directly or set timeout?
	// Even cleaner: run Call 1 with negative timeout? No, timeoutSec=-15 makes waitDuration=0! Wait: -14 makes waitDuration=1s!
	_, ec1, err1 := bot.ExecCommandInTab("first", -15, false, "", "")
	if err1 == nil || ec1 != 124 {
		t.Fatalf("expected local timeout on call 1, got ec=%d err=%v", ec1, err1)
	}

	// Call 2 waits ~220ms; stale response from call 1 arrives at 150ms and must be ignored.
	out2, ec2, err2 := bot.ExecCommandInTab("second", 5, false, "", "")
	if err2 != nil || ec2 != 0 || out2 != "FRESH-2" {
		t.Fatalf("expected FRESH-2 from call 2 (ignoring stale STALE-1), got out=%q ec=%d err=%v", out2, ec2, err2)
	}

	// ListFiles must ignore unrelated transfer_id=999 fm_error and succeed cleanly.
	entries, listErr := bot.ListFiles(".")
	if listErr != nil || len(entries) != 1 || entries[0].Name != "ok.txt" {
		t.Fatalf("ListFiles failed due to unrelated transfer fm_error: entries=%+v err=%v", entries, listErr)
	}
}
