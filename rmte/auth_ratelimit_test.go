package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSessionAuthLimiterUnitBackoffIsolationAndCaps(t *testing.T) {
	resetSessionAuthLimiter()
	t.Cleanup(resetSessionAuthLimiter)

	now := time.Unix(1700000000, 0)

	// 1. 5 free failures on (ip, sessionID) -> 6th attempt blocked; case/whitespace normalized.
	for i := 0; i < sessionAuthFreeFailures; i++ {
		if ok, _ := sessionAuthAllowed("1.1.1.1", "MySess", now); !ok {
			t.Fatalf("attempt %d throttled too early", i+1)
		}
		sessionAuthFailed("1.1.1.1", " mysess ", now)
	}
	if ok, wait := sessionAuthAllowed("1.1.1.1", "MYSESS", now); ok || wait != time.Second {
		t.Fatalf("expected 1s lockout after 5th failure, got ok=%v wait=%v", ok, wait)
	}

	// 2. Isolation: other IP on same session & same IP on other session are unaffected.
	if ok, _ := sessionAuthAllowed("2.2.2.2", "mysess", now); !ok {
		t.Fatal("other IP on same session should not be throttled")
	}
	if ok, _ := sessionAuthAllowed("1.1.1.1", "othersess", now); !ok {
		t.Fatal("same IP on different session should not be throttled")
	}

	// 3. Exponential backoff progression (2s, 4s, ..., capped strictly at 15m).
	now2 := now.Add(2 * time.Second)
	if ok, _ := sessionAuthAllowed("1.1.1.1", "mysess", now2); !ok {
		t.Fatal("expected lockout to clear after 1s elapsed")
	}
	sessionAuthFailed("1.1.1.1", "mysess", now2) // 6th failure -> 2s
	if ok, wait := sessionAuthAllowed("1.1.1.1", "mysess", now2); ok || wait != 2*time.Second {
		t.Fatalf("expected 2s lockout after 6th failure, got ok=%v wait=%v", ok, wait)
	}

	// Drive failures far past 15m cap (advancing >1m per step so per-IP/global windows reset).
	cur := now2
	for i := 0; i < 15; i++ {
		cur = cur.Add(20 * time.Minute)
		sessionAuthFailed("1.1.1.1", "mysess", cur)
	}
	if ok, wait := sessionAuthAllowed("1.1.1.1", "mysess", cur); ok || wait != sessionAuthMaxLockout {
		t.Fatalf("expected backoff capped at %v, got ok=%v wait=%v", sessionAuthMaxLockout, ok, wait)
	}

	// 4. Forget after 1 hour (sessionAuthForgetAfter): 4 failures -> +61m -> counter resets to 0.
	resetSessionAuthLimiter()
	for i := 0; i < sessionAuthFreeFailures-1; i++ {
		sessionAuthFailed("6.6.6.6", "forget1", now)
	}
	afterForget := now.Add(sessionAuthForgetAfter + time.Second)
	for i := 0; i < sessionAuthFreeFailures; i++ {
		if ok, _ := sessionAuthAllowed("6.6.6.6", "forget1", afterForget); !ok {
			t.Fatalf("attempt %d after 1h forget window should be allowed", i+1)
		}
		sessionAuthFailed("6.6.6.6", "forget1", afterForget)
	}
	if ok, _ := sessionAuthAllowed("6.6.6.6", "forget1", afterForget); ok {
		t.Fatal("expected lockout after 5 fresh failures following forget window")
	}

	// 5. Success clears (ip, sessionID) counter: 4 failures -> success -> 5 fresh attempts.
	resetSessionAuthLimiter()
	for i := 0; i < sessionAuthFreeFailures-1; i++ {
		sessionAuthFailed("3.3.3.3", "sess1", now)
	}
	sessionAuthSucceeded("3.3.3.3", "SESS1")
	for i := 0; i < sessionAuthFreeFailures; i++ {
		if ok, _ := sessionAuthAllowed("3.3.3.3", "sess1", now); !ok {
			t.Fatalf("attempt %d after success should be allowed", i+1)
		}
		sessionAuthFailed("3.3.3.3", "sess1", now)
	}
	if ok, _ := sessionAuthAllowed("3.3.3.3", "sess1", now); ok {
		t.Fatal("expected lockout after 5 fresh failures post-success")
	}

	// 6. Per-IP aggregate cap (30/min across distinct session IDs) blocks only the scanning IP
	// without burning the global cap for innocent IPs; logging into a dummy session does not reset it.
	resetSessionAuthLimiter()
	for i := 0; i < sessionAuthIPPerMin; i++ {
		sessionAuthFailed("4.4.4.4", fmt.Sprintf("scan%d", i), now)
	}
	sessionAuthSucceeded("4.4.4.4", "dummy")
	if ok, _ := sessionAuthAllowed("4.4.4.4", "freshsess", now); ok {
		t.Fatal("expected scanning IP to hit per-IP 1-minute cap")
	}
	if ok, _ := sessionAuthAllowed("5.5.5.5", "freshsess", now); !ok {
		t.Fatal("innocent IP should not be affected by a single IP hitting per-IP cap")
	}
	if ok, _ := sessionAuthAllowed("4.4.4.4", "freshsess", now.Add(61*time.Second)); !ok {
		t.Fatal("per-IP cap should recover after 1 minute")
	}

	// 7. Global cap (60/min across rotating IPs) blocks fresh IPs and recovers after 1 minute.
	resetSessionAuthLimiter()
	for i := 0; i < sessionAuthGlobalPerMin; i++ {
		sessionAuthFailed(fmt.Sprintf("10.0.%d.%d", i/256, i%256), "target", now)
	}
	if ok, _ := sessionAuthAllowed("198.51.100.7", "target", now); ok {
		t.Fatal("expected global cap to block fresh IP")
	}
	if ok, _ := sessionAuthAllowed("198.51.100.7", "target", now.Add(61*time.Second)); !ok {
		t.Fatal("expected global cap to reset after 1 minute")
	}

	// 8. Separate state from adminLogin limiter.
	resetAdminLoginLimiter()
	if ok, _ := adminLoginAllowed("198.51.100.7", now); !ok {
		t.Fatal("session auth limiter must not affect adminLoginAllowed")
	}
}

func TestSessionAuthLimiterEvictionPreservesActiveLockoutsAndFreshCounters(t *testing.T) {
	resetSessionAuthLimiter()
	t.Cleanup(resetSessionAuthLimiter)

	sessionAuthLimiter.mu.Lock()
	sessionAuthLimiter.maxKeys = 3
	sessionAuthLimiter.maxIPs = 2
	sessionAuthLimiter.mu.Unlock()

	t0 := time.Unix(1700000000, 0)

	// Entry 1 (oldest unlocked): 2 failures at t0 (still fresh, <1h).
	sessionAuthFailed("10.1.0.1", "k1", t0)
	sessionAuthFailed("10.1.0.1", "k1", t0)

	// Entry 2 (actively locked): 5 failures at t0+10s.
	t1 := t0.Add(10 * time.Second)
	for i := 0; i < sessionAuthFreeFailures; i++ {
		sessionAuthFailed("10.1.0.2", "k2", t1)
	}

	// Entry 3 (newer unlocked): 3 failures at t0+10s.
	sessionAuthFailed("10.1.0.2", "k3", t1)
	sessionAuthFailed("10.1.0.2", "k3", t1)
	sessionAuthFailed("10.1.0.2", "k3", t1)

	// Entry 4 triggers byKey cap (3) and byIP cap (2) at t0+10s.
	sessionAuthFailed("10.1.0.3", "k4", t1)

	sessionAuthLimiter.mu.Lock()
	gotKeys := len(sessionAuthLimiter.byKey)
	gotIPs := len(sessionAuthLimiter.byIP)
	_, hasK1 := sessionAuthLimiter.byKey[sessionAuthKey{ip: "10.1.0.1", sessionID: "k1"}]
	stK2 := sessionAuthLimiter.byKey[sessionAuthKey{ip: "10.1.0.2", sessionID: "k2"}]
	stK3 := sessionAuthLimiter.byKey[sessionAuthKey{ip: "10.1.0.2", sessionID: "k3"}]
	_, hasIP1 := sessionAuthLimiter.byIP["10.1.0.1"]
	_, hasIP2 := sessionAuthLimiter.byIP["10.1.0.2"]
	_, hasIP3 := sessionAuthLimiter.byIP["10.1.0.3"]
	sessionAuthLimiter.mu.Unlock()

	if gotKeys != 3 {
		t.Fatalf("expected byKey bounded at maxKeys=3, got %d", gotKeys)
	}
	if hasK1 {
		t.Fatal("expected oldest unlocked entry k1 to be evicted")
	}
	if stK2 == nil || stK2.failures != sessionAuthFreeFailures {
		t.Fatalf("expected active lockout k2 to be preserved, got %+v", stK2)
	}
	if stK3 == nil || stK3.failures != 3 {
		t.Fatalf("expected fresh unlocked counter k3 (3 failures) to be preserved, got %+v", stK3)
	}
	if gotIPs != 2 || hasIP1 || !hasIP2 || !hasIP3 {
		t.Fatalf("expected byIP to evict only oldest IP (10.1.0.1) and keep 10.1.0.2 & 10.1.0.3, got len=%d has1=%v has2=%v has3=%v", gotIPs, hasIP1, hasIP2, hasIP3)
	}
}

func TestTerminalReconnectErrorHelpers(t *testing.T) {
	viewerTerminal := []string{
		"relay rejected viewer: invalid session or password",
		"relay rejected viewer: too many failed attempts, try again later",
		"relay rejected viewer: session not found",
		"relay rejected viewer: invalid password",
		"CLI clients are disabled on this relay",
		"IP address is banned",
	}
	for _, msg := range viewerTerminal {
		if !isTerminalViewerReconnectError(errors.New(msg)) {
			t.Fatalf("expected viewer terminal error for %q", msg)
		}
	}
	if isTerminalViewerReconnectError(errors.New("dial tcp: i/o timeout")) {
		t.Fatal("transient network error must not abort viewer reconnect")
	}

	hostTerminal := []string{
		"relay rejected host: session ID \"abc\" already has an active host",
		"relay rejected host: session ID \"abc\" is already in use",
		"relay rejected host: too many failed attempts, try again later",
		"relay disabled: server is running in standalone mode",
	}
	for _, msg := range hostTerminal {
		if !isTerminalHostReconnectError(errors.New(msg)) {
			t.Fatalf("expected host terminal error for %q", msg)
		}
	}
	if isTerminalHostReconnectError(errors.New("websocket: bad handshake")) {
		t.Fatal("transient WS handshake error must not abort host reconnect")
	}
}

func postPollAuthJSON(t *testing.T, pollBase string, payload map[string]interface{}) (int, map[string]interface{}) {
	t.Helper()
	b, _ := json.Marshal(payload)
	resp, err := http.Post(pollBase+"/auth", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST /auth failed: %v", err)
	}
	defer resp.Body.Close()
	var body map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func dialWSAuthJSON(t *testing.T, wsURL string, payload map[string]interface{}) map[string]interface{} {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial failed: %v", err)
	}
	defer c.Close()
	if err := c.WriteJSON(payload); err != nil {
		t.Fatalf("WS write auth failed: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var resp map[string]interface{}
	if err := c.ReadJSON(&resp); err != nil {
		t.Fatalf("WS read auth resp failed: %v", err)
	}
	return resp
}

func TestSessionAuthUnifiedErrorsAndThrottlingWSAndPoll(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 50, false)
	defer srv.Close()
	pollBase, err := derivePollBaseURL(wsURL)
	if err != nil {
		t.Fatalf("derivePollBaseURL: %v", err)
	}

	keys, err := deriveSessionKeys("correctpass", "rltest1")
	if err != nil {
		t.Fatalf("deriveSessionKeys: %v", err)
	}
	hostConn, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Buffer: 16}, "rltest1", keys.authToken, "inst-rl1")
	if err != nil {
		t.Fatalf("host connect: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	// 1. Unified viewer error: missing session vs wrong password are byte-for-byte identical on both WS and polling.
	wsMissing := dialWSAuthJSON(t, wsURL, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "nosuch1", "viewer_id": "v1", "auth_token": "bad",
	})
	wsBadPass := dialWSAuthJSON(t, wsURL, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "rltest1", "viewer_id": "v1", "auth_token": "bad",
	})
	if wsMissing["message"] != errMsgInvalidSessionOrPass || wsBadPass["message"] != errMsgInvalidSessionOrPass {
		t.Fatalf("WS viewer errors not unified: missing=%v badPass=%v", wsMissing, wsBadPass)
	}

	stMissing, pollMissing := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "nosuch2", "viewer_id": "v1", "auth_token": "bad",
	})
	stBadPass, pollBadPass := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "rltest1", "viewer_id": "v1", "auth_token": "bad",
	})
	if stMissing != http.StatusForbidden || stBadPass != http.StatusForbidden {
		t.Fatalf("expected 403 for unified poll failures, got missing=%d badPass=%d", stMissing, stBadPass)
	}
	if pollMissing["message"] != errMsgInvalidSessionOrPass || pollBadPass["message"] != errMsgInvalidSessionOrPass {
		t.Fatalf("Poll viewer errors not unified: missing=%v badPass=%v", pollMissing, pollBadPass)
	}

	// 2. Drive rltest1 to 5 failures total (already has 2 above: 1 WS + 1 poll).
	for i := 0; i < sessionAuthFreeFailures-2; i++ {
		st, body := postPollAuthJSON(t, pollBase, map[string]interface{}{
			"type": "auth", "role": "viewer", "session_id": "rltest1", "viewer_id": "v1", "auth_token": "bad",
		})
		if st != http.StatusForbidden || body["message"] != errMsgInvalidSessionOrPass {
			t.Fatalf("failure %d expected 403 unified error, got %d %v", i+3, st, body)
		}
	}

	// 6th attempt even with CORRECT password must be throttled on both polling (429) and WS.
	st429, body429 := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "rltest1", "viewer_id": "v1", "auth_token": keys.authToken,
	})
	if st429 != http.StatusTooManyRequests || body429["message"] != errMsgTooManyAuthAttempts {
		t.Fatalf("expected 429 lockout on poll even with valid token, got %d %v", st429, body429)
	}
	wsLocked := dialWSAuthJSON(t, wsURL, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "rltest1", "viewer_id": "v1", "auth_token": keys.authToken,
	})
	if wsLocked["message"] != errMsgTooManyAuthAttempts {
		t.Fatalf("expected WS lockout even with valid token, got %v", wsLocked)
	}

	// Same IP on a different session still succeeds.
	keys2, _ := deriveSessionKeys("otherpass", "rltest2")
	host2, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Buffer: 16}, "rltest2", keys2.authToken, "inst-rl2")
	if err != nil {
		t.Fatalf("host2 connect on different session should succeed: %v", err)
	}
	defer func() { _ = host2.Close() }()
	stOK, bodyOK := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "rltest2", "viewer_id": "v2", "auth_token": keys2.authToken,
	})
	if stOK != http.StatusOK || bodyOK["type"] != "auth_success" {
		t.Fatalf("viewer on other session should not be locked, got %d %v", stOK, bodyOK)
	}
}

func TestSessionAuthCrossRoleSharedKeyAndNonCredentialExclusions(t *testing.T) {
	resetPollTestGlobals(t)
	srv, wsURL := startPollTestMux(t, 1, false) // maxViewers = 1 for session full check
	defer srv.Close()
	pollBase, _ := derivePollBaseURL(wsURL)

	keys, _ := deriveSessionKeys("secret", "cross1")
	hostConn, _, err := connectHostPollClient(HostOptions{DialURL: wsURL, Buffer: 16}, "cross1", keys.authToken, "inst-c1")
	if err != nil {
		t.Fatalf("host connect: %v", err)
	}
	defer func() { _ = hostConn.Close() }()

	// 1. Non-credential errors do NOT count: invalid session_id format (6x) & session full (6x).
	for i := 0; i < sessionAuthFreeFailures+2; i++ {
		st, _ := postPollAuthJSON(t, pollBase, map[string]interface{}{
			"type": "auth", "role": "viewer", "session_id": "../bad!", "viewer_id": "v1", "auth_token": "x",
		})
		if st != http.StatusForbidden {
			t.Fatalf("invalid session_id format should not trigger 429, got %d", st)
		}
	}

	// Occupy the single viewer slot so subsequent valid viewers get "session full".
	stV1, bodyV1 := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "cross1", "viewer_id": "v1", "auth_token": keys.authToken,
	})
	if stV1 != http.StatusOK || bodyV1["type"] != "auth_success" {
		t.Fatalf("initial viewer connect failed: %d %v", stV1, bodyV1)
	}
	for i := 0; i < sessionAuthFreeFailures+2; i++ {
		stFull, bodyFull := postPollAuthJSON(t, pollBase, map[string]interface{}{
			"type": "auth", "role": "viewer", "session_id": "cross1", "viewer_id": "v2", "auth_token": keys.authToken,
		})
		if stFull != http.StatusForbidden || bodyFull["message"] != "session full" {
			t.Fatalf("expected session full (not 429) on attempt %d, got %d %v", i+1, stFull, bodyFull)
		}
	}

	// 2. Cross-role shared key: 3 viewer failures + 2 host failures ("already in use") -> 6th attempt locked for BOTH roles (poll AND WS).
	for i := 0; i < 3; i++ {
		st, _ := postPollAuthJSON(t, pollBase, map[string]interface{}{
			"type": "auth", "role": "viewer", "session_id": "cross1", "viewer_id": "v3", "auth_token": "wrong",
		})
		if st != http.StatusForbidden {
			t.Fatalf("viewer failure %d expected 403, got %d", i+1, st)
		}
	}
	for i := 0; i < 2; i++ {
		st, body := postPollAuthJSON(t, pollBase, map[string]interface{}{
			"type": "auth", "role": "host", "session_id": "cross1", "auth_token": "wrong-host-token", "host_instance_id": "inst-evil",
		})
		if st != http.StatusForbidden || !strings.Contains(fmt.Sprint(body["message"]), "already in use") {
			t.Fatalf("host failure %d expected 403 already in use, got %d %v", i+1, st, body)
		}
	}
	// 6th attempt as host over HTTP polling -> 429 lockout
	stHostLock, bodyHostLock := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "host", "session_id": "cross1", "auth_token": "wrong-host-token", "host_instance_id": "inst-evil",
	})
	if stHostLock != http.StatusTooManyRequests || bodyHostLock["message"] != errMsgTooManyAuthAttempts {
		t.Fatalf("expected 429 lockout on poll host after cross-role failures, got %d %v", stHostLock, bodyHostLock)
	}
	// Host over WebSocket -> JSON lockout error
	wsHostLock := dialWSAuthJSON(t, wsURL, map[string]interface{}{
		"type": "auth", "role": "host", "session_id": "cross1", "auth_token": "wrong-host-token", "host_instance_id": "inst-evil",
	})
	if wsHostLock["message"] != errMsgTooManyAuthAttempts {
		t.Fatalf("expected WS host lockout after cross-role failures, got %v", wsHostLock)
	}
	// Viewer on same (ip, cross1) is also locked
	stViewerLock, bodyViewerLock := postPollAuthJSON(t, pollBase, map[string]interface{}{
		"type": "auth", "role": "viewer", "session_id": "cross1", "viewer_id": "v3", "auth_token": keys.authToken,
	})
	if stViewerLock != http.StatusTooManyRequests || bodyViewerLock["message"] != errMsgTooManyAuthAttempts {
		t.Fatalf("expected 429 lockout on viewer after cross-role failures, got %d %v", stViewerLock, bodyViewerLock)
	}
}
