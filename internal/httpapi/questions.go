package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/mcp"
	"github.com/Dachacho/acp-connector/internal/provider"
)

// pendingQuestionState is one ask_question tool call waiting for the UI.
type pendingQuestionState struct {
	pq       provider.PendingQuestion
	answerCh chan mcp.AskQuestionResult
	once     sync.Once
	resolved sync.Once
}

// deliverQuestionResult hands res to the waiting tool call at most once.
func deliverQuestionResult(q *pendingQuestionState, res mcp.AskQuestionResult) {
	if q == nil {
		return
	}
	q.once.Do(func() {
		q.answerCh <- res
	})
}

// resolveQuestion publishes question_resolved at most once, so a superseded
// prompt cannot emit a late resolution after the prompt that replaced it.
func (s *Server) resolveQuestion(q *pendingQuestionState) {
	if q == nil {
		return
	}
	q.resolved.Do(func() {
		s.hubFor(q.pq.ThreadID).publish(provider.StreamEvent{
			Type:     provider.EventQuestionResolved,
			ThreadID: q.pq.ThreadID,
			ToolID:   q.pq.ID,
		})
	})
}

// AskQuestion implements mcp.QuestionAsker. It publishes the prompt on the
// thread's SSE stream and blocks until the UI answers, the turn is cancelled,
// or the server shuts down.
func (s *Server) AskQuestion(ctx context.Context, req mcp.AskQuestionRequest) (mcp.AskQuestionResult, error) {
	if req.ParentThreadID == "" {
		return mcp.AskQuestionResult{}, errors.New("parentThreadId is required")
	}
	if len(req.Questions) == 0 {
		return mcp.AskQuestionResult{}, errors.New("at least one question is required")
	}

	// A typo or a deleted thread must fail fast instead of registering a
	// prompt that nothing can answer.
	s.mu.Lock()
	closed := s.closed
	_, gone := s.deleted[req.ParentThreadID]
	s.mu.Unlock()
	if closed {
		return mcp.AskQuestionResult{Cancelled: true}, errServerClosed
	}
	if gone {
		return mcp.AskQuestionResult{Cancelled: true}, errThreadDeleted
	}
	if _, err := s.store.GetThread(req.ParentThreadID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return mcp.AskQuestionResult{Cancelled: true}, fmt.Errorf("thread not found: %s", req.ParentThreadID)
		}
		return mcp.AskQuestionResult{}, err
	}

	items := make([]provider.QuestionItem, 0, len(req.Questions))
	for _, item := range req.Questions {
		items = append(items, provider.QuestionItem{
			Question:      item.Question,
			Options:       append([]string(nil), item.Options...),
			IsMultiSelect: item.IsMultiSelect,
		})
	}

	pq := provider.PendingQuestion{
		ID:        "q_" + shortID(),
		ThreadID:  req.ParentThreadID,
		Questions: items,
		CreatedAt: time.Now().UnixMilli(),
	}
	st := &pendingQuestionState{
		pq:       pq,
		answerCh: make(chan mcp.AskQuestionResult, 1),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return mcp.AskQuestionResult{Cancelled: true}, errServerClosed
	}
	if _, gone := s.deleted[req.ParentThreadID]; gone {
		// A DELETE that already committed must not let the tool wedge in
		// s.questions: nothing would ever answer it.
		s.mu.Unlock()
		return mcp.AskQuestionResult{Cancelled: true}, errThreadDeleted
	}
	superseded := s.questions[req.ParentThreadID]
	s.questions[req.ParentThreadID] = st
	s.mu.Unlock()

	if superseded != nil {
		// A newer prompt supersedes the one still waiting for this thread.
		// Resolve the old prompt before announcing the new one so the client
		// never sees a resolution after its replacement.
		deliverQuestionResult(superseded, mcp.AskQuestionResult{Cancelled: true})
		s.resolveQuestion(superseded)
	}

	pqCopy := pq
	pqCopy.Questions = append([]provider.QuestionItem(nil), pq.Questions...)
	s.hubFor(req.ParentThreadID).publish(provider.StreamEvent{
		Type:     provider.EventQuestion,
		ThreadID: req.ParentThreadID,
		Question: &pqCopy,
	})

	defer func() {
		s.mu.Lock()
		if s.questions[req.ParentThreadID] == st {
			delete(s.questions, req.ParentThreadID)
		}
		s.mu.Unlock()
		s.resolveQuestion(st)
	}()

	select {
	case res := <-st.answerCh:
		if err := ctx.Err(); err != nil {
			return mcp.AskQuestionResult{Cancelled: true}, err
		}
		return res, nil
	case <-ctx.Done():
		return mcp.AskQuestionResult{Cancelled: true}, ctx.Err()
	}
}

// pendingQuestion returns a copy of the unanswered prompt for a thread, if any.
func (s *Server) pendingQuestion(threadID string) *provider.PendingQuestion {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.questions[threadID]
	if st == nil {
		return nil
	}
	pq := st.pq
	pq.Questions = append([]provider.QuestionItem(nil), st.pq.Questions...)
	return &pq
}

// cancelPendingQuestion removes and unblocks an ask_question call. AskQuestion's
// defer publishes question_resolved once the waiter observes the cancellation.
func (s *Server) cancelPendingQuestion(threadID string) {
	s.mu.Lock()
	st := s.questions[threadID]
	delete(s.questions, threadID)
	s.mu.Unlock()
	deliverQuestionResult(st, mcp.AskQuestionResult{Cancelled: true})
}

// --- HTTP ----------------------------------------------------------------

// validQuestionAnswer reports whether an answer payload says something: either
// an explicit cancellation or at least one answer that selects an option or
// fills in the free-form "other" field. A bare `{}` or `{"answers":[]}` is not
// an answer and must not resolve the pending question.
func validQuestionAnswer(res mcp.AskQuestionResult) bool {
	if res.Cancelled {
		return true
	}
	if len(res.Answers) == 0 {
		return false
	}
	for _, answer := range res.Answers {
		if strings.TrimSpace(answer.Question) == "" {
			return false
		}
		chosen := strings.TrimSpace(answer.Other) != ""
		for _, option := range answer.Selected {
			if strings.TrimSpace(option) != "" {
				chosen = true
				break
			}
		}
		if !chosen {
			return false
		}
	}
	return true
}

// handleAnswerQuestion delivers the UI's answer to one pending question.
func (s *Server) handleAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")

	var res mcp.AskQuestionResult
	if err := decodeJSON(w, r, &res); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validQuestionAnswer(res) {
		writeError(w, http.StatusBadRequest, "an answer or cancellation is required")
		return
	}

	// Claim the question in the same critical section that verifies its id:
	// exactly one concurrent answer can find and remove the pending state, so
	// the loser gets a 404 instead of delivering a second result.
	s.mu.Lock()
	st := s.questions[id]
	if st == nil || st.pq.ID != qid {
		s.mu.Unlock()
		writeError(w, http.StatusNotFound, "question not found")
		return
	}
	delete(s.questions, id)
	s.mu.Unlock()

	deliverQuestionResult(st, res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Compile-time contract: the HTTP server can answer MCP ask_question calls.
var _ mcp.QuestionAsker = (*Server)(nil)
