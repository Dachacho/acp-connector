package store

import (
	"fmt"
	"strings"
	"testing"
)

func FuzzHandoffDelta(f *testing.F) {
	// u/a append a question/reply, o/g hand off to OpenCode/Antigravity.
	f.Add("uauaoogguago")
	f.Add("oguogaugooug")
	f.Add("uaouaouaggg")
	f.Fuzz(func(t *testing.T, ops string) {
		s := newTestStore(t)
		id := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"}).ID
		providers := []string{ProviderOpenCode, ProviderACP}
		for _, p := range providers {
			if err := s.SetProviderSession(id, p, "session-"+p); err != nil {
				t.Fatal(err)
			}
		}
		var entries []string
		var synced [2]int
		active := 0
		handoff := func(i int) {
			t.Helper()
			p := providers[i]
			want := ""
			if unseen := entries[synced[i]:]; len(unseen) > 0 {
				want = handoffOpen + strings.Join(unseen, "\n") + "\n" + handoffClose
			}
			got, err := s.BuildDeltaHandoff(id, p, DefaultHandoffChars)
			if err != nil || got != want {
				t.Fatalf("%s from %d: got %q (%v), want %q", p, synced[i], got, err, want)
			}
			// Acknowledge successful delivery before asking for another delta.
			synced[i] = len(entries)
			if err := s.SetSyncedSeq(id, p, synced[i]); err != nil {
				t.Fatal(err)
			}
			th, err := s.GetThread(id)
			if err != nil {
				t.Fatal(err)
			}
			if cursors := [2]int{th.OpenCodeSyncedSeq, th.ACPSyncedSeq}; cursors != synced {
				t.Fatalf("cursors = %v, want %v", cursors, synced)
			}
			if repeat, err := s.BuildDeltaHandoff(id, p, DefaultHandoffChars); err != nil || repeat != "" {
				t.Fatalf("%s repeated delta = %q (%v)", p, repeat, err)
			}
		}
		// Bound SQLite work and keep the complete transcript within the rune budget.
		for _, op := range []byte(ops[:min(len(ops), 32)]) {
			switch op {
			case 'o', 'g':
				active = 0
				if op == 'g' {
					active = 1
				}
				handoff(active)
			default:
				role, text := RoleUser, "Review change"
				if op == 'a' || (op != 'u' && op%2 == 0) {
					role, text = RoleAssistant, "Reviewed change ✓"
				}
				content := fmt.Sprintf("%s #%d", text, len(entries)+1)
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: id, Role: role, Provider: providers[active], Content: content})
				entries = append(entries, "["+role+"] "+content)
			}
		}
		handoff(0)
		handoff(1)
	})
}
