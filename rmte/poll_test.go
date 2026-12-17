package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func resetPollTestGlobals(t *testing.T) {
	t.Helper()
	origCfg := serverCfg
	origHostWorkDir := hostWorkDir
	origHostSandbox := hostSandbox
	origHostCtl := hostCtl
	origHostConn := getHostConn()
	origOpts := getHostOptions()
	origBuf := getMaxBufferSize()
	origExpiry := getPollConnExpiry()

	t.Cleanup(func() {
		// All scoped test servers and mock host workers have exited before this
		// outer cleanup runs (LIFO), leaving only sweeper/registry state to reset.
		sessionMu.Lock()
		oldSessions := sessions
		sessions = make(map[string]*Session)
		sessionMu.Unlock()

		for _, s := range oldSessions {
			s.Mutex.Lock()
			if s.ReconnectTimer != nil {
				s.ReconnectTimer.Stop()
				s.ReconnectTimer = nil
			}
			s.Mutex.Unlock()
		}

		pollUnregWG.Wait()
		handleAIExecReset("", nil)

		pollRegMu.Lock()
		pollRegistry = make(map[string]*pollConn)
		pollClosedReasons = make(map[string]pollClosedEntry)
		pollRegMu.Unlock()
		resetSessionAuthLimiter()
		resetMCPAuthLimiter()
		mcpPlaintextMu.Lock()
		mcpPlaintextIndex = make(map[string]*Session)
		mcpPlaintextMu.Unlock()
		resetHostMCPPlaintext()

		serverCfg = origCfg
		hostWorkDir = origHostWorkDir
		hostSandbox = origHostSandbox
		hostCtl = origHostCtl
		setHostConn(origHostConn)
		setHostOptions(origOpts)
		setMaxBufferSize(origBuf)
		setPollConnExpiry(origExpiry)
	})
}

func startPollTestMux(t *testing.T, maxViewers int, noCLI bool) (*httptest.Server, string) {
	t.Helper()
	serverCfg = &ServeConfig{
		Mode:       modeHybrid,
		Port:       0,
		WebPath:    "/",
		WSPath:     "/ws-rmte",
		MaxViewers: maxViewers,
		NoCLI:      noCLI,
	}
	sessionMu.Lock()
	sessions = make(map[string]*Session)
	sessionMu.Unlock()
	pollRegMu.Lock()
	pollRegistry = make(map[string]*pollConn)
	pollRegMu.Unlock()

	var muxWSWG sync.WaitGroup
	mux := http.NewServeMux()
	mux.HandleFunc(serverCfg.WSPath, func(w http.ResponseWriter, r *http.Request) {
		muxWSWG.Add(1)
		defer muxWSWG.Done()
		handleWS(w, r)
	})
	mux.HandleFunc(relayPollPrefixForWS(serverCfg.WSPath), handlePollHTTP)

	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		sessionMu.RLock()
		for _, s := range sessions {
			s.Mutex.Lock()
			if s.ReconnectTimer != nil {
				s.ReconnectTimer.Stop()
				s.ReconnectTimer = nil
			}
			if s.Host != nil {
				_ = s.Host.Close()
			}
			for _, conns := range s.Viewers {
				for _, vc := range conns {
					_ = vc.Close()
				}
			}
			s.Mutex.Unlock()
		}
		sessionMu.RUnlock()

		srv.Close()
		muxWSWG.Wait()
		pollUnregWG.Wait()
	})
	return srv, "ws" + strings.TrimPrefix(srv.URL, "http") + serverCfg.WSPath
}

func startMockPollHost(t *testing.T, wsURL, sessionID, password, workDir string) (*SafeConn, chan struct{}, chan map[string]interface{}) {
	t.Helper()
	// Isolate $HOME so Unix ~/.bashrc (e.g. "cd /working_dir") cannot hijack PTY CWD.
	t.Setenv("HOME", workDir)
	// Reset global [AI] tab so every test spawns its PTY cleanly inside workDir
	// rather than reusing a previous test's deleted t.TempDir() CWD on Linux.
	handleAIExecReset("", nil)

	keys, err := deriveSessionKeys(password, sessionID)
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}
	if canonical, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = canonical
	}
	hostWorkDir = filepath.ToSlash(workDir)
	hostSandbox = true
	setMaxBufferSize(16 * 1024 * 1024)
	setHostOptions(HostOptions{
		AllowExec: true,
		Sandbox:   true,
		Buffer:    16,
		MaxChat:   10,
	})

	rawHost, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("host dial: %v", err)
	}
	hostConn := &SafeConn{Conn: rawHost}
	if err := hostConn.WriteJSON(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       sessionID,
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
		"buffer":           16,
		"host_instance_id": getHostInstanceID(),
	}); err != nil {
		_ = hostConn.Close()
		t.Fatalf("host auth write: %v", err)
	}
	var hostAuthResp map[string]interface{}
	if err := hostConn.ReadJSON(&hostAuthResp); err != nil || hostAuthResp["type"] != "auth_success" {
		_ = hostConn.Close()
		t.Fatalf("host auth failed: err=%v resp=%+v", err, hostAuthResp)
	}

	hostCtl = newCtlChannel(getAESGCM(), sessionID, true)
	hostConn.ctl = hostCtl
	setHostConn(hostConn)
	announceHostEpoch(hostConn)

	hostDone := make(chan struct{})
	events := make(chan map[string]interface{}, 32)
	var workersWG sync.WaitGroup
	go func() {
		defer close(hostDone)
		defer workersWG.Wait()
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
				select {
				case events <- ctrl:
				default:
				}
				switch action {
				case ctlHelloAction:
					_ = hostConn.WriteJSON(map[string]interface{}{
						"type":        "control",
						"action":      ctlHelloAction,
						"target_conn": targetConn,
					})
				case "req_read_file":
					reqPath, _ := ctrl["path"].(string)
					workersWG.Add(1)
					go func() {
						defer workersWG.Done()
						handleReqReadFile(reqPath, targetConn, ctrlTransferID(ctrl), hostConn)
					}()
				case "prepare_save", "prepare_upload":
					reqPath, _ := ctrl["path"].(string)
					workersWG.Add(1)
					go func() {
						defer workersWG.Done()
						handlePrepareSave(reqPath, targetConn, ctrlTransferID(ctrl), hostConn)
					}()
				case "ai_exec":
					workersWG.Add(1)
					go func() {
						defer workersWG.Done()
						handleAIExec(ctrl, hostConn)
					}()
				case "ai_get_info":
					handleAIGetInfo(targetConn, hostConn)
				}
			}
		}
	}()
	t.Cleanup(func() {
		_ = hostConn.Close()
		<-hostDone
	})
	return hostConn, hostDone, events
}

func doTestPollAuth(t *testing.T, baseURL, sessionID, viewerID, authToken string) (connID, pollToken string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"type":             "auth",
		"role":             "viewer",
		"session_id":       sessionID,
		"viewer_id":        viewerID,
		"auth_token":       authToken,
		"protocol_version": protocolVersion,
		"client":           "cli",
	})
	resp, err := http.Post(baseURL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /auth: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth status=%d body=%s", resp.StatusCode, string(raw))
	}
	var res struct {
		Type      string `json:"type"`
		ConnID    string `json:"conn_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Type != "auth_success" {
		t.Fatalf("POST /auth invalid response: %s", string(raw))
	}
	return res.ConnID, res.PollToken
}

func doTestPollFetch(t *testing.T, baseURL, connID, pollToken string, after uint64, wait int) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/ws-rmte-poll/poll?after=%d&wait=%d", baseURL, after, wait), nil)
	if err != nil {
		t.Fatalf("NewRequest /poll: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+pollToken)
	req.Header.Set("X-RMTE-Conn", connID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /poll: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll /poll: %v", err)
	}
	return resp, body
}

func doTestPollSend(t *testing.T, baseURL, connID, pollToken string, seq uint64, xType string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/ws-rmte-poll/send", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest /send: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+pollToken)
	req.Header.Set("X-RMTE-Conn", connID)
	req.Header.Set("X-RMTE-Seq", fmt.Sprintf("%d", seq))
	req.Header.Set("X-RMTE-Type", xType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /send: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func TestResolveBotTransportModeAndDerivedURLs(t *testing.T) {
	t.Setenv("RMTE_TRANSPORT", "")
	m, err := resolveBotTransportMode()
	if err != nil || m != pollTransportAuto {
		t.Fatalf("expected auto for unset, got mode=%q err=%v", m, err)
	}

	t.Setenv("RMTE_TRANSPORT", "auto")
	m, err = resolveBotTransportMode()
	if err != nil || m != pollTransportAuto {
		t.Fatalf("expected auto for RMTE_TRANSPORT=auto, got mode=%q err=%v", m, err)
	}

	t.Setenv("RMTE_TRANSPORT", "ws")
	if m, err := resolveBotTransportMode(); err != nil || m != pollTransportWS {
		t.Fatalf("expected ws, got mode=%q err=%v", m, err)
	}

	t.Setenv("RMTE_TRANSPORT", "https")
	if m, err := resolveBotTransportMode(); err != nil || m != pollTransportHTTPS {
		t.Fatalf("expected https, got mode=%q err=%v", m, err)
	}

	t.Setenv("RMTE_TRANSPORT", "bogus")
	if _, err := resolveBotTransportMode(); err == nil {
		t.Fatal("expected error for invalid RMTE_TRANSPORT=bogus")
	}

	cases := map[string]string{
		"wss://relay.example.com/ws-rmte":  "https://relay.example.com/ws-rmte-poll",
		"https://relay.example.com/custom": "https://relay.example.com/custom-poll",
		"ws://127.0.0.1:3000/ws-rmte":      "http://127.0.0.1:3000/ws-rmte-poll",
		"http://127.0.0.1:3000/ws-rmte/":   "http://127.0.0.1:3000/ws-rmte-poll",
	}
	for in, want := range cases {
		got, err := derivePollBaseURL(in)
		if err != nil || got != want {
			t.Fatalf("derivePollBaseURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	if got, err := deriveWSURL("https://relay.example.com/ws-rmte"); err != nil || got != "wss://relay.example.com/ws-rmte" {
		t.Fatalf("deriveWSURL(https) = %q, %v", got, err)
	}
	if got, err := deriveWSURL("http://127.0.0.1:3000/ws-rmte"); err != nil || got != "ws://127.0.0.1:3000/ws-rmte" {
		t.Fatalf("deriveWSURL(http) = %q, %v", got, err)
	}
}

func TestPollConnMailboxRedeliveryBinaryFilterAndOverflow(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "pollunit1", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	keys, _ := deriveSessionKeys("pass1234", "pollunit1")
	connID, pollToken := doTestPollAuth(t, srv.URL, "pollunit1", "v-mb", keys.authToken)
	pc := getPollConn(connID)
	if pc == nil {
		t.Fatal("expected pollConn in registry")
	}

	// Non-Tab-255 binary frame must be silently dropped before buffering.
	if err := pc.WriteMessage(websocket.BinaryMessage, []byte{0, 'h', 'i'}); err != nil {
		t.Fatalf("WriteMessage terminal frame: %v", err)
	}
	resp, _ := doTestPollFetch(t, srv.URL, connID, pollToken, 0, 0)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 after dropped terminal frame, got %d", resp.StatusCode)
	}

	// Enqueue text + Tab 255 binary frames.
	if err := pc.WriteMessage(websocket.TextMessage, []byte(`{"type":"control","action":"one"}`)); err != nil {
		t.Fatalf("WriteMessage text: %v", err)
	}
	tab255 := append([]byte{dataChannelTabID}, []byte("payload-255")...)
	if err := pc.WriteMessage(websocket.BinaryMessage, tab255); err != nil {
		t.Fatalf("WriteMessage tab255: %v", err)
	}

	// Poll with after=0 -> receives both frames.
	resp, body := doTestPollFetch(t, srv.URL, connID, pollToken, 0, 0)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	ackMax := resp.Header.Get("X-RMTE-Ack-Max")
	if ackMax != "2" {
		t.Fatalf("expected X-RMTE-Ack-Max=2, got %q", ackMax)
	}
	frames, err := parsePollBatch(body)
	if err != nil || len(frames) != 2 {
		t.Fatalf("parsePollBatch len=%d err=%v", len(frames), err)
	}

	// Redelivery: polling again with after=0 must return the same unacked frames.
	resp2, body2 := doTestPollFetch(t, srv.URL, connID, pollToken, 0, 0)
	if resp2.StatusCode != http.StatusOK || !bytes.Equal(body, body2) {
		t.Fatalf("expected identical redelivery batch on after=0; status=%d", resp2.StatusCode)
	}

	// Ack seq<=2 -> mailbox becomes empty -> 204.
	resp3, _ := doTestPollFetch(t, srv.URL, connID, pollToken, 2, 0)
	if resp3.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 after ack=2, got %d", resp3.StatusCode)
	}

	// Overflow non-blocking abort at relayWriteQueueDepth + 1.
	for i := 0; i < relayWriteQueueDepth; i++ {
		if err := pc.WriteMessage(websocket.TextMessage, []byte("f")); err != nil {
			t.Fatalf("unexpected error at frame %d: %v", i, err)
		}
	}
	if err := pc.WriteMessage(websocket.TextMessage, []byte("overflow")); !errors.Is(err, errSlowConsumer) {
		t.Fatalf("expected errSlowConsumer on queue overflow, got %v", err)
	}
	resp4, _ := doTestPollFetch(t, srv.URL, connID, pollToken, 2, 0)
	if resp4.StatusCode != http.StatusGone && resp4.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 410 or 401 after overflow abort, got %d", resp4.StatusCode)
	}
}

func TestPollSendDedupeConflictMethodsAndBodyCap(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, events := startMockPollHost(t, wsURL, "pollsend1", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	keys, _ := deriveSessionKeys("pass1234", "pollsend1")
	connID, pollToken := doTestPollAuth(t, srv.URL, "pollsend1", "v-sd", keys.authToken)

	// Method checks -> 405
	respMethod, _ := http.Get(srv.URL + "/ws-rmte-poll/send")
	_ = respMethod.Body.Close()
	if respMethod.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /send expected 405, got %d", respMethod.StatusCode)
	}
	respPostPoll, _ := http.Post(srv.URL+"/ws-rmte-poll/poll", "application/json", nil)
	_ = respPostPoll.Body.Close()
	if respPostPoll.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /poll expected 405, got %d", respPostPoll.StatusCode)
	}

	// Perform hello handshake so botCtl receives the host epoch before sealing ai_get_info.
	botCtl := newCtlChannel(getAESGCM(), "pollsend1", false)
	helloMsg, err := botCtl.seal(map[string]interface{}{"type": "control", "action": ctlHelloAction})
	if err != nil {
		t.Fatalf("seal hello: %v", err)
	}
	rHello, bHello := doTestPollSend(t, srv.URL, connID, pollToken, 1, "text", helloMsg)
	if rHello.StatusCode != http.StatusOK {
		t.Fatalf("hello /send status=%d body=%s", rHello.StatusCode, string(bHello))
	}
	var ackSeq uint64
	deadlineEpoch := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineEpoch) {
		rP, bP := doTestPollFetch(t, srv.URL, connID, pollToken, ackSeq, 1)
		if rP.StatusCode == http.StatusOK {
			batch, _ := parsePollBatch(bP)
			for _, f := range batch {
				if f.seq > ackSeq {
					ackSeq = f.seq
				}
				var outer ctlOuter
				if json.Unmarshal(f.data, &outer) == nil && outer.Type == ctlEnvelopeType {
					if _, flush, _ := botCtl.open(&outer); len(flush) > 0 {
						for _, fm := range flush {
							_ = fm
						}
					}
				}
			}
			botCtl.mu.Lock()
			hasEpoch := botCtl.epoch != ""
			botCtl.mu.Unlock()
			if hasEpoch {
				break
			}
		}
	}

	// Sealed control frame with seq=2 -> reaches host once even if sent twice.
	sealed, err := botCtl.seal(map[string]interface{}{"type": "control", "action": "ai_get_info"})
	if err != nil || sealed == nil {
		t.Fatalf("seal ai_get_info: err=%v sealed=%v", err, sealed)
	}

	r1, b1 := doTestPollSend(t, srv.URL, connID, pollToken, 2, "text", sealed)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("first seq=2 status=%d body=%s", r1.StatusCode, string(b1))
	}
	rDup, bDup := doTestPollSend(t, srv.URL, connID, pollToken, 2, "text", sealed)
	if rDup.StatusCode != http.StatusOK {
		t.Fatalf("duplicate seq=2 status=%d body=%s", rDup.StatusCode, string(bDup))
	}

	// Count host events received for ai_get_info -> must be exactly 1.
	infoCount := 0
	timeout := time.After(400 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-events:
			if ev["action"] == "ai_get_info" {
				infoCount++
			}
		case <-timeout:
			break drainLoop
		}
	}
	if infoCount != 1 {
		t.Fatalf("expected deduped /send seq=2 to reach host once, got %d", infoCount)
	}

	// Out-of-order seq=4 (skipping 3) -> 409 Conflict.
	rConflict, _ := doTestPollSend(t, srv.URL, connID, pollToken, 4, "text", sealed)
	if rConflict.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for out-of-order seq=4, got %d", rConflict.StatusCode)
	}

	// Body > relayPreAuthReadLimit on /auth -> 413.
	bigAuth := make([]byte, relayPreAuthReadLimit+64)
	for i := range bigAuth {
		bigAuth[i] = 'a'
	}
	rBig, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(bigAuth))
	if err != nil {
		t.Fatalf("oversized /auth POST: %v", err)
	}
	_ = rBig.Body.Close()
	if rBig.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized /auth, got %d", rBig.StatusCode)
	}
}

func TestPollOverflowAndCloseUnderSessionMutexNoDeadlock(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "polllock1", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	keys, _ := deriveSessionKeys("pass1234", "polllock1")
	connID1, _ := doTestPollAuth(t, srv.URL, "polllock1", "v-lock1", keys.authToken)
	connID2, _ := doTestPollAuth(t, srv.URL, "polllock1", "v-lock2", keys.authToken)

	sessionMu.RLock()
	sess := sessions["polllock1"]
	sessionMu.RUnlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		sess.Mutex.RLock()
		vc1 := sess.Viewers["v-lock1"][connID1]
		for i := 0; i < relayWriteQueueDepth+5; i++ {
			_ = vc1.WriteMessage(websocket.TextMessage, []byte("x"))
		}
		sess.Mutex.RUnlock()

		sess.Mutex.Lock()
		vc2 := sess.Viewers["v-lock2"][connID2]
		_ = vc2.Close()
		sess.Mutex.Unlock()
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected during pollConn overflow/Close while holding s.Mutex")
	}
}

func TestPollSweepExpiredFreesSlotAndNotifiesHost(t *testing.T) {
	resetPollTestGlobals(t)
	setPollConnExpiry(50 * time.Millisecond)
	srv, wsURL := startPollTestMux(t, 1, false)
	hostConn, hostDone, events := startMockPollHost(t, wsURL, "pollsweep", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	keys, _ := deriveSessionKeys("pass1234", "pollsweep")
	connID, _ := doTestPollAuth(t, srv.URL, "pollsweep", "v-sw", keys.authToken)
	pc := getPollConn(connID)
	pc.mu.Lock()
	pc.lastSeen = time.Now().Add(-time.Second)
	pc.mu.Unlock()

	sweepExpiredPollConns(time.Now())

	// Host should receive viewer_disconnected.
	foundDisconnect := false
	deadline := time.After(2 * time.Second)
waitEv:
	for !foundDisconnect {
		select {
		case ev := <-events:
			if ev["action"] == "viewer_disconnected" && ev["viewer_id"] == "v-sw" {
				foundDisconnect = true
			}
		case <-deadline:
			break waitEv
		}
	}
	if !foundDisconnect {
		t.Fatal("expected viewer_disconnected event after poll conn expired")
	}

	// MaxViewers=1 slot must now be free for a new poll viewer.
	_, _ = doTestPollAuth(t, srv.URL, "pollsweep", "v-sw2", keys.authToken)
}

func TestPollMaxViewersNoCLIAndSessionClosedDrain(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 1, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "pollcap1", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	keys, _ := deriveSessionKeys("pass1234", "pollcap1")
	connID, pollToken := doTestPollAuth(t, srv.URL, "pollcap1", "v-c1", keys.authToken)

	// Second viewer exceeds MaxViewers=1 -> JSON "session full" 403.
	auth2, _ := json.Marshal(map[string]string{
		"type":       "auth",
		"role":       "viewer",
		"session_id": "pollcap1",
		"viewer_id":  "v-c2",
		"auth_token": keys.authToken,
		"client":     "cli",
	})
	respFull, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(auth2))
	if err != nil {
		t.Fatalf("second auth POST: %v", err)
	}
	fullBody, _ := io.ReadAll(respFull.Body)
	_ = respFull.Body.Close()
	if respFull.StatusCode != http.StatusForbidden || !strings.Contains(string(fullBody), "session full") {
		t.Fatalf("expected 403 session full, got %d %s", respFull.StatusCode, string(fullBody))
	}

	// Enqueue session_closed then Close() -> draining preserves queued frame until acked, then 410.
	pc := getPollConn(connID)
	_ = pc.WriteJSON(map[string]interface{}{"type": "control", "action": "session_closed", "message": "bye"})
	_ = pc.Close()

	r1, body1 := doTestPollFetch(t, srv.URL, connID, pollToken, 0, 0)
	if r1.StatusCode != http.StatusOK || !bytes.Contains(body1, []byte("session_closed")) {
		t.Fatalf("expected session_closed during drain, got status=%d body=%q", r1.StatusCode, string(body1))
	}
	ackMax := r1.Header.Get("X-RMTE-Ack-Max")
	var seq uint64
	_, _ = fmt.Sscan(ackMax, &seq)

	r2, _ := doTestPollFetch(t, srv.URL, connID, pollToken, seq, 0)
	if r2.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone after draining queue, got %d", r2.StatusCode)
	}

	// Admin terminateSession queues session_closed then drains to 410 Gone.
	cTerminate, tokTerminate := func() (string, string) {
		sessionMu.RLock()
		s := sessions["pollcap1"]
		sessionMu.RUnlock()
		s.Mutex.Lock()
		delete(s.Viewers, "v-c1")
		s.Mutex.Unlock()
		return doTestPollAuth(t, srv.URL, "pollcap1", "v-c3", keys.authToken)
	}()
	if !terminateSession("pollcap1") {
		t.Fatal("terminateSession returned false")
	}
	rTerm1, termBody := doTestPollFetch(t, srv.URL, cTerminate, tokTerminate, 0, 0)
	if rTerm1.StatusCode != http.StatusOK || !bytes.Contains(termBody, []byte("session_closed")) {
		t.Fatalf("expected session_closed before 410 after terminateSession, got status=%d body=%q", rTerm1.StatusCode, string(termBody))
	}
	var termSeq uint64
	_, _ = fmt.Sscan(rTerm1.Header.Get("X-RMTE-Ack-Max"), &termSeq)
	rTerm2, _ := doTestPollFetch(t, srv.URL, cTerminate, tokTerminate, termSeq, 0)
	if rTerm2.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone after draining terminateSession notice, got %d", rTerm2.StatusCode)
	}

	// NoCLI=true must reject ALL poll /auth requests: client="cli", omitted client, and client="web".
	t.Run("NoCLI", func(t *testing.T) {
		resetPollTestGlobals(t)
		srvNoCLI, _ := startPollTestMux(t, 1, true)
		authNoClientField, _ := json.Marshal(map[string]string{
			"type":       "auth",
			"role":       "viewer",
			"session_id": "pollcap1",
			"viewer_id":  "v-noclient",
			"auth_token": keys.authToken,
		})
		authSpoofWeb, _ := json.Marshal(map[string]string{
			"type":       "auth",
			"role":       "viewer",
			"session_id": "pollcap1",
			"viewer_id":  "v-webspoof",
			"auth_token": keys.authToken,
			"client":     "web",
		})
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"client=cli", auth2},
			{"no client field", authNoClientField},
			{"client=web", authSpoofWeb},
		} {
			respNoCLI, err := http.Post(srvNoCLI.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(tc.body))
			if err != nil {
				t.Fatalf("NoCLI (%s) auth POST: %v", tc.name, err)
			}
			noCLIBody, _ := io.ReadAll(respNoCLI.Body)
			_ = respNoCLI.Body.Close()
			if respNoCLI.StatusCode != http.StatusForbidden || !strings.Contains(string(noCLIBody), "CLI clients are disabled") {
				t.Fatalf("NoCLI (%s) expected 403 CLI disabled, got %d %s", tc.name, respNoCLI.StatusCode, string(noCLIBody))
			}
		}
	})
}

func TestPollAuthErrorClassification(t *testing.T) {
	resetPollTestGlobals(t)

	// 1. JSON error 403 -> preserves exact relay message
	srvJSONErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writePollJSONError(w, http.StatusForbidden, "invalid password")
	}))
	defer srvJSONErr.Close()
	ctl := newCtlChannel(nil, "sess1", false)
	_, err := connectPollClient(srvJSONErr.URL+"/ws-rmte", "sess1", "wrongpass", "v1", "bot", ctl, true)
	if err == nil || !strings.Contains(err.Error(), "invalid password") || errors.Is(err, errPollUnsupported) {
		t.Fatalf("expected verbatim invalid password error, got: %v", err)
	}

	// 2. Non-JSON 404 -> errPollUnsupported
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv404.Close()
	_, err = connectPollClient(srv404.URL+"/ws-rmte", "sess1", "pass", "v1", "bot", ctl, true)
	if !errors.Is(err, errPollUnsupported) {
		t.Fatalf("expected errPollUnsupported on 404 non-JSON, got: %v", err)
	}

	// 3. Non-JSON 403 -> proxy/WAF block error (NOT invalid password)
	srvWAF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>Cloudflare challenge</html>"))
	}))
	defer srvWAF.Close()
	_, err = connectPollClient(srvWAF.URL+"/ws-rmte", "sess1", "pass", "v1", "bot", ctl, true)
	if err == nil || strings.Contains(err.Error(), "invalid password") || !strings.Contains(strings.ToLower(err.Error()), "waf") {
		t.Fatalf("expected proxy/WAF 403 error, got: %v", err)
	}
}

func TestPollIntegrationExecAndMultiMBFileOverHTTPS(t *testing.T) {
	resetPollTestGlobals(t)
	workDir := t.TempDir()
	srv, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "polle2e1", "secret-pass", workDir)
	defer func() { _ = hostConn.Close(); <-hostDone }()

	t.Setenv("RMTE_TRANSPORT", "https")
	bot, err := newBotClient(srv.URL+"/ws-rmte", "polle2e1", "secret-pass", "poll-bot", false)
	if err != nil {
		t.Fatalf("newBotClient HTTPS: %v", err)
	}
	defer bot.Close()

	if _, ok := bot.conn.(*pollClient); !ok {
		t.Fatalf("expected *pollClient when RMTE_TRANSPORT=https, got %T", bot.conn)
	}

	// Two sequential exec commands
	out1, code1, err := bot.ExecCommand("echo poll-exec-one", 10, false, "")
	if err != nil || code1 != 0 || !strings.Contains(out1, "poll-exec-one") {
		t.Fatalf("exec 1 failed: code=%d err=%v out=%q", code1, err, out1)
	}
	out2, code2, err := bot.ExecCommand("echo poll-exec-two", 10, false, "")
	if err != nil || code2 != 0 || !strings.Contains(out2, "poll-exec-two") {
		t.Fatalf("exec 2 failed: code=%d err=%v out=%q", code2, err, out2)
	}

	// Multi-MB file upload + download round-trip over Tab 255 HTTPS polling
	payload := make([]byte, 2*1024*1024+123)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := bot.WriteFile("big.bin", payload); err != nil {
		t.Fatalf("WriteFile multi-MB over polling: %v", err)
	}
	got, err := bot.ReadFile("big.bin")
	if err != nil {
		t.Fatalf("ReadFile multi-MB over polling: %v", err)
	}
	if !bytes.Equal(payload, got) {
		t.Fatalf("multi-MB round-trip mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	// Verify disk copy matches too
	diskBytes, err := os.ReadFile(filepath.Join(workDir, "big.bin"))
	if err != nil || !bytes.Equal(diskBytes, payload) {
		t.Fatalf("disk file verification failed: err=%v len=%d", err, len(diskBytes))
	}
}

func TestPollAutoFallbackAndWrongPasswordNoFallback(t *testing.T) {
	resetPollTestGlobals(t)
	_, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "pollauto", "right-pass", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	// 1. Proxy rejects WS upgrade with 400 -> auto falls back to HTTPS polling.
	blockWSProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte" {
			http.Error(w, "websocket blocked by proxy", http.StatusBadRequest)
			return
		}
		handlePollHTTP(w, r)
	}))
	defer blockWSProxy.Close()

	t.Setenv("RMTE_TRANSPORT", "")
	bot, err := newBotClient(blockWSProxy.URL+"/ws-rmte", "pollauto", "right-pass", "auto-bot", false)
	if err != nil {
		t.Fatalf("expected auto fallback to succeed, got: %v", err)
	}
	if _, ok := bot.conn.(*pollClient); !ok {
		t.Fatalf("expected fallback *pollClient, got %T", bot.conn)
	}
	out, code, err := bot.ExecCommand("echo auto-fallback-ok", 10, false, "")
	if err != nil || code != 0 || !strings.Contains(out, "auto-fallback-ok") {
		t.Fatalf("exec over auto fallback failed: code=%d err=%v out=%q", code, err, out)
	}
	_ = bot.Close()

	// 2. Old relay simulation: WS blocked (400) AND poll endpoint returns 404 non-JSON.
	oldRelayProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte" {
			http.Error(w, "ws blocked", http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	defer oldRelayProxy.Close()

	_, err = newBotClient(oldRelayProxy.URL+"/ws-rmte", "pollauto", "right-pass", "old-bot", false)
	if err == nil || !strings.Contains(err.Error(), "WebSocket handshake failed") || !strings.Contains(err.Error(), "does not support HTTPS polling") {
		t.Fatalf("expected combined WS + poll unsupported error, got: %v", err)
	}

	// 3. Wrong password over WS -> must fail fast with ZERO poll /auth hits.
	var pollHits atomic.Int64
	trackingProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ws-rmte-poll/") {
			pollHits.Add(1)
			handlePollHTTP(w, r)
			return
		}
		handleWS(w, r)
	}))
	defer trackingProxy.Close()

	_, err = newBotClient(trackingProxy.URL+"/ws-rmte", "pollauto", "wrong-pass", "badpw-bot", false)
	if err == nil || !strings.Contains(err.Error(), errMsgInvalidSessionOrPass) {
		t.Fatalf("expected %q error, got: %v", errMsgInvalidSessionOrPass, err)
	}
	if hits := pollHits.Load(); hits != 0 {
		t.Fatalf("expected 0 poll requests when WS auth rejected password, got %d", hits)
	}
}

func TestPollDroppedSendRetryDedupeConcurrentWriteAndResync(t *testing.T) {
	resetPollTestGlobals(t)
	_, wsURL := startPollTestMux(t, 50, false)
	workDir := t.TempDir()
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "pollretry", "retry-pass", workDir)
	defer func() { _ = hostConn.Close(); <-hostDone }()

	// Intercept /send after handshake (dropSeq == 4 -> first command after hello/epoch/unfocus,
	// or simply drop HTTP response on the very next /send once armed): forward to relay,
	// then return 502 so client retries the same seq.
	var dropNextSend atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte-poll/send" {
			body, _ := io.ReadAll(r.Body)
			rec := httptest.NewRecorder()
			reqCopy := r.Clone(r.Context())
			reqCopy.Body = io.NopCloser(bytes.NewReader(body))
			handlePollHTTP(rec, reqCopy)
			if dropNextSend.CompareAndSwap(true, false) {
				http.Error(w, "injected 502 after forward", http.StatusBadGateway)
				return
			}
			for k, vs := range rec.Header() {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		handlePollHTTP(w, r)
	}))
	defer proxy.Close()

	t.Setenv("RMTE_TRANSPORT", "https")
	bot, err := newBotClient(proxy.URL+"/ws-rmte", "pollretry", "retry-pass", "retry-bot", false)
	if err != nil {
		t.Fatalf("newBotClient: %v", err)
	}
	defer bot.Close()

	// Verify dropped /send response triggers client retry with same seq and executes once.
	oncePath := filepath.Join(workDir, "once.txt")
	dropNextSend.Store(true)
	_, onceCode, err := bot.ExecCommand(fmt.Sprintf(`echo retry-once >> "%s"`, oncePath), 10, false, "")
	if err != nil || onceCode != 0 {
		t.Fatalf("retry-once exec failed: code=%d err=%v", onceCode, err)
	}
	onceData, err := os.ReadFile(oncePath)
	if err != nil {
		t.Fatalf("read once.txt: %v", err)
	}
	// PowerShell outputs UTF-16LE with NUL bytes, whereas sh outputs UTF-8.
	cleanedOnce := strings.ReplaceAll(string(onceData), "\x00", "")
	if count := strings.Count(cleanedOnce, "retry-once"); count != 1 {
		t.Fatalf("expected exactly 1 execution on retry, got count=%d in %q", count, cleanedOnce)
	}

	// Concurrent WriteJSON + ExecCommand must serialize cleanly on sendMu (never 409).
	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- bot.conn.WriteJSON(map[string]interface{}{"type": "control", "action": "unfocus", "viewer_id": bot.viewerID})
	}()
	go func() {
		defer wg.Done()
		out, code, e := bot.ExecCommand("echo concurrent-ok", 10, false, "")
		if e != nil || code != 0 || !strings.Contains(out, "concurrent-ok") {
			errCh <- fmt.Errorf("concurrent exec failed: code=%d err=%v out=%q", code, e, out)
			return
		}
		errCh <- nil
	}()
	wg.Wait()
	close(errCh)
	for e := range errCh {
		if e != nil {
			t.Fatal(e)
		}
	}

	// Simulate host disconnect & reconnect mid-session -> new epoch propagates via pollClient and exec succeeds.
	_ = hostConn.Close()
	<-hostDone

	hostConn2, hostDone2, _ := startMockPollHost(t, wsURL, "pollretry", "retry-pass", workDir)
	defer func() { _ = hostConn2.Close(); <-hostDone2 }()

	hostConn2.ctl.mu.Lock()
	wantEpoch := hostConn2.ctl.epoch
	hostConn2.ctl.mu.Unlock()

	deadline := time.Now().Add(3 * time.Second)
	for {
		bot.conn.ctlChannel().mu.Lock()
		gotEpoch := bot.conn.ctlChannel().epoch
		bot.conn.ctlChannel().mu.Unlock()
		if gotEpoch == wantEpoch {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for epoch sync on pollClient (got=%q want=%q)", gotEpoch, wantEpoch)
		}
		time.Sleep(25 * time.Millisecond)
	}

	outAfter, codeAfter, err := bot.ExecCommand("echo after-reconnect", 10, false, "")
	if err != nil || codeAfter != 0 || !strings.Contains(outAfter, "after-reconnect") {
		t.Fatalf("exec after host reconnect failed: code=%d err=%v out=%q", codeAfter, err, outAfter)
	}
}

func TestPollRelayConcurrencyLifecycleAndWireInvariants(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 50, false)
	keys, _ := deriveSessionKeys("pass1234", "polllife")

	// 1. Unknown connID -> 410 Gone; bad X-RMTE-Poll-Token -> 403 Forbidden.
	hostConn, hostDone, events := startMockPollHost(t, wsURL, "polllife", "pass1234", t.TempDir())
	connID, pollToken := doTestPollAuth(t, srv.URL, "polllife", "v-life", keys.authToken)

	reqUnknown, _ := http.NewRequest(http.MethodGet, srv.URL+"/ws-rmte-poll/poll?after=0&wait=0", nil)
	reqUnknown.Header.Set("X-RMTE-Conn", "c-missing")
	reqUnknown.Header.Set("X-RMTE-Poll-Token", pollToken)
	rUnk, _ := http.DefaultClient.Do(reqUnknown)
	_ = rUnk.Body.Close()
	if rUnk.StatusCode != http.StatusGone {
		t.Fatalf("unknown connID expected 410 Gone, got %d", rUnk.StatusCode)
	}

	reqBadTok, _ := http.NewRequest(http.MethodGet, srv.URL+"/ws-rmte-poll/poll?after=0&wait=0", nil)
	reqBadTok.Header.Set("X-RMTE-Conn", connID)
	reqBadTok.Header.Set("X-RMTE-Poll-Token", "deadbeef")
	rBad, _ := http.DefaultClient.Do(reqBadTok)
	_ = rBad.Body.Close()
	if rBad.StatusCode != http.StatusForbidden {
		t.Fatalf("bad poll token expected 403 Forbidden, got %d", rBad.StatusCode)
	}

	// 2. Concurrent /send (seq=2 + retry seq=2 + seq=3) serializes cleanly in order.
	pc := getPollConn(connID)

	botCtl := newCtlChannel(getAESGCM(), "polllife", false)
	helloMsg, _ := botCtl.seal(map[string]interface{}{"type": "control", "action": ctlHelloAction})
	rHello, _ := doTestPollSend(t, srv.URL, connID, pollToken, 1, "text", helloMsg)
	if rHello.StatusCode != http.StatusOK {
		t.Fatalf("hello send failed: %d", rHello.StatusCode)
	}
	var ackSeq uint64
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rP, bP := doTestPollFetch(t, srv.URL, connID, pollToken, ackSeq, 1)
		if rP.StatusCode == http.StatusOK {
			batch, _ := parsePollBatch(bP)
			for _, f := range batch {
				if f.seq > ackSeq {
					ackSeq = f.seq
				}
				var outer ctlOuter
				if json.Unmarshal(f.data, &outer) == nil && outer.Type == ctlEnvelopeType {
					_, _, _ = botCtl.open(&outer)
				}
			}
			botCtl.mu.Lock()
			okEpoch := botCtl.epoch != ""
			botCtl.mu.Unlock()
			if okEpoch {
				break
			}
		}
	}

	msg2, _ := botCtl.seal(map[string]interface{}{"type": "control", "action": "ai_get_info"})
	msg3, _ := botCtl.seal(map[string]interface{}{"type": "control", "action": "ai_get_info"})
	var sendWG sync.WaitGroup
	sendWG.Add(3)
	go func() { defer sendWG.Done(); _, _ = doTestPollSend(t, srv.URL, connID, pollToken, 2, "text", msg2) }()
	go func() { defer sendWG.Done(); _, _ = doTestPollSend(t, srv.URL, connID, pollToken, 2, "text", msg2) }()
	go func() {
		defer sendWG.Done()
		time.Sleep(10 * time.Millisecond)
		_, _ = doTestPollSend(t, srv.URL, connID, pollToken, 3, "text", msg3)
	}()
	sendWG.Wait()

	// Drain ai_get_info -> must reach host strictly twice (never 3).
	gotInfo := 0
	for len(events) > 0 || gotInfo < 2 {
		select {
		case ev := <-events:
			if ev["action"] == "ai_get_info" {
				gotInfo++
			}
		case <-time.After(300 * time.Millisecond):
			goto doneInfoCount
		}
	}
doneInfoCount:
	if gotInfo != 2 {
		t.Fatalf("expected 2 ai_get_info executions across retry+seq3, got %d", gotInfo)
	}

	// 3. Overflow abort + competing unregisterPollConn from /poll must still emit viewer_disconnected.
	for i := 0; i < relayWriteQueueDepth+1; i++ {
		_ = pc.WriteMessage(websocket.TextMessage, []byte("fill"))
	}
	unregisterPollConn(pc) // call synchronously before background goroutine; suppressDisconnect must be false!
	gotDisc := false
	discDeadline := time.After(2 * time.Second)
	for !gotDisc {
		select {
		case ev := <-events:
			if ev["action"] == "viewer_disconnected" && ev["viewer_id"] == "v-life" {
				gotDisc = true
			}
		case <-discDeadline:
			t.Fatal("expected viewer_disconnected even when unregisterPollConn raced overflow")
		}
	}

	// 4. Terminated then replaced session ID rejects old poll token with 410 and does not forward.
	connOld, tokOld := doTestPollAuth(t, srv.URL, "polllife", "v-old", keys.authToken)
	if !terminateSession("polllife") {
		t.Fatal("terminateSession failed")
	}
	<-hostDone
	_ = hostConn.Close()

	// Replace with fresh session reusing same ID "polllife".
	hostConnNew, hostDoneNew, eventsNew := startMockPollHost(t, wsURL, "polllife", "pass1234", t.TempDir())
	defer func() { _ = hostConnNew.Close(); <-hostDoneNew }()

	rStale, _ := doTestPollSend(t, srv.URL, connOld, tokOld, 1, "text", msg2)
	if rStale.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone for terminated-then-replaced session, got %d", rStale.StatusCode)
	}
	select {
	case ev := <-eventsNew:
		if ev["action"] == "ai_get_info" {
			t.Fatal("stale poll connection leaked message into replacement session")
		}
	case <-time.After(150 * time.Millisecond):
	}
}

func TestPollClientRejectedSendPreservesSeqAndFatalPollCancels(t *testing.T) {
	resetPollTestGlobals(t)
	_, wsURL := startPollTestMux(t, 50, false)
	hostConn, hostDone, _ := startMockPollHost(t, wsURL, "pollcli2", "pass1234", t.TempDir())
	defer func() { _ = hostConn.Close(); <-hostDone }()

	var force413 atomic.Bool
	var force403Poll atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte-poll/send" && force413.Swap(false) {
			writePollJSONError(w, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		if r.URL.Path == "/ws-rmte-poll/poll" {
			if force403Poll.Load() {
				writePollJSONError(w, http.StatusForbidden, "blocked")
				return
			}
			// Clamp poll wait in this test so force403Poll takes effect within ~1s.
			q := r.URL.Query()
			q.Set("wait", "1")
			r.URL.RawQuery = q.Encode()
		}
		handlePollHTTP(w, r)
	}))
	defer proxy.Close()

	t.Setenv("RMTE_TRANSPORT", "https")
	bot, err := newBotClient(proxy.URL+"/ws-rmte", "pollcli2", "pass1234", "cli-bot", false)
	if err != nil {
		t.Fatalf("newBotClient: %v", err)
	}
	defer bot.Close()

	// Wait for handshake unfocus flush to settle before injecting 413 on ExecCommand.
	if _, _, err := bot.ExecCommand("echo warmup", 10, false, ""); err != nil {
		t.Fatalf("warmup exec: %v", err)
	}

	// Rejected 413 on attempt 0 must NOT consume sequence number and leave future sends broken with 409.
	force413.Store(true)
	if _, _, err := bot.ExecCommand("echo blocked-once", 5, false, ""); err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("expected 413 error on oversized send, got %v", err)
	}
	out, code, err := bot.ExecCommand("echo still-works", 10, false, "")
	if err != nil || code != 0 || !strings.Contains(out, "still-works") {
		t.Fatalf("expected subsequent exec to succeed without 409 seq gap: code=%d err=%v out=%q", code, err, out)
	}

	// Fatal 403 on /poll must cancel baseCtx so subsequent writes fail cleanly.
	force403Poll.Store(true)
	select {
	case <-bot.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("expected BotClient to close after fatal 403 /poll")
	}
	if err := bot.conn.WriteJSON(map[string]interface{}{"type": "control", "action": "ai_get_info"}); err == nil {
		t.Fatal("expected WriteJSON to fail after fatal /poll cancelled baseCtx")
	}

	// Validate path collision rules: allow broader /app/ with /app/ws, reject shadowed /ws-rmte-poll/auth/.
	if !validateWebPathNotShadowingPoll("/app/", "/app/ws") {
		t.Fatal("expected /app/ and /app/ws to coexist cleanly")
	}
	if validateWebPathNotShadowingPoll("/ws-rmte-poll/auth/", "/ws-rmte") {
		t.Fatal("expected nested /ws-rmte-poll/auth/ under poll prefix to be rejected")
	}

	// Ambiguous retry (502 then 413) must cancel the transport rather than reuse seq.
	var armed502 atomic.Bool
	var seqStage atomic.Int32
	proxyErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte-poll/send" && armed502.Load() {
			n := seqStage.Add(1)
			if n == 1 { // attempt 0 -> 502 (ambiguous)
				http.Error(w, "ambiguous 502", http.StatusBadGateway)
				return
			}
			if n == 2 { // attempt 1 -> 413 -> must cancel transport
				writePollJSONError(w, http.StatusRequestEntityTooLarge, "too large on retry")
				return
			}
		}
		handlePollHTTP(w, r)
	}))
	defer proxyErr.Close()

	bot2, err := newBotClient(proxyErr.URL+"/ws-rmte", "pollcli2", "pass1234", "cli-bot-2", false)
	if err != nil {
		t.Fatalf("newBotClient bot2: %v", err)
	}
	defer bot2.Close()
	if _, _, err := bot2.ExecCommand("echo ready2", 10, false, ""); err != nil {
		t.Fatalf("bot2 warmup exec: %v", err)
	}
	armed502.Store(true)
	pc2 := bot2.conn.(*pollClient)
	if err := pc2.WriteMessage(websocket.TextMessage, []byte(`{"type":"control","action":"ping","t":1}`)); err == nil {
		t.Fatal("expected retry 502->413 error")
	}
	if err := pc2.WriteMessage(websocket.TextMessage, []byte(`{"type":"control","action":"ping","t":2}`)); !errors.Is(err, websocket.ErrCloseSent) {
		t.Fatalf("expected cancelled transport (ErrCloseSent) after retry 502->413, got %v", err)
	}
}

func TestPollAutoVsExplicitWSHandshakeTimeout(t *testing.T) {
	resetPollTestGlobals(t)

	// Server delays WS upgrade by 80ms: 30ms auto-style handshake timeout fails with errWSHandshake,
	// while dialAndAuthViewer (rmte join / explicit ws) waits for upgrade and succeeds.
	var slowWSWG sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowWSWG.Add(1)
		defer slowWSWG.Done()
		time.Sleep(80 * time.Millisecond)
		handleWS(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		slowWSWG.Wait()
	})

	serverCfg = &ServeConfig{
		Mode:       modeHybrid,
		WebPath:    "/",
		WSPath:     "/ws-rmte",
		MaxViewers: 50,
	}
	sessionMu.Lock()
	sessions = make(map[string]*Session)
	sessionMu.Unlock()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws-rmte"
	ctlShort := newCtlChannel(nil, "slowws", false)
	_, err := dialAndAuthViewerWithTimeout(wsURL, "slowws", "pass", "v-t", "joiner", ctlShort, 30*time.Millisecond)
	if !errors.Is(err, errWSHandshake) {
		t.Fatalf("expected errWSHandshake with short timeout, got: %v", err)
	}

	// Now with host online, explicit dialAndAuthViewer (no 5s clamp) passes upgrade and reaches relay auth (unified rejection -> not errWSHandshake).
	ctlLong := newCtlChannel(nil, "slowws", false)
	_, err = dialAndAuthViewer(wsURL, "slowws", "pass", "v-t2", "joiner", ctlLong)
	if err == nil || errors.Is(err, errWSHandshake) || !strings.Contains(err.Error(), errMsgInvalidSessionOrPass) {
		t.Fatalf("expected dialAndAuthViewer to complete slow upgrade and reach relay auth, got: %v", err)
	}
}
