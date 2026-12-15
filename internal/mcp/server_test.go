package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeDelegator struct {
	mu               sync.Mutex
	delegateRequests []DelegateRequest
	delegateStatus   DelegateStatus
	delegateErr      error
	cancelErr        error
	cancelled        []string
	resultStatus     DelegateStatus
	resultErr        error
	results          []string
}

func (f *fakeDelegator) DelegateTask(_ context.Context, req DelegateRequest) (DelegateStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delegateRequests = append(f.delegateRequests, req)
	return f.delegateStatus, f.delegateErr
}

func (f *fakeDelegator) CancelTask(_ context.Context, taskID string) (DelegateStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled = append(f.cancelled, taskID)
	return DelegateStatus{TaskID: taskID, Status: "cancelled"}, f.cancelErr
}

func (f *fakeDelegator) TaskResult(_ context.Context, taskID string) (DelegateStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, taskID)
	return f.resultStatus, f.resultErr
}

func (f *fakeDelegator) requests() []DelegateRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]DelegateRequest(nil), f.delegateRequests...)
}

func (f *fakeDelegator) cancelledIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancelled...)
}

func (f *fakeDelegator) resultIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.results...)
}

// fakeAsker is a Delegator that also implements QuestionAsker.
type fakeAsker struct {
	fakeDelegator
	mu          sync.Mutex
	askRequests []AskQuestionRequest
	askResult   AskQuestionResult
	askErr      error
}

func (f *fakeAsker) AskQuestion(_ context.Context, req AskQuestionRequest) (AskQuestionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.askRequests = append(f.askRequests, req)
	return f.askResult, f.askErr
}

func (f *fakeAsker) asks() []AskQuestionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AskQuestionRequest(nil), f.askRequests...)
}

// fakeWaiter is a Delegator that also implements TaskWaiter.
type fakeWaiter struct {
	fakeDelegator
	mu                sync.Mutex
	waitTaskIDs       []string
	waitTaskStatus    DelegateStatus
	waitTaskErr       error
	waitTasksCalls    [][]string
	waitTasksStatuses []DelegateStatus
	waitTasksErr      error
}

func (f *fakeWaiter) WaitTask(_ context.Context, taskID string) (DelegateStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitTaskIDs = append(f.waitTaskIDs, taskID)
	return f.waitTaskStatus, f.waitTaskErr
}

func (f *fakeWaiter) WaitTasks(_ context.Context, taskIDs []string) ([]DelegateStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitTasksCalls = append(f.waitTasksCalls, append([]string(nil), taskIDs...))
	return append([]DelegateStatus(nil), f.waitTasksStatuses...), f.waitTasksErr
}

func (f *fakeWaiter) waitedTaskIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.waitTaskIDs...)
}

func (f *fakeWaiter) waitedTaskLists() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := make([][]string, len(f.waitTasksCalls))
	for i, ids := range f.waitTasksCalls {
		calls[i] = append([]string(nil), ids...)
	}
	return calls
}

// blockingWaiter blocks both waits until the request context is cancelled.
type blockingWaiter struct {
	fakeDelegator
	started chan struct{}
}

func (b *blockingWaiter) WaitTask(ctx context.Context, _ string) (DelegateStatus, error) {
	b.started <- struct{}{}
	<-ctx.Done()
	return DelegateStatus{}, ctx.Err()
}

func (b *blockingWaiter) WaitTasks(ctx context.Context, _ []string) ([]DelegateStatus, error) {
	b.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func postRPC(t *testing.T, h http.Handler, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return body
}

func errorCode(t *testing.T, body map[string]any) int {
	t.Helper()
	rpcErr, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("response error = %v, want object", body["error"])
	}
	code, ok := rpcErr["code"].(float64)
	if !ok {
		t.Fatalf("error code = %v, want number", rpcErr["code"])
	}
	return int(code)
}

func toolResultOf(t *testing.T, body map[string]any) (string, bool) {
	t.Helper()
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("response result = %v, want object", body["result"])
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("tool content = %v, want non-empty array", result["content"])
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("tool content[0] = %v, want object", content[0])
	}
	if kind, _ := first["type"].(string); kind != "text" {
		t.Errorf("tool content type = %q, want text", kind)
	}
	text, ok := first["text"].(string)
	if !ok {
		t.Fatalf("tool content text = %v, want string", first["text"])
	}
	isError, _ := result["isError"].(bool)
	return text, isError
}

func decodeStatus(t *testing.T, text string) DelegateStatus {
	t.Helper()
	var status DelegateStatus
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		t.Fatalf("decode status %q: %v", text, err)
	}
	return status
}

func TestHandshake(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantEmpty  bool
		check      func(t *testing.T, body map[string]any)
	}{
		{
			name:       "initialize",
			body:       `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body map[string]any) {
				t.Helper()
				if got, _ := body["jsonrpc"].(string); got != "2.0" {
					t.Errorf("jsonrpc = %q, want 2.0", got)
				}
				if got, _ := body["id"].(float64); got != 1 {
					t.Errorf("id = %v, want 1", body["id"])
				}
				result, ok := body["result"].(map[string]any)
				if !ok {
					t.Fatalf("result = %v, want object", body["result"])
				}
				if got, _ := result["protocolVersion"].(string); got != "2025-03-26" {
					t.Errorf("protocolVersion = %q, want %q", got, "2025-03-26")
				}
				serverInfo, ok := result["serverInfo"].(map[string]any)
				if !ok {
					t.Fatalf("serverInfo = %v, want object", result["serverInfo"])
				}
				if got, _ := serverInfo["name"].(string); got != "acp-connector" {
					t.Errorf("serverInfo.name = %q, want %q", got, "acp-connector")
				}
				if got, _ := serverInfo["version"].(string); got != "0.1.0" {
					t.Errorf("serverInfo.version = %q, want %q", got, "0.1.0")
				}
				capabilities, ok := result["capabilities"].(map[string]any)
				if !ok {
					t.Fatalf("capabilities = %v, want object", result["capabilities"])
				}
				if _, ok := capabilities["tools"].(map[string]any); !ok {
					t.Errorf("capabilities.tools = %v, want object", capabilities["tools"])
				}
			},
		},
		{
			name:       "ping",
			body:       `{"jsonrpc":"2.0","id":"abc","method":"ping"}`,
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body map[string]any) {
				t.Helper()
				if got, _ := body["id"].(string); got != "abc" {
					t.Errorf("id = %v, want abc", body["id"])
				}
				if _, ok := body["result"].(map[string]any); !ok {
					t.Errorf("result = %v, want empty object", body["result"])
				}
			},
		},
		{
			name:       "initialized notification",
			body:       `{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			wantStatus: http.StatusAccepted,
			wantEmpty:  true,
		},
		{
			name:       "unknown notification",
			body:       `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
			wantStatus: http.StatusAccepted,
			wantEmpty:  true,
		},
		{
			name:       "unknown method",
			body:       `{"jsonrpc":"2.0","id":2,"method":"resources/list"}`,
			wantStatus: http.StatusOK,
			check: func(t *testing.T, body map[string]any) {
				t.Helper()
				if code := errorCode(t, body); code != codeMethodNotFound {
					t.Errorf("error code = %d, want %d", code, codeMethodNotFound)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewServer(&fakeDelegator{})
			rec := postRPC(t, h, "/mcp", tt.body, nil)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if tt.wantEmpty {
				if rec.Body.Len() != 0 {
					t.Errorf("body = %q, want empty", rec.Body.String())
				}
				return
			}
			body := decodeBody(t, rec)
			tt.check(t, body)
		})
	}
}

func TestToolsList(t *testing.T) {
	h := NewServer(&fakeDelegator{})
	rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := decodeBody(t, rec)
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("result = %v, want object", body["result"])
	}
	tools, ok := result["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %v, want array", result["tools"])
	}
	if len(tools) != 5 {
		t.Fatalf("tools len = %d, want 5", len(tools))
	}

	byName := make(map[string]map[string]any, len(tools))
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tool = %v, want object", raw)
		}
		name, _ := tool["name"].(string)
		byName[name] = tool
	}
	for _, want := range []string{"delegate_task", "cancel_task", "task_result", "wait_tasks", "ask_question"} {
		tool, ok := byName[want]
		if !ok {
			t.Fatalf("missing tool %q", want)
		}
		if desc, _ := tool["description"].(string); desc == "" {
			t.Errorf("%s description is empty", want)
		}
		schema, ok := tool["inputSchema"].(map[string]any)
		if !ok {
			t.Fatalf("%s inputSchema = %v, want object", want, tool["inputSchema"])
		}
		if kind, _ := schema["type"].(string); kind != "object" {
			t.Errorf("%s inputSchema.type = %q, want object", want, kind)
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Errorf("%s inputSchema.properties = %v, want object", want, schema["properties"])
		}
		required, ok := schema["required"].([]any)
		if !ok || len(required) == 0 {
			t.Errorf("%s inputSchema.required = %v, want non-empty", want, schema["required"])
		}
	}

	delegateSchema := byName["delegate_task"]["inputSchema"].(map[string]any)
	props := delegateSchema["properties"].(map[string]any)
	for _, field := range []string{"title", "task", "model", "cwd", "wait"} {
		if _, ok := props[field]; !ok {
			t.Errorf("delegate_task schema missing %q", field)
		}
	}
	waitSchema, _ := props["wait"].(map[string]any)
	if kind, _ := waitSchema["type"].(string); kind != "boolean" {
		t.Errorf("wait schema type = %q, want boolean", kind)
	}

	resultSchema := byName["task_result"]["inputSchema"].(map[string]any)
	resultProps, ok := resultSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("task_result schema properties = %v, want object", resultSchema["properties"])
	}
	resultWait, _ := resultProps["wait"].(map[string]any)
	if kind, _ := resultWait["type"].(string); kind != "boolean" {
		t.Errorf("task_result wait type = %q, want boolean", kind)
	}
	if _, ok := resultProps["taskId"].(map[string]any); !ok {
		t.Errorf("task_result schema missing taskId")
	}

	waitTasksSchema, ok := byName["wait_tasks"]["inputSchema"].(map[string]any)
	if !ok {
		t.Fatalf("wait_tasks inputSchema = %v, want object", byName["wait_tasks"]["inputSchema"])
	}
	waitTasksProps, ok := waitTasksSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("wait_tasks schema properties = %v, want object", waitTasksSchema["properties"])
	}
	taskIDsSchema, ok := waitTasksProps["taskIds"].(map[string]any)
	if !ok {
		t.Fatalf("wait_tasks taskIds = %v, want object", waitTasksProps["taskIds"])
	}
	if kind, _ := taskIDsSchema["type"].(string); kind != "array" {
		t.Errorf("wait_tasks taskIds type = %q, want array", kind)
	}
	if min, _ := taskIDsSchema["minItems"].(float64); min != 1 {
		t.Errorf("wait_tasks taskIds minItems = %v, want 1", taskIDsSchema["minItems"])
	}
	if max, _ := taskIDsSchema["maxItems"].(float64); max != maxWaitTasks {
		t.Errorf("wait_tasks taskIds maxItems = %v, want %d", taskIDsSchema["maxItems"], maxWaitTasks)
	}
	taskIDItem, _ := taskIDsSchema["items"].(map[string]any)
	if kind, _ := taskIDItem["type"].(string); kind != "string" {
		t.Errorf("wait_tasks taskIds items type = %q, want string", kind)
	}
	if additional, ok := waitTasksSchema["additionalProperties"].(bool); !ok || additional {
		t.Errorf("wait_tasks additionalProperties = %v, want false", waitTasksSchema["additionalProperties"])
	}

	askSchema, _ := byName["ask_question"]["inputSchema"].(map[string]any)
	askProps, ok := askSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("ask_question schema properties = %v, want object", askSchema["properties"])
	}
	questionsSchema, _ := askProps["questions"].(map[string]any)
	if kind, _ := questionsSchema["type"].(string); kind != "array" {
		t.Errorf("ask_question questions type = %q, want array", kind)
	}
	if min, _ := questionsSchema["minItems"].(float64); min != 1 {
		t.Errorf("ask_question questions minItems = %v, want 1", questionsSchema["minItems"])
	}
	if max, _ := questionsSchema["maxItems"].(float64); max != maxQuestions {
		t.Errorf("ask_question questions maxItems = %v, want %d", questionsSchema["maxItems"], maxQuestions)
	}
	itemSchema, _ := questionsSchema["items"].(map[string]any)
	itemProps, _ := itemSchema["properties"].(map[string]any)
	for _, field := range []string{"question", "options", "is_multi_select"} {
		if _, ok := itemProps[field]; !ok {
			t.Errorf("ask_question item schema missing %q", field)
		}
	}
	questionSchema, _ := itemProps["question"].(map[string]any)
	if max, _ := questionSchema["maxLength"].(float64); max != maxQuestionBytes {
		t.Errorf("ask_question question maxLength = %v, want %d", questionSchema["maxLength"], maxQuestionBytes)
	}
	optionsSchema, _ := itemProps["options"].(map[string]any)
	if kind, _ := optionsSchema["type"].(string); kind != "array" {
		t.Errorf("ask_question options type = %q, want array", kind)
	}
	if min, _ := optionsSchema["minItems"].(float64); min != 1 {
		t.Errorf("ask_question options minItems = %v, want 1", optionsSchema["minItems"])
	}
	if max, _ := optionsSchema["maxItems"].(float64); max != maxOptionsPerQuestion {
		t.Errorf("ask_question options maxItems = %v, want %d", optionsSchema["maxItems"], maxOptionsPerQuestion)
	}
	optionSchema, _ := optionsSchema["items"].(map[string]any)
	if max, _ := optionSchema["maxLength"].(float64); max != maxOptionBytes {
		t.Errorf("ask_question option maxLength = %v, want %d", optionSchema["maxLength"], maxOptionBytes)
	}
	multiSchema, _ := itemProps["is_multi_select"].(map[string]any)
	if kind, _ := multiSchema["type"].(string); kind != "boolean" {
		t.Errorf("ask_question is_multi_select type = %q, want boolean", kind)
	}
}

func TestDelegateTask(t *testing.T) {
	tests := []struct {
		name       string
		target     string
		headers    map[string]string
		args       string
		wantParent string
		wantWait   bool
	}{
		{
			name:       "parent from query",
			target:     "/mcp?thread_id=thr_parent",
			args:       `{"title":"Worker","task":"do work","model":"opencode-go/deepseek-v4.1-flash","cwd":"/work","wait":true}`,
			wantParent: "thr_parent",
			wantWait:   true,
		},
		{
			name:       "parent from header",
			target:     "/mcp",
			headers:    map[string]string{"X-Thread-ID": "thr_header"},
			args:       `{"task":"quick job"}`,
			wantParent: "thr_header",
			wantWait:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeDelegator{
				delegateStatus: DelegateStatus{
					TaskID:        "task_1",
					ChildThreadID: "thr_child",
					Status:        "running",
				},
			}
			h := NewServer(fake)
			payload := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"delegate_task","arguments":` + tt.args + `}}`
			rec := postRPC(t, h, tt.target, payload, tt.headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}

			body := decodeBody(t, rec)
			text, isError := toolResultOf(t, body)
			if isError {
				t.Fatalf("delegate_task isError = true, text = %q", text)
			}
			status := decodeStatus(t, text)
			if status.TaskID != "task_1" || status.ChildThreadID != "thr_child" || status.Status != "running" {
				t.Errorf("status = %+v, want task_1/thr_child/running", status)
			}

			requests := fake.requests()
			if len(requests) != 1 {
				t.Fatalf("delegate calls = %d, want 1", len(requests))
			}
			req := requests[0]
			if req.ParentThreadID != tt.wantParent {
				t.Errorf("ParentThreadID = %q, want %q", req.ParentThreadID, tt.wantParent)
			}
			if req.Wait != tt.wantWait {
				t.Errorf("Wait = %v, want %v", req.Wait, tt.wantWait)
			}
			if req.Task == "" {
				t.Errorf("Task is empty")
			}
		})
	}
}

func TestDelegateTaskAllFields(t *testing.T) {
	fake := &fakeDelegator{}
	h := NewServer(fake)
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":{"title":"Worker","task":"do work","model":"m","cwd":"/w","wait":true}}}`
	rec := postRPC(t, h, "/mcp?thread_id=thr_parent", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	requests := fake.requests()
	if len(requests) != 1 {
		t.Fatalf("delegate calls = %d, want 1", len(requests))
	}
	want := DelegateRequest{
		ParentThreadID: "thr_parent",
		Title:          "Worker",
		Task:           "do work",
		Model:          "m",
		CWD:            "/w",
		Wait:           true,
	}
	if requests[0] != want {
		t.Errorf("request = %+v, want %+v", requests[0], want)
	}
}

func TestCancelTask(t *testing.T) {
	fake := &fakeDelegator{}
	h := NewServer(fake)
	rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cancel_task","arguments":{"taskId":"task_9"}}}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := decodeBody(t, rec)
	text, isError := toolResultOf(t, body)
	if isError {
		t.Fatalf("cancel_task isError = true, text = %q", text)
	}
	status := decodeStatus(t, text)
	if status.TaskID != "task_9" || status.Status != "cancelled" {
		t.Errorf("status = %+v, want task_9/cancelled", status)
	}
	cancelled := fake.cancelledIDs()
	if len(cancelled) != 1 || cancelled[0] != "task_9" {
		t.Errorf("cancelled = %v, want [task_9]", cancelled)
	}
}

func TestTaskResult(t *testing.T) {
	fake := &fakeDelegator{
		resultStatus: DelegateStatus{
			TaskID:        "task_3",
			ChildThreadID: "thr_child",
			Status:        "done",
			Summary:       "all tests pass",
		},
	}
	h := NewServer(fake)
	rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3"}}}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := decodeBody(t, rec)
	text, isError := toolResultOf(t, body)
	if isError {
		t.Fatalf("task_result isError = true, text = %q", text)
	}
	status := decodeStatus(t, text)
	if status.Status != "done" || status.Summary != "all tests pass" {
		t.Errorf("status = %+v, want done/all tests pass", status)
	}
}

func TestTaskResultWait(t *testing.T) {
	t.Run("wait false polls task_result", func(t *testing.T) {
		fake := &fakeWaiter{
			fakeDelegator: fakeDelegator{resultStatus: DelegateStatus{
				TaskID:        "task_3",
				ChildThreadID: "thr_child",
				Status:        "running",
			}},
			waitTaskStatus: DelegateStatus{TaskID: "task_3", Status: "done", Summary: "waited"},
		}
		h := NewServer(fake)
		rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3","wait":false}}}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		text, isError := toolResultOf(t, decodeBody(t, rec))
		if isError {
			t.Fatalf("task_result isError = true, text = %q", text)
		}
		if got := decodeStatus(t, text); got.Status != "running" {
			t.Errorf("status = %+v, want running", got)
		}
		if got := fake.resultIDs(); len(got) != 1 || got[0] != "task_3" {
			t.Errorf("TaskResult calls = %v, want [task_3]", got)
		}
		if got := fake.waitedTaskIDs(); len(got) != 0 {
			t.Errorf("WaitTask calls = %v, want none", got)
		}
	})

	t.Run("wait true calls WaitTask", func(t *testing.T) {
		fake := &fakeWaiter{
			fakeDelegator: fakeDelegator{resultStatus: DelegateStatus{TaskID: "task_3", Status: "running"}},
			waitTaskStatus: DelegateStatus{
				TaskID:        "task_3",
				ChildThreadID: "thr_child",
				Status:        "done",
				Summary:       "finished",
			},
		}
		h := NewServer(fake)
		rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3","wait":true}}}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		text, isError := toolResultOf(t, decodeBody(t, rec))
		if isError {
			t.Fatalf("task_result isError = true, text = %q", text)
		}
		status := decodeStatus(t, text)
		if status.Status != "done" || status.Summary != "finished" {
			t.Errorf("status = %+v, want done/finished", status)
		}
		if got := fake.waitedTaskIDs(); len(got) != 1 || got[0] != "task_3" {
			t.Errorf("WaitTask calls = %v, want [task_3]", got)
		}
		if got := fake.resultIDs(); len(got) != 0 {
			t.Errorf("TaskResult calls = %v, want none", got)
		}
	})

	t.Run("wait true falls back when TaskWaiter unsupported", func(t *testing.T) {
		fake := &fakeDelegator{resultStatus: DelegateStatus{
			TaskID:  "task_3",
			Status:  "done",
			Summary: "fallback",
		}}
		h := NewServer(fake)
		rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3","wait":true}}}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		text, isError := toolResultOf(t, decodeBody(t, rec))
		if isError {
			t.Fatalf("task_result isError = true, text = %q", text)
		}
		if got := decodeStatus(t, text); got.Summary != "fallback" {
			t.Errorf("status = %+v, want fallback summary", got)
		}
		if got := fake.resultIDs(); len(got) != 1 || got[0] != "task_3" {
			t.Errorf("TaskResult calls = %v, want [task_3]", got)
		}
	})

	t.Run("wait runtime error", func(t *testing.T) {
		fake := &fakeWaiter{waitTaskErr: context.Canceled}
		h := NewServer(fake)
		rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3","wait":true}}}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := decodeBody(t, rec)
		if _, ok := body["error"]; ok {
			t.Fatalf("response error = %v, want tool result", body["error"])
		}
		text, isError := toolResultOf(t, body)
		if !isError {
			t.Errorf("isError = false, want true, text = %q", text)
		}
	})

	t.Run("unknown wait field value rejected", func(t *testing.T) {
		fake := &fakeWaiter{}
		h := NewServer(fake)
		rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_3","wait":"yes"}}}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if code := errorCode(t, decodeBody(t, rec)); code != codeInvalidParams {
			t.Fatalf("error code = %d, want %d", code, codeInvalidParams)
		}
		if got := fake.resultIDs(); len(got) != 0 {
			t.Errorf("TaskResult calls = %v, want none", got)
		}
		if got := fake.waitedTaskIDs(); len(got) != 0 {
			t.Errorf("WaitTask calls = %v, want none", got)
		}
	})
}

func waitTasksArgs(t *testing.T, ids []string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"taskIds": ids})
	if err != nil {
		t.Fatalf("marshal taskIds: %v", err)
	}
	return string(data)
}

func TestWaitTasks(t *testing.T) {
	t.Run("returns results in requested order", func(t *testing.T) {
		fake := &fakeWaiter{
			waitTasksStatuses: []DelegateStatus{
				{TaskID: "task_b", Status: "done", Summary: "second"},
				{TaskID: "task_a", Status: "error", Error: "boom"},
			},
		}
		h := NewServer(fake)
		payload := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"wait_tasks","arguments":` +
			waitTasksArgs(t, []string{" task_b ", "task_a"}) + `}}`
		rec := postRPC(t, h, "/mcp", payload, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		text, isError := toolResultOf(t, decodeBody(t, rec))
		if isError {
			t.Fatalf("wait_tasks isError = true, text = %q", text)
		}
		var out struct {
			Results []DelegateStatus `json:"results"`
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("decode wait_tasks result %q: %v", text, err)
		}
		if len(out.Results) != 2 {
			t.Fatalf("results = %+v, want 2", out.Results)
		}
		if out.Results[0].TaskID != "task_b" || out.Results[0].Summary != "second" {
			t.Errorf("results[0] = %+v, want task_b/second", out.Results[0])
		}
		if out.Results[1].TaskID != "task_a" || out.Results[1].Status != "error" || out.Results[1].Error != "boom" {
			t.Errorf("results[1] = %+v, want task_a/error/boom", out.Results[1])
		}
		calls := fake.waitedTaskLists()
		if len(calls) != 1 {
			t.Fatalf("WaitTasks calls = %v, want 1", calls)
		}
		if len(calls[0]) != 2 || calls[0][0] != "task_b" || calls[0][1] != "task_a" {
			t.Errorf("WaitTasks ids = %v, want [task_b task_a]", calls[0])
		}
	})

	t.Run("unsupported delegator degrades to tool error", func(t *testing.T) {
		fake := &fakeDelegator{}
		h := NewServer(fake)
		payload := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"wait_tasks","arguments":{"taskIds":["task_1"]}}}`
		rec := postRPC(t, h, "/mcp", payload, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := decodeBody(t, rec)
		if _, ok := body["error"]; ok {
			t.Fatalf("response error = %v, want tool result", body["error"])
		}
		text, isError := toolResultOf(t, body)
		if !isError {
			t.Errorf("isError = false, want true")
		}
		if text == "" {
			t.Errorf("tool error text is empty")
		}
	})

	t.Run("runtime error becomes tool error", func(t *testing.T) {
		fake := &fakeWaiter{waitTasksErr: context.Canceled}
		h := NewServer(fake)
		payload := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"wait_tasks","arguments":{"taskIds":["task_1"]}}}`
		rec := postRPC(t, h, "/mcp", payload, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := decodeBody(t, rec)
		if _, ok := body["error"]; ok {
			t.Fatalf("response error = %v, want tool result", body["error"])
		}
		text, isError := toolResultOf(t, body)
		if !isError {
			t.Errorf("isError = false, want true, text = %q", text)
		}
	})

	validation := []struct {
		name string
		args string
	}{
		{name: "missing taskIds", args: `{}`},
		{name: "empty array", args: `{"taskIds":[]}`},
		{name: "empty string id", args: `{"taskIds":["task_1",""]}`},
		{name: "whitespace id", args: `{"taskIds":["task_1","   "]}`},
		{name: "too many ids", args: waitTasksArgs(t, repeatStrings(maxWaitTasks+1, "task_1"))},
		{name: "unknown field", args: `{"taskIds":["task_1"],"bogus":true}`},
		{name: "wrong type", args: `{"taskIds":"task_1"}`},
		{name: "non-string item", args: `{"taskIds":[1]}`},
		{name: "malformed arguments", args: `"nope"`},
	}
	for _, tt := range validation {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeWaiter{}
			h := NewServer(fake)
			payload := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"wait_tasks","arguments":` + tt.args + `}}`
			rec := postRPC(t, h, "/mcp", payload, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)
			if code := errorCode(t, body); code != codeInvalidParams {
				t.Fatalf("error code = %d, want %d", code, codeInvalidParams)
			}
			if calls := fake.waitedTaskLists(); len(calls) != 0 {
				t.Errorf("WaitTasks calls = %v, want none", calls)
			}
		})
	}

	t.Run("at limit accepted", func(t *testing.T) {
		ids := make([]string, maxWaitTasks)
		statuses := make([]DelegateStatus, maxWaitTasks)
		for i := range ids {
			ids[i] = "task_" + string(rune('a'+i))
			statuses[i] = DelegateStatus{TaskID: ids[i], Status: "done"}
		}
		fake := &fakeWaiter{waitTasksStatuses: statuses}
		h := NewServer(fake)
		payload := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"wait_tasks","arguments":` +
			waitTasksArgs(t, ids) + `}}`
		rec := postRPC(t, h, "/mcp", payload, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := decodeBody(t, rec)
		if _, ok := body["error"]; ok {
			t.Fatalf("response error = %v, want result", body["error"])
		}
		if calls := fake.waitedTaskLists(); len(calls) != 1 || len(calls[0]) != maxWaitTasks {
			t.Errorf("WaitTasks calls = %v, want 1 call with %d ids", calls, maxWaitTasks)
		}
	})
}

func TestWaitToolsRespectContextCancellation(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "task_result wait",
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_1","wait":true}}}`,
		},
		{
			name: "wait_tasks",
			body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_tasks","arguments":{"taskIds":["task_1","task_2"]}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			waiter := &blockingWaiter{started: make(chan struct{}, 1)}
			h := NewServer(waiter)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(tt.body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				done <- rec
			}()

			select {
			case <-waiter.started:
			case <-time.After(5 * time.Second):
				t.Fatal("wait handler never blocked")
			}
			cancel()

			var rec *httptest.ResponseRecorder
			select {
			case rec = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("wait handler did not return after cancellation")
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)
			if _, ok := body["error"]; ok {
				t.Fatalf("response error = %v, want tool result", body["error"])
			}
			text, isError := toolResultOf(t, body)
			if !isError {
				t.Errorf("isError = false, want true")
			}
			if !strings.Contains(text, "context canceled") {
				t.Errorf("tool error text = %q, want context canceled", text)
			}
		})
	}
}

func TestToolErrors(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		delegator   *fakeDelegator
		wantCode    int
		wantToolErr bool
	}{
		{
			name:        "delegate missing task",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":{"title":"x"}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "delegate malformed arguments",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":"nope"}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "delegate unknown argument field",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":{"task":"x","bogus":true}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "cancel missing taskId",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":{}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "cancel null arguments",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":null}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "cancel string arguments",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":"nope"}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "cancel whitespace taskId",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":{"taskId":"   "}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "task result missing taskId",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":{}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "task result null arguments",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":null}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "task result string arguments",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":"nope"}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "task result whitespace taskId",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":" \t "}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "missing params",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "unknown tool",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"frobnicate","arguments":{}}}`,
			delegator:   &fakeDelegator{},
			wantCode:    codeInvalidParams,
			wantToolErr: false,
		},
		{
			name:        "delegate runtime error",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":{"task":"x"}}}`,
			delegator:   &fakeDelegator{delegateErr: context.Canceled},
			wantToolErr: true,
		},
		{
			name:        "cancel runtime error",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel_task","arguments":{"taskId":"task_1"}}}`,
			delegator:   &fakeDelegator{cancelErr: context.Canceled},
			wantToolErr: true,
		},
		{
			name:        "result runtime error",
			body:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_result","arguments":{"taskId":"task_1"}}}`,
			delegator:   &fakeDelegator{resultErr: context.Canceled},
			wantToolErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewServer(tt.delegator)
			rec := postRPC(t, h, "/mcp", tt.body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)

			if !tt.wantToolErr {
				if code := errorCode(t, body); code != tt.wantCode {
					t.Fatalf("error code = %d, want %d", code, tt.wantCode)
				}
				if calls := tt.delegator.requests(); len(calls) != 0 {
					t.Errorf("DelegateTask calls = %d, want 0", len(calls))
				}
				if calls := tt.delegator.cancelledIDs(); len(calls) != 0 {
					t.Errorf("CancelTask calls = %d, want 0", len(calls))
				}
				if calls := tt.delegator.resultIDs(); len(calls) != 0 {
					t.Errorf("TaskResult calls = %d, want 0", len(calls))
				}
				return
			}

			if _, ok := body["error"]; ok {
				t.Fatalf("response error = %v, want tool result", body["error"])
			}
			text, isError := toolResultOf(t, body)
			if !isError {
				t.Errorf("isError = false, want true")
			}
			if text == "" {
				t.Errorf("tool error text is empty")
			}
		})
	}
}

func TestToolCallsWithoutDelegator(t *testing.T) {
	h := NewServer(nil)
	rec := postRPC(t, h, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delegate_task","arguments":{"task":"x"}}}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := decodeBody(t, rec)
	if code := errorCode(t, body); code != codeInternalError {
		t.Errorf("error code = %d, want %d", code, codeInternalError)
	}
}

func TestMethodAndEnvelopeValidation(t *testing.T) {
	h := NewServer(&fakeDelegator{})

	t.Run("GET not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != http.MethodPost {
			t.Errorf("Allow = %q, want POST", got)
		}
	})

	tests := []struct {
		name       string
		body       string
		wantCode   int
		wantNullID bool
	}{
		{name: "malformed JSON", body: `{`, wantCode: codeParseError, wantNullID: true},
		{name: "trailing garbage", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}{"x":1}`, wantCode: codeParseError, wantNullID: true},
		{name: "missing jsonrpc", body: `{"id":1,"method":"ping"}`, wantCode: codeInvalidRequest},
		{name: "missing method", body: `{"jsonrpc":"2.0","id":1}`, wantCode: codeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := postRPC(t, h, "/mcp", tt.body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)
			if code := errorCode(t, body); code != tt.wantCode {
				t.Errorf("error code = %d, want %d", code, tt.wantCode)
			}
			if tt.wantNullID {
				if id, ok := body["id"]; !ok || id != nil {
					t.Errorf("error id = %v, want null", body["id"])
				}
			}
		})
	}
}

func TestInvalidIDTypes(t *testing.T) {
	h := NewServer(&fakeDelegator{})

	t.Run("accepted ids", func(t *testing.T) {
		tests := []struct {
			name string
			body string
		}{
			{name: "string id", body: `{"jsonrpc":"2.0","id":"abc","method":"ping"}`},
			{name: "numeric id", body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
			{name: "fractional id", body: `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`},
			{name: "null id", body: `{"jsonrpc":"2.0","id":null,"method":"ping"}`},
			{name: "trailing whitespace", body: "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				rec := postRPC(t, h, "/mcp", tt.body, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				body := decodeBody(t, rec)
				if _, ok := body["error"]; ok {
					t.Fatalf("response error = %v, want result", body["error"])
				}
				if _, ok := body["result"].(map[string]any); !ok {
					t.Errorf("result = %v, want object", body["result"])
				}
			})
		}
	})

	tests := []struct {
		name string
		body string
	}{
		{name: "boolean id", body: `{"jsonrpc":"2.0","id":true,"method":"ping"}`},
		{name: "object id", body: `{"jsonrpc":"2.0","id":{},"method":"ping"}`},
		{name: "array id", body: `{"jsonrpc":"2.0","id":[],"method":"ping"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := postRPC(t, h, "/mcp", tt.body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)
			if code := errorCode(t, body); code != codeInvalidRequest {
				t.Errorf("error code = %d, want %d", code, codeInvalidRequest)
			}
			if id, ok := body["id"]; !ok || id != nil {
				t.Errorf("error id = %v, want null", body["id"])
			}
		})
	}
}

func TestAskQuestion(t *testing.T) {
	fake := &fakeAsker{
		askResult: AskQuestionResult{
			Answers: []QuestionAnswer{
				{Question: "Pick a color", Selected: []string{"Blue"}},
				{Question: "Pick toppings", Selected: []string{"Cheese", "Olives"}, Other: "Basil"},
			},
		},
	}
	h := NewServer(fake)
	payload := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ask_question","arguments":{"questions":[` +
		`{"question":"Pick a color","options":["Blue","Red"]},` +
		`{"question":"Pick toppings","options":["Cheese","Olives"],"is_multi_select":true}]}}}`
	rec := postRPC(t, h, "/mcp?thread_id=thr_parent", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := decodeBody(t, rec)
	text, isError := toolResultOf(t, body)
	if isError {
		t.Fatalf("ask_question isError = true, text = %q", text)
	}
	var result AskQuestionResult
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf("decode result %q: %v", text, err)
	}
	if result.Cancelled {
		t.Errorf("Cancelled = true, want false")
	}
	if len(result.Answers) != 2 {
		t.Fatalf("answers = %+v, want 2", result.Answers)
	}
	if got := result.Answers[0].Selected; len(got) != 1 || got[0] != "Blue" {
		t.Errorf("answers[0].Selected = %v, want [Blue]", got)
	}
	if got := result.Answers[1].Other; got != "Basil" {
		t.Errorf("answers[1].Other = %q, want Basil", got)
	}

	requests := fake.asks()
	if len(requests) != 1 {
		t.Fatalf("AskQuestion calls = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.ParentThreadID != "thr_parent" {
		t.Errorf("ParentThreadID = %q, want thr_parent", req.ParentThreadID)
	}
	if len(req.Questions) != 2 {
		t.Fatalf("questions = %+v, want 2", req.Questions)
	}
	if !req.Questions[1].IsMultiSelect {
		t.Errorf("questions[1].IsMultiSelect = false, want true")
	}
	if got := req.Questions[0].Options; len(got) != 2 || got[0] != "Blue" {
		t.Errorf("questions[0].Options = %v, want [Blue Red]", got)
	}
}

func TestAskQuestionUnsupported(t *testing.T) {
	// fakeDelegator does not implement QuestionAsker.
	h := NewServer(&fakeDelegator{})
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_question","arguments":{"questions":[{"question":"Q","options":["A"]}]}}}`
	rec := postRPC(t, h, "/mcp", payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := decodeBody(t, rec)
	if _, ok := body["error"]; ok {
		t.Fatalf("response error = %v, want tool result", body["error"])
	}
	text, isError := toolResultOf(t, body)
	if !isError {
		t.Errorf("isError = false, want true")
	}
	if text == "" {
		t.Errorf("tool error text is empty")
	}
}

func TestAskQuestionErrors(t *testing.T) {
	tests := []struct {
		name        string
		args        string
		wantCode    int
		wantToolErr bool
	}{
		{
			name:     "missing questions",
			args:     `{}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "empty questions",
			args:     `{"questions":[]}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "empty question text",
			args:     `{"questions":[{"question":"  ","options":["A"]}]}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "no options",
			args:     `{"questions":[{"question":"Q","options":[]}]}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "empty option",
			args:     `{"questions":[{"question":"Q","options":["A"," "]}]}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "unknown argument field",
			args:     `{"questions":[{"question":"Q","options":["A"]}],"bogus":true}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "unknown question field",
			args:     `{"questions":[{"question":"Q","options":["A"],"bogus":true}]}`,
			wantCode: codeInvalidParams,
		},
		{
			name:     "malformed arguments",
			args:     `"nope"`,
			wantCode: codeInvalidParams,
		},
		{
			name:        "asker runtime error",
			args:        `{"questions":[{"question":"Q","options":["A"]}]}`,
			wantToolErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeAsker{}
			if tt.wantToolErr {
				fake.askErr = context.Canceled
			}
			h := NewServer(fake)
			payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_question","arguments":` + tt.args + `}}`
			rec := postRPC(t, h, "/mcp", payload, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)

			if !tt.wantToolErr {
				if code := errorCode(t, body); code != tt.wantCode {
					t.Fatalf("error code = %d, want %d", code, tt.wantCode)
				}
				if calls := fake.asks(); len(calls) != 0 {
					t.Errorf("AskQuestion calls = %d, want 0", len(calls))
				}
				return
			}

			if _, ok := body["error"]; ok {
				t.Fatalf("response error = %v, want tool result", body["error"])
			}
			text, isError := toolResultOf(t, body)
			if !isError {
				t.Errorf("isError = false, want true")
			}
			if text == "" {
				t.Errorf("tool error text is empty")
			}
		})
	}
}

func askQuestionArgs(t *testing.T, questions []QuestionItem) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"questions": questions})
	if err != nil {
		t.Fatalf("marshal questions: %v", err)
	}
	return string(data)
}

func repeatStrings(n int, value string) []string {
	values := make([]string, n)
	for i := range values {
		values[i] = value
	}
	return values
}

func TestAskQuestionBounds(t *testing.T) {
	repeatQuestions := func(n int) []QuestionItem {
		questions := make([]QuestionItem, n)
		for i := range questions {
			questions[i] = QuestionItem{Question: "Q", Options: []string{"A"}}
		}
		return questions
	}

	tests := []struct {
		name string
		args string
	}{
		{
			name: "too many questions",
			args: askQuestionArgs(t, repeatQuestions(maxQuestions+1)),
		},
		{
			name: "too many options",
			args: askQuestionArgs(t, []QuestionItem{{Question: "Q", Options: repeatStrings(maxOptionsPerQuestion+1, "A")}}),
		},
		{
			name: "question too long",
			args: askQuestionArgs(t, []QuestionItem{{Question: strings.Repeat("q", maxQuestionBytes+1), Options: []string{"A"}}}),
		},
		{
			name: "option too long",
			args: askQuestionArgs(t, []QuestionItem{{Question: "Q", Options: []string{strings.Repeat("a", maxOptionBytes+1)}}}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeAsker{}
			h := NewServer(fake)
			payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_question","arguments":` + tt.args + `}}`
			rec := postRPC(t, h, "/mcp", payload, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := decodeBody(t, rec)
			if code := errorCode(t, body); code != codeInvalidParams {
				t.Fatalf("error code = %d, want %d", code, codeInvalidParams)
			}
			if calls := fake.asks(); len(calls) != 0 {
				t.Errorf("AskQuestion calls = %d, want 0", len(calls))
			}
		})
	}

	t.Run("at limits accepted", func(t *testing.T) {
		questions := make([]QuestionItem, maxQuestions)
		for i := range questions {
			questions[i] = QuestionItem{
				Question: strings.Repeat("q", maxQuestionBytes),
				Options:  repeatStrings(maxOptionsPerQuestion, strings.Repeat("a", maxOptionBytes)),
			}
		}

		fake := &fakeAsker{}
		h := NewServer(fake)
		payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_question","arguments":` + askQuestionArgs(t, questions) + `}}`
		rec := postRPC(t, h, "/mcp", payload, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		body := decodeBody(t, rec)
		if _, ok := body["error"]; ok {
			t.Fatalf("response error = %v, want result", body["error"])
		}
		if calls := fake.asks(); len(calls) != 1 {
			t.Errorf("AskQuestion calls = %d, want 1", len(calls))
		}
	})
}

type catalogDelegator struct {
	*fakeDelegator
	summary string
}

func (d *catalogDelegator) ModelSummary(context.Context) string { return d.summary }
func (d *catalogDelegator) ListModels(_ context.Context, p, q string) (string, error) {
	return p + " / " + q, nil
}

func TestModelCatalogTools(t *testing.T) {
	d := &catalogDelegator{fakeDelegator: &fakeDelegator{}}
	s := NewServer(d)
	for _, summary := range []string{"Pinned: acp / gemini", "Default worker: claude / opus"} {
		d.summary = summary
		result, err := s.handle(t.Context(), rpcRequest{Method: "tools/list"}, "")
		data, _ := json.Marshal(result)
		if err != nil || !strings.Contains(string(data), "list_models") || strings.Count(string(data), summary) != 2 {
			t.Fatal(string(data), err)
		}
	}
	result, err := s.handleToolCall(t.Context(), json.RawMessage(`{"name":"list_models","arguments":{"provider":"claude","query":"opus"}}`), "")
	if err != nil || result.(toolResult).Content[0].Text != "claude / opus" {
		t.Fatal(result, err)
	}
}
