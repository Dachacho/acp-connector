// Package mcp implements the built-in delegation MCP endpoint served at
// POST /mcp. It speaks the stateless subset of Streamable HTTP JSON-RPC 2.0
// that ACP agents use: initialize, notifications/initialized, ping, tools/list,
// and tools/call.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Protocol constants advertised to MCP clients.
const (
	protocolVersion = "2025-03-26"
	serverName      = "acp-connector"
	serverVersion   = "0.1.0"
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

// Bounds for ask_question input, mirroring the published tool schema.
const (
	maxQuestions          = 8
	maxOptionsPerQuestion = 12
	maxQuestionBytes      = 2000
	maxOptionBytes        = 500
	maxWaitTasks          = 16
)

// DelegateRequest asks a Delegator to run a child task.
type DelegateRequest struct {
	ParentThreadID string
	Title          string
	Task           string
	Provider       string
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
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	// WaitTimedOut is set only on a bounded wait that returned while the task
	// was still running. The task keeps running.
	WaitTimedOut bool `json:"waitTimedOut,omitempty"`
	// Next tells the agent what to do with a still-running task.
	Next string `json:"next,omitempty"`
}

// QuestionItem is one multiple-choice question presented to the user.
type QuestionItem struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	IsMultiSelect bool     `json:"is_multi_select,omitempty"`
}

// AskQuestionRequest asks the UI to collect answers from the user.
type AskQuestionRequest struct {
	ParentThreadID string
	Questions      []QuestionItem
}

// QuestionAnswer is the user's selection for one question.
type QuestionAnswer struct {
	Question string   `json:"question"`
	Selected []string `json:"selected,omitempty"`
	Other    string   `json:"other,omitempty"`
}

// AskQuestionResult is the outcome of an interactive question round.
type AskQuestionResult struct {
	Answers   []QuestionAnswer `json:"answers,omitempty"`
	Cancelled bool             `json:"cancelled,omitempty"`
}

// Delegator runs delegated child tasks. The HTTP API layer implements it.
type Delegator interface {
	DelegateTask(ctx context.Context, req DelegateRequest) (DelegateStatus, error)
	CancelTask(ctx context.Context, taskID string) (DelegateStatus, error)
	TaskResult(ctx context.Context, taskID string) (DelegateStatus, error)
}

// QuestionAsker is an optional capability of a Delegator: it presents
// interactive multiple-choice questions in the UI and blocks for an answer.
// Delegators that do not implement it keep compiling unchanged; callers
// degrade by returning a tool error.
type QuestionAsker interface {
	AskQuestion(ctx context.Context, req AskQuestionRequest) (AskQuestionResult, error)
}

// TaskWaiter is an optional capability of a Delegator: it blocks until the
// listed delegated tasks finish or the wait context is cancelled. Delegators
// that do not implement it keep compiling unchanged; callers degrade by
// returning a tool error (or falling back to TaskResult for task_result wait).
type TaskWaiter interface {
	WaitTask(ctx context.Context, taskID string) (DelegateStatus, error)
	WaitTasks(ctx context.Context, taskIDs []string) ([]DelegateStatus, error)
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

	dec := json.NewDecoder(body)
	var req rpcRequest
	if err := dec.Decode(&req); err != nil {
		writeError(w, nil, codeParseError, "parse error: "+err.Error())
		return
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, nil, codeParseError, "parse error: unexpected data after request")
		return
	}

	notification, validID := classifyID(req.ID)
	if !validID {
		writeError(w, nil, codeInvalidRequest, "invalid JSON-RPC id: must be a string, number, or null")
		return
	}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeError(w, req.ID, codeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	if notification {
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
			"protocolVersion": protocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    serverName,
				"version": serverVersion,
			},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		defs := toolDefs
		if catalog, ok := s.delegator.(ModelCatalog); ok {
			defs = buildToolDefinitions(catalog.ModelSummary(ctx))
			defs = append(defs, map[string]any{
				"name":        "list_models",
				"description": "List live provider / model IDs for delegate_task. Optionally filter by provider and query.",
				"inputSchema": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"provider": map[string]string{"type": "string"},
						"query":    map[string]string{"type": "string"},
					},
				},
			})
		}
		return map[string]any{"tools": defs}, nil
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

	ctx = withCallerThread(ctx, parentThreadID)
	switch params.Name {
	case "list_models":
		catalog, ok := s.delegator.(ModelCatalog)
		if !ok {
			return nil, invalidParams("model catalog unavailable")
		}
		var args struct {
			Provider string `json:"provider"`
			Query    string `json:"query"`
		}
		if len(params.Arguments) > 0 {
			if err := decodeArguments(params.Arguments, &args); err != nil {
				return nil, invalidParams(err.Error())
			}
		}
		result, err := catalog.ListModels(ctx, args.Provider, args.Query)
		if err != nil {
			return errorToolResult(err), nil
		}
		return toolResult{Content: []toolContent{{Type: "text", Text: result}}}, nil
	case "delegate_task":
		return s.callDelegateTask(ctx, params.Arguments, parentThreadID)
	case "cancel_task":
		return s.callCancelTask(ctx, params.Arguments)
	case "task_result":
		return s.callTaskResult(ctx, params.Arguments)
	case "wait_tasks":
		return s.callWaitTasks(ctx, params.Arguments)
	case "ask_question":
		return s.callAskQuestion(ctx, params.Arguments, parentThreadID)
	default:
		return nil, invalidParams("unknown tool: " + params.Name)
	}
}

func (s *Server) callDelegateTask(ctx context.Context, raw json.RawMessage, parentThreadID string) (any, *rpcError) {
	var args struct {
		Title    string `json:"title"`
		Task     string `json:"task"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
		CWD      string `json:"cwd"`
		Wait     bool   `json:"wait"`
	}
	if err := decodeArguments(raw, &args); err != nil {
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
		Provider:       args.Provider,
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

	status, err := s.delegator.CancelTask(ctx, taskID)
	if err != nil {
		return errorToolResult(err), nil
	}
	return statusToolResult(status)
}

func (s *Server) callTaskResult(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var args struct {
		TaskID string `json:"taskId"`
		Wait   bool   `json:"wait"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, invalidParams("invalid task_result arguments: " + err.Error())
	}
	taskID := strings.TrimSpace(args.TaskID)
	if taskID == "" {
		return nil, invalidParams("taskId is required")
	}
	if s.delegator == nil {
		return nil, &rpcError{Code: codeInternalError, Message: "delegation is not configured"}
	}

	var status DelegateStatus
	var err error
	if args.Wait {
		if waiter, ok := s.delegator.(TaskWaiter); ok {
			status, err = waiter.WaitTask(ctx, taskID)
		} else {
			status, err = s.delegator.TaskResult(ctx, taskID)
		}
	} else {
		status, err = s.delegator.TaskResult(ctx, taskID)
	}
	if err != nil {
		return errorToolResult(err), nil
	}
	return statusToolResult(status)
}

func (s *Server) callWaitTasks(ctx context.Context, raw json.RawMessage) (any, *rpcError) {
	var args struct {
		TaskIDs []string `json:"taskIds"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, invalidParams("invalid wait_tasks arguments: " + err.Error())
	}
	taskIDs, err := validateTaskIDs(args.TaskIDs)
	if err != nil {
		return nil, invalidParams(err.Error())
	}

	waiter, ok := s.delegator.(TaskWaiter)
	if !ok {
		return errorToolResult(errors.New("wait_tasks is not supported by this delegator")), nil
	}

	results, err := waiter.WaitTasks(ctx, taskIDs)
	if err != nil {
		return errorToolResult(err), nil
	}
	if results == nil {
		results = []DelegateStatus{}
	}
	data, err := json.Marshal(struct {
		Results []DelegateStatus `json:"results"`
	}{Results: results})
	if err != nil {
		return nil, &rpcError{Code: codeInternalError, Message: "encode task results: " + err.Error()}
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: string(data)}}}, nil
}

func validateTaskIDs(taskIDs []string) ([]string, error) {
	if len(taskIDs) == 0 {
		return nil, errors.New("taskIds is required")
	}
	if len(taskIDs) > maxWaitTasks {
		return nil, fmt.Errorf("taskIds must contain at most %d items", maxWaitTasks)
	}
	cleaned := make([]string, len(taskIDs))
	for i, id := range taskIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return nil, fmt.Errorf("taskIds[%d] must not be empty", i)
		}
		cleaned[i] = trimmed
	}
	return cleaned, nil
}

func (s *Server) callAskQuestion(ctx context.Context, raw json.RawMessage, parentThreadID string) (any, *rpcError) {
	var args struct {
		Questions []QuestionItem `json:"questions"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return nil, invalidParams("invalid ask_question arguments: " + err.Error())
	}
	if err := validateQuestions(args.Questions); err != nil {
		return nil, invalidParams(err.Error())
	}

	asker, ok := s.delegator.(QuestionAsker)
	if !ok {
		return errorToolResult(errors.New("ask_question is not supported by this delegator")), nil
	}

	result, err := asker.AskQuestion(ctx, AskQuestionRequest{
		ParentThreadID: parentThreadID,
		Questions:      args.Questions,
	})
	if err != nil {
		return errorToolResult(err), nil
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, &rpcError{Code: codeInternalError, Message: "encode question result: " + err.Error()}
	}
	return toolResult{Content: []toolContent{{Type: "text", Text: string(data)}}}, nil
}

func validateQuestions(questions []QuestionItem) error {
	if len(questions) == 0 {
		return errors.New("questions is required")
	}
	if len(questions) > maxQuestions {
		return fmt.Errorf("questions must contain at most %d items", maxQuestions)
	}
	for i, q := range questions {
		if strings.TrimSpace(q.Question) == "" {
			return fmt.Errorf("questions[%d].question is required", i)
		}
		if len(q.Question) > maxQuestionBytes {
			return fmt.Errorf("questions[%d].question must be at most %d bytes", i, maxQuestionBytes)
		}
		if len(q.Options) == 0 {
			return fmt.Errorf("questions[%d].options must contain at least 1 item", i)
		}
		if len(q.Options) > maxOptionsPerQuestion {
			return fmt.Errorf("questions[%d].options must contain at most %d items", i, maxOptionsPerQuestion)
		}
		for j, opt := range q.Options {
			if strings.TrimSpace(opt) == "" {
				return fmt.Errorf("questions[%d].options[%d] must not be empty", i, j)
			}
			if len(opt) > maxOptionBytes {
				return fmt.Errorf("questions[%d].options[%d] must be at most %d bytes", i, j, maxOptionBytes)
			}
		}
	}
	return nil
}

func taskIDArgument(raw json.RawMessage, tool string) (string, *rpcError) {
	var args struct {
		TaskID string `json:"taskId"`
	}
	if err := decodeArguments(raw, &args); err != nil {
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

// ModelCatalog is optional so delegators without model discovery still work.
type ModelCatalog interface {
	ModelSummary(context.Context) string
	ListModels(context.Context, string, string) (string, error)
}

var toolDefs = buildToolDefinitions("")

func buildToolDefinitions(summary string) []map[string]any {
	return []map[string]any{
		{
			"name":        "delegate_task",
			"description": "Create a child thread and run a task on another model. Returns immediately. Do not wait on or poll running tasks: when a task finishes, its result is sent to this thread as a new message, so dispatch everything you need, continue other work, and end your turn when none is left.",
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
					"provider": map[string]any{
						"type":        "string",
						"description": "Optional target provider name (for example opencode, acp, claude, or codex). Inferred from model when omitted." + summary,
					},
					"model": map[string]any{
						"type":        "string",
						"description": "Optional model id, for example opencode-go/deepseek-v4.1-flash." + summary,
					},
					"cwd": map[string]any{
						"type":        "string",
						"description": "Optional absolute working directory; defaults to the parent thread cwd.",
					},
					"wait": map[string]any{
						"type":        "boolean",
						"description": "Only if this turn cannot continue without the result: block up to 45 s for it. A timeout returns waitTimedOut and does not cancel the child; its result still arrives as a new message.",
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
			"description": "Return the current status and summary of a delegated task. Set wait to true to block up to 45 s for it to finish.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId": map[string]any{
						"type":        "string",
						"description": "Task id returned by delegate_task.",
					},
					"wait": map[string]any{
						"type":        "boolean",
						"description": "Block up to 45 s for the task to finish before returning its status and summary.",
					},
				},
				"required":             []string{"taskId"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "wait_tasks",
			"description": "Wait up to 45 s for the listed delegated tasks and return their statuses and summaries in order. Usually unnecessary: finished results arrive as a new message on their own. Still-running tasks come back with waitTimedOut and keep running.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskIds": map[string]any{
						"type":        "array",
						"minItems":    1,
						"maxItems":    maxWaitTasks,
						"description": "Task ids returned by delegate_task.",
						"items": map[string]any{
							"type": "string",
						},
					},
				},
				"required":             []string{"taskIds"},
				"additionalProperties": false,
			},
		},
		{
			"name":        "ask_question",
			"description": "Ask the user one or more multiple-choice questions via an interactive popup in the UI and wait for their selection. Always include a recommended option first when applicable.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"questions": map[string]any{
						"type":        "array",
						"minItems":    1,
						"maxItems":    maxQuestions,
						"description": "One or more questions to present to the user.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"question": map[string]any{
									"type":        "string",
									"maxLength":   maxQuestionBytes,
									"description": "The question text shown to the user.",
								},
								"options": map[string]any{
									"type":        "array",
									"minItems":    1,
									"maxItems":    maxOptionsPerQuestion,
									"description": "Selectable options; put the recommended option first.",
									"items": map[string]any{
										"type":      "string",
										"maxLength": maxOptionBytes,
									},
								},
								"is_multi_select": map[string]any{
									"type":        "boolean",
									"description": "Allow selecting more than one option.",
								},
							},
							"required":             []string{"question", "options"},
							"additionalProperties": false,
						},
					},
				},
				"required":             []string{"questions"},
				"additionalProperties": false,
			},
		},
	}
}

// --- helpers ------------------------------------------------------------

type callerThreadKey struct{}

func withCallerThread(ctx context.Context, threadID string) context.Context {
	if threadID == "" {
		return ctx
	}
	return context.WithValue(ctx, callerThreadKey{}, threadID)
}

// CallerThread returns the thread whose agent made the current tool call, or
// "" outside an MCP request. Delegators use it to scope task ids to their
// owner.
func CallerThread(ctx context.Context) string {
	id, _ := ctx.Value(callerThreadKey{}).(string)
	return id
}

// RequestThreadID is the calling thread named by an MCP HTTP request, the
// same value the tool handlers see.
func RequestThreadID(r *http.Request) string {
	return parentThreadID(r)
}

func parentThreadID(r *http.Request) string {
	if id := strings.TrimSpace(r.URL.Query().Get("thread_id")); id != "" {
		return id
	}
	return strings.TrimSpace(r.Header.Get("X-Thread-ID"))
}

// classifyID inspects a request id before dispatch. Missing ids mark a
// notification; strings, numbers, and explicit null are valid request ids.
func classifyID(raw json.RawMessage) (notification, valid bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true, true
	}
	if string(trimmed) == "null" {
		return false, true
	}
	switch trimmed[0] {
	case '"', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return false, true
	default:
		return false, false
	}
}

// decodeArguments strictly decodes a tool's JSON arguments object. Unknown
// fields are rejected per the published additionalProperties:false schemas,
// and trailing data after the object is an error.
func decodeArguments(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("missing arguments object")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after arguments")
	}
	return nil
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
	if len(bytes.TrimSpace(id)) == 0 {
		// Notifications carry no id; a response to one uses null.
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
