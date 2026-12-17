package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestIsInternalRmteFile(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"rmte-1234.meta", true},
		{"rmte-abcd.pid", true},
		{"rmte-sess99.log", true},
		{"RMTE-1234.META", true},
		{"Rmte-abcd.PID", true},
		{"RMTE-sess99.LOG", true},
		{"/path/to/rmte-test.meta", true},
		{"/path/to/RMTE-test.Meta", true},
		{"C:\\workspace\\rmte-test.pid", true},
		{"C:\\workspace\\RMTE-TEST.PID", true},
		{"main.go", false},
		{"rmte.exe", false},
		{"rmte_notes.txt", false},
		{"rmte-other.txt", false},
		{"notes-rmte.meta", false},
	}

	for _, tc := range tests {
		// filepath.Base only splits on '\' on Windows.
		if strings.Contains(tc.input, "\\") && runtime.GOOS != "windows" {
			continue
		}
		got := isInternalRmteFile(tc.input)
		if got != tc.expected {
			t.Errorf("isInternalRmteFile(%q) = %v; want %v", tc.input, got, tc.expected)
		}
	}
}

func TestApplyPresenceTransition(t *testing.T) {
	pMap := make(map[string]ViewersPresence)

	// 1. Initial connect via unfocus (Lobby / 255)
	tabs, evt, user, shouldLog := applyPresenceTransition(pMap, "unfocus", "v1", "Alice", lobbyTabID)
	if !shouldLog || evt != "CONNECT" || user != "Alice" {
		t.Fatalf("expected initial unfocus to log CONNECT for Alice, got evt=%q, user=%q, log=%v", evt, user, shouldLog)
	}
	if len(tabs["255"]) != 1 || tabs["255"][0] != "Alice" {
		t.Fatalf("expected Alice in Lobby (255), got: %+v", tabs)
	}

	// 2. Alice switches to Tab 0 (set_focus)
	tabs, evt, user, shouldLog = applyPresenceTransition(pMap, "set_focus", "v1", "Alice", 0)
	if shouldLog {
		t.Fatalf("expected no connect log for already-connected Alice, got: %v", shouldLog)
	}
	if len(tabs["0"]) != 1 || tabs["0"][0] != "Alice" {
		t.Fatalf("expected Alice on Tab 0, got: %+v", tabs)
	}
	if len(tabs["255"]) != 0 {
		t.Fatalf("expected Alice removed from Lobby, got: %+v", tabs["255"])
	}

	// 3. Second viewer connects directly via unfocus with empty display name (fallback to viewerID)
	tabs, evt, user, shouldLog = applyPresenceTransition(pMap, "unfocus", "v2", "", lobbyTabID)
	if !shouldLog || evt != "CONNECT" || user != "v2" {
		t.Fatalf("expected connect log for v2 fallback name, got evt=%q, user=%q", evt, user)
	}
	if len(tabs["255"]) != 1 || tabs["255"][0] != "v2" {
		t.Fatalf("expected v2 in Lobby (255), got: %+v", tabs["255"])
	}
	if len(tabs["0"]) != 1 || tabs["0"][0] != "Alice" {
		t.Fatalf("expected Alice still on Tab 0, got: %+v", tabs["0"])
	}

	// 4. Alice exits back to menu (unfocus -> Lobby 255)
	tabs, _, _, shouldLog = applyPresenceTransition(pMap, "unfocus", "v1", "Alice", lobbyTabID)
	if shouldLog {
		t.Fatalf("expected no connect log when Alice exits to lobby, got: %v", shouldLog)
	}
	if len(tabs["255"]) != 2 {
		t.Fatalf("expected both Alice and v2 in Lobby (255), got: %+v", tabs["255"])
	}
	if len(tabs["0"]) != 0 {
		t.Fatalf("expected Tab 0 empty, got: %+v", tabs["0"])
	}

	// 5. Alice disconnects
	tabs, evt, user, shouldLog = applyPresenceTransition(pMap, "viewer_disconnected", "v1", "", 0)
	if !shouldLog || evt != "DISCONNECT" || user != "Alice" {
		t.Fatalf("expected disconnect log for Alice, got evt=%q, user=%q, log=%v", evt, user, shouldLog)
	}
	if len(tabs["255"]) != 1 || tabs["255"][0] != "v2" {
		t.Fatalf("expected only v2 in Lobby, got: %+v", tabs["255"])
	}
}

func TestBuildPresenceMessageDuplicateNames(t *testing.T) {
	pMap := make(map[string]ViewersPresence)
	applyPresenceTransitionWithBot(pMap, "set_focus", "v-1", "Alice", 0, false)
	applyPresenceTransitionWithBot(pMap, "set_focus", "v-2", "Alice", 0, false)
	applyPresenceTransitionWithBot(pMap, "unfocus", "v-bot", "Claude", lobbyTabID, true)

	msg := buildPresenceMessage(pMap)
	viewers, ok := msg["viewers"].([]PresenceViewer)
	if !ok {
		t.Fatalf("expected []PresenceViewer in presence message, got %T", msg["viewers"])
	}
	if len(viewers) != 3 {
		t.Fatalf("expected 3 distinct viewer entries even with duplicate names, got %d (%+v)", len(viewers), viewers)
	}
	seenIDs := make(map[string]bool)
	for _, v := range viewers {
		seenIDs[v.ID] = true
	}
	if !seenIDs["v-1"] || !seenIDs["v-2"] || !seenIDs["v-bot"] {
		t.Fatalf("missing expected viewer IDs in %+v", viewers)
	}
	tabs, _ := msg["tabs"].(map[string][]string)
	if len(tabs["0"]) != 2 {
		t.Fatalf("expected backward-compatible tabs[0] with 2 entries, got %+v", tabs["0"])
	}
}

func TestIsSubPath(t *testing.T) {
	base := filepath.Join(os.TempDir(), "rmte-test-base")

	// Standard subpaths
	ok, err := isSubPath(base, filepath.Join(base, "sub", "file.txt"))
	if err != nil || !ok {
		t.Errorf("expected subpath to be allowed: %v, err=%v", ok, err)
	}

	// Exact base path
	ok, err = isSubPath(base, base)
	if err != nil || !ok {
		t.Errorf("expected base path to be allowed: %v, err=%v", ok, err)
	}

	// Traversal to parent
	ok, _ = isSubPath(base, filepath.Join(base, ".."))
	if ok {
		t.Errorf("expected .. to be denied")
	}

	// Traversal escaping base
	ok, _ = isSubPath(base, filepath.Join(base, "..", "other"))
	if ok {
		t.Errorf("expected ../other to be denied")
	}

	// File starting with .. (e.g. ..custom_config) inside base
	ok, err = isSubPath(base, filepath.Join(base, "..custom_config"))
	if err != nil || !ok {
		t.Errorf("expected ..custom_config to be allowed: %v, err=%v", ok, err)
	}

	// Windows specific: different drive letter fail-deny
	if runtime.GOOS == "windows" {
		ok, err = isSubPath(`C:\workspace`, `D:\other\file.txt`)
		if ok || err == nil {
			t.Errorf("expected cross-drive to return error and false, got ok=%v, err=%v", ok, err)
		}

		// Windows case-folding
		ok, err = isSubPath(`C:\Workspace\Root`, `c:\workspace\root\sub\file.txt`)
		if err != nil || !ok {
			t.Errorf("expected Windows case-folding to be allowed: %v, err=%v", ok, err)
		}
	}
}

func TestHostSandboxEdgeCases(t *testing.T) {
	tempDir := t.TempDir()
	if c, err := filepath.EvalSymlinks(tempDir); err == nil {
		tempDir = c
	}

	oldHostWorkDir := hostWorkDir
	oldSandbox := hostSandbox
	defer func() {
		hostWorkDir = oldHostWorkDir
		hostSandbox = oldSandbox
	}()

	hostWorkDir = tempDir
	hostSandbox = true

	// 1. Valid existing and non-existing file inside sandbox
	subDir := filepath.Join(tempDir, "subdir")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("failed to create subdir: %v", err)
	}

	p1, err := sanitizePath("subdir/newfile.txt")
	if err != nil {
		t.Errorf("expected allowed for subdir/newfile.txt, got err: %v", err)
	}
	expectedP1 := filepath.Join(tempDir, "subdir", "newfile.txt")
	if strings.ToLower(filepath.Clean(p1)) != strings.ToLower(filepath.Clean(expectedP1)) {
		t.Errorf("expected %s, got %s", expectedP1, p1)
	}

	// 2. File starting with .. in name (e.g. ..custom_config)
	p2, err := sanitizePath("..custom_config")
	if err != nil {
		t.Errorf("expected allowed for ..custom_config, got err: %v", err)
	}
	expectedP2 := filepath.Join(tempDir, "..custom_config")
	if strings.ToLower(filepath.Clean(p2)) != strings.ToLower(filepath.Clean(expectedP2)) {
		t.Errorf("expected %s, got %s", expectedP2, p2)
	}

	// 3. Traversal attempt ..
	_, err = sanitizePath("..")
	if err == nil || !strings.Contains(err.Error(), "escapes sandbox root") {
		t.Errorf("expected access denied for '..', got %v", err)
	}

	// 4. Traversal attempt ../escape.txt
	_, err = sanitizePath("../escape.txt")
	if err == nil || !strings.Contains(err.Error(), "escapes sandbox root") {
		t.Errorf("expected access denied for '../escape.txt', got %v", err)
	}

	// 5. Nested traversal attempt
	_, err = sanitizePath("subdir/../../escape.txt")
	if err == nil || !strings.Contains(err.Error(), "escapes sandbox root") {
		t.Errorf("expected access denied for 'subdir/../../escape.txt', got %v", err)
	}

	// 6. Cross-boundary check for rename
	// oldPath inside, newPath outside: sanitizePath(oldPath) OK, sanitizePath(newPath) DENIED
	_, errOld := sanitizePath("old_name.txt")
	_, errNew := sanitizePath("../new_name.txt")
	if errOld != nil {
		t.Errorf("expected old inside path to succeed, got %v", errOld)
	}
	if errNew == nil {
		t.Errorf("expected new outside path to fail in sandbox")
	}

	// 7. Symlink escape check
	outsideDir := t.TempDir()
	if c, err := filepath.EvalSymlinks(outsideDir); err == nil {
		outsideDir = c
	}
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0644); err != nil {
		t.Fatalf("failed to write secret file: %v", err)
	}

	symlinkPath := filepath.Join(tempDir, "link_to_outside")
	if err := os.Symlink(outsideDir, symlinkPath); err == nil {
		// Symlink creation succeeded
		_, err = sanitizePath("link_to_outside/secret.txt")
		if err == nil || !strings.Contains(err.Error(), "escapes sandbox root") {
			t.Errorf("expected symlink escape to be denied, got %v", err)
		}
	}
}

func TestHostChatHistoryMaxChat(t *testing.T) {
	// Reset hostChatHistory before test
	hostChatHistoryMu.Lock()
	hostChatHistory = nil
	hostChatHistoryMu.Unlock()

	// 1. With MaxChat = 3
	setHostOptions(HostOptions{
		MaxChat: 3,
	})

	for i := 1; i <= 5; i++ {
		appendHostChatHistory(map[string]interface{}{
			"type":    "control",
			"action":  "chat",
			"sender":  "Alice",
			"message": fmt.Sprintf("msg %d", i),
		})
	}

	chats := getHostChatHistory()
	if len(chats) != 3 {
		t.Fatalf("expected 3 chats retained, got %d", len(chats))
	}
	if chats[0]["message"] != "msg 3" || chats[1]["message"] != "msg 4" || chats[2]["message"] != "msg 5" {
		t.Errorf("unexpected chat messages order: %+v", chats)
	}

	// 2. With MaxChat = 0 (disabled/ephemeral mode)
	hostChatHistoryMu.Lock()
	hostChatHistory = nil
	hostChatHistoryMu.Unlock()

	setHostOptions(HostOptions{
		MaxChat: 0,
	})

	appendHostChatHistory(map[string]interface{}{
		"type":    "control",
		"action":  "chat",
		"sender":  "Bob",
		"message": "ephemeral msg",
	})

	chatsZero := getHostChatHistory()
	if len(chatsZero) != 0 {
		t.Errorf("expected 0 chats with MaxChat=0, got %d", len(chatsZero))
	}
}

func newTestConnPair(t *testing.T) (*SafeConn, *websocket.Conn) {
	t.Helper()
	up := websocket.Upgrader{}
	serverConnCh := make(chan *SafeConn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConnCh <- &SafeConn{Conn: raw}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	serverConn := <-serverConnCh
	t.Cleanup(func() { _ = serverConn.Close() })
	return serverConn, client
}

func newCanonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if canonical, err := filepath.EvalSymlinks(dir); err == nil {
		dir = canonical
	}
	return dir
}

func TestPrepareSaveTransferIDCollisionFromTwoViewers(t *testing.T) {
	workDir := newCanonicalTempDir(t)
	origWorkDir := hostWorkDir
	origSandbox := hostSandbox
	origBuf := getMaxBufferSize()
	t.Cleanup(func() {
		hostWorkDir = origWorkDir
		hostSandbox = origSandbox
		setMaxBufferSize(origBuf)
		pendingSaveMu.Lock()
		pendingSaves = make(map[uint32]*PendingSave)
		pendingSaveMu.Unlock()
	})
	hostWorkDir = workDir
	hostSandbox = true
	setMaxBufferSize(1024 * 1024)

	conn, client := newTestConnPair(t)
	const sharedID uint32 = 777

	// 1. Viewer A registers transfer_id 777 for a.txt
	handlePrepareSave("a.txt", "viewer-a", sharedID, conn)
	var msg1 map[string]interface{}
	if err := client.ReadJSON(&msg1); err != nil {
		t.Fatalf("read msg1: %v", err)
	}
	if msg1["action"] != "ready_for_data" || msg1["target_conn"] != "viewer-a" {
		t.Fatalf("expected ready_for_data for viewer-a, got %+v", msg1)
	}

	// 2. Viewer B tries to register the same transfer_id 777 while A's save is in flight
	handlePrepareSave("b.txt", "viewer-b", sharedID, conn)
	var msg2 map[string]interface{}
	if err := client.ReadJSON(&msg2); err != nil {
		t.Fatalf("read msg2: %v", err)
	}
	if msg2["action"] != "fm_error" || msg2["target_conn"] != "viewer-b" || !strings.Contains(fmt.Sprint(msg2["message"]), "in flight") {
		t.Fatalf("expected collision fm_error for viewer-b, got %+v", msg2)
	}

	// 3. Viewer A's data frame still writes to a.txt intact (b.txt must not exist)
	handleDataChannelWrite(sharedID, []byte("from-viewer-a"), conn)
	var msg3 map[string]interface{}
	if err := client.ReadJSON(&msg3); err != nil {
		t.Fatalf("read msg3: %v", err)
	}
	if msg3["action"] != "file_saved" || msg3["target_conn"] != "viewer-a" {
		t.Fatalf("expected file_saved for viewer-a, got %+v", msg3)
	}
	gotA, err := os.ReadFile(filepath.Join(workDir, "a.txt"))
	if err != nil || string(gotA) != "from-viewer-a" {
		t.Fatalf("a.txt unexpected: err=%v data=%q", err, string(gotA))
	}
	if _, err := os.Stat(filepath.Join(workDir, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("b.txt should not exist after collision rejection")
	}
}

func TestPrepareSaveTTLExpirationDeletesPendingSave(t *testing.T) {
	workDir := newCanonicalTempDir(t)
	origWorkDir := hostWorkDir
	origSandbox := hostSandbox
	origTTL := pendingSaveTTL
	origBuf := getMaxBufferSize()
	t.Cleanup(func() {
		hostWorkDir = origWorkDir
		hostSandbox = origSandbox
		pendingSaveTTL = origTTL
		setMaxBufferSize(origBuf)
		pendingSaveMu.Lock()
		pendingSaves = make(map[uint32]*PendingSave)
		pendingSaveMu.Unlock()
	})
	hostWorkDir = workDir
	hostSandbox = true
	pendingSaveTTL = 60 * time.Millisecond
	setMaxBufferSize(1024 * 1024)

	conn, client := newTestConnPair(t)
	const xferID uint32 = 888

	handlePrepareSave("stale.txt", "viewer-stale", xferID, conn)
	var msg1 map[string]interface{}
	if err := client.ReadJSON(&msg1); err != nil || msg1["action"] != "ready_for_data" {
		t.Fatalf("expected ready_for_data, got err=%v msg=%+v", err, msg1)
	}

	// Wait past TTL and confirm entry was deleted from pendingSaves
	deadline := time.Now().Add(1 * time.Second)
	expired := false
	for time.Now().Before(deadline) {
		pendingSaveMu.Lock()
		_, exists := pendingSaves[xferID]
		pendingSaveMu.Unlock()
		if !exists {
			expired = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !expired {
		t.Fatalf("expected pendingSaves[%d] to be deleted after TTL", xferID)
	}

	// Late Tab 255 data frame for expired transfer must NOT write stale.txt
	handleDataChannelWrite(xferID, []byte("late-payload"), conn)
	if _, err := os.Stat(filepath.Join(workDir, "stale.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale.txt should not be written after TTL expiry")
	}

	// Another viewer can now reuse xferID cleanly
	handlePrepareSave("fresh.txt", "viewer-fresh", xferID, conn)
	var msg2 map[string]interface{}
	if err := client.ReadJSON(&msg2); err != nil || msg2["action"] != "ready_for_data" || msg2["target_conn"] != "viewer-fresh" {
		t.Fatalf("expected ready_for_data for viewer-fresh after expiry, got err=%v msg=%+v", err, msg2)
	}
}

func TestHandleReqDirWithID(t *testing.T) {
	workDir := newCanonicalTempDir(t)
	subDir := filepath.Join(workDir, "a")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "note.txt"), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}

	origWorkDir := hostWorkDir
	origSandbox := hostSandbox
	t.Cleanup(func() {
		hostWorkDir = origWorkDir
		hostSandbox = origSandbox
	})
	hostWorkDir = workDir
	hostSandbox = true

	conn, client := newTestConnPair(t)

	// 1. Relative request with request_id echoes request_id on canonical dir_data
	handleReqDirWithID("a", "dir-42", "viewer-1", conn)
	var okMsg map[string]interface{}
	if err := client.ReadJSON(&okMsg); err != nil {
		t.Fatalf("read dir_data failed: %v", err)
	}
	if okMsg["action"] != "dir_data" || okMsg["request_id"] != "dir-42" || okMsg["target_conn"] != "viewer-1" {
		t.Fatalf("unexpected dir_data response: %+v", okMsg)
	}
	wantPath := filepath.ToSlash(subDir)
	if okMsg["path"] != wantPath {
		t.Fatalf("expected canonical path %q, got %v", wantPath, okMsg["path"])
	}

	// 2. Error response also echoes request_id
	handleReqDirWithID("missing-dir", "dir-43", "viewer-1", conn)
	var errMsg map[string]interface{}
	if err := client.ReadJSON(&errMsg); err != nil {
		t.Fatalf("read fm_error failed: %v", err)
	}
	if errMsg["action"] != "fm_error" || errMsg["request_id"] != "dir-43" {
		t.Fatalf("unexpected fm_error response: %+v", errMsg)
	}

	// 3. Legacy request without request_id omits request_id field
	handleReqDir("a", "viewer-legacy", conn)
	var legacyMsg map[string]interface{}
	if err := client.ReadJSON(&legacyMsg); err != nil {
		t.Fatalf("read legacy dir_data failed: %v", err)
	}
	if _, hasReqID := legacyMsg["request_id"]; hasReqID {
		t.Fatalf("expected legacy dir_data without request_id, got %+v", legacyMsg)
	}
}

func TestBuildTabCreatedMessage(t *testing.T) {
	withCreator := buildTabCreatedMessage(2, "Terminal 2", "v-web-abc")
	if withCreator["action"] != "tab_created" || withCreator["tab_id"] != byte(2) || withCreator["title"] != "Terminal 2" || withCreator["creator_id"] != "v-web-abc" {
		t.Fatalf("unexpected tab_created with creator_id: %+v", withCreator)
	}

	aiMsg := buildTabCreatedMessage(3, "[AI]", "ai")
	if aiMsg["creator_id"] != "ai" || aiMsg["title"] != "[AI]" {
		t.Fatalf("unexpected AI tab_created message: %+v", aiMsg)
	}

	legacy := buildTabCreatedMessage(1, "Terminal 1", "")
	if _, hasCreator := legacy["creator_id"]; hasCreator {
		t.Fatalf("expected empty creator_id to be omitted, got %+v", legacy)
	}
}

func readNextNonEventControl(t *testing.T, client *websocket.Conn) map[string]interface{} {
	t.Helper()
	for {
		mt, data, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read ws frame: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg map[string]interface{}
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("unmarshal text frame: %v", err)
		}
		if msg["action"] == "event_log" {
			continue
		}
		return msg
	}
}

func TestHandleRenameFileRefusesOverwrite(t *testing.T) {
	workDir := newCanonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "dst.md"), []byte("keep-me"), 0644); err != nil {
		t.Fatal(err)
	}

	origWorkDir := hostWorkDir
	origSandbox := hostSandbox
	t.Cleanup(func() {
		hostWorkDir = origWorkDir
		hostSandbox = origSandbox
	})
	hostWorkDir = workDir
	hostSandbox = true

	conn, client := newTestConnPair(t)

	// 1. Renaming src.txt -> existing dst.md must fail with EEXIST without overwriting dst.md
	handleRenameFile("src.txt", "dst.md", "v1", conn)
	errMsg := readNextNonEventControl(t, client)
	if errMsg["action"] != "fm_error" || errMsg["code"] != "EEXIST" {
		t.Fatalf("expected EEXIST fm_error, got %+v", errMsg)
	}
	if b, err := os.ReadFile(filepath.Join(workDir, "dst.md")); err != nil || string(b) != "keep-me" {
		t.Fatalf("dst.md must not be overwritten, got err=%v content=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(workDir, "src.txt")); err != nil || string(b) != "source" {
		t.Fatalf("src.txt must still exist, got err=%v content=%q", err, string(b))
	}

	// 2. Explicit overwrite=true succeeds
	handleRenameFileWithOptions("src.txt", "dst.md", true, "v1", conn)
	okMsg := readNextNonEventControl(t, client)
	if okMsg["action"] != "file_renamed" {
		t.Fatalf("expected file_renamed, got %+v", okMsg)
	}
	if b, err := os.ReadFile(filepath.Join(workDir, "dst.md")); err != nil || string(b) != "source" {
		t.Fatalf("expected dst.md to have overwritten content, got %q", string(b))
	}
}

func TestPrepareSaveConflictAndDeleted(t *testing.T) {
	workDir := newCanonicalTempDir(t)
	target := filepath.Join(workDir, "doc.txt")
	if err := os.WriteFile(target, []byte("initial"), 0644); err != nil {
		t.Fatal(err)
	}

	origWorkDir := hostWorkDir
	origSandbox := hostSandbox
	origBuf := getMaxBufferSize()
	t.Cleanup(func() {
		hostWorkDir = origWorkDir
		hostSandbox = origSandbox
		setMaxBufferSize(origBuf)
		pendingSaveMu.Lock()
		pendingSaves = make(map[uint32]*PendingSave)
		pendingSaveMu.Unlock()
	})
	hostWorkDir = workDir
	hostSandbox = true
	setMaxBufferSize(1024 * 1024)

	conn, client := newTestConnPair(t)

	// 1. Open file and capture base hash from read_file_start
	handleReqReadFile("doc.txt", "v1", 101, conn)
	startMsg := readNextNonEventControl(t, client)
	baseHash, _ := startMsg["hash"].(string)
	if baseHash == "" {
		t.Fatalf("expected non-empty hash in read_file_start, got %+v", startMsg)
	}

	// 2. Modify externally -> prepare_save without force must reject with CONFLICT
	if err := os.WriteFile(target, []byte("external-edit"), 0644); err != nil {
		t.Fatal(err)
	}
	handlePrepareSaveWithOptions("doc.txt", "v1", 102, baseHash, false, conn)
	conflictMsg := readNextNonEventControl(t, client)
	if conflictMsg["action"] != "fm_error" || conflictMsg["code"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT fm_error, got %+v", conflictMsg)
	}

	// 3. force=true overwrites and returns updated hash
	handlePrepareSaveWithOptions("doc.txt", "v1", 103, baseHash, true, conn)
	readyMsg := readNextNonEventControl(t, client)
	if readyMsg["action"] != "ready_for_data" {
		t.Fatalf("expected ready_for_data on force save, got %+v", readyMsg)
	}
	handleDataChannelWrite(103, []byte("forced-save"), conn)
	savedMsg := readNextNonEventControl(t, client)
	if savedMsg["action"] != "file_saved" {
		t.Fatalf("expected file_saved, got %+v", savedMsg)
	}
	newHash, _ := savedMsg["hash"].(string)
	if newHash == "" || newHash == baseHash {
		t.Fatalf("expected updated hash after save, got %q", newHash)
	}

	// 4. Delete externally -> prepare_save with hash without force rejects with ENOENT_CONFLICT
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	handlePrepareSaveWithOptions("doc.txt", "v1", 104, newHash, false, conn)
	delMsg := readNextNonEventControl(t, client)
	if delMsg["action"] != "fm_error" || delMsg["code"] != "ENOENT_CONFLICT" {
		t.Fatalf("expected ENOENT_CONFLICT fm_error, got %+v", delMsg)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("deleted file must not be recreated when ENOENT_CONFLICT rejected")
	}
}

func TestFormatExecArgsQuoting(t *testing.T) {
	posix := formatPOSIXExecArgs([]string{"python3", "-c", "print('a b')"})
	if posix != `python3 -c 'print('\''a b'\'')'` {
		t.Fatalf("unexpected POSIX quoting: %q", posix)
	}
	ps := formatPowerShellExecArgs([]string{"python", "-c", "print('a b')"})
	if ps != `python -c 'print(''a b'')'` {
		t.Fatalf("unexpected PowerShell quoting: %q", ps)
	}
	psSpaceCmd := formatPowerShellExecArgs([]string{"C:\\Program Files\\app.exe", "arg with space"})
	if psSpaceCmd != `& 'C:\Program Files\app.exe' 'arg with space'` {
		t.Fatalf("unexpected PowerShell quoted binary: %q", psSpaceCmd)
	}
}

func TestStopByTargetErrorsOnMissingPIDAndWorksAcrossCwd(t *testing.T) {
	// 1. Missing numeric PID must return errProcessNotFound
	if _, _, err := stopByTarget("99999999"); !errors.Is(err, errProcessNotFound) {
		t.Fatalf("expected errProcessNotFound for missing PID, got %v", err)
	}

	// 2. Session PID written from dirA can be found from dirB (different cwd)
	dirA := t.TempDir()
	dirB := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}
	const fakeSession = "stopcwd01"
	const deadPID = 99999998
	writeSessionPidFiles(fakeSession, deadPID)
	t.Cleanup(func() { removeSessionPidFiles(fakeSession, deadPID) })

	if err := os.Chdir(dirB); err != nil {
		t.Fatal(err)
	}
	_, _, stopErr := stopByTarget(fakeSession)
	if !errors.Is(stopErr, errProcessNotFound) {
		t.Fatalf("expected errProcessNotFound when stopping stale session from another cwd, got %v", stopErr)
	}
	// Stale PID file in os.TempDir should be cleaned up automatically
	globalPidPath := filepath.Join(os.TempDir(), fmt.Sprintf("rmte-%s.pid", fakeSession))
	if _, statErr := os.Stat(globalPidPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected stale global PID file %s to be removed", globalPidPath)
	}
}

func TestByteCoalescerMergesRapidChunks(t *testing.T) {
	var mu sync.Mutex
	var frames [][]byte
	var combined []byte
	c := newByteCoalescer(25*time.Millisecond, 32*1024, func(chunk []byte) {
		mu.Lock()
		frames = append(frames, append([]byte(nil), chunk...))
		combined = append(combined, chunk...)
		mu.Unlock()
	})

	var expected strings.Builder
	for i := 0; i < 200; i++ {
		line := fmt.Sprintf("line-%d\n", i)
		expected.WriteString(line)
		c.Push([]byte(line))
	}
	c.Close()

	mu.Lock()
	defer mu.Unlock()
	if string(combined) != expected.String() {
		t.Fatalf("combined output mismatch: got %d bytes, want %d", len(combined), expected.Len())
	}
	if len(frames) >= 200 {
		t.Fatalf("expected rapid pushes to coalesce into far fewer frames, got %d frames", len(frames))
	}
}

func TestByteCoalescerFlushesMaxBytesImmediately(t *testing.T) {
	done := make(chan []byte, 4)
	c := newByteCoalescer(5*time.Second, 64, func(chunk []byte) {
		done <- append([]byte(nil), chunk...)
	})
	defer c.Close()

	payload := strings.Repeat("A", 130) // 130 >= 64 -> flushes 64 + 64 without waiting 5s
	start := time.Now()
	c.Push([]byte(payload))

	var got []byte
	for len(got) < 128 {
		select {
		case ch := <-done:
			if len(ch) > 64 {
				t.Fatalf("expected chunk <= maxBytes (64), got %d", len(ch))
			}
			got = append(got, ch...)
		case <-time.After(time.Second):
			t.Fatalf("expected immediate flush when reaching maxBytes, waited too long")
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("expected immediate maxBytes flush, took %v", elapsed)
	}
}

func TestByteCoalescerCloseFlushesRemainder(t *testing.T) {
	var mu sync.Mutex
	var got []byte
	c := newByteCoalescer(5*time.Second, 1024, func(chunk []byte) {
		mu.Lock()
		got = append(got, chunk...)
		mu.Unlock()
	})
	c.Push([]byte("tail"))
	start := time.Now()
	c.Close()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("expected Close to flush immediately without waiting for timer, took %v", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if string(got) != "tail" {
		t.Fatalf("expected flushed tail 'tail', got %q", string(got))
	}
}

func TestByteCoalescerMaxPendingBackpressure(t *testing.T) {
	unblockEmit := make(chan struct{})
	firstEmitted := make(chan struct{}, 1)
	var totalBytes int
	var mu sync.Mutex

	c := newByteCoalescerWithMaxPending(5*time.Millisecond, 16, 64, func(chunk []byte) {
		select {
		case firstEmitted <- struct{}{}:
		default:
		}
		<-unblockEmit
		mu.Lock()
		totalBytes += len(chunk)
		mu.Unlock()
	})

	// Push 16 bytes -> triggers emit and blocks inside emit on unblockEmit.
	c.Push([]byte(strings.Repeat("x", 16)))
	<-firstEmitted

	// The emitting 16-byte batch still counts toward the 64-byte budget.
	c.Push([]byte(strings.Repeat("y", 48)))
	pushDone := make(chan struct{})
	go func() {
		c.Push([]byte("overflow"))
		close(pushDone)
	}()

	select {
	case <-pushDone:
		t.Fatalf("expected Push to block when pending buffer reached maxPending")
	case <-time.After(60 * time.Millisecond):
	}

	close(unblockEmit)
	select {
	case <-pushDone:
	case <-time.After(time.Second):
		t.Fatalf("expected Push to unblock once emitter drained")
	}
	c.Close()

	mu.Lock()
	defer mu.Unlock()
	if totalBytes != 16+48+len("overflow") {
		t.Fatalf("expected all 72 bytes emitted, got %d", totalBytes)
	}
}

func TestByteCoalescerOversizedPushAndClose(t *testing.T) {
	for _, closeWhileBlocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("closeWhileBlocked=%v", closeWhileBlocked), func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			var releaseOnce sync.Once
			var got []byte
			c := newByteCoalescerWithMaxPending(time.Millisecond, 16, 64, func(chunk []byte) {
				once.Do(func() { close(entered) })
				<-release
				got = append(got, chunk...)
			})
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				c.Close()
			})
			payload := strings.Repeat("oversized", 100)
			pushed := make(chan struct{})
			go func() {
				c.Push([]byte(payload))
				close(pushed)
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("emitter did not start")
			}
			c.mu.Lock()
			pending := c.pending
			c.mu.Unlock()
			if pending != 64 {
				t.Fatalf("pending payload = %d, want 64 including in-flight batch", pending)
			}
			select {
			case <-pushed:
				t.Fatal("oversized Push bypassed the pending budget")
			default:
			}
			closed := make(chan struct{})
			if closeWhileBlocked {
				go func() {
					c.Close()
					close(closed)
				}()
				select {
				case <-pushed:
				case <-time.After(time.Second):
					t.Fatal("Close did not wake blocked Push")
				}
			}
			releaseOnce.Do(func() { close(release) })
			if closeWhileBlocked {
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("Close did not finish after emitter resumed")
				}
				if string(got) != payload[:64] {
					t.Fatalf("Close did not flush accepted prefix: %q", got)
				}
			} else {
				select {
				case <-pushed:
				case <-time.After(time.Second):
					t.Fatal("oversized Push did not finish after drain")
				}
				c.Close()
				if string(got) != payload {
					t.Fatal("oversized Push lost or reordered bytes")
				}
			}
		})
	}
}

func TestEventLogCandidateDirs(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")

	// Portable binary keeps its own directory first, then cache dir (no TempDir root).
	portableExe := filepath.Join(root, "portable", "rmte")
	gotPortable := eventLogCandidateDirsFor(portableExe, portableExe, cacheDir)
	wantPortable := []string{
		filepath.Join(root, "portable"),
		filepath.Join(cacheDir, "rmte", "logs"),
	}
	if len(gotPortable) != len(wantPortable) {
		t.Fatalf("portable candidates = %v; want %v", gotPortable, wantPortable)
	}
	for i := range wantPortable {
		if gotPortable[i] != wantPortable[i] {
			t.Errorf("portable[%d] = %q; want %q", i, gotPortable[i], wantPortable[i])
		}
	}

	// Direct npm install path skips node_modules/@milio48/rmte/... (and node_modules/rmte/...) and writes to cache dir only.
	npmExe := filepath.Join(root, "node_modules", "@milio48", "rmte", "vendor", "rmte")
	gotNpm := eventLogCandidateDirsFor(npmExe, npmExe, cacheDir)
	wantNpm := []string{
		filepath.Join(cacheDir, "rmte", "logs"),
	}
	if len(gotNpm) != len(wantNpm) {
		t.Fatalf("npm candidates = %v; want %v", gotNpm, wantNpm)
	}
	for i := range wantNpm {
		if gotNpm[i] != wantNpm[i] {
			t.Errorf("npm[%d] = %q; want %q", i, gotNpm[i], wantNpm[i])
		}
	}

	// Symlink pointing into node_modules/rmte/... also skips executable dir.
	symlinkExe := filepath.Join(root, "bin", "rmte")
	gotSymlink := eventLogCandidateDirsFor(symlinkExe, npmExe, cacheDir)
	if len(gotSymlink) != len(wantNpm) {
		t.Fatalf("symlinked npm candidates = %v; want %v", gotSymlink, wantNpm)
	}
	for i := range wantNpm {
		if gotSymlink[i] != wantNpm[i] {
			t.Errorf("symlink[%d] = %q; want %q", i, gotSymlink[i], wantNpm[i])
		}
	}

	// Verify os.TempDir() root is never included as a fallback candidate.
	for _, d := range eventLogCandidateDirs() {
		if filepath.Clean(d) == filepath.Clean(os.TempDir()) {
			t.Errorf("eventLogCandidateDirs() must not include shared TempDir root %q", d)
		}
	}
}

func TestOpenEventLogInDirsFallbackAndPerms(t *testing.T) {
	root := t.TempDir()
	blockerFile := filepath.Join(root, "not-a-dir")
	if err := os.WriteFile(blockerFile, []byte("x"), 0600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	fallbackDir := filepath.Join(root, "cache", "rmte", "logs")

	f, logPath, err := openEventLogInDirs("sess123", []string{blockerFile, fallbackDir})
	if err != nil {
		t.Fatalf("openEventLogInDirs failed: %v", err)
	}
	defer f.Close()

	wantPath := filepath.Join(fallbackDir, "rmte-sess123.log")
	if logPath != wantPath {
		t.Errorf("logPath = %q; want %q", logPath, wantPath)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatalf("stat %q: %v", logPath, err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("new log file perm = %#o; want 0600", perm)
		}
	}

	// Pre-existing 0644 log file must be tightened to 0600 on open.
	legacyDir := filepath.Join(root, "legacy")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	legacyPath := filepath.Join(legacyDir, "rmte-old01.log")
	if err := os.WriteFile(legacyPath, []byte("old-entry\n"), 0644); err != nil {
		t.Fatalf("write legacy log: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(legacyPath, 0644); err != nil {
			t.Fatalf("chmod legacy log 0644: %v", err)
		}
	}
	fLegacy, gotLegacyPath, err := openEventLogInDirs("old01", []string{legacyDir})
	if err != nil {
		t.Fatalf("openEventLogInDirs on legacy file failed: %v", err)
	}
	defer fLegacy.Close()
	if gotLegacyPath != legacyPath {
		t.Errorf("legacy path = %q; want %q", gotLegacyPath, legacyPath)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(legacyPath)
		if err != nil {
			t.Fatalf("stat legacy %q: %v", legacyPath, err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("tightened legacy log file perm = %#o; want 0600", perm)
		}
	}

	// Read-only executable directory falls back to cache dir (non-root Unix).
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(root, "readonly-exe")
		if err := os.MkdirAll(roDir, 0500); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0700) })
		fRO, roPath, err := openEventLogInDirs("ro01", []string{roDir, fallbackDir})
		if err != nil {
			t.Fatalf("openEventLogInDirs read-only fallback failed: %v", err)
		}
		defer fRO.Close()
		if roPath != filepath.Join(fallbackDir, "rmte-ro01.log") {
			t.Errorf("read-only fallback path = %q; want %q", roPath, filepath.Join(fallbackDir, "rmte-ro01.log"))
		}
	}

	// All failing dirs must return an error without panicking.
	if f2, _, err2 := openEventLogInDirs("sess999", []string{blockerFile}); err2 == nil {
		if f2 != nil {
			f2.Close()
		}
		t.Fatalf("expected error when all candidate dirs fail")
	}
}

func TestSessionFileConstructorsRejectInvalidSessionIDs(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "nested", "work")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	invalidIDs := []string{
		"a/../../evil",
		"../evil",
		"bad_id",
		"toolongsessionid",
		"a\\..\\evil",
	}

	for _, badID := range invalidIDs {
		if f, _, err := openEventLogInDirs(badID, []string{workDir}); err == nil {
			if f != nil {
				_ = f.Close()
			}
			t.Errorf("openEventLogInDirs(%q) succeeded; want error", badID)
		}

		if got := metaFilename(badID); got != "" {
			t.Errorf("metaFilename(%q) = %q; want empty string", badID, got)
		}
		if err := saveSessionMeta(SessionMeta{SessionID: badID, PID: os.Getpid()}); err == nil {
			t.Errorf("saveSessionMeta(%q) succeeded; want error", badID)
		}
		if _, err := loadSessionMeta(badID); err == nil {
			t.Errorf("loadSessionMeta(%q) succeeded; want error", badID)
		}
		removeSessionMeta(badID)

		writeSessionPidFiles(badID, os.Getpid())
		removeSessionPidFiles(badID, os.Getpid())
	}

	// Confirm no stray files were created anywhere under root.
	var created []string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr == nil && !info.IsDir() {
			created = append(created, path)
		}
		return nil
	})
	if len(created) > 0 {
		t.Fatalf("unexpected files created for invalid session IDs: %v", created)
	}
}

func TestHostAuthRejectsMismatchedSessionIDWSAndNoPollFallback(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var pollHitsMu sync.Mutex
	pollHits := 0

	cases := []struct {
		name            string
		returnedSession string
	}{
		{"traversal", "a/../../evil"},
		{"different_valid", "other99"},
		{"empty", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pollHitsMu.Lock()
			pollHits = 0
			pollHitsMu.Unlock()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/poll/") {
					pollHitsMu.Lock()
					pollHits++
					pollHitsMu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"type":       "auth_success",
						"session_id": "abc123",
						"conn_id":    "c1",
						"poll_token": "tok1",
					})
					return
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				var req map[string]any
				if err := conn.ReadJSON(&req); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{
					"type":       "auth_success",
					"session_id": tc.returnedSession,
				})
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			opts := HostOptions{DialURL: wsURL}

			// Direct WS auth must reject mismatch with terminal (non-errWSHandshake) error.
			conn, _, err := dialAndAuthHostWS(opts, "abc123", "tok", "inst1", 2*time.Second)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("dialAndAuthHostWS succeeded for returned session %q; want mismatch error", tc.returnedSession)
			}
			if !strings.Contains(err.Error(), "mismatched session_id") {
				t.Fatalf("unexpected error: %v", err)
			}
			if errors.Is(err, errWSHandshake) {
				t.Fatalf("mismatch error must not wrap errWSHandshake: %v", err)
			}
			if !isTerminalHostReconnectError(err) {
				t.Fatalf("mismatch error must be treated as terminal on reconnect: %v", err)
			}

			// Auto transport must NOT fall back to HTTPS polling on WS session_id mismatch.
			conn2, _, _, err2 := dialAndAuthHost(opts, "abc123", "tok", "inst1", pollTransportAuto)
			if err2 == nil {
				_ = conn2.Close()
				t.Fatalf("dialAndAuthHost(auto) succeeded; want mismatch error")
			}
			pollHitsMu.Lock()
			gotPollHits := pollHits
			pollHitsMu.Unlock()
			if gotPollHits != 0 {
				t.Fatalf("dialAndAuthHost(auto) fell back to HTTPS polling (%d hits) after WS session_id mismatch", gotPollHits)
			}
		})
	}
}

func TestHostAuthRejectsMismatchedSessionIDPolling(t *testing.T) {
	cases := []struct {
		name            string
		returnedSession string
	}{
		{"traversal", "a/../../evil"},
		{"different_valid", "other99"},
		{"empty", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":       "auth_success",
					"session_id": tc.returnedSession,
					"conn_id":    "c1",
					"poll_token": "tok1",
				})
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			opts := HostOptions{DialURL: wsURL}

			conn, _, err := connectHostPollClient(opts, "abc123", "tok", "inst1")
			if err == nil {
				_ = conn.Close()
				t.Fatalf("connectHostPollClient succeeded for returned session %q; want mismatch error", tc.returnedSession)
			}
			if !strings.Contains(err.Error(), "mismatched session_id") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
