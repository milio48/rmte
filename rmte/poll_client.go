package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	pollTransportAuto  = "auto"
	pollTransportWS    = "ws"
	pollTransportHTTPS = "https"

	pollClientSendMaxAttempts = 4 // initial send + 3 retries on network/timeout/5xx
	pollClientOutageThreshold = 60 * time.Second
	pollClientMinWait         = 2
	pollClientDefaultWait     = 20
)

var errPollUnsupported = errors.New("relay does not support HTTPS polling")

func resolveBotTransportMode() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("RMTE_TRANSPORT")))
	switch raw {
	case "", pollTransportAuto:
		if raw == pollTransportAuto {
			return "", fmt.Errorf("invalid RMTE_TRANSPORT=%q (use ws, https, or unset for automatic WebSocket + HTTPS polling fallback)", raw)
		}
		return pollTransportAuto, nil
	case pollTransportWS:
		return pollTransportWS, nil
	case pollTransportHTTPS:
		return pollTransportHTTPS, nil
	default:
		return "", fmt.Errorf("invalid RMTE_TRANSPORT=%q (use ws, https, or unset for automatic WebSocket + HTTPS polling fallback)", raw)
	}
}

func derivePollBaseURL(rawServerURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawServerURL))
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	case "http", "https":
	case "":
		return "", fmt.Errorf("missing URL scheme in %q", rawServerURL)
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	basePath := strings.TrimRight(u.Path, "/")
	if basePath == "" {
		basePath = defaultWSPath
	}
	u.Path = basePath + "-poll"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type pollClientMsg struct {
	msgType int
	data    []byte
}

type pollClient struct {
	baseURL    string
	httpClient *http.Client
	transport  *http.Transport
	connID     string
	pollToken  string
	ctl        *ctlChannel
	waitMax    int

	baseCtx context.Context
	cancel  context.CancelFunc

	closeOnce sync.Once
	sendMu    sync.Mutex
	nextSeq   uint64

	msgCh       chan pollClientMsg
	lastRecvSeq uint64

	readErrMu sync.Mutex
	readErr   error
}

func (pc *pollClient) ctlChannel() *ctlChannel {
	return pc.ctl
}

func (pc *pollClient) setReadErr(err error) {
	pc.readErrMu.Lock()
	if pc.readErr == nil {
		pc.readErr = err
	}
	pc.readErrMu.Unlock()
}

func (pc *pollClient) getReadErr() error {
	pc.readErrMu.Lock()
	defer pc.readErrMu.Unlock()
	if pc.readErr != nil {
		return pc.readErr
	}
	return io.EOF
}

func connectPollClient(serverURL, sessionID, password, viewerID, displayName string, ctl *ctlChannel, insecure bool) (*pollClient, error) {
	pollBase, err := derivePollBaseURL(serverURL)
	if err != nil {
		return nil, err
	}

	keys, err := deriveSessionKeys(password, sessionID)
	if err != nil {
		return nil, err
	}
	if err := installSessionKeys(keys); err != nil {
		return nil, err
	}
	if ctl != nil {
		ctl.setAEAD(aesGCM)
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.TLSClientConfig = buildTLSConfig(insecure)
	httpClient := &http.Client{Transport: transport}

	authBody, err := json.Marshal(map[string]string{
		"type":             "auth",
		"role":             "viewer",
		"session_id":       sessionID,
		"viewer_id":        viewerID,
		"viewer_name":      displayName,
		"auth_token":       keys.authToken,
		"protocol_version": protocolVersion,
		"client":           "cli",
	})
	if err != nil {
		return nil, err
	}

	authURL := pollBase + "/auth"
	authCtx, authCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer authCancel()

	req, err := http.NewRequestWithContext(authCtx, http.MethodPost, authURL, bytes.NewReader(authBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		transport.CloseIdleConnections()
		return nil, readErr
	}

	var authResp struct {
		Type           string `json:"type"`
		Message        string `json:"message"`
		ViewerID       string `json:"viewer_id"`
		ConnID         string `json:"conn_id"`
		PollToken      string `json:"poll_token"`
		WaitMaxSeconds int    `json:"wait_max_seconds"`
	}
	jsonErr := json.Unmarshal(respBody, &authResp)

	// New relay explicit JSON rejections (invalid password, session not found, etc.)
	// must surface their exact message verbatim instead of misdiagnosing relay age.
	if jsonErr == nil && authResp.Type == "error" {
		transport.CloseIdleConnections()
		msg := strings.TrimSpace(authResp.Message)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("relay rejected viewer: %s", msg)
	}

	if resp.StatusCode == http.StatusNotFound {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("%w (HTTP 404 from %s)", errPollUnsupported, authURL)
	}
	if resp.StatusCode == http.StatusForbidden {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("HTTPS polling blocked by intermediary proxy/WAF (HTTP 403 from %s)", authURL)
	}
	if resp.StatusCode != http.StatusOK {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("HTTPS polling auth failed with HTTP %d from %s", resp.StatusCode, authURL)
	}
	if jsonErr != nil || authResp.Type != "auth_success" || authResp.ConnID == "" || authResp.PollToken == "" {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("unexpected HTTPS polling auth response from %s", authURL)
	}

	waitMax := authResp.WaitMaxSeconds
	if waitMax <= 0 {
		waitMax = pollWaitMaxSeconds
	} else if waitMax > pollWaitMaxSeconds {
		waitMax = pollWaitMaxSeconds
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	pc := &pollClient{
		baseURL:    pollBase,
		httpClient: httpClient,
		transport:  transport,
		connID:     authResp.ConnID,
		pollToken:  authResp.PollToken,
		ctl:        ctl,
		waitMax:    waitMax,
		baseCtx:    baseCtx,
		cancel:     cancel,
		msgCh:      make(chan pollClientMsg, 256),
	}

	go pc.pollLoop()

	if err := pc.WriteJSON(map[string]interface{}{"type": "control", "action": ctlHelloAction}); err != nil {
		_ = pc.Close()
		return nil, err
	}

	return pc, nil
}

func (pc *pollClient) ReadMessage() (int, []byte, error) {
	m, ok := <-pc.msgCh
	if !ok {
		return 0, nil, pc.getReadErr()
	}
	return m.msgType, m.data, nil
}

func (pc *pollClient) WriteMessage(messageType int, data []byte) error {
	pc.sendMu.Lock()
	defer pc.sendMu.Unlock()

	if pc.baseCtx.Err() != nil {
		return websocket.ErrCloseSent
	}
	xType := "text"
	if messageType == websocket.BinaryMessage {
		xType = "binary"
	}
	return pc.sendLocked(xType, data)
}

func (pc *pollClient) WriteJSON(v interface{}) error {
	pc.sendMu.Lock()
	defer pc.sendMu.Unlock()

	if pc.baseCtx.Err() != nil {
		return websocket.ErrCloseSent
	}
	var payload []byte
	var err error
	if pc.ctl != nil {
		payload, err = pc.ctl.seal(v)
		if err != nil || payload == nil {
			return err
		}
	} else {
		payload, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	return pc.sendLocked("text", payload)
}

func (pc *pollClient) sendLocked(xType string, payload []byte) error {
	seq := pc.nextSeq + 1
	seqStr := strconv.FormatUint(seq, 10)
	sendURL := pc.baseURL + "/send"

	var lastErr error
	for attempt := 0; attempt < pollClientSendMaxAttempts; attempt++ {
		if pc.baseCtx.Err() != nil {
			return websocket.ErrCloseSent
		}

		reqCtx, reqCancel := context.WithTimeout(pc.baseCtx, 30*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, sendURL, bytes.NewReader(payload))
		if err != nil {
			reqCancel()
			return err
		}
		req.Header.Set("X-RMTE-Poll-Token", pc.pollToken)
		req.Header.Set("Authorization", "Bearer "+pc.pollToken)
		req.Header.Set("X-RMTE-Conn", pc.connID)
		req.Header.Set("X-RMTE-Seq", seqStr)
		req.Header.Set("X-RMTE-Frame-Type", xType)
		req.Header.Set("X-RMTE-Type", xType)
		if xType == "binary" {
			req.Header.Set("Content-Type", "application/octet-stream")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := pc.httpClient.Do(req)
		if err == nil {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			reqCancel()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				pc.nextSeq = seq
				return nil
			}
			// Non-retryable client/connection state errors
			if resp.StatusCode == http.StatusConflict ||
				resp.StatusCode == http.StatusGone ||
				resp.StatusCode == http.StatusForbidden ||
				resp.StatusCode == http.StatusUnauthorized ||
				resp.StatusCode == http.StatusBadRequest ||
				resp.StatusCode == http.StatusRequestEntityTooLarge {
				isRejectPreAccept := resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge
				// 409/410/401/403 leave the transport permanently dead or out of sync;
				// 400/413 only keeps the sequence intact if this was attempt 0 (no prior
				// ambiguous timeout/5xx retry could have already reached the relay).
				if !isRejectPreAccept || attempt > 0 {
					pc.cancel()
				}
				if msg := parsePollErrorMsg(respBody); msg != "" {
					return fmt.Errorf("HTTPS send failed (HTTP %d): %s", resp.StatusCode, msg)
				}
				return fmt.Errorf("HTTPS send failed with HTTP %d", resp.StatusCode)
			}
			lastErr = fmt.Errorf("HTTPS send failed with HTTP %d", resp.StatusCode)
		} else {
			reqCancel()
			if pc.baseCtx.Err() != nil {
				return websocket.ErrCloseSent
			}
			lastErr = err
		}

		if attempt+1 < pollClientSendMaxAttempts {
			backoff := time.Duration(attempt+1) * 150 * time.Millisecond
			select {
			case <-time.After(backoff):
			case <-pc.baseCtx.Done():
				return websocket.ErrCloseSent
			}
		}
	}
	pc.cancel()
	return lastErr
}

func parsePollErrorMsg(body []byte) string {
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	return ""
}

func (pc *pollClient) pollLoop() {
	defer close(pc.msgCh)
	defer pc.cancel()

	maxCap := pollClientDefaultWait
	if pc.waitMax < maxCap {
		maxCap = pc.waitMax
	}
	curWait := maxCap
	if curWait < pollClientMinWait {
		curWait = maxCap
	}

	cleanEmptyCount := 0
	var outageStart time.Time

	for pc.baseCtx.Err() == nil {
		pollURL := fmt.Sprintf("%s/poll?after=%d&wait=%d", pc.baseURL, pc.lastRecvSeq, curWait)
		reqStart := time.Now()
		reqCtx, reqCancel := context.WithTimeout(pc.baseCtx, time.Duration(curWait+10)*time.Second)

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, pollURL, nil)
		if err != nil {
			reqCancel()
			pc.setReadErr(err)
			return
		}
		req.Header.Set("X-RMTE-Poll-Token", pc.pollToken)
		req.Header.Set("Authorization", "Bearer "+pc.pollToken)
		req.Header.Set("X-RMTE-Conn", pc.connID)

		resp, err := pc.httpClient.Do(req)
		if err != nil {
			reqCancel()
			if pc.baseCtx.Err() != nil {
				pc.setReadErr(io.EOF)
				return
			}
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			if time.Since(outageStart) >= pollClientOutageThreshold {
				pc.setReadErr(fmt.Errorf("HTTPS polling lost connectivity for %v: %w", pollClientOutageThreshold, err))
				pc.cancel()
				return
			}
			cleanEmptyCount = 0
			if curWait > pollClientMinWait {
				curWait = max(pollClientMinWait, curWait/2)
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-pc.baseCtx.Done():
				pc.setReadErr(io.EOF)
				return
			}
			continue
		}

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		reqCancel()
		elapsed := time.Since(reqStart)

		if readErr != nil {
			if pc.baseCtx.Err() != nil {
				pc.setReadErr(io.EOF)
				return
			}
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			if time.Since(outageStart) >= pollClientOutageThreshold {
				pc.setReadErr(fmt.Errorf("HTTPS polling read error for %v: %w", pollClientOutageThreshold, readErr))
				pc.cancel()
				return
			}
			cleanEmptyCount = 0
			if curWait > pollClientMinWait {
				curWait = max(pollClientMinWait, curWait/2)
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-pc.baseCtx.Done():
				pc.setReadErr(io.EOF)
				return
			}
			continue
		}

		switch resp.StatusCode {
		case http.StatusGone, http.StatusUnauthorized:
			if msg := parsePollErrorMsg(body); msg != "" {
				pc.setReadErr(fmt.Errorf("HTTPS poll closed (%d): %s", resp.StatusCode, msg))
			} else {
				pc.setReadErr(io.EOF)
			}
			return

		case http.StatusForbidden:
			if msg := parsePollErrorMsg(body); msg != "" {
				pc.setReadErr(fmt.Errorf("HTTPS poll rejected (HTTP 403): %s", msg))
			} else {
				pc.setReadErr(errors.New("HTTPS poll blocked by intermediary proxy/WAF (HTTP 403)"))
			}
			return

		case http.StatusNoContent:
			outageStart = time.Time{}
			cutThreshold := time.Duration(curWait)*time.Second - 2*time.Second
			if cutThreshold < 0 {
				cutThreshold = 0
			}
			if curWait > pollClientMinWait && elapsed < cutThreshold {
				cleanEmptyCount = 0
				curWait = max(pollClientMinWait, curWait/2)
			} else {
				cleanEmptyCount++
				if cleanEmptyCount >= 3 && curWait < maxCap {
					curWait = min(maxCap, curWait+5)
					cleanEmptyCount = 0
				}
			}
			continue

		case http.StatusOK:
			frames, parseErr := parsePollBatch(body)
			if parseErr != nil {
				if outageStart.IsZero() {
					outageStart = time.Now()
				}
				if time.Since(outageStart) >= pollClientOutageThreshold {
					pc.setReadErr(fmt.Errorf("HTTPS polling corrupt batch for %v: %w", pollClientOutageThreshold, parseErr))
					pc.cancel()
					return
				}
				cleanEmptyCount = 0
				if curWait > pollClientMinWait {
					curWait = max(pollClientMinWait, curWait/2)
				}
				select {
				case <-time.After(200 * time.Millisecond):
				case <-pc.baseCtx.Done():
					pc.setReadErr(io.EOF)
					return
				}
				continue
			}
			outageStart = time.Time{}
			cleanEmptyCount = 0
			for _, f := range frames {
				if f.seq <= pc.lastRecvSeq {
					continue
				}
				pc.lastRecvSeq = f.seq
				select {
				case pc.msgCh <- pollClientMsg{msgType: f.msgType, data: f.data}:
				case <-pc.baseCtx.Done():
					pc.setReadErr(io.EOF)
					return
				}
			}

		default:
			if resp.StatusCode >= 500 {
				if outageStart.IsZero() {
					outageStart = time.Now()
				}
				if time.Since(outageStart) >= pollClientOutageThreshold {
					pc.setReadErr(fmt.Errorf("HTTPS polling server errors for %v (HTTP %d)", pollClientOutageThreshold, resp.StatusCode))
					pc.cancel()
					return
				}
				cleanEmptyCount = 0
				if curWait > pollClientMinWait {
					curWait = max(pollClientMinWait, curWait/2)
				}
				select {
				case <-time.After(500 * time.Millisecond):
				case <-pc.baseCtx.Done():
					pc.setReadErr(io.EOF)
					return
				}
				continue
			}
			pc.setReadErr(fmt.Errorf("unexpected HTTPS poll status %d", resp.StatusCode))
			return
		}
	}
	pc.setReadErr(io.EOF)
}

type parsedPollFrame struct {
	seq     uint64
	msgType int
	data    []byte
}

func parsePollBatch(body []byte) ([]parsedPollFrame, error) {
	var out []parsedPollFrame
	off := 0
	for off < len(body) {
		if off+13 > len(body) {
			return nil, errors.New("truncated poll record header")
		}
		typeCode := body[off]
		seq := binary.BigEndian.Uint64(body[off+1 : off+9])
		n := binary.BigEndian.Uint32(body[off+9 : off+13])
		off += 13
		if int(n) < 0 || off+int(n) > len(body) {
			return nil, errors.New("truncated poll record payload")
		}
		var mt int
		switch typeCode {
		case pollMsgText:
			mt = websocket.TextMessage
		case pollMsgBinary:
			mt = websocket.BinaryMessage
		default:
			return nil, fmt.Errorf("unknown poll message type %d", typeCode)
		}
		payload := append([]byte(nil), body[off:off+int(n)]...)
		off += int(n)
		out = append(out, parsedPollFrame{
			seq:     seq,
			msgType: mt,
			data:    payload,
		})
	}
	return out, nil
}

func (pc *pollClient) Close() error {
	pc.closeOnce.Do(func() {
		pc.setReadErr(io.EOF)
		pc.cancel()

		if pc.connID != "" && pc.pollToken != "" {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer closeCancel()
			req, err := http.NewRequestWithContext(closeCtx, http.MethodPost, pc.baseURL+"/close", nil)
			if err == nil {
				req.Header.Set("X-RMTE-Poll-Token", pc.pollToken)
				req.Header.Set("Authorization", "Bearer "+pc.pollToken)
				req.Header.Set("X-RMTE-Conn", pc.connID)
				resp, doErr := pc.httpClient.Do(req)
				if doErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
		}
		if pc.transport != nil {
			pc.transport.CloseIdleConnections()
		}
	})
	return nil
}
