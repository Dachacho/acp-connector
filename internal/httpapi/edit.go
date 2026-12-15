package httpapi

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/Dachacho/acp-connector/internal/provider"
	"github.com/Dachacho/acp-connector/internal/store"
)

type editMessageRequest struct {
	ModelMentions       []provider.ModelMention `json:"modelMentions"`
	Revert              bool                    `json:"revert"`
	CheckpointID        string                  `json:"checkpoint_id"`
	Content             string                  `json:"content"`
	Provider            string                  `json:"provider"`
	ActiveProvider      string                  `json:"active_provider"`
	ActiveProviderCamel string                  `json:"activeProvider"`
	Model               string                  `json:"model"`
	ActiveModel         string                  `json:"active_model"`
	ActiveModelCamel    string                  `json:"activeModel"`
	Attachments         []attachmentInput       `json:"attachments"`
}

// handleEditMessage implements POST /api/threads/{id}/messages/{mid}/edit.
// It truncates the target user message and everything after it, clears every
// cached provider session so the next turn seeds a fresh session from the
// surviving transcript, then launches the edited prompt through the shared
// send pipeline.
func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	messageID := r.PathValue("mid")

	var req editMessageRequest
	if err := decodeJSONLimit(w, r, &req, maxSendMessageBody); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	content := strings.TrimSpace(req.Content)
	hasNewAttachments := len(req.Attachments) > 0

	thread, err := s.store.GetThread(id)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	if s.isClosed() {
		writeError(w, http.StatusServiceUnavailable, errServerClosed.Error())
		return
	}

	s.mu.Lock()
	active := s.turns[id]
	closed := s.closed
	s.mu.Unlock()
	if closed {
		writeError(w, http.StatusServiceUnavailable, errServerClosed.Error())
		return
	}
	if active != nil {
		active.mu.Lock()
		mirrored := active.snap.Mirrored
		active.mu.Unlock()
		if mirrored {
			writeError(w, http.StatusConflict, "cannot edit a mirrored turn")
		} else {
			writeError(w, http.StatusConflict, errTurnRunning.Error())
		}
		return
	}

	providerName := firstNonEmpty(req.Provider, req.ActiveProvider, req.ActiveProviderCamel, thread.ActiveProvider)
	if !s.knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	model := firstNonEmpty(req.Model, req.ActiveModel, req.ActiveModelCamel)
	providerName, model = s.resolveThreadProviderModel(thread, providerName, model)
	if s.providers[providerName] == nil {
		writeError(w, http.StatusServiceUnavailable, "provider unavailable: "+providerName)
		return
	}

	target, err := s.store.GetMessage(id, messageID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if target.Role != store.RoleUser {
		writeError(w, http.StatusBadRequest, "only user messages can be edited")
		return
	}

	if err := s.store.CheckLatestUser(id, messageID); err != nil {
		if errors.Is(err, store.ErrNotLatestUser) {
			writeError(w, 409, err.Error())
		} else {
			writeError(w, 500, err.Error())
		}
		return
	}

	var newAttachments []store.Attachment
	if hasNewAttachments {
		newAttachments, err = s.persistAttachments(id, req.Attachments)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	keepNewFiles := false
	defer func() {
		if !keepNewFiles {
			s.removeAttachmentFiles(newAttachments)
		}
	}()

	preserveAttachments := !hasNewAttachments
	var reattach []store.Attachment
	if preserveAttachments {
		reattach = target.Attachments
	} else {
		reattach = newAttachments
	}
	if content == "" && len(reattach) == 0 {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}

	ctx, turn, err := s.beginTurn(id, providerName, model)
	if err != nil {
		switch {
		case errors.Is(err, errTurnRunning):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, errServerClosed):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	// Reserve first: beginTurn itself takes the gate for reading.
	if req.Revert && !s.restoreCheckpoint(w, id, req.CheckpointID, target, turn) {
		s.endTurn(id, turn)
		return
	}

	deletedAttachments, keptAttachments, err := s.store.TruncateMessagesFrom(id, messageID)
	if err != nil {
		s.endTurn(id, turn)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "message not found")
		case errors.Is(err, store.ErrNotLatestUser):
			writeError(w, 409, err.Error())
		case errors.Is(err, store.ErrNotUserMessage):
			writeError(w, http.StatusBadRequest, "only user messages can be edited")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	if preserveAttachments {
		reattach = keptAttachments
	}

	// Tell every open tab to reload the truncated transcript once the new user
	// message is persisted, before the provider starts streaming.
	beforeRun := func() {
		s.hubFor(id).publish(provider.StreamEvent{
			Type:     provider.EventSnapshotRequired,
			ThreadID: id,
			Summary:  "edit",
		})
	}

	userMsg, newTitle, launchErr := s.launchReservedPrompt(ctx, turn, thread, providerName, model, content, reattach, "", beforeRun, req.ModelMentions)
	persisted := launchErr == nil || userMsg.ID != ""
	if persisted {
		if len(newAttachments) > 0 {
			keepNewFiles = true
		}
		used := make(map[string]struct{}, len(userMsg.Attachments))
		for _, att := range userMsg.Attachments {
			used[att.ID] = struct{}{}
		}
		orphaned := make([]store.Attachment, 0, len(deletedAttachments))
		for _, att := range deletedAttachments {
			if _, ok := used[att.ID]; !ok {
				orphaned = append(orphaned, att)
			}
		}
		s.removeAttachmentFiles(orphaned)
	} else {
		s.removeAttachmentFiles(deletedAttachments)
	}

	if launchErr != nil {
		if errors.Is(launchErr, errServerClosed) {
			writeError(w, http.StatusServiceUnavailable, launchErr.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, launchErr.Error())
		return
	}

	response := map[string]any{
		"message": userMsg,
		"status":  "running",
	}
	if newTitle != "" {
		response["title"] = newTitle
	}
	writeJSON(w, http.StatusAccepted, response)
}
