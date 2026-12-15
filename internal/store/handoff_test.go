package store

import "testing"

func TestRenderHandoffEntrySubagentCard(t *testing.T) {
	running := `{"kind":"subagent","taskId":"task_1","title":"Audit","status":"running","summary":"partial"}`
	done := `{"kind":"subagent","taskId":"task_1","title":"Audit","status":"done","summary":"all good"}`
	tests := []struct {
		role, content, want string
	}{
		{RoleSystem, running, "[subagent] Audit (task_1): running"},
		{RoleSystem, done, "[subagent] Audit (task_1): done\nall good"},
		{RoleSystem, `{"kind":"subagent",broken`, `[system] {"kind":"subagent",broken`},
		{RoleSystem, "plain note", "[system] plain note"},
		{RoleUser, done, "[user] " + done},
	}
	for _, tc := range tests {
		if got := renderHandoffEntry(tc.role, tc.content); got != tc.want {
			t.Errorf("renderHandoffEntry(%s, %q) = %q, want %q", tc.role, tc.content, got, tc.want)
		}
	}
}
