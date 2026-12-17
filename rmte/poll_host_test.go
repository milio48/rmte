package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPollHostAuthStandaloneNoCLIAndPreviewForcedOff(t *testing.T) {
	resetPollTestGlobals(t)
	srv, _ := startPollTestMux(t, 10, true) // NoCLI = true

	// 1. Standalone mode must reject host polling even if internal_token matches.
	origCfg := serverCfg
	serverCfg = &ServeConfig{
		Mode:          modeStandalone,
		InternalToken: "secret-internal",
		WSPath:        defaultWSPath,
		WebPath:       "/",
		MaxViewers:    10,
	}
	keys, err := deriveSessionKeys("pass1234", "hostst1")
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	authStandalone, _ := json.Marshal(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       "hostst1",
		"auth_token":       keys.authToken,
		"internal_token":   "secret-internal",
		"protocol_version": protocolVersion,
	})
	resp, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(authStandalone))
	if err != nil {
		t.Fatalf("standalone auth POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "standalone mode") {
		t.Fatalf("expected 403 standalone rejection, got %d %s", resp.StatusCode, string(body))
	}

	// 2. Restore relay mode with NoCLI=true: host polling MUST still succeed (NoCLI applies only to viewers),
	//    and preview=true MUST be forced to preview_enabled=false.
	serverCfg = origCfg
	authHost, _ := json.Marshal(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       "hostnc1",
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
		"preview":          true,
		"buffer":           16,
		"host_instance_id": "inst-nc1",
		"transport":        "poll",
	})
	resp2, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(authHost))
	if err != nil {
		t.Fatalf("host poll auth POST: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 host auth even with --no-cli, got %d %s", resp2.StatusCode, string(body2))
	}
	var parsed hostAuthResp
	if err := json.Unmarshal(body2, &parsed); err != nil {
		t.Fatalf("unmarshal auth response: %v", err)
	}
	if parsed.Type != "auth_success" || parsed.SessionID != "hostnc1" || parsed.ConnID == "" || parsed.PollToken == "" {
		t.Fatalf("unexpected host auth response: %+v", parsed)
	}
	if parsed.PreviewEnabled {
		t.Fatalf("expected preview_enabled=false for poll host, got true")
	}

	sessionMu.RLock()
	s := sessions["hostnc1"]
	sessionMu.RUnlock()
	if s == nil {
		t.Fatal("expected session hostnc1 to be registered")
	}
	s.Mutex.RLock()
	prev := s.PreviewEnabled
	s.Mutex.RUnlock()
	if prev {
		t.Fatal("expected Session.PreviewEnabled to be false for poll host")
	}
}

func TestPollHostBatchSendViewerRoundTripAndNoTabFilter(t *testing.T) {
	resetPollTestGlobals(t)
	_, wsURL := startPollTestMux(t, 10, false)

	keys, err := deriveSessionKeys("pass-host-rt", "hostrt1")
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	opts := HostOptions{
		DialURL: wsURL,
		Pass:    "pass-host-rt",
		Buffer:  16,
		Preview: true,
	}
	hostConn, authResp, err := connectHostPollClient(opts, "hostrt1", keys.authToken, "inst-rt1")
	if err != nil {
		t.Fatalf("connectHostPollClient: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	if authResp.PreviewEnabled {
		t.Fatal("expected preview_enabled=false")
	}

	hCtl := newCtlChannel(getAESGCM(), "hostrt1", true)
	hostConn.setCtlChannel(hCtl)
	announceHostEpoch(hostConn)

	// Connect a regular WebSocket viewer to the polling host's session.
	vCtl := newCtlChannel(getAESGCM(), "hostrt1", false)
	vConn, err := dialAndAuthViewer(wsURL, "hostrt1", "pass-host-rt", "v-ws1", "viewer", vCtl)
	if err != nil {
		t.Fatalf("dialAndAuthViewer: %v", err)
	}
	defer func() { _ = vConn.Close() }()

	// Viewer sends a Tab 0 terminal binary frame (non-Tab-255): host poll mailbox MUST NOT drop it.
	termIn, err := encryptBinary(dirToHost, 0, []byte("ls -la\n"))
	if err != nil {
		t.Fatalf("encryptBinary: %v", err)
	}
	if err := vConn.WriteMessage(websocket.BinaryMessage, termIn); err != nil {
		t.Fatalf("viewer WriteMessage: %v", err)
	}

	// Host reads the Tab 0 binary frame over HTTPS poll.
	readDone := make(chan struct{})
	var gotMT int
	var gotData []byte
	var gotErr error
	go func() {
		defer close(readDone)
		for {
			mt, data, err := hostConn.ReadMessage()
			if err != nil || mt == websocket.BinaryMessage {
				gotMT, gotData, gotErr = mt, data, err
				return
			}
		}
	}()
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Tab 0 binary frame on poll host")
	}
	if gotErr != nil || gotMT != websocket.BinaryMessage {
		t.Fatalf("expected binary frame on poll host, got mt=%d err=%v", gotMT, gotErr)
	}
	tabID, plain, err := decryptBinary(dirToHost, gotData)
	if err != nil || tabID != 0 || string(plain) != "ls -la\n" {
		t.Fatalf("unexpected decrypted viewer input: tab=%d plain=%q err=%v", tabID, string(plain), err)
	}

	// Host sends a burst of 20 encrypted terminal frames -> batched via in-flight pipelining -> viewer receives all in order.
	for i := 0; i < 20; i++ {
		frame, err := encryptBinary(dirToViewer, 0, []byte{byte('a' + i)})
		if err != nil {
			t.Fatalf("encryptBinary %d: %v", i, err)
		}
		if err := hostConn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
			t.Fatalf("host WriteMessage %d: %v", i, err)
		}
	}

	var received strings.Builder
	_ = vConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for received.Len() < 20 {
		mt, data, err := vConn.ReadMessage()
		if err != nil {
			t.Fatalf("viewer ReadMessage (got %d/20): %v", received.Len(), err)
		}
		if mt != websocket.BinaryMessage {
			continue
		}
		tid, p, err := decryptBinary(dirToViewer, data)
		if err != nil || tid != 0 {
			t.Fatalf("decryptBinary: tid=%d err=%v", tid, err)
		}
		received.Write(p)
	}
	if received.String() != "abcdefghijklmnopqrst" {
		t.Fatalf("expected ordered burst abcdefghijklmnopqrst, got %q", received.String())
	}
}

func TestPollHostGraceResumeSupersededAndDuplicateReject(t *testing.T) {
	resetPollTestGlobals(t)
	origGrace := getHostReconnectGracePeriod()
	setHostReconnectGracePeriod(2 * time.Second)
	defer setHostReconnectGracePeriod(origGrace)

	srv, wsURL := startPollTestMux(t, 10, false)
	keys, _ := deriveSessionKeys("pass-gr1", "hostgr1")

	// 1. Start host via WS with preview enabled.
	rawWS, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	wsHost := &SafeConn{Conn: rawWS}
	if err := wsHost.WriteJSON(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       "hostgr1",
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
		"preview":          true,
		"host_instance_id": "inst-same",
	}); err != nil {
		t.Fatalf("ws auth write: %v", err)
	}
	var wsResp hostAuthResp
	if err := wsHost.ReadJSON(&wsResp); err != nil || wsResp.Type != "auth_success" || !wsResp.PreviewEnabled {
		t.Fatalf("expected WS host auth_success with preview_enabled=true, got %+v err=%v", wsResp, err)
	}

	// 2. Duplicate host with different instance ID via polling must be rejected.
	opts := HostOptions{DialURL: wsURL, Pass: "pass-gr1", Buffer: 16}
	if _, _, err := connectHostPollClient(opts, "hostgr1", keys.authToken, "inst-other"); err == nil || !strings.Contains(err.Error(), "already has an active host") {
		t.Fatalf("expected duplicate host rejection, got: %v", err)
	}

	// 3. Reconnect SAME host_instance_id via HTTPS polling (WS -> Polling transition).
	pollHost1, pollResp1, err := connectHostPollClient(opts, "hostgr1", keys.authToken, "inst-same")
	if err != nil {
		t.Fatalf("WS->Poll resume failed: %v", err)
	}
	if pollResp1.PreviewEnabled {
		t.Fatal("expected preview_enabled=false after WS->Poll transition")
	}
	_ = wsHost.Close()

	sessionMu.RLock()
	s := sessions["hostgr1"]
	sessionMu.RUnlock()
	s.Mutex.RLock()
	prevAfter := s.PreviewEnabled
	s.Mutex.RUnlock()
	if prevAfter {
		t.Fatal("expected Session.PreviewEnabled=false after WS->Poll transition")
	}

	// Capture connID/token of pollHost1 to verify superseded /send rejection after pollHost2 takes over.
	oldConnID := pollHost1.connID
	oldToken := pollHost1.pollToken

	// 4. Close pollHost1 -> session enters GRACE (Host == nil, ReconnectTimer != nil).
	_ = pollHost1.Close()

	deadline := time.Now().Add(2 * time.Second)
	enteredGrace := false
	for time.Now().Before(deadline) {
		s.Mutex.RLock()
		enteredGrace = (s.Host == nil && s.ReconnectTimer != nil)
		s.Mutex.RUnlock()
		if enteredGrace {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !enteredGrace {
		t.Fatal("expected session to enter GRACE after poll host closed")
	}

	// 5. Resume during GRACE with same instance ID.
	pollHost2, _, err := connectHostPollClient(opts, "hostgr1", keys.authToken, "inst-same")
	if err != nil {
		t.Fatalf("resume from grace failed: %v", err)
	}
	defer func() { _ = pollHost2.Close() }()

	s.Mutex.RLock()
	resumed := (s.Host != nil && s.ReconnectTimer == nil)
	s.Mutex.RUnlock()
	if !resumed {
		t.Fatal("expected session to resume from grace with active host and cleared timer")
	}

	// 6. Stale /send from oldConnID must be rejected with 410 Gone.
	batchBody := encodePollBatch([]pollClientMsg{{msgType: websocket.BinaryMessage, data: []byte{0, 1, 2}}})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/ws-rmte-poll/send", bytes.NewReader(batchBody))
	req.Header.Set("X-RMTE-Conn", oldConnID)
	req.Header.Set("X-RMTE-Poll-Token", oldToken)
	req.Header.Set("X-RMTE-Seq", "1")
	req.Header.Set("X-RMTE-Batch", "1")
	staleResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stale send POST: %v", err)
	}
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone for stale poll host /send, got %d", staleResp.StatusCode)
	}

	// 7. Admin terminateSession cleanly terminates polling host session.
	if !terminateSession("hostgr1") {
		t.Fatal("expected terminateSession to return true")
	}
	sessionMu.RLock()
	_, stillExists := sessions["hostgr1"]
	sessionMu.RUnlock()
	if stillExists {
		t.Fatal("expected session hostgr1 to be removed after terminateSession")
	}
}

func TestPollHostAutoFallbackAndWrongSessionNoFallback(t *testing.T) {
	resetPollTestGlobals(t)

	// Server blocks WS upgrade with 403, but allows /ws-rmte-poll/*.
	origCfg := serverCfg
	serverCfg = &ServeConfig{
		Mode:       modeRelay,
		WSPath:     defaultWSPath,
		WebPath:    "/",
		MaxViewers: 10,
	}
	defer func() { serverCfg = origCfg }()

	mux := http.NewServeMux()
	mux.HandleFunc(defaultWSPath, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "websocket blocked by proxy", http.StatusForbidden)
	})
	mux.HandleFunc(relayPollPrefixForWS(defaultWSPath), handlePollHTTP)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + defaultWSPath
	keys, _ := deriveSessionKeys("pass-auto", "hostauto1")
	opts := HostOptions{DialURL: wsURL, Pass: "pass-auto", Buffer: 16}

	conn, resp, usedTransport, err := dialAndAuthHost(opts, "hostauto1", keys.authToken, "inst-auto1", pollTransportAuto)
	if err != nil {
		t.Fatalf("expected auto fallback to succeed, got error: %v", err)
	}
	if usedTransport != pollTransportHTTPS {
		_ = conn.Close()
		t.Fatalf("expected usedTransport=https, got %q", usedTransport)
	}
	if resp.SessionID != "hostauto1" || resp.PreviewEnabled {
		_ = conn.Close()
		t.Fatalf("unexpected fallback authResp: %+v", resp)
	}
	_ = conn.Close()
	srv.Close()

	// Now verify WS JSON rejection (duplicate host) fails fast WITHOUT falling back to poll.
	srv2, wsURL2 := startPollTestMux(t, 10, false)
	_ = srv2
	keys2, _ := deriveSessionKeys("pass-auto2", "hostauto2")
	opts2 := HostOptions{DialURL: wsURL2, Pass: "pass-auto2", Buffer: 16}
	c1, _, tr1, err := dialAndAuthHost(opts2, "hostauto2", keys2.authToken, "inst-1", pollTransportAuto)
	if err != nil || tr1 != pollTransportWS {
		t.Fatalf("expected first host on WS, got tr=%q err=%v", tr1, err)
	}
	defer func() { _ = c1.Close() }()

	_, _, _, err2 := dialAndAuthHost(opts2, "hostauto2", keys2.authToken, "inst-2", pollTransportAuto)
	if err2 == nil || !strings.Contains(err2.Error(), "already has an active host") {
		t.Fatalf("expected fast WS rejection for duplicate host, got: %v", err2)
	}
}

func TestPollHostBackpressureControlOrdering(t *testing.T) {
	resetPollTestGlobals(t)
	_, _ = startPollTestMux(t, 10, false)

	keys, err := deriveSessionKeys("pass-bp1", "hostbp1")
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	var sendBlocked atomic.Bool
	gateCh := make(chan struct{})
	firstBlocked := make(chan struct{})
	var firstOnce sync.Once

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws-rmte-poll/send" && r.Header.Get("X-RMTE-Batch") == "1" && sendBlocked.Load() {
			firstOnce.Do(func() { close(firstBlocked) })
			select {
			case <-gateCh:
			case <-r.Context().Done():
				return
			}
		}
		handlePollHTTP(w, r)
	}))
	defer proxy.Close()
	defer func() {
		sendBlocked.Store(false)
		select {
		case <-gateCh:
		default:
			close(gateCh)
		}
	}()

	wsURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + defaultWSPath
	opts := HostOptions{DialURL: wsURL, Pass: "pass-bp1", Buffer: 16}
	hostConn, _, err := connectHostPollClient(opts, "hostbp1", keys.authToken, "inst-bp1")
	if err != nil {
		t.Fatalf("connectHostPollClient: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	hCtl := newCtlChannel(getAESGCM(), "hostbp1", true)
	hostConn.setCtlChannel(hCtl)

	vCtl := newCtlChannel(getAESGCM(), "hostbp1", false)
	vConn, err := connectPollClient(proxy.URL+"/ws-rmte", "hostbp1", "pass-bp1", "v-bp1", "v-bp1", vCtl, false)
	if err != nil {
		t.Fatalf("connectPollClient: %v", err)
	}
	defer func() { _ = vConn.Close() }()

	// Broadcast host epoch AFTER viewer is registered so ctl_hello lands and completes /send cleanly BEFORE gating.
	announceHostEpoch(hostConn)

	// Wait until vCtl has learned the host epoch (ctl_hello completed) BEFORE gating /send.
	epochDeadline := time.After(4 * time.Second)
	for {
		vCtl.mu.Lock()
		gotEpoch := vCtl.epoch
		vCtl.mu.Unlock()
		if gotEpoch != "" {
			break
		}
		ch := make(chan struct {
			mt   int
			data []byte
			err  error
		}, 1)
		go func() {
			mt, d, e := vConn.ReadMessage()
			ch <- struct {
				mt   int
				data []byte
				err  error
			}{mt, d, e}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("read while awaiting ctl_hello: %v", res.err)
			}
			if res.mt == websocket.TextMessage {
				_, _ = clientAcceptControl(vConn, res.data)
			}
		case <-epochDeadline:
			t.Fatal("timed out waiting for ctl_hello epoch before gating")
		}
	}

	// Verify byte-cap admission with len(pending) == 1 (well under frame cap) before saturating frames.
	sendBlocked.Store(true)
	if err := hostConn.WriteMessage(websocket.BinaryMessage, []byte{0, 'x'}); err != nil {
		t.Fatalf("initial binary: %v", err)
	}
	select {
	case <-firstBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first /send to block")
	}

	// Enqueue 1 frame so len(pending) == 1, then set pendingBytes near 8 MiB limit.
	if err := hostConn.WriteMessage(websocket.BinaryMessage, []byte{0, 'y'}); err != nil {
		t.Fatalf("single pending frame: %v", err)
	}
	hostConn.batchMu.Lock()
	hostConn.pendingBytes = pollHostClientMaxPendingBytes - 100
	hostConn.batchMu.Unlock()

	byteBlockedDone := make(chan error, 1)
	go func() {
		byteBlockedDone <- hostConn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte("b"), 256))
	}()
	select {
	case err := <-byteBlockedDone:
		t.Fatalf("expected binary WriteMessage exceeding pendingBytes+len to block (len(pending)==1), returned early: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	// Reset pendingBytes back down and broadcast so the waiting byte write proceeds.
	hostConn.batchMu.Lock()
	hostConn.pendingBytes = 2
	hostConn.batchCond.Broadcast()
	hostConn.batchMu.Unlock()
	if err := <-byteBlockedDone; err != nil {
		t.Fatalf("blocked byte WriteMessage failed: %v", err)
	}

	hostConn.batchMu.Lock()
	fillCount := pollHostClientMaxPendingFrames - len(hostConn.pending)
	hostConn.batchMu.Unlock()
	for i := 0; i < fillCount; i++ {
		if err := hostConn.WriteMessage(websocket.BinaryMessage, []byte{0, byte(i)}); err != nil {
			t.Fatalf("fill pending %d: %v", i, err)
		}
	}

	// Queue 16 concurrent WriteJSON calls under saturated backpressure.
	const totalControls = 16
	var wg sync.WaitGroup
	wg.Add(totalControls)
	writeErrs := make(chan error, totalControls)
	for i := 0; i < totalControls; i++ {
		go func(idx int) {
			defer wg.Done()
			writeErrs <- hostConn.WriteJSON(map[string]interface{}{
				"type":   "control",
				"action": "bp_probe",
				"seq_id": idx,
			})
		}(i)
	}

	// Let some goroutines enter batchCond.Wait(), then release the gate.
	time.Sleep(80 * time.Millisecond)
	sendBlocked.Store(false)
	close(gateCh)

	wg.Wait()
	close(writeErrs)
	for e := range writeErrs {
		if e != nil {
			t.Fatalf("concurrent WriteJSON error: %v", e)
		}
	}

	// Open every sealed control directly with vCtl.open so any replay/out-of-order rejection fails clearly.
	seen := 0
	deadline := time.After(8 * time.Second)
	for seen < totalControls {
		type readRes struct {
			mt   int
			data []byte
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			mt, d, e := vConn.ReadMessage()
			ch <- readRes{mt, d, e}
		}()
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("viewer ReadMessage (seen=%d): %v", seen, res.err)
			}
			if res.mt != websocket.TextMessage {
				continue
			}
			var outer ctlOuter
			if err := json.Unmarshal(res.data, &outer); err != nil {
				continue
			}
			if outer.Type != ctlEnvelopeType {
				continue
			}
			msg, _, err := vCtl.open(&outer)
			if err != nil {
				t.Fatalf("viewer rejected sealed control #%d (out-of-order/replay): %v", seen, err)
			}
			if msg != nil && msg["action"] == "bp_probe" {
				seen++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for sealed controls (seen=%d/%d)", seen, totalControls)
		}
	}
}

func TestPollHostBatchLimitRetryDedupeAndPollRedelivery(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 10, false)

	// 1. Verify parser enforces pollMaxSendBatchFrames during parse (256 OK, 257 rejected)
	// and relay rejects 257 without consuming X-RMTE-Seq.
	frames256 := make([]pollClientMsg, pollMaxSendBatchFrames)
	for i := range frames256 {
		frames256[i] = pollClientMsg{msgType: websocket.BinaryMessage, data: []byte{}}
	}
	b256 := encodePollBatch(frames256)
	parsed, err := parsePollBatchWithLimit(b256, pollMaxSendBatchFrames)
	if err != nil || len(parsed) != pollMaxSendBatchFrames {
		t.Fatalf("expected 256 zero-len records to parse cleanly, got len=%d err=%v", len(parsed), err)
	}
	b257 := encodePollBatch(append(frames256, pollClientMsg{msgType: websocket.BinaryMessage, data: []byte{}}))
	if _, err := parsePollBatchWithLimit(b257, pollMaxSendBatchFrames); err == nil {
		t.Fatal("expected parsePollBatchWithLimit to reject record 257")
	}

	keys, _ := deriveSessionKeys("pass-lim1", "hostlim1")
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	// Authenticate raw host poll connection to test 257-record rejection + X-RMTE-Seq intact.
	authBody, _ := json.Marshal(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       "hostlim1",
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
	})
	aResp, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(authBody))
	if err != nil {
		t.Fatalf("auth POST: %v", err)
	}
	var aParsed hostAuthResp
	_ = json.NewDecoder(aResp.Body).Decode(&aParsed)
	_ = aResp.Body.Close()

	req257, _ := http.NewRequest(http.MethodPost, srv.URL+"/ws-rmte-poll/send", bytes.NewReader(b257))
	req257.Header.Set("X-RMTE-Conn", aParsed.ConnID)
	req257.Header.Set("X-RMTE-Poll-Token", aParsed.PollToken)
	req257.Header.Set("X-RMTE-Seq", "1")
	req257.Header.Set("X-RMTE-Batch", "1")
	resp257, err := http.DefaultClient.Do(req257)
	if err != nil {
		t.Fatalf("send 257: %v", err)
	}
	_ = resp257.Body.Close()
	if resp257.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for 257-frame batch, got %d", resp257.StatusCode)
	}

	// Seq 1 must NOT have been consumed by the rejected 257-frame batch.
	b1 := encodePollBatch([]pollClientMsg{{msgType: websocket.BinaryMessage, data: []byte{0, 1}}})
	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/ws-rmte-poll/send", bytes.NewReader(b1))
	req1.Header.Set("X-RMTE-Conn", aParsed.ConnID)
	req1.Header.Set("X-RMTE-Poll-Token", aParsed.PollToken)
	req1.Header.Set("X-RMTE-Seq", "1")
	req1.Header.Set("X-RMTE-Batch", "1")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("send seq 1 after 257 rejection: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected seq 1 to succeed after pre-seq rejection, got %d", resp1.StatusCode)
	}

	// 2. Test lost /send ACK retry dedupe + truncated /poll response redelivery via proxy.
	var dropSendACK atomic.Bool
	var truncateNextPoll atomic.Bool
	var muSeq sync.Mutex
	var sendSeqs []string
	var pollAfters []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws-rmte-poll/send":
			if r.Header.Get("X-RMTE-Batch") == "1" {
				muSeq.Lock()
				sendSeqs = append(sendSeqs, r.Header.Get("X-RMTE-Seq"))
				muSeq.Unlock()
			}
			body, _ := io.ReadAll(r.Body)
			rec := httptest.NewRecorder()
			rc := r.Clone(r.Context())
			rc.Body = io.NopCloser(bytes.NewReader(body))
			handlePollHTTP(rec, rc)
			if dropSendACK.CompareAndSwap(true, false) {
				http.Error(w, "lost ACK after forward", http.StatusBadGateway)
				return
			}
			for k, vs := range rec.Header() {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		case "/ws-rmte-poll/poll":
			muSeq.Lock()
			pollAfters = append(pollAfters, r.URL.Query().Get("after"))
			muSeq.Unlock()
			rec := httptest.NewRecorder()
			handlePollHTTP(rec, r)
			if rec.Code == http.StatusOK && truncateNextPoll.CompareAndSwap(true, false) {
				b := rec.Body.Bytes()
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				if len(b) > 5 {
					_, _ = w.Write(b[:len(b)-3])
				}
				return
			}
			for k, vs := range rec.Header() {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		default:
			handlePollHTTP(w, r)
		}
	}))
	defer proxy.Close()

	keys2, _ := deriveSessionKeys("pass-lim1", "hostlim2")
	if err := installSessionKeys(keys2); err != nil {
		t.Fatalf("installSessionKeys 2: %v", err)
	}
	proxyWSURL := "ws" + strings.TrimPrefix(proxy.URL, "http") + defaultWSPath
	hostConn, _, err := connectHostPollClient(HostOptions{DialURL: proxyWSURL, Pass: "pass-lim1", Buffer: 16}, "hostlim2", keys2.authToken, "inst-lim2")
	if err != nil {
		t.Fatalf("connectHostPollClient: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	vCtl := newCtlChannel(getAESGCM(), "hostlim2", false)
	vConn, err := dialAndAuthViewer(wsURL, "hostlim2", "pass-lim1", "v-lim2", "viewer", vCtl)
	if err != nil {
		t.Fatalf("dialAndAuthViewer: %v", err)
	}
	defer func() { _ = vConn.Close() }()

	// Drop ACK on /send after relay forwards -> host retries same X-RMTE-Seq -> viewer receives once.
	dropSendACK.Store(true)
	f1, _ := encryptBinary(dirToViewer, 0, []byte("once-batch"))
	if err := hostConn.WriteMessage(websocket.BinaryMessage, f1); err != nil {
		t.Fatalf("host WriteMessage: %v", err)
	}
	_ = vConn.SetReadDeadline(time.Now().Add(4 * time.Second))
	mt, got1, err := vConn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage {
		t.Fatalf("viewer read 1: mt=%d err=%v", mt, err)
	}
	if _, p, e := decryptBinary(dirToViewer, got1); e != nil || string(p) != "once-batch" {
		t.Fatalf("unexpected viewer payload: %q err=%v", string(p), e)
	}
	// Ensure no duplicate arrives.
	_ = vConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if mtDup, gotDup, errDup := vConn.ReadMessage(); errDup == nil {
		t.Fatalf("unexpected duplicate frame after /send retry: mt=%d len=%d", mtDup, len(gotDup))
	}
	muSeq.Lock()
	seqCount := len(sendSeqs)
	sameRetrySeq := seqCount >= 2 && sendSeqs[0] == sendSeqs[1]
	muSeq.Unlock()
	if !sameRetrySeq {
		t.Fatalf("expected /send retry to reuse identical X-RMTE-Seq, saw %v", sendSeqs)
	}

	// Truncate next /poll response to host -> host must retry prior cursor and receive frame once.
	truncateNextPoll.Store(true)
	inFrame, _ := encryptBinary(dirToHost, 0, []byte("poll-redeliver-ok"))
	if err := vConn.WriteMessage(websocket.BinaryMessage, inFrame); err != nil {
		t.Fatalf("viewer WriteMessage: %v", err)
	}
	readCh := make(chan []byte, 2)
	go func() {
		for {
			mType, d, e := hostConn.ReadMessage()
			if e != nil {
				return
			}
			if mType == websocket.BinaryMessage {
				readCh <- d
			}
		}
	}()
	select {
	case raw := <-readCh:
		if _, p, e := decryptBinary(dirToHost, raw); e != nil || string(p) != "poll-redeliver-ok" {
			t.Fatalf("unexpected redelivered payload: %q err=%v", string(p), e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for redelivered /poll frame after truncation")
	}
	select {
	case dup := <-readCh:
		t.Fatalf("unexpected duplicate host delivery after /poll redelivery: len=%d", len(dup))
	case <-time.After(250 * time.Millisecond):
	}
	muSeq.Lock()
	reusedCursor := false
	for i := 1; i < len(pollAfters); i++ {
		if pollAfters[i] == pollAfters[i-1] {
			reusedCursor = true
			break
		}
	}
	muSeq.Unlock()
	if !reusedCursor {
		t.Fatalf("expected truncated /poll retry to reuse prior after cursor, saw %v", pollAfters)
	}
}

func TestPollHostClosedAbortsQueuedCommandsAndAdminTerminate(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 10, false)
	keys, _ := deriveSessionKeys("pass-adm1", "hostadm1")

	// 1. Enqueue viewer command onto active poll host, then terminateSession -> /poll gets 410, NOT queued cmd.
	authBody, _ := json.Marshal(map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       "hostadm1",
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
	})
	aResp, err := http.Post(srv.URL+"/ws-rmte-poll/auth", "application/json", bytes.NewReader(authBody))
	if err != nil {
		t.Fatalf("auth POST: %v", err)
	}
	var aParsed hostAuthResp
	_ = json.NewDecoder(aResp.Body).Decode(&aParsed)
	_ = aResp.Body.Close()

	sessionMu.RLock()
	s := sessions["hostadm1"]
	sessionMu.RUnlock()
	if err := s.Host.WriteMessage(websocket.TextMessage, []byte(`{"type":"control","action":"queued_secret"}`)); err != nil {
		t.Fatalf("enqueue to host mailbox: %v", err)
	}

	if !terminateSession("hostadm1") {
		t.Fatal("terminateSession returned false")
	}

	reqPoll, _ := http.NewRequest(http.MethodGet, srv.URL+"/ws-rmte-poll/poll?after=0&wait=1", nil)
	reqPoll.Header.Set("X-RMTE-Conn", aParsed.ConnID)
	reqPoll.Header.Set("X-RMTE-Poll-Token", aParsed.PollToken)
	pResp, err := http.DefaultClient.Do(reqPoll)
	if err != nil {
		t.Fatalf("poll after terminate: %v", err)
	}
	pBody, _ := io.ReadAll(pResp.Body)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusGone || !strings.Contains(string(pBody), "terminated by administrator") {
		t.Fatalf("expected 410 terminated by administrator without delivering queued cmd, got %d %s", pResp.StatusCode, string(pBody))
	}

	// 2. Verify tombstone preserves errPollSessionTerminated across concurrent/ordered unregister & sweeper.
	hostConn, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Pass: "pass-adm1", Buffer: 16}, "hostadm2", keys.authToken, "inst-adm2")
	if err != nil {
		t.Fatalf("connectHostPollClient 2: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	if !terminateSession("hostadm2") {
		t.Fatal("terminateSession hostadm2 returned false")
	}
	// Trigger sweeper to evict the aborted connection from pollRegistry BEFORE a /send happens,
	// proving tombstone still delivers errPollSessionTerminated rather than generic 410 invalid/expired.
	sweepExpiredPollConns(time.Now().Add(2 * time.Minute))

	reqAfterSweep, _ := http.NewRequest(http.MethodPost, srv.URL+"/ws-rmte-poll/send", bytes.NewReader(encodePollBatch([]pollClientMsg{{msgType: websocket.BinaryMessage, data: []byte{0, 9}}})))
	reqAfterSweep.Header.Set("X-RMTE-Conn", hostConn.connID)
	reqAfterSweep.Header.Set("X-RMTE-Poll-Token", hostConn.pollToken)
	reqAfterSweep.Header.Set("X-RMTE-Seq", "99")
	reqAfterSweep.Header.Set("X-RMTE-Batch", "1")
	sweepSendResp, err := http.DefaultClient.Do(reqAfterSweep)
	if err != nil {
		t.Fatalf("send after sweep: %v", err)
	}
	sweepBody, _ := io.ReadAll(sweepSendResp.Body)
	_ = sweepSendResp.Body.Close()
	if sweepSendResp.StatusCode != http.StatusGone || !strings.Contains(string(sweepBody), "terminated by administrator") {
		t.Fatalf("expected tombstone 410 terminated by administrator after sweep, got %d %s", sweepSendResp.StatusCode, string(sweepBody))
	}

	_ = hostConn.WriteMessage(websocket.BinaryMessage, []byte{0, 'z'})
	_, _, readErr := hostConn.ReadMessage()
	if !errors.Is(readErr, errPollSessionTerminated) {
		t.Fatalf("expected errPollSessionTerminated on terminated poll host after sweep, got: %v", readErr)
	}
}

func TestPollHostAtomicRouteOnSupersedeAndLargeFrameCompat(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 10, false)
	keys, _ := deriveSessionKeys("pass-sup1", "hostsup1")
	_ = srv

	h1, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Pass: "pass-sup1", Buffer: 64}, "hostsup1", keys.authToken, "inst-s1")
	if err != nil {
		t.Fatalf("connectHostPollClient h1: %v", err)
	}
	defer func() { _ = h1.Close() }()

	sessionMu.RLock()
	s := sessions["hostsup1"]
	sessionMu.RUnlock()
	s.Mutex.RLock()
	oldRelayConn := s.Host
	s.Mutex.RUnlock()

	// Replace with h2 using same instance ID -> routeHostFrameIfActive for oldRelayConn returns false.
	h2, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Pass: "pass-sup1", Buffer: 64}, "hostsup1", keys.authToken, "inst-s1")
	if err != nil {
		t.Fatalf("connectHostPollClient h2: %v", err)
	}
	defer func() { _ = h2.Close() }()

	if routeHostFrameIfActive(s, oldRelayConn, websocket.BinaryMessage, []byte{0, 1, 2}) {
		t.Fatal("expected routeHostFrameIfActive to reject superseded host atomically")
	}
	if !routeHostFrameIfActive(s, s.Host, websocket.BinaryMessage, []byte{0, 1, 2}) {
		t.Fatal("expected routeHostFrameIfActive to accept active host")
	}

	// Verify v0.8.2 compatibility: single 40 MiB Tab 255 frame to a polling viewer (above 32 MiB backlog cap,
	// within relayFrameReadLimit) succeeds AND subsequent small control frames do not abort the mailbox;
	// a second 40 MiB frame overflows cleanly.
	vPC := newPollConn("c-big", "hostsup1", "v-big", [32]byte{1})
	big40M := make([]byte, 40*1024*1024)
	big40M[0] = dataChannelTabID
	if err := vPC.WriteMessage(websocket.BinaryMessage, big40M); err != nil {
		t.Fatalf("expected single 40 MiB Tab 255 frame to pass on idle viewer mailbox, got: %v", err)
	}
	if err := vPC.WriteMessage(websocket.TextMessage, []byte(`{"type":"control","action":"small_followup"}`)); err != nil {
		t.Fatalf("expected small control follow-up after 40 MiB frame to pass without aborting, got: %v", err)
	}
	if err := vPC.WriteMessage(websocket.BinaryMessage, big40M); !errors.Is(err, errSlowConsumer) {
		t.Fatalf("expected second queued 40 MiB frame to overflow with errSlowConsumer, got: %v", err)
	}
}

func TestPollHostPreviewTeardownAndStaleProxyRejected(t *testing.T) {
	resetPollTestGlobals(t)
	origCfg := serverCfg
	serverCfg = &ServeConfig{
		Mode:       modeRelay,
		WSPath:     defaultWSPath,
		WebPath:    "/",
		MaxViewers: 10,
	}
	defer func() { serverCfg = origCfg }()

	mux := http.NewServeMux()
	mux.HandleFunc(defaultWSPath, handleWS)
	mux.HandleFunc(defaultWSPath+"-proxy", handleWSProxy)
	mux.HandleFunc(relayPollPrefixForWS(defaultWSPath), handlePollHTTP)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + defaultWSPath
	keys, _ := deriveSessionKeys("pass-pv1", "hostpv1")
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	// 1. Connect via WS with preview=true and attach proxy channel.
	wsConn, wsResp, err := dialAndAuthHostWS(HostOptions{DialURL: wsURL, Pass: "pass-pv1", Preview: true, Buffer: 16}, "hostpv1", keys.authToken, "inst-pv1", 5*time.Second)
	if err != nil || !wsResp.PreviewEnabled || wsResp.ProxySecret == "" {
		t.Fatalf("WS preview auth failed: err=%v resp=%+v", err, wsResp)
	}
	defer func() { _ = wsConn.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	go runHostProxy(ctx, HostOptions{DialURL: wsURL}, "hostpv1", wsResp.ProxySecret, wsResp.WSProxyPath)

	sessionMu.RLock()
	s := sessions["hostpv1"]
	sessionMu.RUnlock()

	// Wait for SmuxSession to connect.
	deadline := time.Now().Add(4 * time.Second)
	proxyUp := false
	for time.Now().Before(deadline) {
		s.SmuxMu.Lock()
		proxyUp = (s.SmuxSession != nil)
		s.SmuxMu.Unlock()
		if proxyUp {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !proxyUp {
		cancel()
		t.Fatal("timed out waiting for initial SmuxSession")
	}

	// 2. Switch same host to HTTPS polling -> SmuxSession cleared, PreviewEnabled=false,
	// cancel closes proxy goroutine, and stale handleWSProxy with old secret is rejected.
	cancel()
	pollConn, pollResp, err := connectHostPollClient(HostOptions{DialURL: wsURL, Pass: "pass-pv1", Preview: true, Buffer: 16}, "hostpv1", keys.authToken, "inst-pv1")
	if err != nil || pollResp.PreviewEnabled {
		t.Fatalf("poll transition failed: err=%v resp=%+v", err, pollResp)
	}
	defer func() { _ = pollConn.Close() }()

	s.Mutex.RLock()
	prevEnabled := s.PreviewEnabled
	s.Mutex.RUnlock()
	s.SmuxMu.Lock()
	smuxAfter := s.SmuxSession
	s.SmuxMu.Unlock()
	if prevEnabled || smuxAfter != nil {
		t.Fatalf("expected PreviewEnabled=false and SmuxSession=nil after poll transition, got prev=%v smux=%v", prevEnabled, smuxAfter)
	}

	staleProxyConn, _, err := websocket.DefaultDialer.Dial(wsURL+"-proxy", nil)
	if err != nil {
		t.Fatalf("dial stale proxy: %v", err)
	}
	defer staleProxyConn.Close()
	_ = staleProxyConn.WriteJSON(map[string]string{
		"type":         "auth",
		"role":         "host_proxy",
		"session_id":   "hostpv1",
		"proxy_secret": wsResp.ProxySecret,
	})
	var staleResp map[string]string
	_ = staleProxyConn.ReadJSON(&staleResp)
	if staleResp["type"] != "error" {
		t.Fatalf("expected delayed stale host_proxy auth to be rejected when PreviewEnabled=false, got: %+v", staleResp)
	}

	// 3. Verify PreviewGen rejects a delayed proxy that authenticated BEFORE WS->poll->WS transition
	// even if PreviewEnabled is true again with the same ProxySecret.
	wsPreAuthConn, _, err := websocket.DefaultDialer.Dial(wsURL+"-proxy", nil)
	if err != nil {
		t.Fatalf("dial pre-auth proxy: %v", err)
	}
	defer wsPreAuthConn.Close()
	// Re-enable preview via WS, record PreviewGen change, and verify old secret cannot bypass PreviewGen when stalled before auth.
	_ = wsConn.Close()
	wsConn2, wsResp2, err := dialAndAuthHostWS(HostOptions{DialURL: wsURL, Pass: "pass-pv1", Preview: true, Buffer: 16}, "hostpv1", keys.authToken, "inst-pv1", 5*time.Second)
	if err != nil || !wsResp2.PreviewEnabled {
		t.Fatalf("WS re-enable failed: err=%v resp=%+v", err, wsResp2)
	}
	defer func() { _ = wsConn2.Close() }()
	s.Mutex.RLock()
	genAfterReEnable := s.PreviewGen
	s.Mutex.RUnlock()
	if genAfterReEnable <= 2 {
		t.Fatalf("expected PreviewGen to advance across WS->poll->WS transitions, got %d", genAfterReEnable)
	}
	// Now switch back to polling again and confirm runHostProxy stops promptly when ctx cancels mid-auth.
	pollConn2, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Pass: "pass-pv1", Preview: true, Buffer: 16}, "hostpv1", keys.authToken, "inst-pv1")
	if err != nil {
		t.Fatalf("pollConn2 failed: %v", err)
	}
	_ = pollConn2.Close()

	stallProxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		var dummy map[string]interface{}
		_ = c.ReadJSON(&dummy) // read auth, never reply
		<-r.Context().Done()
	}))
	defer stallProxySrv.Close()
	stallWSURL := "ws" + strings.TrimPrefix(stallProxySrv.URL, "http") + "/ws-rmte"
	ctxStall, cancelStall := context.WithCancel(context.Background())
	stallDone := make(chan struct{})
	go func() {
		defer close(stallDone)
		runHostProxy(ctxStall, HostOptions{DialURL: stallWSURL}, "stall", "sec", "/ws-rmte-proxy")
	}()
	time.Sleep(80 * time.Millisecond)
	cancelStall()
	select {
	case <-stallDone:
	case <-time.After(2 * time.Second):
		t.Fatal("runHostProxy stalled mid-auth did not exit promptly on ctx cancel")
	}
}

func TestViewerAuthSuccessAlwaysPrecedesConcurrentHostBroadcasts(t *testing.T) {
	resetPollTestGlobals(t)
	_, wsURL := startPollTestMux(t, 20, false)

	keys, err := deriveSessionKeys("pass-race-order", "vorder1")
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	if err := installSessionKeys(keys); err != nil {
		t.Fatalf("installSessionKeys: %v", err)
	}

	opts := HostOptions{
		DialURL: wsURL,
		Pass:    "pass-race-order",
		Buffer:  16,
	}
	hostConn, _, err := dialAndAuthHostWS(opts, "vorder1", keys.authToken, "inst-ord1", 5*time.Second)
	if err != nil {
		t.Fatalf("dialAndAuthHostWS: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	// Continuously broadcast host frames while viewers authenticate concurrently.
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			select {
			case <-stopCh:
				return
			default:
				_ = hostConn.WriteJSON(map[string]interface{}{
					"type":   "control",
					"action": "ping_flood",
				})
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() {
		close(stopCh)
		<-doneCh
	}()

	const numViewers = 12
	errCh := make(chan error, numViewers)
	var wg sync.WaitGroup
	for i := 0; i < numViewers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			vCtl := newCtlChannel(getAESGCM(), "vorder1", false)
			vConn, err := dialAndAuthViewer(wsURL, "vorder1", "pass-race-order", fmt.Sprintf("v-ord-%d", idx), "viewer", vCtl)
			if err != nil {
				errCh <- fmt.Errorf("viewer %d: %w", idx, err)
				return
			}
			_ = vConn.Close()
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
