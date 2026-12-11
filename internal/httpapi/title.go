package httpapi

import (
	"strings"
	"unicode"
)

const (
	// maxAutoTitleRunes is the soft budget for a derived thread title.
	maxAutoTitleRunes = 48
	// minTitleBreakRunes keeps truncation from producing a stub title; below
	// this we prefer an ellipsis over a very short word fragment.
	minTitleBreakRunes = 24
	// placeholderTitle is the API default until the first user message.
	placeholderTitle = "New thread"
)

// leadingTitleTrim is stripped from the first user message before it becomes a
// thread title (markdown headings, bullets, emphasis, quotes, punctuation).
const leadingTitleTrim = " \t\r\n#*`>_~-.,;:!?\"'"

// isPlaceholderTitle reports whether title is still unset, so the first user
// message may replace it.
func isPlaceholderTitle(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "new thread", "untitled":
		return true
	}
	return false
}

// deriveTitle turns the first user message into a short sidebar title:
// whitespace collapses to single spaces, leading markdown/punctuation is
// dropped, and long text is cut at a word boundary with an ellipsis.
func deriveTitle(message string) string {
	title := strings.Join(strings.Fields(message), " ")
	title = strings.TrimSpace(strings.TrimLeft(title, leadingTitleTrim))
	if title == "" {
		return ""
	}

	runes := []rune(title)
	if len(runes) <= maxAutoTitleRunes {
		return title
	}

	cut := maxAutoTitleRunes
	for i := maxAutoTitleRunes - 1; i >= minTitleBreakRunes; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	shortened := strings.TrimRight(strings.TrimSpace(string(runes[:cut])), leadingTitleTrim)
	if shortened == "" {
		return string(runes[:maxAutoTitleRunes]) + "…"
	}
	return shortened + "…"
}
