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

	pollHostSendBatchMaxFrames     = 64
	pollHostSendBatchMaxBytes      = 256 * 1024
	pollHostClientMaxPendingFrames = 512
	pollHostClientMaxPendingBytes  = 8 * 1024 * 1024
)

var (
	errPollUnsupported       = errors.New("relay does not support HTTPS polling")
	errPollSessionTerminated = errors.New("session terminated by administrator")
)

func resolveBotTransportMode() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("RMTE_TRANSPORT")))
	switch raw {
	case "", pollTransportAuto:
		return pollTransportAuto, nil
	case pollTransportWS:
		return pollTransportWS, nil
	case pollTransportHTTPS:
		return pollTransportHTTPS, nil
	default:
		return "", fmt.Errorf("invalid RMTE_TRANSPORT=%q (use ws, https, auto, or unset for automatic WebSocket + HTTPS polling fallback)", raw)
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
	ctlMu      sync.RWMutex
	ctl        *ctlChannel
	waitMax    int

	baseCtx context.Context
	cancel  context.CancelFunc

	closeOnce sync.Once
	sendMu    sync.Mutex
	nextSeq   uint64

	batchedSend  bool
	jsonOrderMu  sync.Mutex // serializes WriteJSON seal+admission order across capacity waits
	batchMu      sync.Mutex
	batchCond    *sync.Cond
	pending      []pollClientMsg
	pendingBytes int
	sendDone     chan struct{}

	msgCh       chan pollClientMsg
	lastRecvSeq uint64
	pollDone    chan struct{}

	readErrMu sync.Mutex
	readErr   error
}

func (pc *pollClient) ctlChannel() *ctlChannel {
	pc.ctlMu.RLock()
	defer pc.ctlMu.RUnlock()
	return pc.ctl
}

func (pc *pollClient) setCtlChannel(ctl *ctlChannel) {
	pc.ctlMu.Lock()
	pc.ctl = ctl
	pc.ctlMu.Unlock()
}

func (pc *pollClient) abortClient() {
	pc.cancel()
	if pc.batchCond != nil {
		pc.batchMu.Lock()
		pc.batchCond.Broadcast()
		pc.batchMu.Unlock()
	}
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
		ctl.setAEAD(getAESGCM())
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
		pollDone:   make(chan struct{}),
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

func (pc *pollClient) waitBatchSpaceLocked(incomingBytes int) error {
	for pc.baseCtx.Err() == nil && len(pc.pending) > 0 &&
		(len(pc.pending) >= pollHostClientMaxPendingFrames || pc.pendingBytes+incomingBytes > pollHostClientMaxPendingBytes) {
		pc.batchCond.Wait()
	}
	if pc.baseCtx.Err() != nil {
		return websocket.ErrCloseSent
	}
	return nil
}

func (pc *pollClient) enqueueBatchLocked(messageType int, data []byte) error {
	if err := pc.waitBatchSpaceLocked(len(data)); err != nil {
		return err
	}
	cp := append([]byte(nil), data...)
	pc.pending = append(pc.pending, pollClientMsg{msgType: messageType, data: cp})
	pc.pendingBytes += len(cp)
	pc.batchCond.Signal()
	return nil
}

func (pc *pollClient) WriteMessage(messageType int, data []byte) error {
	if pc.batchedSend {
		pc.batchMu.Lock()
		defer pc.batchMu.Unlock()
		return pc.enqueueBatchLocked(messageType, data)
	}
	pc.sendMu.Lock()
	defer pc.sendMu.Unlock()

	if pc.baseCtx.Err() != nil {
		return websocket.ErrCloseSent
	}
	xType := "text"
	if messageType == websocket.BinaryMessage {
		xType = "binary"
	}
	return pc.sendLocked(xType, data, false)
}

func (pc *pollClient) WriteJSON(v interface{}) error {
	if pc.batchedSend {
		// Serialize JSON writers across seal + exact-size backlog admission so
		// neither monotonic ctl sequence order nor pendingBytes budget can break.
		pc.jsonOrderMu.Lock()
		defer pc.jsonOrderMu.Unlock()

		var payload []byte
		var err error
		if ctl := pc.ctlChannel(); ctl != nil {
			payload, err = ctl.seal(v)
			if err != nil || payload == nil {
				return err
			}
		} else {
			payload, err = json.Marshal(v)
			if err != nil {
				return err
			}
		}

		pc.batchMu.Lock()
		defer pc.batchMu.Unlock()
		return pc.enqueueBatchLocked(websocket.TextMessage, payload)
	}
	pc.sendMu.Lock()
	defer pc.sendMu.Unlock()

	if pc.baseCtx.Err() != nil {
		return websocket.ErrCloseSent
	}
	var payload []byte
	var err error
	if ctl := pc.ctlChannel(); ctl != nil {
		payload, err = ctl.seal(v)
		if err != nil || payload == nil {
			return err
		}
	} else {
		payload, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	return pc.sendLocked("text", payload, false)
}

func (pc *pollClient) sendLocked(xType string, payload []byte, isBatch bool) error {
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
		if isBatch {
			req.Header.Set("X-RMTE-Batch", "1")
			req.Header.Set("Content-Type", "application/octet-stream")
		} else {
			req.Header.Set("X-RMTE-Frame-Type", xType)
			req.Header.Set("X-RMTE-Type", xType)
			if xType == "binary" {
				req.Header.Set("Content-Type", "application/octet-stream")
			} else {
				req.Header.Set("Content-Type", "application/json")
			}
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
				var sendErr error
				if msg := parsePollErrorMsg(respBody); msg != "" {
					if (resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusUnauthorized) &&
						strings.Contains(strings.ToLower(msg), "terminated by administrator") {
						sendErr = fmt.Errorf("HTTPS send failed (HTTP %d): %w (%s)", resp.StatusCode, errPollSessionTerminated, msg)
					} else {
						sendErr = fmt.Errorf("HTTPS send failed (HTTP %d): %s", resp.StatusCode, msg)
					}
				} else {
					sendErr = fmt.Errorf("HTTPS send failed with HTTP %d", resp.StatusCode)
				}
				// Publish definitive error before cancelling baseCtx so pollLoop
				// cannot race ahead and record io.EOF first.
				if !isRejectPreAccept || attempt > 0 {
					pc.setReadErr(sendErr)
					pc.abortClient()
				}
				return sendErr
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
	pc.setReadErr(lastErr)
	pc.abortClient()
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
	defer close(pc.pollDone)
	defer close(pc.msgCh)
	defer pc.abortClient()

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
				pc.abortClient()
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

		readCap := max(int64(pollMaxBatchBytes), relayFrameReadLimit()) + 4096
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, readCap+1))
		_ = resp.Body.Close()
		reqCancel()
		elapsed := time.Since(reqStart)
		if readErr == nil && int64(len(body)) > readCap {
			readErr = fmt.Errorf("HTTPS poll response exceeds %d byte safety limit", readCap)
		}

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
				pc.abortClient()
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
				if strings.Contains(strings.ToLower(msg), "terminated by administrator") {
					pc.setReadErr(fmt.Errorf("HTTPS poll closed (%d): %w (%s)", resp.StatusCode, errPollSessionTerminated, msg))
				} else {
					pc.setReadErr(fmt.Errorf("HTTPS poll closed (%d): %s", resp.StatusCode, msg))
				}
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
					pc.abortClient()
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
					pc.abortClient()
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
	return parsePollBatchWithLimit(body, 0)
}

func parsePollBatchWithLimit(body []byte, maxFrames int) ([]parsedPollFrame, error) {
	var out []parsedPollFrame
	off := 0
	for off < len(body) {
		if maxFrames > 0 && len(out) >= maxFrames {
			return nil, fmt.Errorf("batch exceeds maximum %d frames", maxFrames)
		}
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
		pc.abortClient()
		if pc.sendDone != nil {
			<-pc.sendDone
		}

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
	if pc.pollDone != nil {
		<-pc.pollDone
	}
	return nil
}

type hostAuthResp struct {
	Type                string `json:"type"`
	SessionID           string `json:"session_id"`
	Message             string `json:"message"`
	WebPath             string `json:"web_path"`
	WSPath              string `json:"ws_path"`
	NoWeb               bool   `json:"no_web"`
	NoCLI               bool   `json:"no_cli"`
	PreviewEnabled      bool   `json:"preview_enabled"`
	ProxySecret         string `json:"proxy_secret"`
	WSProxyPath         string `json:"ws_proxy_path"`
	ClampedBuffer       int    `json:"clamped_buffer"`
	HostInstanceID      string `json:"host_instance_id"`
	ConnID              string `json:"conn_id"`
	PollToken           string `json:"poll_token"`
	WaitMaxSeconds      int    `json:"wait_max_seconds"`
	MCPPlaintextEnabled bool   `json:"mcp_plaintext_enabled"`
	MCPPlaintextPath    string `json:"mcp_plaintext_path"`
}

func encodePollBatch(frames []pollClientMsg) []byte {
	var buf bytes.Buffer
	var hdr [13]byte
	for _, f := range frames {
		msgCode := pollMsgText
		if f.msgType == websocket.BinaryMessage {
			msgCode = pollMsgBinary
		}
		hdr[0] = msgCode
		// Per-record seq is 0 on client->relay batches; X-RMTE-Seq orders batches.
		binary.BigEndian.PutUint64(hdr[1:9], 0)
		binary.BigEndian.PutUint32(hdr[9:13], uint32(len(f.data)))
		buf.Write(hdr[:])
		buf.Write(f.data)
	}
	return buf.Bytes()
}

func (pc *pollClient) sendLoop() {
	defer close(pc.sendDone)
	for {
		pc.batchMu.Lock()
		for len(pc.pending) == 0 && pc.baseCtx.Err() == nil {
			pc.batchCond.Wait()
		}
		if pc.baseCtx.Err() != nil {
			pc.batchMu.Unlock()
			return
		}
		take := 0
		batchBytes := 0
		for take < len(pc.pending) && take < pollHostSendBatchMaxFrames {
			fLen := len(pc.pending[take].data)
			if take > 0 && batchBytes+fLen > pollHostSendBatchMaxBytes {
				break
			}
			batchBytes += fLen
			take++
		}
		batch := make([]pollClientMsg, take)
		copy(batch, pc.pending[:take])
		if take == len(pc.pending) {
			pc.pending = nil
			pc.pendingBytes = 0
		} else {
			remaining := make([]pollClientMsg, len(pc.pending)-take)
			copy(remaining, pc.pending[take:])
			pc.pending = remaining
			pc.pendingBytes -= batchBytes
		}
		pc.batchCond.Broadcast()
		pc.batchMu.Unlock()

		encoded := encodePollBatch(batch)
		pc.sendMu.Lock()
		err := pc.sendLocked("binary", encoded, true)
		pc.sendMu.Unlock()
		if err != nil {
			pc.setReadErr(err)
			pc.abortClient()
			return
		}
	}
}

func connectHostPollClient(opts HostOptions, sessionID, authToken, hostInstanceID string) (*pollClient, hostAuthResp, error) {
	pollBase, err := derivePollBaseURL(opts.DialURL)
	if err != nil {
		return nil, hostAuthResp{}, err
	}

	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.TLSClientConfig = buildTLSConfig(opts.Insecure)
	httpClient := &http.Client{Transport: transport}

	authPayload := map[string]interface{}{
		"type":             "auth",
		"role":             "host",
		"session_id":       sessionID,
		"auth_token":       authToken,
		"protocol_version": protocolVersion,
		"preview":          false,
		"buffer":           opts.Buffer,
		"host_instance_id": hostInstanceID,
		"transport":        "poll",
	}
	if st := getHostMCPPlaintextState(); opts.MCPHTTPPlaintext && st.Enabled {
		authPayload["mcp_plaintext"] = true
		authPayload["mcp_id"] = st.MCPID
		authPayload["mcp_token_hash"] = st.TokenHash
	}
	authBody, err := json.Marshal(authPayload)
	if err != nil {
		return nil, hostAuthResp{}, err
	}

	authURL := pollBase + "/auth"
	authCtx, authCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer authCancel()

	req, err := http.NewRequestWithContext(authCtx, http.MethodPost, authURL, bytes.NewReader(authBody))
	if err != nil {
		return nil, hostAuthResp{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, err
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, readErr
	}

	var authResp hostAuthResp
	jsonErr := json.Unmarshal(respBody, &authResp)

	if jsonErr == nil && authResp.Type == "error" {
		transport.CloseIdleConnections()
		msg := strings.TrimSpace(authResp.Message)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, hostAuthResp{}, fmt.Errorf("relay rejected host: %s", msg)
	}

	if resp.StatusCode == http.StatusNotFound {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, fmt.Errorf("%w (HTTP 404 from %s)", errPollUnsupported, authURL)
	}
	if resp.StatusCode == http.StatusForbidden {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, fmt.Errorf("HTTPS polling blocked by intermediary proxy/WAF (HTTP 403 from %s)", authURL)
	}
	if resp.StatusCode != http.StatusOK {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, fmt.Errorf("HTTPS polling auth failed with HTTP %d from %s", resp.StatusCode, authURL)
	}
	if jsonErr != nil || authResp.Type != "auth_success" || authResp.ConnID == "" || authResp.PollToken == "" {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, fmt.Errorf("unexpected HTTPS polling auth response from %s", authURL)
	}
	expectedID := normalizeSessionID(sessionID)
	returnedID := normalizeSessionID(authResp.SessionID)
	if returnedID == "" || returnedID != expectedID {
		transport.CloseIdleConnections()
		return nil, hostAuthResp{}, fmt.Errorf("relay returned mismatched session_id (got %q, expected %q)", authResp.SessionID, sessionID)
	}
	authResp.SessionID = expectedID

	waitMax := authResp.WaitMaxSeconds
	if waitMax <= 0 {
		waitMax = pollWaitMaxSeconds
	} else if waitMax > pollWaitMaxSeconds {
		waitMax = pollWaitMaxSeconds
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	pc := &pollClient{
		baseURL:     pollBase,
		httpClient:  httpClient,
		transport:   transport,
		connID:      authResp.ConnID,
		pollToken:   authResp.PollToken,
		waitMax:     waitMax,
		baseCtx:     baseCtx,
		cancel:      cancel,
		batchedSend: true,
		sendDone:    make(chan struct{}),
		msgCh:       make(chan pollClientMsg, 256),
		pollDone:    make(chan struct{}),
	}
	pc.batchCond = sync.NewCond(&pc.batchMu)

	go pc.sendLoop()
	go pc.pollLoop()

	return pc, authResp, nil
}
