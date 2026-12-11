// Package mcp implements the built-in delegation MCP endpoint served at
// POST /mcp. It speaks the stateless subset of Streamable HTTP JSON-RPC 2.0
// that ACP agents use: initialize, notifications/initialized, ping, tools/list,
// and tools/call.
package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// Protocol constants advertised to MCP clients.
const (
	ProtocolVersion = "2025-03-26"
	ServerName      = "acp-connector"
	ServerVersion   = "0.1.0"
)

// JSON-RPC 2.0 error codes.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
)

const maxRequestBody = 1 << 20 // 1 MiB

// DelegateRequest asks a Delegator to run a child task.
type DelegateRequest struct {
	ParentThreadID string
	Title          string
	Task           string
	Model          string
	CWD            string
	Wait           bool
}

// DelegateStatus is the state of a delegated child task.
type DelegateStatus struct {
	TaskID        string `json:"taskId"`
	ChildThreadID string `json:"childThreadId"`
	Status        string `json:"status"` // running | done | error | cancelled
	Summary       string `json:"summary,omitempty"`
	Error         string `json:"error,omitempty"`
}

// Delegator runs delegated child tasks. The HTTP API layer implements it.
type Delegator interface {
	DelegateTask(ctx context.Context, req DelegateRequest) (DelegateStatus, error)
	CancelTask(ctx context.Context, taskID string) error
	TaskResult(ctx context.Context, taskID string) (DelegateStatus, error)
}

// Server is an http.Handler serving the delegation MCP endpoint.
type Server struct {
	delegator Delegator
}

// NewServer returns a handler backed by delegator.
func NewServer(delegator Delegator) *Server {
	return &Server{delegator: delegator}
}

// --- JSON-RPC wire types ------------------------------------------------

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// --- handler ------------------------------------------------------------

// ServeHTTP handles one JSON-RPC message. Requests get a JSON response;
// notifications get 202 with an empty body.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body := http.MaxBytesReader(w, r.Body, maxRequestBody)
	defer body.Close()

	var req rpcRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeError(w, nil, codeParseError, "parse error: "+err.Error())
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeError(w, req.ID, codeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	if isNotification(req.ID) {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rpcErr := s.handle(r.Context(), req, parentThreadID(r))
	if rpcErr != nil {
		writeError(w, req.ID, rpcErr.Code, rpcErr.Message)
		return
	}
	writeResult(w, req.ID, result)
}

func (s *Server) handle(ctx context.Context, req rpcRequest, parentThreadID string) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": toolDefinitions()}, nil
	case "tools/call":
		return s.handleToolCall(ctx, req.Params, parentThreadID)
	default:
		return nil, &rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method}
	}
}

func (s *Server) handleToolCall(ctx context.Context, raw json.RawMessage, parentThreadID string) (any, *rpcError) {
	if len(raw) == 0 {
		return nil, invalidParams("missing tool call params")
	}
	var params toolCallParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, invalidParams("invalid tool call params: " + err.Error())
	}
	if strings.TrimSpace(params.Name) == "" {
		return nil, invalidParams("tool name is required")
	}

	switch params.Name {
	case "delegate_task":
		return s.callDelegateTask(ctx, params.Arguments, parentThreadID)
	case "cancel_task":
		return s.callCancelTask(ctx, params.Arguments)
	case "task_result":
		return s.callTaskResult(ctx, params.Arguments)
	default:
		return nil, invalidParams("unknown tool: " + params.Name)
	}
}

func (s *Server) callDelegateTask(ctx context.Context, raw json.RawMessage, parentThreadID string) (any, *rpcError) {
	var args struct {
		Title string `json:"title"`
		Task  string `json:"task"`
		Model string `json:"model"`
		CWD   string `json:"cwd"`
		Wait  bool   `json:"wait"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, invalidParams("invalid delegate_task arguments: " + err.Error())
	}
	if strings.TrimSpace(args.Task) == "" {
		return nil, invalidParams("task is required")
	}
	if s.delegator == nil {
		return nil, &rpcError{Code: codeInternalError, Message: "delegation is not configured"}
	}

	status, err := s.delegator.DelegateTask(ctx, DelegateRequest{
		ParentThreadID: parentThreadID,
		Title:          args.Title,
		Task:           args.Task,
		Model:          args.Model,
		CWD:            args.CWD,
		Wait:           args.Wait,
	})
	if err != nil {
		return errorToolResult(err), nil
	}
	return statusToolResult(status)
}

func (s *Server) callCancelTask(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	taskID, rpcErr := taskIDArgument(raw, "cancel_task")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if s.delegator == nil {
		return nil, &rpcError{Code: codeInternalError, Message: "delegation is not configured"}
	}

	if err := s.delegator.CancelTask(ctx, taskID); err != nil {
		return errorToolResult(err), nil
	}
	return statusToolResult(DelegateStatus{TaskID: taskID, Status: "cancelled"})
}

func (s *Server) callTaskResult(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	taskID, rpcErr := taskIDArgument(raw, "task_result")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if s.delegator == nil {
		return nil, &rpcError{Code: codeInternalError, Message: "delegation is not configured"}
	}

	status, err := s.delegator.TaskResult(ctx, taskID)
	if err != nil {
		return errorToolResult(err), nil
	}
	return statusToolResult(status)
}

func taskIDArgument(raw json.RawMessage, tool string) (string, *rpcError) {
	var args struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", invalidParams("invalid " + tool + " arguments: " + err.Error())
	}
	taskID := strings.TrimSpace(args.TaskID)
	if taskID == "" {
		return "", invalidParams("taskId is required")
	}
	return taskID, nil
}

func statusToolResult(status DelegateStatus) (any, *rpcError) {
	data, err := json.Marshal(status)
	if err != nil {
		return nil, &rpcError{Code: codeInternalError, Message: "encode task status: " + err.Error()}
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: string(data)}}}, nil
}

func errorToolResult(err error) any {
	return toolResult{
		Content: []toolContent{{Type: "text", Text: err.Error()}},
		IsError: true,
	}
}

// --- tools --------------------------------------------------------------

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "delegate_task",
			"description": "Create a child thread and run a task on another model. Returns immediately unless wait is true.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{
						"type":        "string",
						"description": "Short human-readable title for the delegated task.",
					},
					"task": map[string]any{
						"type":        "string",
						"description": "Full instruction for the child agent.",
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model id, for example opencode-go/deepseek-v4.1-flash.",
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional absolute working directory; defaults to the parent thread cwd.",
					},
					"wait": map[string]any{
						"type":        "boolean",
						"description": "Block until the child turn finishes and return its summary.",
					},
				},
				"required":             []string{"task"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "cancel_task",
			"description": "Cancel a running delegated task by task id.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId": map[string]any{
						"type":        "string",
						"description": "Task id returned by delegate_task.",
					},
				},
				"required":             []string{"taskId"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "task_result",
			"description": "Return the current status and summary of a delegated task.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId": map[string]any{
						"type":        "string",
						"description": "Task id returned by delegate_task.",
					},
				},
				"required":             []string{"taskId"},
				"additionalProperties": false,
			},
		},
	}
}

// --- helpers ------------------------------------------------------------

func parentThreadID(r *http.Request) string {
	if id := strings.TrimSpace(r.URL.Query().Get("thread_id")); id != "" {
		return id
	}
	return strings.TrimSpace(r.Header.Get("X-Thread-ID"))
}

func isNotification(id json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(id))
	return trimmed == "" || trimmed == "null"
}

func invalidParams(message string) *rpcError {
	return &rpcError{Code: codeInvalidParams, Message: message}
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func writeError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	if isNotification(id) {
		id = json.RawMessage(`null`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}
