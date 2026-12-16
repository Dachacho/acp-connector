package provider

import "strings"

// connectorSecretEnv names daemon-only credentials. Agent subprocesses never
// need them, and an agent that can read its environment could otherwise leak
// the connector's bearer token or the OpenCode basic-auth password.
var connectorSecretEnv = map[string]struct{}{
	"RAMEN_TOKEN":         {},
	"ACP_CONNECTOR_TOKEN": {}, // pre-rename name, still honoured
	"OPENCODE_PASSWORD":   {},
}

// sanitizedEnv returns env without connector-only secrets. Keys match exactly
// (the text before the first '='); every other entry is preserved in order.
func sanitizedEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if _, secret := connectorSecretEnv[key]; secret {
			continue
		}
		out = append(out, kv)
	}
	return out
}
