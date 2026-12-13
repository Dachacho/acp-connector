package provider

import (
	"encoding/json"
	"sort"
	"strings"
)

// splitNativeSubagentToolID splits a `<subagent-uuid>:<call-id>` tool id. The
// left side must be a UUID or a subagent already registered on this turn, so a
// normal tool id that happens to contain a colon is never swallowed.
func (t *acpTurn) splitNativeSubagentToolID(toolCallID string) (subID, callID string, ok bool) {
	id := strings.TrimSpace(toolCallID)
	idx := strings.IndexByte(id, ':')
	if idx <= 0 || idx >= len(id)-1 {
		return "", "", false
	}
	left, right := id[:idx], id[idx+1:]
	if isUUID(left) {
		return left, right, true
	}
	if _, tracked := t.nativeSubagents[left]; tracked {
		return left, right, true
	}
	return "", "", false
}

// ensureNativeSubagent lazily registers a native subagent. Prefixed tool calls
// can arrive before invoke_subagent completes (and reports the UUID), so the
// fallback title is upgraded when the real Role/TypeName arrives.
func (t *acpTurn) ensureNativeSubagent(subID string) *nativeSubagent {
	if t.nativeSubagents == nil {
		t.nativeSubagents = make(map[string]*nativeSubagent)
	}
	sub := t.nativeSubagents[subID]
	if sub == nil {
		sub = &nativeSubagent{title: "Subagent", status: "running"}
		t.nativeSubagents[subID] = sub
	}
	return sub
}

func (t *acpTurn) handleInvokeSubagent(u acpUpdatePayload) {
	id := strings.TrimSpace(u.ToolCallID)
	invoke := t.invokes[id]
	if invoke == nil {
		invoke = &nativeSubagentInvoke{}
		t.invokes[id] = invoke
	}
	if role := argString(u.Args, "Role", "role"); role != "" {
		invoke.role = role
	}
	if typeName := argString(u.Args, "TypeName", "typeName", "type_name"); typeName != "" {
		invoke.typeName = typeName
	}
	if prompt := argString(u.Args, "Prompt", "prompt"); prompt != "" {
		invoke.prompt = prompt
	}

	terminal := u.Status == "completed" || u.Status == "failed"
	if !terminal {
		// The invocation itself is represented by the subagent card once it
		// completes; never emit a flat parent tool row for it.
		return
	}

	// A failed invocation has no subagent to group, and one without a
	// conversation id has nothing to group under; keep a normal parent tool row
	// so the turn still shows what happened.
	subID := ""
	if u.Status != "failed" {
		subID = extractSubagentUUID(acpToolOutput(u))
	}
	if subID == "" {
		if !t.toolStarted[id] {
			t.startTool(u)
		}
		t.finishTool(u)
		return
	}

	sub := t.ensureNativeSubagent(subID)
	if title := firstNonEmpty(invoke.role, invoke.typeName, "Subagent"); title != "Subagent" {
		sub.title = title
	}
	t.emit(StreamEvent{
		Type:     EventSubagent,
		ThreadID: t.threadID,
		ToolID:   subID,
		ToolName: sub.title,
		Status:   sub.status,
		Summary:  truncate(oneLine(invoke.prompt), 160),
		Native:   true,
	})
}

// handleNativeSubagentTool surfaces one prefixed child tool call as a
// subagent_update. It deliberately never emits EventToolStart/EventToolEnd:
// those belong only to the parent's own flat tool list.
func (t *acpTurn) handleNativeSubagentTool(u acpUpdatePayload, subID, callID, name string) {
	sub := t.ensureNativeSubagent(subID)
	fullID := strings.TrimSpace(u.ToolCallID)
	terminal := u.Status == "completed" || u.Status == "failed"

	summary := acpArgsSummary(u.Args)
	if summary == "" {
		summary = truncate(oneLine(u.Title), 160)
	}
	output := ""
	if terminal {
		// A finished call is described by its output, which is more useful than
		// the invocation arguments.
		output = acpToolOutput(u)
		if finishSummary := truncate(oneLine(output), 200); finishSummary != "" {
			summary = finishSummary
		}
	}

	if summary != "" {
		t.toolSummary[fullID] = summary
	}

	status := strings.TrimSpace(u.Status)
	if status == "" {
		status = "running"
	}
	eventSummary := name
	if summary != "" {
		eventSummary = truncate(name+": "+summary, 200)
	}
	sub.summary = eventSummary

	t.emit(StreamEvent{
		Type:     EventSubagent,
		ThreadID: t.threadID,
		ToolID:   subID,
		ToolName: sub.title,
		Status:   sub.status,
		Summary:  eventSummary,
		Native:   true,
		SubagentTool: &SubagentToolUpdate{
			ID:      callID,
			Name:    name,
			Status:  status,
			Summary: summary,
		},
	})

	if terminal {
		line := oneLine(output)
		if line == "" {
			line = t.toolSummary[fullID]
		}
		if line == "" {
			line = summary
		}
		if line == "" {
			line = "no output"
		}
		t.summaries = append(t.summaries, truncate(sub.title+" · "+name+": "+line, 200))
	}
}

// handleManageSubagents applies kill/kill_all once the management call
// completes, so a killed native subagent never stays running in the UI.
func (t *acpTurn) handleManageSubagents(u acpUpdatePayload) {
	action := strings.ToLower(strings.TrimSpace(argString(u.Args, "Action", "action")))
	if action != "kill" && action != "kill_all" {
		return
	}
	target := argString(u.Args,
		"SubagentId", "subagentId", "subagent_id",
		"ConversationId", "conversationId", "conversation_id",
		"Target", "target", "Id", "id",
	)
	for _, id := range t.nativeSubagentIDs() {
		sub := t.nativeSubagents[id]
		if sub.status != "running" {
			continue
		}
		if action == "kill" && target != "" &&
			!strings.EqualFold(target, id) && !strings.EqualFold(target, sub.title) {
			continue
		}
		sub.status = "cancelled"
		t.emit(StreamEvent{
			Type:     EventSubagent,
			ThreadID: t.threadID,
			ToolID:   id,
			ToolName: sub.title,
			Status:   "cancelled",
			Native:   true,
		})
	}
}

// finalizeSubagents closes out every still-running native subagent so a clean,
// cancelled, or failed turn never leaves a subagent card stuck on running.
func (t *acpTurn) finalizeSubagents(finalStatus string) {
	if len(t.nativeSubagents) == 0 {
		return
	}
	for _, id := range t.nativeSubagentIDs() {
		sub := t.nativeSubagents[id]
		if sub.status != "running" {
			continue
		}
		sub.status = finalStatus
		t.emit(StreamEvent{
			Type:     EventSubagent,
			ThreadID: t.threadID,
			ToolID:   id,
			ToolName: sub.title,
			Status:   finalStatus,
			Summary:  sub.summary,
			Native:   true,
		})
	}
}

// nativeSubagentIDs returns the registered UUIDs in deterministic order.
func (t *acpTurn) nativeSubagentIDs() []string {
	ids := make([]string, 0, len(t.nativeSubagents))
	for id := range t.nativeSubagents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func isInvokeSubagentTool(name string) bool {
	return strings.Contains(strings.ToLower(name), "invoke_subagent")
}

func isManageSubagentsTool(name string) bool {
	return strings.Contains(strings.ToLower(name), "manage_subagents")
}

// argString returns the first non-empty string argument among keys.
func argString(args map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := args[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// isUUID reports whether s is exactly a 36-character 8-4-4-4-12 hex UUID.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func isHexOrDash(c byte) bool {
	return c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// extractSubagentUUID finds the subagent conversation id in tool output. ACP
// agents return JSON with conversationId/conversation_id; some builds only
// mention the UUID in prose, so fall back to a boundary-checked scan.
func extractSubagentUUID(output string) string {
	text := strings.TrimSpace(output)
	if text == "" {
		return ""
	}
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err == nil {
			if id := findConversationID(parsed); id != "" {
				return id
			}
		}
	}
	for i := 0; i+36 <= len(text); i++ {
		if !isUUID(text[i : i+36]) {
			continue
		}
		beforeOK := i == 0 || !isHexOrDash(text[i-1])
		afterOK := i+36 == len(text) || !isHexOrDash(text[i+36])
		if beforeOK && afterOK {
			return text[i : i+36]
		}
	}
	return ""
}

// findConversationID walks decoded JSON looking for a conversationId value.
func findConversationID(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch strings.ToLower(key) {
			case "conversationid", "conversation_id":
				if id, ok := child.(string); ok && isUUID(strings.TrimSpace(id)) {
					return strings.TrimSpace(id)
				}
			}
		}
		for _, child := range typed {
			if id := findConversationID(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range typed {
			if id := findConversationID(child); id != "" {
				return id
			}
		}
	}
	return ""
}
