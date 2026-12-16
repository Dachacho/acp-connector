package provider

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestACPPermissionPrefersAllowOnceOverAllowAlways(t *testing.T) {
	conn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	prov.mu.Lock()
	prov.transport = conn.transport()
	prov.mu.Unlock()

	// allow_always is offered first; the daemon must still pick allow_once so
	// no permanent grant is written into the agent's settings.
	prov.handleServerRequest(nil, rpcMessage{
		ID:     json.RawMessage(`"perm-once"`),
		Method: "session/request_permission",
		Params: json.RawMessage(`{
			"sessionId":"sess-1",
			"options":[
				{"optionId":"always","name":"Always","kind":"allow_always"},
				{"optionId":"once","name":"Once","kind":"allow_once"},
				{"optionId":"deny","name":"Deny","kind":"reject_once"}
			]
		}`),
	})

	if got := permissionOutcomeOption(t, conn.next(t)); got != "once" {
		t.Errorf("permission optionId = %q, want once", got)
	}
}

func TestPreferredAllowOption(t *testing.T) {
	tests := []struct {
		name    string
		options []acpPermissionOption
		want    string
	}{
		{
			name: "allow_once beats earlier allow_always",
			options: []acpPermissionOption{
				{OptionID: "always", Kind: "allow_always"},
				{OptionID: "once", Kind: "allow_once"},
			},
			want: "once",
		},
		{
			name: "allow_always is used when it is the only allow option",
			options: []acpPermissionOption{
				{OptionID: "deny", Kind: "reject_once"},
				{OptionID: "always", Kind: "allow_always"},
			},
			want: "always",
		},
		{
			name: "blank allow_once id is skipped for allow_always",
			options: []acpPermissionOption{
				{OptionID: " ", Kind: "allow_once"},
				{OptionID: "always", Kind: "allow_always"},
			},
			want: "always",
		},
		{
			name: "no allow option falls back",
			options: []acpPermissionOption{
				{OptionID: "deny", Kind: "reject_always"},
			},
			want: "allow",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := preferredAllowOption(tt.options, "allow"); got != tt.want {
				t.Fatalf("preferredAllowOption = %q, want %q", got, tt.want)
			}
		})
	}
}

func permissionOutcomeOption(t *testing.T, reply rpcMessage) string {
	t.Helper()
	var result struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatalf("decode permission reply: %v", err)
	}
	if result.Outcome.Outcome != "selected" {
		t.Fatalf("permission outcome = %q, want selected", result.Outcome.Outcome)
	}
	return result.Outcome.OptionID
}

// A permission request read from an agent process that has since been reaped
// or restarted must not be answered on the new process: the request id is
// meaningless there and could resolve an unrelated pending request.
func TestACPServerRequestReplyDroppedForStaleProcess(t *testing.T) {
	oldConn := newFakeACPConn(t)
	newConn := newFakeACPConn(t)
	prov := NewACP(ACPConfig{
		CommandFactory: func() (*ACPTransport, error) { return newConn.transport(), nil },
		IdleTimeout:    time.Hour,
	})
	defer prov.Close()

	oldTransport := oldConn.transport()
	current := newConn.transport()
	prov.mu.Lock()
	prov.transport = current
	prov.mu.Unlock()

	if err := prov.writeTransport(context.Background(), oldTransport, map[string]any{"x": 1}); !errors.Is(err, errStaleTransport) {
		t.Fatalf("stale write err = %v, want errStaleTransport", err)
	}

	prov.handleServerRequest(oldTransport, rpcMessage{
		ID:     json.RawMessage(`"perm-stale"`),
		Method: "session/request_permission",
		Params: json.RawMessage(`{"sessionId":"sess-1","options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`),
	})
	// Writes on io.Pipe are synchronous, so a sentinel sent afterwards must be
	// the first thing the new process sees if the stale reply was dropped.
	if err := prov.writeTransport(context.Background(), current, map[string]any{"jsonrpc": "2.0", "method": "sentinel"}); err != nil {
		t.Fatalf("current write: %v", err)
	}
	if got := newConn.next(t); got.Method != "sentinel" {
		t.Fatalf("new process received %+v before sentinel; stale reply leaked", got)
	}
}
