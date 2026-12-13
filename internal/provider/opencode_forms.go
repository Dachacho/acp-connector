package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// openCodeForm mirrors Form.Info from the OpenCode v2 Form API.
type openCodeForm struct {
	ID        string              `json:"id"`
	SessionID string              `json:"sessionID"`
	Title     string              `json:"title"`
	Fields    []openCodeFormField `json:"fields"`
}

// openCodeFormField mirrors Form.Field.
type openCodeFormField struct {
	Key         string               `json:"key"`
	Title       string               `json:"title"`
	Description string               `json:"description"`
	Type        string               `json:"type"`
	Hidden      bool                 `json:"hidden"`
	Required    bool                 `json:"required"`
	Custom      bool                 `json:"custom"`
	Options     []openCodeFormOption `json:"options"`
}

// openCodeFormOption mirrors Form.Option.
type openCodeFormOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// openCodePendingForm is the in-memory form metadata AnswerQuestion needs. It
// stores the exact session id so an answer works on the first turn, before the
// orchestrator has persisted OpenCodeSessionID.
type openCodePendingForm struct {
	SessionID string
	Fields    []openCodePendingField
}

// openCodePendingField maps one visible form field to the question item shown
// in the UI and remembers how to turn a display label back into its wire value.
type openCodePendingField struct {
	Key       string
	Type      string
	Prompt    string
	Options   []string
	ByDisplay map[string]string
}

// AnswerQuestion implements QuestionResponder. It forwards the UI's answer for
// an OpenCode Form API prompt back to the server. The session id comes from the
// stored form when the caller does not have one yet (first turn), and display
// labels are mapped back to their wire option values.
func (o *OpenCodeProvider) AnswerQuestion(ctx context.Context, sessionID, questionID string, reply QuestionReply) error {
	o.mu.Lock()
	form, known := o.pendingForms[questionID]
	o.mu.Unlock()

	if sessionID == "" && known {
		sessionID = form.SessionID
	}
	if sessionID == "" {
		return fmt.Errorf("opencode: answer question %s: no session id", questionID)
	}
	path := "/api/session/" + url.PathEscape(sessionID) + "/form/" + url.PathEscape(questionID)

	if reply.Cancelled {
		err := o.request(ctx, http.MethodDelete, path, nil, nil)
		o.forgetPendingForm(questionID)
		return err
	}
	if !known {
		return fmt.Errorf("opencode: answer question %s: form is not pending", questionID)
	}

	body := map[string]any{"answer": openCodeAnswerFromReply(form.Fields, reply)}
	if err := o.request(ctx, http.MethodPost, path+"/reply", body, nil); err != nil {
		return err
	}
	o.forgetPendingForm(questionID)
	return nil
}

// cleanupActiveForms forgets every form a finished turn still had pending and
// tells the UI to dismiss them, so no popup outlives its turn.
func (o *OpenCodeProvider) cleanupActiveForms(threadID string, active map[string]struct{}, emit func(StreamEvent)) {
	if len(active) == 0 {
		return
	}
	o.mu.Lock()
	for id := range active {
		delete(o.pendingForms, id)
	}
	o.mu.Unlock()
	for id := range active {
		emit(StreamEvent{Type: EventQuestionResolved, ThreadID: threadID, ToolID: id})
	}
}

// forgetPendingForm drops a form's metadata after it was answered or cancelled.
func (o *OpenCodeProvider) forgetPendingForm(id string) {
	o.mu.Lock()
	delete(o.pendingForms, id)
	o.mu.Unlock()
}

// registerPendingForm snapshots one form for a later AnswerQuestion call and
// announces it to the UI. The live SSE path and reconnect recovery share it so
// both register identical state. Reports whether the form was announced.
func (o *OpenCodeProvider) registerPendingForm(threadID string, form *openCodeForm, active map[string]struct{}, emit func(StreamEvent)) bool {
	if form == nil || form.ID == "" {
		return false
	}
	items := openCodeQuestionItems(form)
	if len(items) == 0 {
		// Every field is hidden/external: nothing to ask.
		return false
	}
	pending := newOpenCodePendingForm(form)
	o.mu.Lock()
	o.pendingForms[form.ID] = pending
	o.mu.Unlock()
	active[form.ID] = struct{}{}
	emit(StreamEvent{
		Type:     EventQuestion,
		ThreadID: threadID,
		Question: &PendingQuestion{
			ID:        form.ID,
			ThreadID:  threadID,
			Questions: items,
			CreatedAt: time.Now().UnixMilli(),
		},
	})
	return true
}

// recoverPendingForms re-registers forms that were created while the SSE stream
// was down and therefore never reached the turn.
func (o *OpenCodeProvider) recoverPendingForms(ctx context.Context, sessionID, threadID string, active map[string]struct{}, emit func(StreamEvent)) {
	if sessionID == "" {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var payload struct {
		Data []openCodeForm `json:"data"`
	}
	if err := o.request(reqCtx, http.MethodGet, "/api/session/"+url.PathEscape(sessionID)+"/form", nil, &payload); err != nil {
		return
	}
	for i := range payload.Data {
		form := &payload.Data[i]
		if form.ID == "" {
			continue
		}
		if _, ok := active[form.ID]; ok {
			continue
		}
		if form.SessionID == "" {
			form.SessionID = sessionID
		}
		o.registerPendingForm(threadID, form, active, emit)
	}
}

// openCodeQuestionItems converts a form's visible fields into UI questions.
func openCodeQuestionItems(form *openCodeForm) []QuestionItem {
	items := make([]QuestionItem, 0, len(form.Fields))
	for _, field := range form.Fields {
		if field.Hidden || field.Type == "external" {
			continue
		}
		items = append(items, QuestionItem{
			Question:      openCodeFieldPrompt(form.Title, field),
			Options:       openCodeFieldOptions(field),
			IsMultiSelect: field.Type == "multiselect",
		})
	}
	return items
}

// openCodeFieldPrompt renders the text shown for one field.
func openCodeFieldPrompt(formTitle string, field openCodeFormField) string {
	title := strings.TrimSpace(field.Title)
	desc := strings.TrimSpace(field.Description)
	switch {
	case title != "" && desc != "" && title != desc:
		return title + " — " + desc
	case title != "":
		return title
	case desc != "":
		return desc
	case strings.TrimSpace(formTitle) != "":
		return strings.TrimSpace(formTitle)
	default:
		return field.Key
	}
}

// openCodeFieldOptions renders selectable options, synthesizing Yes/No for a
// boolean field without explicit options.
func openCodeFieldOptions(field openCodeFormField) []string {
	options := make([]string, 0, len(field.Options))
	for _, opt := range field.Options {
		label := strings.TrimSpace(opt.Label)
		if label == "" {
			label = strings.TrimSpace(opt.Value)
		}
		if label == "" {
			continue
		}
		if desc := strings.TrimSpace(opt.Description); desc != "" {
			label += " — " + desc
		}
		options = append(options, label)
	}
	if len(options) == 0 && field.Type == "boolean" {
		return []string{"Yes", "No"}
	}
	return options
}

// newOpenCodePendingForm snapshots the visible fields and their label->value
// mappings for a later AnswerQuestion call.
func newOpenCodePendingForm(form *openCodeForm) openCodePendingForm {
	pending := openCodePendingForm{SessionID: form.SessionID}
	for _, field := range form.Fields {
		if field.Hidden || field.Type == "external" {
			continue
		}
		pf := openCodePendingField{
			Key:       field.Key,
			Type:      field.Type,
			Prompt:    openCodeFieldPrompt(form.Title, field),
			Options:   openCodeFieldOptions(field),
			ByDisplay: make(map[string]string, len(field.Options)*3+2),
		}
		for _, opt := range field.Options {
			value := strings.TrimSpace(opt.Value)
			if value == "" {
				continue
			}
			pf.ByDisplay[value] = value
			label := strings.TrimSpace(opt.Label)
			if label == "" {
				continue
			}
			pf.ByDisplay[label] = value
			if desc := strings.TrimSpace(opt.Description); desc != "" {
				pf.ByDisplay[label+" — "+desc] = value
			}
		}
		if field.Type == "boolean" && len(field.Options) == 0 {
			pf.ByDisplay["Yes"] = "true"
			pf.ByDisplay["No"] = "false"
		}
		pending.Fields = append(pending.Fields, pf)
	}
	return pending
}

// openCodeAnswerFromReply maps the UI's display-level answers to the Form API's
// field-key/value answer object.
func openCodeAnswerFromReply(fields []openCodePendingField, reply QuestionReply) map[string]any {
	answer := make(map[string]any, len(reply.Answers))
	for i, ans := range reply.Answers {
		field, ok := matchOpenCodeField(fields, ans.Question, i, len(reply.Answers))
		if !ok {
			continue
		}
		value, ok := openCodeFieldValue(field, ans)
		if !ok {
			continue
		}
		answer[field.Key] = value
	}
	return answer
}

// matchOpenCodeField pairs an answer with its field. The UI echoes the prompt
// text; the key and a positional fallback keep older clients working.
func matchOpenCodeField(fields []openCodePendingField, question string, index, count int) (openCodePendingField, bool) {
	q := strings.TrimSpace(question)
	for _, field := range fields {
		if q != "" && (q == field.Prompt || q == field.Key) {
			return field, true
		}
	}
	if count == 1 && len(fields) == 1 {
		return fields[0], true
	}
	if count == len(fields) {
		return fields[index], true
	}
	return openCodePendingField{}, false
}

// openCodeFieldValue converts one UI answer to the JSON type the Form API
// expects for the field's type.
func openCodeFieldValue(field openCodePendingField, ans QuestionAnswer) (any, bool) {
	switch field.Type {
	case "multiselect":
		values := make([]string, 0, len(ans.Selected)+1)
		for _, selected := range ans.Selected {
			if value, ok := resolveOpenCodeOption(field, selected); ok && strings.TrimSpace(value) != "" {
				values = append(values, value)
			}
		}
		if other := strings.TrimSpace(ans.Other); other != "" {
			values = append(values, other)
		}
		if len(values) == 0 {
			return nil, false
		}
		return values, true
	case "boolean":
		if len(ans.Selected) == 0 {
			return nil, false
		}
		value, _ := resolveOpenCodeOption(field, ans.Selected[0])
		return parseOpenCodeBool(value)
	case "integer":
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		number, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, false
		}
		return number, true
	case "number":
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		number, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, false
		}
		return number, true
	default: // string
		raw := openCodeScalarAnswer(field, ans)
		if raw == "" {
			return nil, false
		}
		return raw, true
	}
}

// openCodeScalarAnswer returns the selected option value or the free-form text.
func openCodeScalarAnswer(field openCodePendingField, ans QuestionAnswer) string {
	for _, selected := range ans.Selected {
		if value, ok := resolveOpenCodeOption(field, selected); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(ans.Other)
}

// resolveOpenCodeOption maps a display label back to its wire option value.
func resolveOpenCodeOption(field openCodePendingField, selected string) (string, bool) {
	s := strings.TrimSpace(selected)
	if s == "" {
		return "", false
	}
	if value, ok := field.ByDisplay[s]; ok {
		return value, true
	}
	return s, true
}

func parseOpenCodeBool(raw string) (any, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "yes", "1", "on", "allow":
		return true, true
	case "false", "no", "0", "off", "deny":
		return false, true
	default:
		return nil, false
	}
}
