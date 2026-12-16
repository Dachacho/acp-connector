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

// assertNoClientFSOrTerminal checks that initialize does not claim the client
// fs/* or terminal/* methods, which handleServerRequest answers with -32601.
func assertNoClientFSOrTerminal(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var caps struct {
		FS *struct {
			ReadTextFile  *bool `json:"readTextFile"`
			WriteTextFile *bool `json:"writeTextFile"`
		} `json:"fs"`
		Terminal *bool `json:"terminal"`
	}
	if err := json.Unmarshal(raw, &caps); err != nil {
		t.Fatalf("decode clientCapabilities %s: %v", raw, err)
	}
	if caps.FS == nil || caps.FS.ReadTextFile == nil || caps.FS.WriteTextFile == nil || caps.Terminal == nil {
		t.Fatalf("clientCapabilities = %s, want explicit fs.readTextFile, fs.writeTextFile and terminal", raw)
	}
	if *caps.FS.ReadTextFile || *caps.FS.WriteTextFile || *caps.Terminal {
		t.Fatalf("clientCapabilities = %s, want fs and terminal false (not implemented)", raw)
	}
}

func TestACPInitializeDoesNotAdvertiseUnimplementedClientMethods(t *testing.T) {
	raw, err := json.Marshal(initializeParams())
	if err != nil {
		t.Fatalf("marshal initialize params: %v", err)
	}
	var params struct {
		ClientCapabilities json.RawMessage `json:"clientCapabilities"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("decode initialize params: %v", err)
	}
	assertNoClientFSOrTerminal(t, params.ClientCapabilities)
}

// Every server->client request other than session/request_permission,
// including the fs/* and terminal/* methods we do not advertise, gets an
// immediate -32601 so the agent never waits on a reply.
func TestACPUnknownServerRequestsGetMethodNotFound(t *testing.T) {
	methods := []string{
		"fs/read_text_file",
		"fs/write_text_file",
		"terminal/create",
		"terminal/output",
		"terminal/kill",
		"some/unknown_method",
	}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			conn := newFakeACPConn(t)
			prov := NewACP(ACPConfig{
				CommandFactory: func() (*ACPTransport, error) { return conn.transport(), nil },
				IdleTimeout:    time.Hour,
			})
			defer prov.Close()
			prov.mu.Lock()
			prov.transport = conn.transport()
			prov.mu.Unlock()

			prov.handleServerRequest(nil, rpcMessage{
				ID:     json.RawMessage(`7`),
				Method: method,
				Params: json.RawMessage(`{"sessionId":"sess-1"}`),
			})

			reply := conn.next(t)
			if string(reply.ID) != "7" {
				t.Errorf("reply id = %s, want 7", reply.ID)
			}
			if reply.Error == nil || reply.Error.Code != -32601 {
				t.Fatalf("reply = %+v, want error -32601", reply)
			}
			if len(reply.Result) != 0 {
				t.Errorf("reply result = %s, want none", reply.Result)
			}
		})
	}
}
