package store

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHandoffPinsFirstUserMessage(t *testing.T) {
	filler := strings.Repeat("x", 300)

	tests := []struct {
		name         string
		task         string
		maxChars     int
		fillers      int
		wantPinned   bool
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "keeps the original task when middle messages are dropped",
			task:         "ORIGINAL TASK: fix the login bug",
			maxChars:     1200,
			fillers:      10,
			wantPinned:   true,
			wantContains: []string{"ORIGINAL TASK", "[...earlier context truncated]", "newest-answer"},
		},
		{
			name:         "clips an oversized task to a quarter of the budget",
			task:         "BIG TASK " + strings.Repeat("y", 2000),
			maxChars:     1200,
			fillers:      10,
			wantPinned:   true,
			wantContains: []string{"BIG TASK", "…", "newest-answer"},
		},
		{
			name:         "no pin when everything fits",
			task:         "ORIGINAL TASK",
			maxChars:     DefaultHandoffChars,
			fillers:      3,
			wantContains: []string{"ORIGINAL TASK"},
			wantMissing:  []string{"[...earlier context truncated]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
			mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleUser, Content: tt.task})
			for range tt.fillers {
				mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: filler})
			}
			mustAppendMessage(t, s, AppendMessageParams{ThreadID: th.ID, Role: RoleAssistant, Content: "newest-answer"})

			report, err := s.PreviewDeltaHandoff(th.ID, ProviderOpenCode, tt.maxChars)
			if err != nil {
				t.Fatalf("PreviewDeltaHandoff() error = %v", err)
			}
			got := report.Text
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("handoff missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range tt.wantMissing {
				if strings.Contains(got, unwanted) {
					t.Errorf("handoff unexpectedly contains %q", unwanted)
				}
			}
			if report.AnchorPinned != tt.wantPinned {
				t.Errorf("AnchorPinned = %v, want %v", report.AnchorPinned, tt.wantPinned)
			}
			if n := utf8.RuneCountInString(got); n > tt.maxChars || n != report.Chars {
				t.Errorf("runes = %d, Chars = %d, cap = %d", n, report.Chars, tt.maxChars)
			}
			if tt.wantPinned {
				if strings.Index(got, "TASK") > strings.Index(got, "[...earlier context truncated]") {
					t.Errorf("anchor must precede the truncation marker:\n%s", got)
				}
			}
			total := tt.fillers + 2
			if report.Total != total || report.Included+report.Dropped != total {
				t.Errorf("Total=%d Included=%d Dropped=%d, want total %d", report.Total, report.Included, report.Dropped, total)
			}
			if tt.wantPinned && report.Dropped == 0 {
				t.Errorf("Dropped = 0, want > 0 when truncated")
			}
			if report.Mode != "fresh" {
				t.Errorf("Mode = %q, want fresh", report.Mode)
			}
			if report.ApproxTokens <= 0 {
				t.Errorf("ApproxTokens = %d, want > 0", report.ApproxTokens)
			}
			// The send path must render exactly what the preview showed.
			sent, err := s.BuildDeltaHandoff(th.ID, ProviderOpenCode, tt.maxChars)
			if err != nil || sent != got {
				t.Errorf("BuildDeltaHandoff() differs from preview (err=%v)", err)
			}
		})
	}
}

func TestPreviewDeltaHandoffModes(t *testing.T) {
	s := newTestStore(t)
	th := mustCreateThread(t, s, CreateThreadParams{CWD: "/work"})
	seedTranscript(t, s, th.ID)

	empty, err := s.PreviewDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil || empty.Mode != "fresh" || empty.Total != 3 || empty.Included != 3 || empty.Dropped != 0 {
		t.Fatalf("fresh preview = %+v, err = %v", empty, err)
	}

	if err := s.SetProviderSession(th.ID, ProviderOpenCode, "ses_1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSyncedSeq(th.ID, ProviderOpenCode, 3); err != nil {
		t.Fatal(err)
	}
	warm, err := s.PreviewDeltaHandoff(th.ID, ProviderOpenCode, 0)
	if err != nil || warm.Mode != "delta" || warm.Total != 0 || warm.Text != "" {
		t.Fatalf("up-to-date preview = %+v, err = %v", warm, err)
	}
}
