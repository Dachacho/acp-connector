package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type askOutcome struct {
	result mcp.AskQuestionResult
	err    error
}

// startAskQuestion calls AskQuestion in the background and reports its result
// over a channel so tests never need to sleep.
func startAskQuestion(t *testing.T, env *testEnv, threadID string) <-chan askOutcome {
	t.Helper()
	outcomes := make(chan askOutcome, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	go func() {
		result, err := env.server.AskQuestion(ctx, mcp.AskQuestionRequest{
			ParentThreadID: threadID,
			Questions: []mcp.QuestionItem{{
				Question:      "Which branch?",
				Options:       []string{"main", "release"},
				IsMultiSelect: true,
			}},
		})
		outcomes <- askOutcome{result: result, err: err}
	}()
	return outcomes
}

func waitAskOutcome(t *testing.T, outcomes <-chan askOutcome) askOutcome {
	t.Helper()
	select {
	case outcome := <-outcomes:
		return outcome
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for AskQuestion")
		return askOutcome{}
	}
}

// listedPendingQuestion returns the prompt attached to a thread row in
// GET /api/threads, which is what a freshly reloaded sidebar sees.
func listedPendingQuestion(t *testing.T, env *testEnv, threadID string) *provider.PendingQuestion {
	t.Helper()
	list := decodeResponse[struct {
		Threads []struct {
			ID              string                    `json:"id"`
			PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
		} `json:"threads"`
	}](t, env.do(t, http.MethodGet, "/api/threads", nil, ""))
	for _, row := range list.Threads {
		if row.ID == threadID {
			return row.PendingQuestion
		}
	}
	t.Fatalf("thread %s missing from /api/threads", threadID)
	return nil
}

func TestAskQuestionRoundTrip(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":    "Questions",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)

	events := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})
	question := events[len(events)-1].Question
	if question == nil {
		t.Fatal("question event carried no question payload")
	}
	if !strings.HasPrefix(question.ID, "q_") {
		t.Errorf("question id = %q, want q_ prefix", question.ID)
	}
	if question.ThreadID != thread.ID {
		t.Errorf("question thread = %q, want %q", question.ThreadID, thread.ID)
	}
	if question.CreatedAt <= 0 {
		t.Errorf("question createdAt = %d, want > 0", question.CreatedAt)
	}
	if len(question.Questions) != 1 || question.Questions[0].Question != "Which branch?" {
		t.Fatalf("question items = %+v", question.Questions)
	}
	if !question.Questions[0].IsMultiSelect || len(question.Questions[0].Options) != 2 {
		t.Errorf("question options = %+v", question.Questions[0])
	}

	detail := decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.PendingQuestion == nil || detail.PendingQuestion.ID != question.ID {
		t.Fatalf("thread detail pendingQuestion = %+v", detail.PendingQuestion)
	}
	if listed := listedPendingQuestion(t, env, thread.ID); listed == nil || listed.ID != question.ID {
		t.Fatalf("thread list pendingQuestion = %+v, want %q", listed, question.ID)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/"+question.ID, map[string]any{
		"answers": []map[string]any{{
			"question": "Which branch?",
			"selected": []string{"release"},
			"other":    "hotfix",
		}},
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answer status = %d, want 200", resp.StatusCode)
	}
	ack := decodeResponse[struct {
		OK bool `json:"ok"`
	}](t, resp)
	if !ack.OK {
		t.Error("answer response ok = false")
	}

	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil {
		t.Fatalf("AskQuestion error = %v", outcome.err)
	}
	if outcome.result.Cancelled {
		t.Error("result cancelled = true, want false")
	}
	if len(outcome.result.Answers) != 1 {
		t.Fatalf("answers = %+v", outcome.result.Answers)
	}
	answer := outcome.result.Answers[0]
	if answer.Question != "Which branch?" || len(answer.Selected) != 1 || answer.Selected[0] != "release" || answer.Other != "hotfix" {
		t.Errorf("answer = %+v", answer)
	}

	resolved := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestionResolved
	})
	if got := resolved[len(resolved)-1].ToolID; got != question.ID {
		t.Errorf("resolved tool id = %q, want %q", got, question.ID)
	}

	after := decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if after.PendingQuestion != nil {
		t.Errorf("pendingQuestion after answer = %+v", after.PendingQuestion)
	}
	if listed := listedPendingQuestion(t, env, thread.ID); listed != nil {
		t.Errorf("thread list pendingQuestion after answer = %+v", listed)
	}

	// The question is gone, so answering it again is a 404.
	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/"+question.ID, map[string]any{
		"cancelled": true,
	}, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("repeat answer status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestCancelPendingQuestionUnblocksAsk(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Cancel question",
		"cwd":   t.TempDir(),
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)
	events := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})
	question := events[len(events)-1].Question
	if question == nil {
		t.Fatal("question event carried no question payload")
	}

	if pending := env.server.pendingQuestion(thread.ID); pending == nil || pending.ID != question.ID {
		t.Fatalf("pendingQuestion = %+v, want id %q", pending, question.ID)
	}

	env.server.cancelPendingQuestion(thread.ID)

	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil {
		t.Fatalf("AskQuestion error = %v", outcome.err)
	}
	if !outcome.result.Cancelled {
		t.Error("result cancelled = false, want true")
	}
	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after cancel = %+v, want nil", pending)
	}

	resolved := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestionResolved
	})
	if got := resolved[len(resolved)-1].ToolID; got != question.ID {
		t.Errorf("resolved tool id = %q, want %q", got, question.ID)
	}
}

func TestDeleteThreadUnblocksPendingQuestion(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Delete while asking",
		"cwd":   t.TempDir(),
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)
	readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})

	resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil {
		t.Fatalf("AskQuestion error after delete = %v", outcome.err)
	}
	if !outcome.result.Cancelled {
		t.Errorf("AskQuestion result = %+v, want cancelled", outcome.result)
	}
	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after delete = %+v, want nil", pending)
	}
}

func TestAnswerQuestionNotFound(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Missing",
		"cwd":   t.TempDir(),
	})

	// No pending question at all.
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/q_missing", map[string]any{
		"cancelled": true,
	}, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()

	// A pending question exists, but the qid does not match it.
	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)
	readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/q_wrong", map[string]any{
		"cancelled": true,
	}, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong qid status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()

	if pending := env.server.pendingQuestion(thread.ID); pending == nil {
		t.Error("pendingQuestion = nil after wrong qid, want it still pending")
	}

	// Unblock the waiting goroutine so the test leaves nothing behind.
	env.server.cancelPendingQuestion(thread.ID)
	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil || !outcome.result.Cancelled {
		t.Errorf("cancelled outcome = %+v, err = %v", outcome.result, outcome.err)
	}
}

func TestAnswerQuestionRejectsEmptyPayloads(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Invalid answers",
		"cwd":   t.TempDir(),
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)
	events := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})
	question := events[len(events)-1].Question
	if question == nil {
		t.Fatal("question event carried no question payload")
	}
	answerPath := "/api/threads/" + thread.ID + "/questions/" + question.ID

	invalid := []struct {
		name string
		body any
	}{
		{name: "empty object", body: map[string]any{}},
		{name: "empty answers", body: map[string]any{"answers": []map[string]any{}}},
		{name: "null body", body: json.RawMessage("null")},
		{name: "answer without selection", body: map[string]any{
			"answers": []map[string]any{{"question": "Which branch?"}},
		}},
		{name: "answer without question", body: map[string]any{
			"answers": []map[string]any{{"selected": []string{"main"}}},
		}},
		{name: "blank selection and other", body: map[string]any{
			"answers": []map[string]any{{
				"question": "Which branch?",
				"selected": []string{"   "},
				"other":    "  ",
			}},
		}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			resp := env.do(t, http.MethodPost, answerPath, tc.body, "")
			if resp.StatusCode != http.StatusBadRequest {
				payload, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, payload)
			}
			resp.Body.Close()

			pending := env.server.pendingQuestion(thread.ID)
			if pending == nil || pending.ID != question.ID {
				t.Fatalf("pendingQuestion after invalid answer = %+v, want still pending %q", pending, question.ID)
			}
		})
	}

	// A real cancellation is a valid payload and resolves the pending question.
	resp := env.do(t, http.MethodPost, answerPath, map[string]any{"cancelled": true}, "")
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("cancel status = %d, want 200: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil {
		t.Fatalf("AskQuestion error = %v", outcome.err)
	}
	if !outcome.result.Cancelled {
		t.Errorf("result = %+v, want cancelled", outcome.result)
	}
	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after cancel = %+v, want nil", pending)
	}
}

func TestConcurrentQuestionAnswersResolveOnce(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Double answer",
		"cwd":   t.TempDir(),
	})

	scanner, closeSSE := env.openSSE(t, thread.ID)
	defer closeSSE()

	outcomes := startAskQuestion(t, env, thread.ID)
	events := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})
	question := events[len(events)-1].Question
	if question == nil {
		t.Fatal("question event carried no question payload")
	}

	post := func(selected string) (int, error) {
		data, err := json.Marshal(map[string]any{
			"answers": []map[string]any{{
				"question": "Which branch?",
				"selected": []string{selected},
			}},
		})
		if err != nil {
			return 0, err
		}
		req, err := http.NewRequest(http.MethodPost,
			env.ts.URL+"/api/threads/"+thread.ID+"/questions/"+question.ID,
			bytes.NewReader(data))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}

	type answerResult struct {
		index  int
		status int
		err    error
	}
	selections := []string{"main", "release"}
	start := make(chan struct{})
	results := make(chan answerResult, len(selections))
	var wg sync.WaitGroup
	for i, selection := range selections {
		wg.Add(1)
		go func(index int, selected string) {
			defer wg.Done()
			<-start
			status, err := post(selected)
			results <- answerResult{index: index, status: status, err: err}
		}(i, selection)
	}
	close(start)
	wg.Wait()
	close(results)

	statuses := make(map[int]int, len(selections))
	winner := -1
	for result := range results {
		if result.err != nil {
			t.Fatalf("answer %d failed: %v", result.index, result.err)
		}
		statuses[result.status]++
		if result.status == http.StatusOK {
			winner = result.index
		}
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusNotFound] != 1 {
		t.Fatalf("statuses = %v, want exactly one 200 and one 404", statuses)
	}

	outcome := waitAskOutcome(t, outcomes)
	if outcome.err != nil {
		t.Fatalf("AskQuestion error = %v", outcome.err)
	}
	if outcome.result.Cancelled {
		t.Error("result cancelled = true, want false")
	}
	if len(outcome.result.Answers) != 1 || len(outcome.result.Answers[0].Selected) != 1 {
		t.Fatalf("answers = %+v", outcome.result.Answers)
	}
	if got := outcome.result.Answers[0].Selected[0]; got != selections[winner] {
		t.Errorf("delivered selection = %q, want the winning %q", got, selections[winner])
	}
	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after double answer = %+v, want nil", pending)
	}
}

func TestAskQuestionRejectsUnknownThread(t *testing.T) {
	env := newTestEnv(t, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := env.server.AskQuestion(ctx, mcp.AskQuestionRequest{
		ParentThreadID: "thr_missing",
		Questions:      []mcp.QuestionItem{{Question: "Anyone?", Options: []string{"yes"}}},
	})
	if err == nil || !strings.Contains(err.Error(), "thread not found") {
		t.Fatalf("AskQuestion(unknown) error = %v, want thread not found", err)
	}
	if !result.Cancelled {
		t.Error("AskQuestion(unknown) result cancelled = false, want true")
	}
	if pending := env.server.pendingQuestion("thr_missing"); pending != nil {
		t.Errorf("pendingQuestion on unknown thread = %+v, want nil", pending)
	}
}

func TestSupersededQuestionResolvesBeforeReplacement(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Supersede",
		"cwd":   t.TempDir(),
	})

	sub := env.server.hubFor(thread.ID).subscribeFrom(0)
	defer sub.cancel()

	first := startAskQuestion(t, env, thread.ID)
	firstEvent := <-sub.events
	if firstEvent.Type != provider.EventQuestion || firstEvent.Question == nil {
		t.Fatalf("first event = %+v, want a question", firstEvent)
	}
	firstID := firstEvent.Question.ID

	second := startAskQuestion(t, env, thread.ID)

	resolved := <-sub.events
	replacement := <-sub.events
	if resolved.Type != provider.EventQuestionResolved || resolved.ToolID != firstID {
		t.Fatalf("event after supersede = %+v, want question_resolved(%s)", resolved, firstID)
	}
	if replacement.Type != provider.EventQuestion || replacement.Question == nil || replacement.Question.ID == firstID {
		t.Fatalf("replacement event = %+v, want a new question", replacement)
	}

	outcome := waitAskOutcome(t, first)
	if outcome.err != nil || !outcome.result.Cancelled {
		t.Errorf("superseded outcome = %+v, err = %v, want cancelled", outcome.result, outcome.err)
	}

	// Unblock the replacement so no goroutine outlives the test.
	env.server.cancelPendingQuestion(thread.ID)
	if outcome := waitAskOutcome(t, second); outcome.err != nil || !outcome.result.Cancelled {
		t.Errorf("replacement outcome = %+v, err = %v, want cancelled", outcome.result, outcome.err)
	}
}

func TestAskQuestionRejectsDeletedThread(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title":    "Deleted question thread",
		"cwd":      t.TempDir(),
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	})

	resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := env.server.AskQuestion(ctx, mcp.AskQuestionRequest{
		ParentThreadID: thread.ID,
		Questions:      []mcp.QuestionItem{{Question: "Late?", Options: []string{"yes"}}},
	})
	if !errors.Is(err, errThreadDeleted) {
		t.Fatalf("AskQuestion after delete error = %v, want %v", err, errThreadDeleted)
	}
	if !result.Cancelled {
		t.Error("AskQuestion result cancelled = false, want true")
	}
	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion on deleted thread = %+v, want nil", pending)
	}
}

// providerPendingQuestion is the form prompt the fake provider emits.
func providerPendingQuestion(threadID, questionID string) *provider.PendingQuestion {
	return &provider.PendingQuestion{
		ID:       questionID,
		ThreadID: threadID,
		Questions: []provider.QuestionItem{{
			Question:      "Pick environments",
			Options:       []string{"staging", "prod"},
			IsMultiSelect: true,
		}},
		CreatedAt: 1,
	}
}

// startProviderQuestionSend makes the fake provider emit one question and block
// until release is closed or the turn is cancelled.
func startProviderQuestionSend(env *testEnv, questionID string, release <-chan struct{}) {
	env.opencode.setSend(func(ctx context.Context, p provider.SendParams, emit func(provider.StreamEvent)) (string, string, []string, error) {
		emit(provider.StreamEvent{
			Type:     provider.EventQuestion,
			ThreadID: p.ThreadID,
			Question: providerPendingQuestion(p.ThreadID, questionID),
		})
		select {
		case <-release:
		case <-ctx.Done():
			return p.SessionID, "", nil, ctx.Err()
		}
		return "ses_provider", "done", nil, nil
	})
}

// beginProviderQuestion starts a turn and waits until its question is live.
func beginProviderQuestion(t *testing.T, env *testEnv, threadID, questionID string, release <-chan struct{}) *bufio.Scanner {
	t.Helper()
	startProviderQuestionSend(env, questionID, release)

	scanner, closeSSE := env.openSSE(t, threadID)
	t.Cleanup(closeSSE)

	resp := env.do(t, http.MethodPost, "/api/threads/"+threadID+"/messages", map[string]any{
		"content":  "ask me",
		"provider": store.ProviderOpenCode,
		"model":    store.DefaultOpenCodeModel,
	}, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("send status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	events := readUntil(t, scanner, func(event provider.StreamEvent) bool {
		return event.Type == provider.EventQuestion
	})
	question := events[len(events)-1].Question
	if question == nil || question.ID != questionID {
		t.Fatalf("question event = %+v, want id %q", question, questionID)
	}
	return scanner
}

func TestProviderQuestionHydratesAndForwardsAnswer(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Provider question",
		"cwd":   t.TempDir(),
	})

	answered := make(chan provider.QuestionReply, 1)
	env.opencode.setAnswer(func(_ context.Context, sessionID, questionID string, reply provider.QuestionReply) error {
		if sessionID != "" {
			t.Errorf("AnswerQuestion sessionID = %q, want empty so the provider resolves it", sessionID)
		}
		if questionID != "frm_1" {
			t.Errorf("AnswerQuestion questionID = %q, want frm_1", questionID)
		}
		answered <- reply
		return nil
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	scanner := beginProviderQuestion(t, env, thread.ID, "frm_1", release)

	detail := decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.PendingQuestion == nil || detail.PendingQuestion.ID != "frm_1" {
		t.Fatalf("thread detail pendingQuestion = %+v, want frm_1", detail.PendingQuestion)
	}

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/frm_1", map[string]any{
		"answers": []map[string]any{{
			"question": "Pick environments",
			"selected": []string{"prod"},
		}},
	}, "")
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("answer status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case reply := <-answered:
		if reply.Cancelled {
			t.Error("reply cancelled = true, want false")
		}
		if len(reply.Answers) != 1 || reply.Answers[0].Question != "Pick environments" ||
			len(reply.Answers[0].Selected) != 1 || reply.Answers[0].Selected[0] != "prod" {
			t.Fatalf("forwarded reply = %+v", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("answer was not forwarded to the provider")
	}

	releaseOnce.Do(func() { close(release) })
	readUntil(t, scanner, isDone)

	after := decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if after.PendingQuestion != nil {
		t.Errorf("pendingQuestion after answer = %+v, want nil", after.PendingQuestion)
	}
}

func TestProviderQuestionAnswerErrorRestoresPrompt(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Provider question retry",
		"cwd":   t.TempDir(),
	})

	var mu sync.Mutex
	failures := 1
	env.opencode.setAnswer(func(context.Context, string, string, provider.QuestionReply) error {
		mu.Lock()
		defer mu.Unlock()
		if failures > 0 {
			failures--
			return errors.New("upstream unavailable")
		}
		return nil
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	scanner := beginProviderQuestion(t, env, thread.ID, "frm_retry", release)

	answer := map[string]any{"cancelled": true}
	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/frm_retry", answer, "")
	if resp.StatusCode != http.StatusBadGateway {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("failed answer status = %d, want 502: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	detail := decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.PendingQuestion == nil || detail.PendingQuestion.ID != "frm_retry" {
		t.Fatalf("pendingQuestion after failure = %+v, want the prompt restored", detail.PendingQuestion)
	}

	resp = env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/frm_retry", answer, "")
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("retry status = %d, want 200: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	detail = decodeResponse[struct {
		PendingQuestion *provider.PendingQuestion `json:"pendingQuestion"`
	}](t, env.do(t, http.MethodGet, "/api/threads/"+thread.ID, nil, ""))
	if detail.PendingQuestion != nil {
		t.Errorf("pendingQuestion after retry = %+v, want nil", detail.PendingQuestion)
	}

	releaseOnce.Do(func() { close(release) })
	readUntil(t, scanner, isDone)
}

// A failed provider answer must not resurrect the prompt when the thread was
// deleted (or the server closed) while the provider call was in flight.
func TestProviderQuestionAnswerErrorAfterDeleteStaysGone(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Provider question gone",
		"cwd":   t.TempDir(),
	})

	env.opencode.setAnswer(func(context.Context, string, string, provider.QuestionReply) error {
		// The thread disappears while the provider call is in flight.
		env.server.mu.Lock()
		env.server.deleted[thread.ID] = struct{}{}
		env.server.mu.Unlock()
		return errors.New("upstream unavailable")
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	beginProviderQuestion(t, env, thread.ID, "frm_gone", release)

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/questions/frm_gone", map[string]any{"cancelled": true}, "")
	if resp.StatusCode != http.StatusBadGateway {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("failed answer status = %d, want 502: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	env.server.mu.Lock()
	st := env.server.questions[thread.ID]
	env.server.mu.Unlock()
	if st != nil {
		t.Fatalf("question restored for a deleted thread: %+v", st.pq)
	}
}

func TestProviderQuestionCancelForwardsCancelled(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Cancel provider question",
		"cwd":   t.TempDir(),
	})

	cancelled := make(chan provider.QuestionReply, 1)
	env.opencode.setAnswer(func(_ context.Context, _, questionID string, reply provider.QuestionReply) error {
		if questionID != "frm_cancel" {
			t.Errorf("AnswerQuestion questionID = %q, want frm_cancel", questionID)
		}
		cancelled <- reply
		return nil
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	scanner := beginProviderQuestion(t, env, thread.ID, "frm_cancel", release)

	resp := env.do(t, http.MethodPost, "/api/threads/"+thread.ID+"/cancel", nil, "")
	if resp.StatusCode != http.StatusAccepted {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("cancel status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case reply := <-cancelled:
		if !reply.Cancelled {
			t.Fatalf("forwarded reply = %+v, want cancelled", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel was not forwarded to the provider")
	}

	readUntil(t, scanner, isDone)

	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after cancel = %+v, want nil", pending)
	}
}

func TestDeleteThreadForwardsProviderQuestionCancel(t *testing.T) {
	env := newTestEnv(t, "")
	thread := env.createThread(t, map[string]any{
		"title": "Delete provider question",
		"cwd":   t.TempDir(),
	})

	cancelled := make(chan provider.QuestionReply, 1)
	env.opencode.setAnswer(func(context.Context, string, string, provider.QuestionReply) error {
		cancelled <- provider.QuestionReply{Cancelled: true}
		return nil
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	beginProviderQuestion(t, env, thread.ID, "frm_delete", release)

	resp := env.do(t, http.MethodDelete, "/api/threads/"+thread.ID, nil, "")
	if resp.StatusCode != http.StatusNoContent {
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("delete status = %d: %s", resp.StatusCode, payload)
	}
	resp.Body.Close()

	select {
	case reply := <-cancelled:
		if !reply.Cancelled {
			t.Fatalf("forwarded reply = %+v, want cancelled", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not cancel the provider question")
	}

	if pending := env.server.pendingQuestion(thread.ID); pending != nil {
		t.Errorf("pendingQuestion after delete = %+v, want nil", pending)
	}
}
