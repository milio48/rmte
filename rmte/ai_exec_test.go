package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestStripANSI(t *testing.T) {
	input := []byte("\x1b[32mHello\x1b[0m \x1b[1;34mWorld\x1b[0m\r\n\x1b]0;Title\x07Line 2")
	expected := "Hello World\nLine 2"
	got := stripANSI(input)
	if got != expected {
		t.Fatalf("stripANSI failed: got %q, want %q", got, expected)
	}
}

func TestHandleAIExecSecurityGuardDisabled(t *testing.T) {
	setHostOptions(HostOptions{
		AllowExec: false,
	})

	// Create test websocket server and client pair
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		ctrl := map[string]interface{}{
			"action":      "ai_exec",
			"target_conn": "c-viewer-123",
			"command":     "echo hello",
		}
		handleAIExec(ctrl, conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	err = clientRaw.ReadJSON(&resp)
	if err != nil {
		t.Fatalf("read response failed: %v", err)
	}

	if resp["action"] != "ai_exec_result" {
		t.Errorf("expected action ai_exec_result, got %v", resp["action"])
	}
	if resp["target_conn"] != "c-viewer-123" {
		t.Errorf("expected target_conn c-viewer-123, got %v", resp["target_conn"])
	}
	errMsg, _ := resp["error"].(string)
	if !strings.Contains(errMsg, "--allow-exec") {
		t.Errorf("expected error mentioning --allow-exec, got %q", errMsg)
	}
	exitCode, _ := resp["exit_code"].(float64)
	if exitCode != 1 {
		t.Errorf("expected exit_code 1, got %v", exitCode)
	}
}

func TestHandleAIExecWindowsSuccess(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("skipping Windows execution test on non-windows platform")
	}

	setHostOptions(HostOptions{
		AllowExec: true,
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		ctrl := map[string]interface{}{
			"action":      "ai_exec",
			"target_conn": "c-viewer-456",
			"command":     "Write-Output \"RMTE_WIN_SUCCESS_TEST\"",
		}
		handleAIExec(ctrl, conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	for {
		err = clientRaw.ReadJSON(&resp)
		if err != nil {
			t.Fatalf("read response failed: %v", err)
		}
		if resp["action"] == "ai_exec_result" {
			break
		}
	}

	stdout, _ := resp["stdout"].(string)
	if !strings.Contains(stdout, "RMTE_WIN_SUCCESS_TEST") {
		t.Errorf("expected stdout containing RMTE_WIN_SUCCESS_TEST, got %q", stdout)
	}
	exitCode, _ := resp["exit_code"].(float64)
	if exitCode != 0 {
		t.Errorf("expected exit_code 0, got %v", exitCode)
	}
}

func TestHandleAIExecWindowsExitCode(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("skipping Windows execution test on non-windows platform")
	}

	setHostOptions(HostOptions{
		AllowExec: true,
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		ctrl := map[string]interface{}{
			"action":      "ai_exec",
			"target_conn": "c-viewer-789",
			"command":     "exit 7",
		}
		handleAIExec(ctrl, conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	for {
		err = clientRaw.ReadJSON(&resp)
		if err != nil {
			t.Fatalf("read response failed: %v", err)
		}
		if resp["action"] == "ai_exec_result" {
			break
		}
	}

	exitCode, _ := resp["exit_code"].(float64)
	if exitCode != 7 {
		t.Errorf("expected exit_code 7, got %v (resp: %+v)", exitCode, resp)
	}
}

func TestHandleAIExecWindowsUTF8(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("skipping Windows execution test on non-windows platform")
	}

	setHostOptions(HostOptions{
		AllowExec: true,
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		ctrl := map[string]interface{}{
			"action":      "ai_exec",
			"target_conn": "c-viewer-utf8",
			"command":     "Write-Output \"Halo Dunia! 🚀 🇮🇩 café déjà vu\"",
		}
		handleAIExec(ctrl, conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	for {
		err = clientRaw.ReadJSON(&resp)
		if err != nil {
			t.Fatalf("read response failed: %v", err)
		}
		if resp["action"] == "ai_exec_result" {
			break
		}
	}

	stdout, _ := resp["stdout"].(string)
	if !strings.Contains(stdout, "Halo Dunia! 🚀 🇮🇩 café déjà vu") {
		t.Errorf("expected stdout containing UTF-8 string, got %q", stdout)
	}
	exitCode, _ := resp["exit_code"].(float64)
	if exitCode != 0 {
		t.Errorf("expected exit_code 0, got %v", exitCode)
	}
}

func TestHandleAIExecWindowsTimeout(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("skipping Windows execution test on non-windows platform")
	}

	setHostOptions(HostOptions{
		AllowExec: true,
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		ctrl := map[string]interface{}{
			"action":          "ai_exec",
			"target_conn":     "c-viewer-timeout",
			"command":         "Start-Sleep -Seconds 10",
			"timeout_seconds": float64(1),
		}
		handleAIExec(ctrl, conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	for {
		err = clientRaw.ReadJSON(&resp)
		if err != nil {
			t.Fatalf("read response failed: %v", err)
		}
		if resp["action"] == "ai_exec_result" {
			break
		}
	}

	exitCode, _ := resp["exit_code"].(float64)
	if exitCode != 124 {
		t.Errorf("expected exit_code 124 for timeout, got %v (resp: %+v)", exitCode, resp)
	}
}

func TestHandleAIGetInfo(t *testing.T) {
	setHostOptions(HostOptions{
		AllowExec: true,
		Preview:   true,
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		handleAIGetInfo("c-target-789", conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var resp map[string]interface{}
	err = clientRaw.ReadJSON(&resp)
	if err != nil {
		t.Fatalf("read response failed: %v", err)
	}

	if resp["action"] != "ai_get_info_result" {
		t.Errorf("expected action ai_get_info_result, got %v", resp["action"])
	}
	if resp["target_conn"] != "c-target-789" {
		t.Errorf("expected target_conn c-target-789, got %v", resp["target_conn"])
	}

	info, _ := resp["info"].(map[string]interface{})
	if info == nil {
		t.Fatalf("expected info object, got nil")
	}

	if info["os"] != runtime.GOOS {
		t.Errorf("expected os %s, got %v", runtime.GOOS, info["os"])
	}
	if info["allow_exec"] != true {
		t.Errorf("expected allow_exec true, got %v", info["allow_exec"])
	}
	if info["preview"] != true {
		t.Errorf("expected preview true, got %v", info["preview"])
	}
}

func TestApplyPresenceTransitionWithBot(t *testing.T) {
	pMap := make(map[string]ViewersPresence)

	// 1. Regular user connects
	tabs, bots, _, _, _ := applyPresenceTransitionWithBot(pMap, "unfocus", "v-alice", "Alice", lobbyTabID, false)
	if len(bots) != 0 {
		t.Fatalf("expected 0 bots, got: %v", bots)
	}
	if len(tabs["255"]) != 1 || tabs["255"][0] != "Alice" {
		t.Fatalf("expected Alice in lobby, got: %v", tabs["255"])
	}

	// 2. AI Bot connects
	tabs, bots, _, _, _ = applyPresenceTransitionWithBot(pMap, "unfocus", "v-bot", "Claude-MCP", lobbyTabID, true)
	if len(bots) != 1 || bots[0] != "Claude-MCP" {
		t.Fatalf("expected Claude-MCP in bots list, got: %v", bots)
	}
	if len(tabs["255"]) != 2 {
		t.Fatalf("expected 2 users in lobby, got: %v", tabs["255"])
	}

	// 3. Alice focuses Tab 0 (regular)
	tabs, bots, _, _, _ = applyPresenceTransitionWithBot(pMap, "set_focus", "v-alice", "Alice", 0, false)
	if len(bots) != 1 || bots[0] != "Claude-MCP" {
		t.Fatalf("expected Claude-MCP still in bots list, got: %v", bots)
	}
	if len(tabs["0"]) != 1 || tabs["0"][0] != "Alice" {
		t.Fatalf("expected Alice on Tab 0, got: %v", tabs["0"])
	}

	// 4. Bot unfocus with is_bot omitted (should retain bot status from prev)
	tabs, bots, _, _, _ = applyPresenceTransitionWithBot(pMap, "unfocus", "v-bot", "Claude-MCP", lobbyTabID, false)
	if len(bots) != 1 || bots[0] != "Claude-MCP" {
		t.Fatalf("expected Claude-MCP still in bots list after unfocus, got: %v", bots)
	}

	// 5. Bot disconnects
	tabs, bots, evt, user, shouldLog := applyPresenceTransitionWithBot(pMap, "viewer_disconnected", "v-bot", "", 0, false)
	if !shouldLog || evt != "DISCONNECT" || user != "Claude-MCP" {
		t.Fatalf("expected disconnect event for bot, got evt=%q, user=%q", evt, user)
	}
	if len(bots) != 0 {
		t.Fatalf("expected 0 bots after disconnect, got: %v", bots)
	}
}

func TestBotClientDeadlockFreeEndToEnd(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		// 1. Read viewer auth
		var authMsg map[string]interface{}
		if err := raw.ReadJSON(&authMsg); err != nil {
			return
		}
		if authMsg["type"] != "auth" || authMsg["role"] != "viewer" {
			return
		}

		// 2. Reply auth success
		_ = raw.WriteJSON(map[string]interface{}{
			"type":       "auth_success",
			"session_id": "test-session-dl",
		})

		// 3. Service client requests over the sealed control channel
		conn := &SafeConn{Conn: raw, ctl: newCtlChannel(aesGCM, "test-session-dl", true)}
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
				// bot initial presence announce / epoch request
			case "ai_exec":
				cmd, _ := msg["command"].(string)
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "ai_exec_result",
					"target_conn": "test-bot",
					"stdout":      "output-of: " + cmd,
					"exit_code":   0,
				})
			case "ai_get_info":
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "ai_get_info_result",
					"target_conn": "test-bot",
					"info": map[string]interface{}{
						"os":         "linux",
						"arch":       "amd64",
						"allow_exec": true,
					},
				})
			case "req_dir":
				_ = conn.WriteJSON(map[string]interface{}{
					"type":        "control",
					"action":      "dir_data",
					"target_conn": "test-bot",
					"path":        "/",
					"files": []interface{}{
						map[string]interface{}{"name": "main.go", "is_dir": false, "size": 1234},
						map[string]interface{}{"name": "src", "is_dir": true, "size": 0},
					},
				})
			}
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	testPass := "testpass12345"

	bot, err := newBotClient(wsURL, "test-session-dl", testPass, "test-bot", false)
	if err != nil {
		t.Fatalf("newBotClient failed: %v", err)
	}
	defer bot.Close()

	// 1. Verify ExecCommand completes without deadlock
	stdout, exitCode, err := bot.ExecCommand("uname -a", 5, false, "")
	if err != nil {
		t.Fatalf("ExecCommand returned error: %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("ExecCommand expected exitCode 0, got %d", exitCode)
	}
	if stdout != "output-of: uname -a" {
		t.Fatalf("ExecCommand expected %q, got %q", "output-of: uname -a", stdout)
	}

	// 2. Verify GetInfo completes without deadlock
	info, err := bot.GetInfo()
	if err != nil {
		t.Fatalf("GetInfo returned error: %v", err)
	}
	if info["os"] != "linux" || info["allow_exec"] != true {
		t.Fatalf("GetInfo unexpected payload: %+v", info)
	}

	// 3. Verify ListFiles completes without deadlock
	entries, err := bot.ListFiles("/")
	if err != nil {
		t.Fatalf("ListFiles returned error: %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "main.go" || entries[1].Name != "src" {
		t.Fatalf("ListFiles unexpected entries: %+v", entries)
	}
}

func TestCleanAIPromptOutput(t *testing.T) {
	raw := "sh-5.1$ latersoo\n/home/latersoo/tes\nsh-5.1$ sh-5.1$\n"
	got := cleanAIPromptOutput(raw)
	want := "latersoo\n/home/latersoo/tes"
	if got != want {
		t.Fatalf("cleanAIPromptOutput = %q, want %q", got, want)
	}
}

func TestHandleAIExecTabNewAndReset(t *testing.T) {
	setHostOptions(HostOptions{AllowExec: true})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer raw.Close()

		conn := &SafeConn{Conn: raw}
		// 1. Run with tab: "new"
		handleAIExec(map[string]interface{}{
			"action":      "ai_exec",
			"target_conn": "c-tab-new",
			"command":     "echo RMTE_TAB_NEW_OK",
			"tab":         "new",
		}, conn)

		// 2. Run ai_exec_reset
		handleAIExecReset("c-tab-new", conn)
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	clientRaw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer clientRaw.Close()

	var execRes map[string]interface{}
	var resetRes map[string]interface{}
	for i := 0; i < 6; i++ {
		var msg map[string]interface{}
		if err := clientRaw.ReadJSON(&msg); err != nil {
			break
		}
		switch msg["action"] {
		case "ai_exec_result":
			execRes = msg
		case "ai_exec_reset_result":
			resetRes = msg
		}
		if execRes != nil && resetRes != nil {
			break
		}
	}

	if execRes == nil {
		t.Fatalf("did not receive ai_exec_result for tab=new")
	}
	if stdout, _ := execRes["stdout"].(string); !strings.Contains(stdout, "RMTE_TAB_NEW_OK") {
		t.Fatalf("expected RMTE_TAB_NEW_OK in stdout, got %q (err=%v)", stdout, execRes["error"])
	}
	if resetRes == nil || resetRes["ok"] != true {
		t.Fatalf("expected ok=true in ai_exec_reset_result, got %+v", resetRes)
	}
}

func TestBackgroundCommandPayload(t *testing.T) {
	cases := []struct {
		goos   string
		isPipe bool
		cmd    string
		want   string
	}{
		{"windows", false, "echo ok", "echo ok\r\n"},
		{"windows", false, "echo ok\n", "echo ok\r\n"},
		{"windows", false, "echo ok\r\n", "echo ok\r\n"},
		{"windows", true, "echo ok", "echo ok\n"},
		{"linux", false, "echo ok", "echo ok\n"},
		{"darwin", false, "echo ok\r\n", "echo ok\n"},
	}
	for _, tc := range cases {
		got := string(backgroundCommandPayload(tc.goos, tc.isPipe, tc.cmd))
		if got != tc.want {
			t.Errorf("backgroundCommandPayload(%q, %v, %q) = %q, want %q", tc.goos, tc.isPipe, tc.cmd, got, tc.want)
		}
	}
}

func TestBoundedCaptureTruncatesAtLimit(t *testing.T) {
	var capBuf boundedCapture
	capBuf.limit = 10
	capBuf.Write([]byte("123456"))
	if capBuf.truncated || capBuf.buf.String() != "123456" {
		t.Fatalf("unexpected pre-limit capture: %+v", capBuf)
	}
	capBuf.Write([]byte("7890abcdef"))
	if !capBuf.truncated || capBuf.buf.Len() != 10 || capBuf.buf.String() != "1234567890" {
		t.Fatalf("expected bounded capture capped at 10 bytes, got len=%d truncated=%v body=%q", capBuf.buf.Len(), capBuf.truncated, capBuf.buf.String())
	}
	formatted := capBuf.FormatOutput(capBuf.buf.String())
	if !strings.Contains(formatted, "[Output truncated by RMTE buffer limit]") {
		t.Fatalf("expected truncation notice, got %q", formatted)
	}
}

func TestPOSIXExecCaptureLargeChunks(t *testing.T) {
	start := []byte("__RMTE_OUT_START_test__")
	end := []byte("__RMTE_OUT_END_test_")
	for _, size := range []int{aiExecMaxCaptureBytes - 10, aiExecMaxCaptureBytes, aiExecMaxCaptureBytes + 4096} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			p := newPOSIXExecCapture(start, end)
			payload := bytes.Repeat([]byte("x"), size)
			// Both markers can be far outside the suffix of a single input chunk.
			chunk := append(bytes.Repeat([]byte("noise"), 20000), start...)
			chunk = append(chunk, '\r', '\n')
			chunk = append(chunk, payload...)
			chunk = append(chunk, end...)
			chunk = append(chunk, []byte("137__"+strings.Repeat("z", 300))...)
			p.Write(chunk)
			if !p.finished || p.exitCode != 137 {
				t.Fatalf("finished=%v exit=%d, want true/137", p.finished, p.exitCode)
			}
			want := string(payload[:min(size, aiExecMaxCaptureBytes)])
			if size > aiExecMaxCaptureBytes {
				want += "\n[Output truncated by RMTE buffer limit]"
			}
			if got := p.output(); got != want {
				t.Fatalf("output mismatch: got %d bytes, want %d; truncated=%v", len(got), len(want), p.capture.truncated)
			}
			if p.capture.buf.Len() > aiExecMaxCaptureBytes || len(p.pending) != 0 {
				t.Fatal("capture retained excess data")
			}
		})
	}
}

func TestPOSIXExecCaptureSplitBoundary(t *testing.T) {
	start := []byte("__RMTE_OUT_START_test__")
	end := []byte("__RMTE_OUT_END_test_")
	marker := append(append([]byte(nil), end...), []byte("123__")...)
	for split := 1; split < len(marker); split++ {
		t.Run(fmt.Sprint(split), func(t *testing.T) {
			p := newPOSIXExecCapture(start, end)
			p.Write(append(append([]byte(nil), start...), '\n'))
			payload := bytes.Repeat([]byte("x"), aiExecMaxCaptureBytes-5)
			p.Write(append(payload, marker[:split]...))
			if p.finished {
				t.Fatal("finished before complete exit suffix")
			}
			p.Write(append(marker[split:], bytes.Repeat([]byte("z"), 300)...))
			if !p.finished || p.exitCode != 123 || p.capture.truncated {
				t.Fatalf("finished=%v exit=%d truncated=%v", p.finished, p.exitCode, p.capture.truncated)
			}
			if got := p.output(); got != string(payload[:aiExecMaxCaptureBytes-5]) {
				t.Fatalf("marker leaked across capture boundary: output length=%d", len(got))
			}
		})
	}
}

func TestPOSIXExecCaptureStreamingState(t *testing.T) {
	start := []byte("__RMTE_OUT_START_test__")
	end := []byte("__RMTE_OUT_END_test_")
	t.Run("bytewise start and exit suffix", func(t *testing.T) {
		p := newPOSIXExecCapture(start, end)
		stream := "ignored" + string(start) + "\r\nhello\n" + string(end) + "42__"
		for i := range stream {
			p.Write([]byte{stream[i]})
			if i < len(stream)-1 && p.finished {
				t.Fatalf("finished at byte %d before suffix completion", i)
			}
		}
		if !p.finished || p.exitCode != 42 || p.output() != "hello\n" {
			t.Fatalf("finished=%v exit=%d output=%q", p.finished, p.exitCode, p.output())
		}
	})
	t.Run("invalid and stale prefixes remain output", func(t *testing.T) {
		p := newPOSIXExecCapture(start, end)
		p.Write(append(append([]byte(nil), start...), '\n'))
		parts := []string{string(end[:10]), strings.Repeat("x", 1000), string(end[10:]) + "7__", string(end) + "oops__", string(end) + strings.Repeat("9", 100)}
		for _, part := range parts {
			p.Write([]byte(part))
			if p.finished {
				t.Fatal("accepted an invalid or noncontiguous sentinel")
			}
		}
		p.Write([]byte(string(end) + "9__"))
		if !p.finished || p.exitCode != 9 || p.output() != strings.Join(parts, "") {
			t.Fatalf("invalid sentinel handling: finished=%v exit=%d", p.finished, p.exitCode)
		}
	})
	t.Run("bounded retained state", func(t *testing.T) {
		p := newPOSIXExecCapture(start, end)
		chunk := bytes.Repeat([]byte("x"), 32768)
		for i := 0; i < 100; i++ {
			p.Write(chunk)
			if len(p.pending) >= len(start) || cap(p.pending) > 16384 {
				t.Fatalf("unbounded start search: len=%d cap=%d", len(p.pending), cap(p.pending))
			}
		}
		p.Write(start)
		p.Write([]byte("\n"))
		for i := 0; i < 100; i++ {
			p.Write(chunk)
			if len(p.pending) >= len(end) || cap(p.pending) > 16384 || p.capture.buf.Len() > aiExecMaxCaptureBytes {
				t.Fatalf("unbounded output search: len=%d cap=%d output=%d", len(p.pending), cap(p.pending), p.capture.buf.Len())
			}
		}
		p.Write([]byte(string(end) + "0__" + strings.Repeat("z", 300)))
		if !p.finished || !p.capture.truncated {
			t.Fatalf("finished=%v truncated=%v", p.finished, p.capture.truncated)
		}
	})
}

type posixCaptureTestWriter struct {
	write func([]byte) (int, error)
}

func (w posixCaptureTestWriter) Write(p []byte) (int, error) { return w.write(p) }
func (w posixCaptureTestWriter) Close() error                { return nil }

func TestExecuteAICommandTimeoutGraceCapture(t *testing.T) {
	// Drive the production POSIX executor without a platform-specific PTY.
	for _, beforeTimeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("markerBeforeTimeout=%v", beforeTimeout), func(t *testing.T) {
			tab := &TabSession{AIProcessDone: make(chan struct{})}
			var listener chan []byte
			var end string
			interrupts := 0
			tab.WriteCloser = posixCaptureTestWriter{write: func(data []byte) (int, error) {
				if bytes.Equal(data, []byte{3}) {
					interrupts++
					if !beforeTimeout {
						// This chunk reaches the old raw capture cap; the next
						// chunk used to search a stale pre-grace tail.
						tab.AIListener <- []byte(strings.Repeat("x", 90) + end[:10])
					}
					tab.AIListener <- []byte(end[10:] + "130_")
					tab.AIListener <- []byte("_" + strings.Repeat("z", 300))
					return len(data), nil
				}
				match := regexp.MustCompile(`"([0-9a-f]{16})"`).FindSubmatch(data)
				if len(match) != 2 {
					return 0, fmt.Errorf("unexpected wrapper write")
				}
				nonce := string(match[1])
				listener = tab.AIListener
				end = "__RMTE_OUT_END_" + nonce + "_"
				initial := "__RMTE_OUT_START_" + nonce + "__\r\n" + strings.Repeat("x", aiExecMaxCaptureBytes-100)
				if beforeTimeout {
					initial += strings.Repeat("x", 90) + end[:10]
				}
				tab.AIListener <- []byte(initial)
				return len(data), nil
			}}
			output, code, err := executeAICommand(tab, "ignored", 1)
			want := strings.Repeat("x", aiExecMaxCaptureBytes-10) + "\n[RMTE Error: Command timed out after 1s (exit 124). For background jobs/servers, set background: true or use 'nohup ... &']"
			if err != nil || code != 124 || output != want || interrupts != 1 {
				t.Fatalf("timeout capture: error=%v code=%d output length=%d want=%d interrupts=%d", err, code, len(output), len(want), interrupts)
			}
			if len(listener) != 0 {
				t.Fatal("grace parsing returned before consuming the complete exit suffix")
			}
		})
	}
}

var _ = json.Marshal
