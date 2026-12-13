package httpapi

import (
	"strings"
	"unicode/utf8"
)

// --- text helpers -------------------------------------------------------

// truncateText keeps at most limit runes from the front. It scans only until
// the cut point instead of converting the whole string to runes.
func truncateText(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		// A string can never hold fewer bytes than runes.
		return text
	}
	if limit <= 3 {
		return text[:byteIndexAfterRunes(text, limit)]
	}
	return text[:byteIndexAfterRunes(text, limit-3)] + "..."
}

// truncateTail keeps the newest runes. A subagent card shows where the child
// ended up, so the tail is the useful part of a long summary.
func truncateTail(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	count := 0
	for i := len(text); i > 0; {
		_, size := utf8.DecodeLastRuneInString(text[:i])
		i -= size
		count++
		if count == limit {
			return text[i:]
		}
	}
	return text
}

// byteIndexAfterRunes returns the byte offset just past the first n runes.
func byteIndexAfterRunes(text string, n int) int {
	if n <= 0 {
		return 0
	}
	count := 0
	for i := range text {
		if count == n {
			return i
		}
		count++
	}
	return len(text)
}

func firstLine(text string) string {
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		return text[:idx]
	}
	return text
}
