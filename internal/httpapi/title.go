package httpapi

import (
	"regexp"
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

var titleListMarker = regexp.MustCompile(`^(?:[0-9]+[.)]|[+])(?:\s+|$)`)

// deriveTitle uses the first meaningful line of the first user message:
// whitespace collapses to single spaces, leading markdown/punctuation is
// dropped, and long text is cut at a word boundary with an ellipsis.
func deriveTitle(message string) string {
	var title string
	for line := range strings.Lines(message) {
		line = strings.TrimLeft(strings.TrimSpace(line), leadingTitleTrim)
		line = titleListMarker.ReplaceAllString(line, "")
		line = strings.ReplaceAll(strings.ReplaceAll(line, "**", ""), "`", "")
		title = strings.Join(strings.Fields(line), " ")
		if title != "" {
			break
		}
	}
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
