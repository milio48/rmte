package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// FileInfoEntry represents a file or directory entry returned by ListFiles.
type FileInfoEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

type pendingTransfer struct {
	readyChan chan struct{}
	doneChan  chan struct{}
	dataChan  chan []byte
	errChan   chan error

	stageMu sync.Mutex
	stage   string
}

func (pt *pendingTransfer) setStage(s string) {
	pt.stageMu.Lock()
	pt.stage = s
	pt.stageMu.Unlock()
}

func (pt *pendingTransfer) getStage() string {
	pt.stageMu.Lock()
	s := pt.stage
	pt.stageMu.Unlock()
	if s == "" {
		return "init"
	}
	return s
}

// BotClient provides a secure, headless viewer client for AI agents (MCP & CLI exec).
type BotClient struct {
	conn       botTransport
	viewerID   string
	sessionID  string
	name       string
	nextXferID atomic.Uint32

	execMu  sync.Mutex // serializes ExecCommand callers
	infoMu  sync.Mutex // serializes GetInfo callers
	dirMu   sync.Mutex // serializes ListFiles callers
	fmMu    sync.Mutex // serializes CreateDir/DeleteFile/RenameFile callers
	resetMu sync.Mutex // serializes ResetAITab callers

	respMu        sync.Mutex // guards pendingExec, pendingExecID, pendingInfo, pendingDir, pendingFM, pendingReset, resyncSubs
	execSeq       atomic.Uint64
	pendingExec   chan map[string]interface{}
	pendingExecID string
	pendingInfo   chan map[string]interface{}
	pendingDir    chan map[string]interface{}
	pendingFM     chan map[string]interface{}
	pendingReset  chan map[string]interface{}
	resyncSeq     uint64
	resyncSubs    map[uint64]chan struct{}

	xferMu      sync.Mutex
	pendingXfer map[uint32]*pendingTransfer

	// Optional timeout overrides (0 uses production defaults)
	opTimeout         time.Duration
	readTimeout       time.Duration
	writeReadyTimeout time.Duration
	writeDoneTimeout  time.Duration

	closed chan struct{}
}

func (b *BotClient) getOpTimeout() time.Duration {
	if b.opTimeout > 0 {
		return b.opTimeout
	}
	return 15 * time.Second
}

func (b *BotClient) getReadTimeout() time.Duration {
	if b.readTimeout > 0 {
		return b.readTimeout
	}
	return 30 * time.Second
}

func (b *BotClient) getWriteReadyTimeout() time.Duration {
	if b.writeReadyTimeout > 0 {
		return b.writeReadyTimeout
	}
	return 15 * time.Second
}

func (b *BotClient) getWriteDoneTimeout() time.Duration {
	if b.writeDoneTimeout > 0 {
		return b.writeDoneTimeout
	}
	return 30 * time.Second
}

func (b *BotClient) subscribeResync() (uint64, chan struct{}) {
	ch := make(chan struct{}, 2)
	b.respMu.Lock()
	b.resyncSeq++
	id := b.resyncSeq
	if b.resyncSubs == nil {
		b.resyncSubs = make(map[uint64]chan struct{})
	}
	b.resyncSubs[id] = ch
	b.respMu.Unlock()
	return id, ch
}

func (b *BotClient) unsubscribeResync(id uint64) {
	b.respMu.Lock()
	delete(b.resyncSubs, id)
	b.respMu.Unlock()
}

func (b *BotClient) notifyResync() {
	b.respMu.Lock()
	for _, ch := range b.resyncSubs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	b.respMu.Unlock()
}

func newBotClient(serverURL, sessionID, password, name string, insecure bool) (*BotClient, error) {
	transportMode, err := resolveBotTransportMode()
	if err != nil {
		return nil, err
	}
	return newBotClientWithTransport(serverURL, sessionID, password, name, transportMode, insecure)
}

func newBotClientWithTransport(serverURL, sessionID, password, name, transportMode string, insecure bool) (*BotClient, error) {
	if insecure {
		setupTLSConfig(true)
	}

	viewerID := generateViewerID()
	if name == "" {
		name = "rmte-bot"
	}

	bot := &BotClient{
		viewerID:    viewerID,
		sessionID:   sessionID,
		name:        name,
		pendingXfer: make(map[uint32]*pendingTransfer),
		resyncSubs:  make(map[uint64]chan struct{}),
		closed:      make(chan struct{}),
	}

	ctl := newCtlChannel(nil, sessionID, false)
	ctl.onResync = bot.notifyResync

	var conn botTransport
	switch transportMode {
	case "", pollTransportAuto:
		wsConn, wsErr := dialAndAuthViewerWithTimeout(serverURL, sessionID, password, viewerID, name, ctl, 5*time.Second)
		if wsErr == nil {
			conn = wsConn
			break
		}
		if !errors.Is(wsErr, errWSHandshake) {
			return nil, fmt.Errorf("relay auth failed: %w", wsErr)
		}
		pollConn, pollErr := connectPollClient(serverURL, sessionID, password, viewerID, name, ctl, insecure)
		if pollErr == nil {
			fmt.Fprintln(os.Stderr, "[RMTE] WebSocket handshake failed; using HTTPS polling fallback")
			conn = pollConn
			break
		}
		if errors.Is(pollErr, errPollUnsupported) {
			return nil, fmt.Errorf("WebSocket handshake failed (%v) and relay does not support HTTPS polling (%v)", wsErr, pollErr)
		}
		return nil, fmt.Errorf("WebSocket handshake failed (%v); HTTPS polling fallback failed: %w", wsErr, pollErr)

	case pollTransportWS:
		wsConn, wsErr := dialAndAuthViewer(serverURL, sessionID, password, viewerID, name, ctl)
		if wsErr != nil {
			return nil, fmt.Errorf("relay auth failed: %w", wsErr)
		}
		conn = wsConn

	case pollTransportHTTPS:
		pollConn, pollErr := connectPollClient(serverURL, sessionID, password, viewerID, name, ctl, insecure)
		if pollErr != nil {
			return nil, fmt.Errorf("relay HTTPS poll failed: %w", pollErr)
		}
		conn = pollConn

	default:
		return nil, fmt.Errorf("invalid transport mode %q (use ws, https, or auto)", transportMode)
	}
	bot.conn = conn

	// Announce bot presence immediately (so host marks bot and updates presence)
	_ = bot.conn.WriteJSON(map[string]interface{}{
		"type":        "control",
		"action":      "unfocus",
		"viewer_id":   viewerID,
		"viewer_name": name,
		"is_bot":      true,
	})

	go bot.readLoop()

	return bot, nil
}

func (b *BotClient) readLoop() {
	defer close(b.closed)
	for {
		mt, data, err := b.conn.ReadMessage()
		if err != nil {
			b.broadcastError(err)
			return
		}

		if mt == websocket.BinaryMessage {
			if len(data) > 0 && data[0] == dataChannelTabID {
				transferID, plaintext, err := decryptDataChannel(dirToViewer, data)
				if err == nil {
					b.xferMu.Lock()
					pt := b.pendingXfer[transferID]
					b.xferMu.Unlock()
					if pt != nil && pt.dataChan != nil {
						pt.setStage("binary_payload_received")
						select {
						case pt.dataChan <- plaintext:
						default:
						}
					}
				}
			}
			continue
		}

		if mt == websocket.TextMessage {
			msg, ok := clientAcceptControl(b.conn, data)
			if !ok {
				continue
			}

			action, _ := msg["action"].(string)
			switch action {
			case "ai_exec_result":
				respReqID, _ := msg["request_id"].(string)
				b.respMu.Lock()
				ch := b.pendingExec
				wantID := b.pendingExecID
				b.respMu.Unlock()
				if ch != nil && (wantID == "" || respReqID == "" || respReqID == wantID) {
					select {
					case ch <- msg:
					default:
					}
				}

			case "ai_get_info_result":
				b.respMu.Lock()
				ch := b.pendingInfo
				b.respMu.Unlock()
				if ch != nil {
					select {
					case ch <- msg:
					default:
					}
				}

			case "ready_for_data":
				tid := ctrlTransferID(msg)
				b.xferMu.Lock()
				pt := b.pendingXfer[tid]
				b.xferMu.Unlock()
				if pt != nil && pt.readyChan != nil {
					pt.setStage("ready_for_data_received")
					select {
					case pt.readyChan <- struct{}{}:
					default:
					}
				}

			case "file_saved":
				tid := ctrlTransferID(msg)
				b.xferMu.Lock()
				pt := b.pendingXfer[tid]
				b.xferMu.Unlock()
				if pt != nil && pt.doneChan != nil {
					pt.setStage("file_saved_received")
					select {
					case pt.doneChan <- struct{}{}:
					default:
					}
				}

			case "read_file_start":
				tid := ctrlTransferID(msg)
				b.xferMu.Lock()
				pt := b.pendingXfer[tid]
				b.xferMu.Unlock()
				if pt != nil {
					pt.setStage("read_file_start_received")
				}

			case "dir_data":
				b.respMu.Lock()
				ch := b.pendingDir
				b.respMu.Unlock()
				if ch != nil {
					select {
					case ch <- msg:
					default:
					}
				}

			case "dir_created", "file_deleted", "file_renamed":
				b.respMu.Lock()
				ch := b.pendingFM
				b.respMu.Unlock()
				if ch != nil {
					select {
					case ch <- msg:
					default:
					}
				}

			case "ai_exec_reset_result":
				b.respMu.Lock()
				ch := b.pendingReset
				b.respMu.Unlock()
				if ch != nil {
					select {
					case ch <- msg:
					default:
					}
				}

			case "fm_error":
				errMsg, _ := msg["message"].(string)
				if errMsg == "" {
					errMsg = "file operation error"
				}
				tid := ctrlTransferID(msg)
				if tid > 0 {
					b.xferMu.Lock()
					pt := b.pendingXfer[tid]
					b.xferMu.Unlock()
					if pt != nil && pt.errChan != nil {
						select {
						case pt.errChan <- fmt.Errorf("%s [transfer_id=%d, stage=%s]", errMsg, tid, pt.getStage()):
						default:
						}
					}
					continue
				}
				// Also notify pending directory listing or file-manager op if active
				b.respMu.Lock()
				chDir := b.pendingDir
				chFM := b.pendingFM
				b.respMu.Unlock()
				if chDir != nil {
					select {
					case chDir <- msg:
					default:
					}
				}
				if chFM != nil {
					select {
					case chFM <- msg:
					default:
					}
				}
			}
		}
	}
}

func (b *BotClient) broadcastError(err error) {
	b.respMu.Lock()
	pExec := b.pendingExec
	pInfo := b.pendingInfo
	pDir := b.pendingDir
	pFM := b.pendingFM
	pReset := b.pendingReset
	b.respMu.Unlock()

	if pExec != nil {
		select {
		case pExec <- map[string]interface{}{"error": err.Error(), "exit_code": float64(1)}:
		default:
		}
	}

	if pInfo != nil {
		select {
		case pInfo <- map[string]interface{}{"error": err.Error()}:
		default:
		}
	}

	if pDir != nil {
		select {
		case pDir <- map[string]interface{}{"action": "fm_error", "message": err.Error()}:
		default:
		}
	}

	if pFM != nil {
		select {
		case pFM <- map[string]interface{}{"action": "fm_error", "message": err.Error()}:
		default:
		}
	}

	if pReset != nil {
		select {
		case pReset <- map[string]interface{}{"error": err.Error()}:
		default:
		}
	}

	b.xferMu.Lock()
	for _, pt := range b.pendingXfer {
		if pt.errChan != nil {
			select {
			case pt.errChan <- err:
			default:
			}
		}
	}
	b.xferMu.Unlock()
}

// ExecCommand executes a command on the remote host tab.
func (b *BotClient) ExecCommand(command string, timeoutSec int, background bool, tabName string) (string, int, error) {
	return b.ExecCommandInTab(command, timeoutSec, background, tabName, "")
}

// ExecCommandInTab executes a command on the remote host tab with an optional tab mode ("new" for an isolated ephemeral tab).
func (b *BotClient) ExecCommandInTab(command string, timeoutSec int, background bool, tabName string, tabMode string) (string, int, error) {
	return b.ExecCommandWithArgs(command, nil, timeoutSec, background, tabName, tabMode)
}

// ExecCommandWithArgs executes a command on the remote host tab, optionally sending argv tokens for multi-arg commands.
func (b *BotClient) ExecCommandWithArgs(command string, args []string, timeoutSec int, background bool, tabName string, tabMode string) (string, int, error) {
	b.execMu.Lock()
	defer b.execMu.Unlock()

	ch := make(chan map[string]interface{}, 1)
	reqID := fmt.Sprintf("exec-%d", b.execSeq.Add(1))
	b.respMu.Lock()
	b.pendingExec = ch
	b.pendingExecID = reqID
	b.respMu.Unlock()

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.respMu.Lock()
		b.pendingExec = nil
		b.pendingExecID = ""
		b.respMu.Unlock()
	}()

	msg := map[string]interface{}{
		"type":            "control",
		"action":          "ai_exec",
		"request_id":      reqID,
		"command":         command,
		"background":      background,
		"timeout_seconds": timeoutSec,
	}
	if len(args) > 1 {
		msg["args"] = args
	}
	if tabName != "" {
		msg["tab_name"] = tabName
	}
	if tabMode != "" {
		msg["tab"] = tabMode
	}

	if err := b.conn.WriteJSON(msg); err != nil {
		return "", 1, fmt.Errorf("failed to send ai_exec: %w", err)
	}

	waitDuration := time.Duration(timeoutSec+15) * time.Second
	timer := time.NewTimer(waitDuration)
	defer timer.Stop()

	for {
		select {
		case res := <-ch:
			exitCode := 0
			if ec, ok := res["exit_code"].(float64); ok {
				exitCode = int(ec)
			}
			stdout, _ := res["stdout"].(string)
			errMsg, _ := res["error"].(string)
			if errMsg != "" && exitCode == 0 {
				exitCode = 1
			}
			if errMsg != "" && stdout == "" {
				return "", exitCode, fmt.Errorf("%s", errMsg)
			}
			if errMsg != "" {
				return fmt.Sprintf("%s\nError: %s", stdout, errMsg), exitCode, nil
			}
			return stdout, exitCode, nil

		case <-resyncCh:
			// Do not blindly resend ai_exec: a resync can also fire for a
			// different message while this command already ran on the
			// previous host, and resending would execute it twice. Surface
			// the ambiguity; the caller decides whether to retry.
			return "", 1, fmt.Errorf("connection resynced during ai_exec; command outcome unknown (it may or may not have run)")

		case <-timer.C:
			return "", 124, fmt.Errorf("ai_exec timed out waiting for host response after %v", waitDuration)
		case <-b.closed:
			return "", 1, fmt.Errorf("connection closed while waiting for ai_exec response")
		}
	}
}

// GetInfo retrieves system and runtime information from the host.
func (b *BotClient) GetInfo() (map[string]interface{}, error) {
	b.infoMu.Lock()
	defer b.infoMu.Unlock()

	ch := make(chan map[string]interface{}, 1)
	b.respMu.Lock()
	b.pendingInfo = ch
	b.respMu.Unlock()

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.respMu.Lock()
		b.pendingInfo = nil
		b.respMu.Unlock()
	}()

	reqMsg := map[string]interface{}{
		"type":   "control",
		"action": "ai_get_info",
	}
	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return nil, fmt.Errorf("failed to send ai_get_info: %w", err)
	}

	timer := time.NewTimer(b.getOpTimeout())
	defer timer.Stop()

	resyncRetries := 0
	for {
		select {
		case res := <-ch:
			if errMsg, _ := res["error"].(string); errMsg != "" {
				return nil, fmt.Errorf("%s", errMsg)
			}
			info, _ := res["info"].(map[string]interface{})
			if info == nil {
				info = res
			}
			return info, nil
		case <-resyncCh:
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					return nil, fmt.Errorf("failed to resend ai_get_info after resync: %w", err)
				}
			}
		case <-timer.C:
			return nil, fmt.Errorf("ai_get_info timed out")
		case <-b.closed:
			return nil, fmt.Errorf("connection closed")
		}
	}
}

func (b *BotClient) allocateTransfer(pt *pendingTransfer) uint32 {
	b.xferMu.Lock()
	defer b.xferMu.Unlock()
	for {
		var buf [4]byte
		var tid uint32
		if _, err := rand.Read(buf[:]); err == nil {
			tid = binary.BigEndian.Uint32(buf[:])
		}
		if tid == 0 {
			tid = b.nextXferID.Add(1)
		}
		if tid == 0 {
			continue
		}
		if _, exists := b.pendingXfer[tid]; !exists {
			b.pendingXfer[tid] = pt
			return tid
		}
	}
}

// ReadFile fetches file contents from the remote host.
func (b *BotClient) ReadFile(remotePath string) ([]byte, error) {
	pt := &pendingTransfer{
		dataChan: make(chan []byte, 1),
		errChan:  make(chan error, 1),
	}
	transferID := b.allocateTransfer(pt)

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.xferMu.Lock()
		delete(b.pendingXfer, transferID)
		b.xferMu.Unlock()
	}()

	reqMsg := map[string]interface{}{
		"type":        "control",
		"action":      "req_read_file",
		"path":        remotePath,
		"transfer_id": transferID,
	}
	pt.setStage("req_read_file_sending")
	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return nil, fmt.Errorf("failed to send req_read_file [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
	}
	pt.setStage("req_read_file_sent")

	timer := time.NewTimer(b.getReadTimeout())
	defer timer.Stop()

	resyncRetries := 0
	for {
		select {
		case data := <-pt.dataChan:
			return data, nil
		case err := <-pt.errChan:
			return nil, err
		case <-resyncCh:
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					return nil, fmt.Errorf("failed to resend req_read_file after resync [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
				}
			}
		case <-timer.C:
			return nil, fmt.Errorf("req_read_file timed out waiting for data [transfer_id=%d, stage=%s]", transferID, pt.getStage())
		case <-b.closed:
			return nil, fmt.Errorf("connection closed [transfer_id=%d, stage=%s]", transferID, pt.getStage())
		}
	}
}

// WriteFile writes content to a file on the remote host.
func (b *BotClient) WriteFile(remotePath string, data []byte) error {
	pt := &pendingTransfer{
		readyChan: make(chan struct{}, 1),
		doneChan:  make(chan struct{}, 1),
		errChan:   make(chan error, 1),
	}
	transferID := b.allocateTransfer(pt)

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.xferMu.Lock()
		delete(b.pendingXfer, transferID)
		b.xferMu.Unlock()
	}()

	reqMsg := map[string]interface{}{
		"type":        "control",
		"action":      "prepare_save",
		"path":        remotePath,
		"transfer_id": transferID,
	}
	pt.setStage("prepare_save_sending")
	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return fmt.Errorf("failed to send prepare_save [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
	}
	pt.setStage("prepare_save_sent")

	readyTimer := time.NewTimer(b.getWriteReadyTimeout())
	resyncRetries := 0
readyWait:
	for {
		select {
		case <-pt.readyChan:
			break readyWait
		case err := <-pt.errChan:
			readyTimer.Stop()
			return err
		case <-resyncCh:
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					readyTimer.Stop()
					return fmt.Errorf("failed to resend prepare_save after resync [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
				}
			}
		case <-readyTimer.C:
			readyTimer.Stop()
			return fmt.Errorf("prepare_save timed out waiting for host ready signal [transfer_id=%d, stage=%s]", transferID, pt.getStage())
		case <-b.closed:
			readyTimer.Stop()
			return fmt.Errorf("connection closed [transfer_id=%d, stage=%s]", transferID, pt.getStage())
		}
	}
	readyTimer.Stop()

	payload, err := encryptDataChannel(dirToHost, transferID, data)
	if err != nil {
		return fmt.Errorf("failed to encrypt file payload [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
	}

	pt.setStage("binary_payload_sending")
	if err := b.conn.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		return fmt.Errorf("failed to write data channel payload [transfer_id=%d, stage=%s]: %w", transferID, pt.getStage(), err)
	}
	pt.setStage("binary_payload_sent")

	doneTimer := time.NewTimer(b.getWriteDoneTimeout())
	defer doneTimer.Stop()

	select {
	case <-pt.doneChan:
		return nil
	case err := <-pt.errChan:
		return err
	case <-doneTimer.C:
		return fmt.Errorf("write timed out waiting for file_saved confirmation [transfer_id=%d, stage=%s]", transferID, pt.getStage())
	case <-b.closed:
		return fmt.Errorf("connection closed [transfer_id=%d, stage=%s]", transferID, pt.getStage())
	}
}

// ListFiles lists directory contents on the remote host.
func (b *BotClient) ListFiles(remotePath string) ([]FileInfoEntry, error) {
	b.dirMu.Lock()
	defer b.dirMu.Unlock()

	ch := make(chan map[string]interface{}, 1)
	b.respMu.Lock()
	b.pendingDir = ch
	b.respMu.Unlock()

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.respMu.Lock()
		b.pendingDir = nil
		b.respMu.Unlock()
	}()

	reqMsg := map[string]interface{}{
		"type":   "control",
		"action": "req_dir",
		"path":   remotePath,
	}
	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return nil, fmt.Errorf("failed to send req_dir: %w", err)
	}

	timer := time.NewTimer(b.getOpTimeout())
	defer timer.Stop()

	resyncRetries := 0
	for {
		select {
		case res := <-ch:
			action, _ := res["action"].(string)
			if action == "fm_error" {
				errMsg, _ := res["message"].(string)
				return nil, fmt.Errorf("%s", errMsg)
			}
			rawFiles, _ := res["files"].([]interface{})
			var entries []FileInfoEntry
			for _, rf := range rawFiles {
				if fm, ok := rf.(map[string]interface{}); ok {
					name, _ := fm["name"].(string)
					isDir, _ := fm["is_dir"].(bool)
					sizeVal, _ := fm["size"].(float64)
					entries = append(entries, FileInfoEntry{
						Name:  name,
						IsDir: isDir,
						Size:  int64(sizeVal),
					})
				}
			}
			return entries, nil
		case <-resyncCh:
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					return nil, fmt.Errorf("failed to resend req_dir after resync: %w", err)
				}
			}
		case <-timer.C:
			return nil, fmt.Errorf("req_dir timed out (path=%s)", remotePath)
		case <-b.closed:
			return nil, fmt.Errorf("connection closed")
		}
	}
}

// doFMControlOp runs a file-manager control operation. Only idempotent
// operations (mkdir) are resent after a ctl resync; delete/rename report
// an unknown outcome instead, because the first attempt may have applied.
func (b *BotClient) doFMControlOp(action string, idempotent bool, reqMsg map[string]interface{}) error {
	b.fmMu.Lock()
	defer b.fmMu.Unlock()

	ch := make(chan map[string]interface{}, 1)
	b.respMu.Lock()
	b.pendingFM = ch
	b.respMu.Unlock()

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.respMu.Lock()
		b.pendingFM = nil
		b.respMu.Unlock()
	}()

	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return fmt.Errorf("failed to send %s: %w", action, err)
	}

	timer := time.NewTimer(b.getOpTimeout())
	defer timer.Stop()

	resyncRetries := 0
	for {
		select {
		case res := <-ch:
			if act, _ := res["action"].(string); act == "fm_error" {
				errMsg, _ := res["message"].(string)
				if errMsg == "" {
					errMsg = action + " failed"
				}
				return fmt.Errorf("%s", errMsg)
			}
			return nil
		case <-resyncCh:
			if !idempotent {
				return fmt.Errorf("connection resynced during %s; outcome unknown (it may or may not have applied)", action)
			}
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					return fmt.Errorf("failed to resend %s after resync: %w", action, err)
				}
			}
		case <-timer.C:
			return fmt.Errorf("%s timed out", action)
		case <-b.closed:
			return fmt.Errorf("connection closed")
		}
	}
}

// CreateDir creates a directory (including parent directories) on the remote host.
func (b *BotClient) CreateDir(remotePath string) error {
	return b.doFMControlOp("create_dir", true, map[string]interface{}{
		"type":   "control",
		"action": "create_dir",
		"path":   remotePath,
	})
}

// DeleteFile deletes a file or directory on the remote host.
func (b *BotClient) DeleteFile(remotePath string) error {
	return b.doFMControlOp("delete_file", false, map[string]interface{}{
		"type":   "control",
		"action": "delete_file",
		"path":   remotePath,
	})
}

// RenameFile renames or moves a file or directory on the remote host.
func (b *BotClient) RenameFile(oldPath, newPath string) error {
	return b.doFMControlOp("rename_file", false, map[string]interface{}{
		"type":     "control",
		"action":   "rename_file",
		"old_path": oldPath,
		"new_path": newPath,
	})
}

// ResetAITab resets the remote host's persistent [AI] tab, terminating any hung command.
func (b *BotClient) ResetAITab() error {
	b.resetMu.Lock()
	defer b.resetMu.Unlock()

	ch := make(chan map[string]interface{}, 1)
	b.respMu.Lock()
	b.pendingReset = ch
	b.respMu.Unlock()

	resyncID, resyncCh := b.subscribeResync()
	defer func() {
		b.unsubscribeResync(resyncID)
		b.respMu.Lock()
		b.pendingReset = nil
		b.respMu.Unlock()
	}()

	reqMsg := map[string]interface{}{
		"type":   "control",
		"action": "ai_exec_reset",
	}
	if err := b.conn.WriteJSON(reqMsg); err != nil {
		return fmt.Errorf("failed to send ai_exec_reset: %w", err)
	}

	timer := time.NewTimer(b.getOpTimeout())
	defer timer.Stop()

	resyncRetries := 0
	for {
		select {
		case res := <-ch:
			if errMsg, _ := res["error"].(string); errMsg != "" {
				return fmt.Errorf("%s", errMsg)
			}
			return nil
		case <-resyncCh:
			if resyncRetries < 1 {
				resyncRetries++
				if err := b.conn.WriteJSON(reqMsg); err != nil {
					return fmt.Errorf("failed to resend ai_exec_reset after resync: %w", err)
				}
			}
		case <-timer.C:
			return fmt.Errorf("ai_exec_reset timed out")
		case <-b.closed:
			return fmt.Errorf("connection closed")
		}
	}
}

// UploadFile uploads a file from the local machine to the remote host.
func (b *BotClient) UploadFile(localPath, remotePath string) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return fmt.Errorf("cannot read local file %s: %w", localPath, err)
	}
	return b.WriteFile(remotePath, data)
}

// DownloadFile downloads a file from the remote host to the local machine.
func (b *BotClient) DownloadFile(remotePath, localPath string) error {
	data, err := b.ReadFile(remotePath)
	if err != nil {
		return fmt.Errorf("cannot read remote file %s: %w", remotePath, err)
	}
	dir := filepath.Dir(localPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("cannot create local directory %s: %w", dir, err)
	}
	if err := os.WriteFile(localPath, data, 0644); err != nil {
		return fmt.Errorf("cannot write local file %s: %w", localPath, err)
	}
	return nil
}

// Close closes the underlying connection and waits for readLoop to exit.
func (b *BotClient) Close() error {
	var err error
	if b.conn != nil {
		err = b.conn.Close()
	}
	if b.closed != nil {
		<-b.closed
	}
	return err
}
