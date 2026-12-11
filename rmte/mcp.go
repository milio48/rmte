package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var mcpIDRegex = regexp.MustCompile(`"id"\s*:\s*([0-9]+|"[^"]*")`)

// MCP JSON-RPC 2.0 structures
type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result,omitempty"`
	Error   *mcpError   `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint"`
	DestructiveHint *bool  `json:"destructiveHint"`
	OpenWorldHint   *bool  `json:"openWorldHint"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
}

type mcpTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema interface{}         `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

var stdoutMu sync.Mutex

func sendMCPResponse(resp mcpResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[MCP] Failed to marshal response: %v\n", err)
		return
	}
	stdoutMu.Lock()
	defer stdoutMu.Unlock()
	os.Stdout.Write(data)
	os.Stdout.Write([]byte("\n"))
}

func mcpToolText(text string, isError bool) mcpToolResult {
	return mcpToolResult{
		Content: []mcpContent{
			{
				Type: "text",
				Text: text,
			},
		},
		IsError: isError,
	}
}

func getMCPToolsList() []mcpTool {
	return []mcpTool{
		{
			Name:        "rmte_exec",
			Description: "Execute a shell command inside the remote host session ([AI] persistent tab, an isolated one-shot 'new' tab, or a dedicated background tab). When background is true, it starts the command and returns immediately with no way to fetch output later. Returns stdout, stderr, and remote exit code.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"command": map[string]interface{}{
						"type":        "string",
						"description": "Shell command to run on the remote host (e.g. 'git status', 'npm test')",
					},
					"timeout_seconds": map[string]interface{}{
						"type":        "integer",
						"description": "Command execution timeout in seconds (default: 60)",
					},
					"background": map[string]interface{}{
						"type":        "boolean",
						"description": "If true, runs command in a dedicated background tab (e.g. for long-running servers) and returns immediately with no output capture",
					},
					"tab": map[string]interface{}{
						"type":        "string",
						"description": "Execution tab target: omit or 'ai' for the persistent [AI] tab, or 'new' to run in an isolated one-shot tab that closes after completion",
					},
					"tab_name": map[string]interface{}{
						"type":        "string",
						"description": "Custom tab title when running in background or 'new' tab (e.g. 'DevServer')",
					},
				},
				"required": []string{"command"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Execute Shell Command",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(true),
				IdempotentHint:  boolPtr(false),
			},
		},
		{
			Name:        "rmte_read_file",
			Description: "Read file contents as UTF-8 text from the remote host workspace.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"path": map[string]interface{}{
						"type":        "string",
						"description": "Path to file on the remote host",
					},
				},
				"required": []string{"path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Read File Content",
				ReadOnlyHint:    boolPtr(true),
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
		{
			Name:        "rmte_write_file",
			Description: "Write or overwrite text content to a file on the remote host.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"path": map[string]interface{}{
						"type":        "string",
						"description": "Path to file on the remote host",
					},
					"content": map[string]interface{}{
						"type":        "string",
						"description": "Text content to write into the file",
					},
				},
				"required": []string{"path", "content"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Write Remote File",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
		{
			Name:        "rmte_upload_file",
			Description: "Upload a local file from the AI runner machine to the remote host.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"local_path": map[string]interface{}{
						"type":        "string",
						"description": "Path to local file on AI runner machine",
					},
					"remote_path": map[string]interface{}{
						"type":        "string",
						"description": "Destination path on the remote host",
					},
				},
				"required": []string{"local_path", "remote_path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Upload Local File",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
		{
			Name:        "rmte_download_file",
			Description: "Download a file from the remote host to the AI runner local machine.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"remote_path": map[string]interface{}{
						"type":        "string",
						"description": "Path to file on remote host",
					},
					"local_path": map[string]interface{}{
						"type":        "string",
						"description": "Destination path on local AI runner machine",
					},
				},
				"required": []string{"remote_path", "local_path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Download Remote File",
				ReadOnlyHint:    boolPtr(true),
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(true),
				IdempotentHint:  boolPtr(false),
			},
		},
		{
			Name:        "rmte_list_files",
			Description: "List files and directories in a remote workspace folder.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"path": map[string]interface{}{
						"type":        "string",
						"description": "Directory path on remote host (default: current workspace root)",
					},
				},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "List Directory Files",
				ReadOnlyHint:    boolPtr(true),
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(false),
			},
		},
		{
			Name:        "rmte_get_info",
			Description: "Get metadata about the remote host environment (OS, architecture, hostname, working directory, PID, host_instance_id, active tabs, permissions).",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Remote System Info",
				ReadOnlyHint:    boolPtr(true),
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
		{
			Name:        "rmte_mkdir",
			Description: "Create a directory (including missing parent directories) on the remote host.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"path": map[string]interface{}{
						"type":        "string",
						"description": "Directory path to create on the remote host",
					},
				},
				"required": []string{"path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Create Remote Directory",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(false),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
		{
			Name:        "rmte_delete_file",
			Description: "Delete a file or directory (recursively) on the remote host.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"path": map[string]interface{}{
						"type":        "string",
						"description": "File or directory path to delete on the remote host",
					},
				},
				"required": []string{"path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Delete Remote File",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(false),
			},
		},
		{
			Name:        "rmte_rename_file",
			Description: "Rename or move a file or directory on the remote host.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"old_path": map[string]interface{}{
						"type":        "string",
						"description": "Existing file or directory path on the remote host",
					},
					"new_path": map[string]interface{}{
						"type":        "string",
						"description": "Destination file or directory path on the remote host",
					},
				},
				"required": []string{"old_path", "new_path"},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Rename Remote File",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(false),
			},
		},
		{
			Name:        "rmte_reset_ai_tab",
			Description: "Forcefully reset the remote host's persistent [AI] execution tab, terminating any hung command or poisoned shell state.",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
			Annotations: &mcpToolAnnotations{
				Title:           "Reset Remote AI Tab",
				ReadOnlyHint:    boolPtr(false),
				DestructiveHint: boolPtr(true),
				OpenWorldHint:   boolPtr(false),
				IdempotentHint:  boolPtr(true),
			},
		},
	}
}

func mcpRequireStringArg(args map[string]interface{}, key string, reqID interface{}) (string, *mcpResponse) {
	val, _ := args[key].(string)
	if strings.TrimSpace(val) == "" {
		return "", &mcpResponse{
			JSONRPC: "2.0",
			ID:      reqID,
			Result:  mcpToolText(fmt.Sprintf("Error: %s parameter is required", key), true),
		}
	}
	return val, nil
}

func mcpRequirePresentStringArg(args map[string]interface{}, key string, reqID interface{}) (string, *mcpResponse) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", &mcpResponse{
			JSONRPC: "2.0",
			ID:      reqID,
			Result:  mcpToolText(fmt.Sprintf("Error: %s parameter is required", key), true),
		}
	}
	val, ok := raw.(string)
	if !ok {
		return "", &mcpResponse{
			JSONRPC: "2.0",
			ID:      reqID,
			Result:  mcpToolText(fmt.Sprintf("Error: %s parameter must be a string", key), true),
		}
	}
	return val, nil
}

func mcpToolErr(reqID interface{}, msg string) *mcpResponse {
	return &mcpResponse{
		JSONRPC: "2.0",
		ID:      reqID,
		Result:  mcpToolText("Error: "+msg, true),
	}
}

func handleMCPRequest(req mcpRequest, bot *BotClient, tools []mcpTool) *mcpResponse {
	switch req.Method {
	case "initialize":
		return &mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"protocolVersion": "2025-03-26",
				"capabilities": map[string]interface{}{
					"tools": map[string]interface{}{},
				},
				"serverInfo": map[string]interface{}{
					"name":    "rmte-mcp",
					"version": appVersion,
				},
				"instructions": "RMTE AI Gateway: Zero-inbound E2EE remote terminal and workspace tools. Use rmte_exec for terminal commands, rmte_read_file / rmte_write_file for files, and rmte_list_files for discovery.",
			},
		}

	case "notifications/initialized":
		return nil

	case "ping":
		if req.ID != nil {
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  map[string]interface{}{},
			}
		}
		return nil

	case "tools/list":
		return &mcpResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"tools": tools,
			},
		}

	case "tools/call":
		var callParams struct {
			Name      string                 `json:"name"`
			Arguments map[string]interface{} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &callParams); err != nil {
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &mcpError{
					Code:    -32602,
					Message: fmt.Sprintf("Invalid params: %v", err),
				},
			}
		}

		switch callParams.Name {
		case "rmte_exec":
			command, errResp := mcpRequireStringArg(callParams.Arguments, "command", req.ID)
			if errResp != nil {
				return errResp
			}
			timeoutSec := 60
			if rawTO, exists := callParams.Arguments["timeout_seconds"]; exists && rawTO != nil {
				to, ok := rawTO.(float64)
				if !ok || to <= 0 || to != float64(int(to)) {
					return mcpToolErr(req.ID, "timeout_seconds must be a positive integer")
				}
				timeoutSec = int(to)
			}
			var background bool
			if rawBg, exists := callParams.Arguments["background"]; exists && rawBg != nil {
				bg, ok := rawBg.(bool)
				if !ok {
					return mcpToolErr(req.ID, "background must be a boolean")
				}
				background = bg
			}
			var tabName string
			if rawTN, exists := callParams.Arguments["tab_name"]; exists && rawTN != nil {
				tn, ok := rawTN.(string)
				if !ok {
					return mcpToolErr(req.ID, "tab_name must be a string")
				}
				tabName = tn
			}
			var tabMode string
			if rawTM, exists := callParams.Arguments["tab"]; exists && rawTM != nil {
				tm, ok := rawTM.(string)
				if !ok {
					return mcpToolErr(req.ID, "tab must be a string")
				}
				if tm != "" && !strings.EqualFold(strings.TrimSpace(tm), "new") {
					return mcpToolErr(req.ID, "tab must be 'new' when specified")
				}
				tabMode = strings.TrimSpace(tm)
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock exec result for test", false),
				}
			}

			stdout, exitCode, err := bot.ExecCommandInTab(command, timeoutSec, background, tabName, tabMode)
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("%s\nError: %v (Exit code: %d)", stdout, err, exitCode), true),
				}
			} else if exitCode != 0 {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("%s\n(Command exited with status %d)", stdout, exitCode), true),
				}
			} else {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(stdout, false),
				}
			}

		case "rmte_read_file":
			path, errResp := mcpRequireStringArg(callParams.Arguments, "path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock read result for test", false),
				}
			}
			data, err := bot.ReadFile(path)
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to read %s: %v", path, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(string(data), false),
			}

		case "rmte_write_file":
			path, errResp := mcpRequireStringArg(callParams.Arguments, "path", req.ID)
			if errResp != nil {
				return errResp
			}
			content, errResp := mcpRequirePresentStringArg(callParams.Arguments, "content", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock write result for test", false),
				}
			}
			err := bot.WriteFile(path, []byte(content))
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to write %s: %v", path, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully saved %d bytes to %s", len(content), path), false),
			}

		case "rmte_upload_file":
			localPath, errResp := mcpRequireStringArg(callParams.Arguments, "local_path", req.ID)
			if errResp != nil {
				return errResp
			}
			remotePath, errResp := mcpRequireStringArg(callParams.Arguments, "remote_path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock upload result for test", false),
				}
			}
			err := bot.UploadFile(localPath, remotePath)
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to upload %s to %s: %v", localPath, remotePath, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully uploaded %s to %s", localPath, remotePath), false),
			}

		case "rmte_download_file":
			remotePath, errResp := mcpRequireStringArg(callParams.Arguments, "remote_path", req.ID)
			if errResp != nil {
				return errResp
			}
			localPath, errResp := mcpRequireStringArg(callParams.Arguments, "local_path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock download result for test", false),
				}
			}
			err := bot.DownloadFile(remotePath, localPath)
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to download %s to %s: %v", remotePath, localPath, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully downloaded %s to %s", remotePath, localPath), false),
			}

		case "rmte_list_files":
			path := "."
			if rawPath, exists := callParams.Arguments["path"]; exists && rawPath != nil {
				p, ok := rawPath.(string)
				if !ok {
					return mcpToolErr(req.ID, "path must be a string")
				}
				if p != "" {
					path = p
				}
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock list result for test", false),
				}
			}
			entries, err := bot.ListFiles(path)
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to list %s: %v", path, err), true),
				}
			}
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("Directory listing for '%s' (%d items):\n", path, len(entries)))
			sb.WriteString(fmt.Sprintf("%-6s  %-10s  %s\n", "TYPE", "SIZE", "NAME"))
			sb.WriteString(strings.Repeat("-", 40) + "\n")
			for _, e := range entries {
				entryType := "FILE"
				if e.IsDir {
					entryType = "DIR"
				}
				sb.WriteString(fmt.Sprintf("%-6s  %-10d  %s\n", entryType, e.Size, e.Name))
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(sb.String(), false),
			}

		case "rmte_get_info":
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("{}", false),
				}
			}
			info, err := bot.GetInfo()
			if err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to get info: %v", err), true),
				}
			}
			raw, _ := json.MarshalIndent(info, "", "  ")
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(string(raw), false),
			}

		case "rmte_mkdir":
			path, errResp := mcpRequireStringArg(callParams.Arguments, "path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock mkdir result for test", false),
				}
			}
			if err := bot.CreateDir(path); err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to create directory %s: %v", path, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully created directory %s", path), false),
			}

		case "rmte_delete_file":
			path, errResp := mcpRequireStringArg(callParams.Arguments, "path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock delete result for test", false),
				}
			}
			if err := bot.DeleteFile(path); err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to delete %s: %v", path, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully deleted %s", path), false),
			}

		case "rmte_rename_file":
			oldPath, errResp := mcpRequireStringArg(callParams.Arguments, "old_path", req.ID)
			if errResp != nil {
				return errResp
			}
			newPath, errResp := mcpRequireStringArg(callParams.Arguments, "new_path", req.ID)
			if errResp != nil {
				return errResp
			}
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock rename result for test", false),
				}
			}
			if err := bot.RenameFile(oldPath, newPath); err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to rename %s to %s: %v", oldPath, newPath, err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText(fmt.Sprintf("Successfully renamed %s to %s", oldPath, newPath), false),
			}

		case "rmte_reset_ai_tab":
			if bot == nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText("Mock reset AI tab result for test", false),
				}
			}
			if err := bot.ResetAITab(); err != nil {
				return &mcpResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result:  mcpToolText(fmt.Sprintf("Failed to reset AI tab: %v", err), true),
				}
			}
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcpToolText("Successfully reset [AI] tab", false),
			}

		default:
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &mcpError{
					Code:    -32601,
					Message: fmt.Sprintf("Tool not found: %s", callParams.Name),
				},
			}
		}

	default:
		if req.ID != nil {
			return &mcpResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &mcpError{
					Code:    -32601,
					Message: fmt.Sprintf("Method not found: %s", req.Method),
				},
			}
		}
		return nil
	}
}

// readMCPLine reads a single line (JSON-RPC message) from reader up to maxLimit bytes.
// If a message exceeds maxLimit, it drains the oversized line and returns tooLarge = true,
// attempting to extract the client's request ID so error responses match the client's promise.
func readMCPLine(r *bufio.Reader, maxLimit int64) (line []byte, tooLarge bool, reqID interface{}, err error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			if err == io.EOF && buf.Len() > 0 {
				return buf.Bytes(), false, nil, nil
			}
			return nil, false, nil, err
		}
		if int64(buf.Len()+len(chunk)) > maxLimit {
			tooLarge = true
			buf.Write(chunk)
			if m := mcpIDRegex.FindSubmatch(buf.Bytes()); len(m) > 1 {
				rawID := string(m[1])
				if strings.HasPrefix(rawID, "\"") && strings.HasSuffix(rawID, "\"") {
					reqID = strings.Trim(rawID, "\"")
				} else if num, err := strconv.ParseInt(rawID, 10, 64); err == nil {
					reqID = num
				}
			}
			for isPrefix {
				_, isPrefix, err = r.ReadLine()
				if err != nil {
					break
				}
			}
			return nil, true, reqID, nil
		}
		buf.Write(chunk)
		if !isPrefix {
			break
		}
	}
	return buf.Bytes(), false, nil, nil
}

// runMCP initiates the Model Context Protocol stdio server connected to the remote session.
func runMCP(serverURL, sessionID, password, name string, insecure bool) {
	fmt.Fprintf(os.Stderr, "[RMTE MCP] Connecting to session %s at %s...\n", sessionID, serverURL)

	bot, err := newBotClient(serverURL, sessionID, password, name, insecure)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[RMTE MCP] Connection failed: %v\n", err)
		os.Exit(1)
	}
	defer bot.Close()

	fmt.Fprintf(os.Stderr, "[RMTE MCP] Connected to session %s as %s. Serving MCP JSON-RPC on stdio.\n", sessionID, name)

	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	tools := getMCPToolsList()
	const maxMessageBytes = 25 * 1024 * 1024 // 25 MB per-message limit

	for {
		line, tooLarge, reqID, err := readMCPLine(reader, maxMessageBytes)
		if err != nil {
			if err == io.EOF {
				fmt.Fprintln(os.Stderr, "[RMTE MCP] Stdin closed, shutting down.")
				return
			}
			fmt.Fprintf(os.Stderr, "[RMTE MCP] Stdin read error: %v\n", err)
			return
		}

		if tooLarge {
			sendMCPResponse(mcpResponse{
				JSONRPC: "2.0",
				ID:      reqID,
				Error: &mcpError{
					Code:    -32600,
					Message: "Request entity too large (exceeds 25MB limit)",
				},
			})
			continue
		}

		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		var req mcpRequest
		if err := json.Unmarshal(line, &req); err != nil {
			sendMCPResponse(mcpResponse{
				JSONRPC: "2.0",
				ID:      nil,
				Error: &mcpError{
					Code:    -32700,
					Message: fmt.Sprintf("Parse error: %v", err),
				},
			})
			continue
		}

		resp := handleMCPRequest(req, bot, tools)
		if resp != nil {
			sendMCPResponse(*resp)
		}
	}
}
