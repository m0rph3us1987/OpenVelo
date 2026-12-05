package ctxengine

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Clamping limits for tool output entering the context window.
const (
	MaxLines     = 100
	MaxBytes     = 16 * 1024
	HeadLines    = 30
	TailLines    = 70
	MaxLineBytes = 2000
)

// Clamp limits tool output to MaxLines / MaxBytes. Oversized output keeps the
// first HeadLines and last TailLines lines (so trailing stack traces and
// error summaries stay visible) with a truncation marker in between.
func Clamp(s string) string {
	return ClampTo(s, MaxLines, MaxBytes, HeadLines, TailLines)
}

// ClampTo is Clamp with explicit limits.
func ClampTo(s string, maxLines, maxBytes, head, tail int) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= maxBytes && strings.Count(s, "\n") < maxLines && !hasLongLine(s) {
		return s
	}

	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if len(l) > MaxLineBytes {
			lines[i] = cutRunes(l, MaxLineBytes) + fmt.Sprintf(" … [line truncated, %d bytes total]", len(l))
		}
	}

	if len(lines) > maxLines {
		omitted := len(lines) - head - tail
		out := make([]string, 0, head+tail+1)
		out = append(out, lines[:head]...)
		out = append(out, fmt.Sprintf("\n... [Truncated %d lines of output] ...\n", omitted))
		out = append(out, lines[len(lines)-tail:]...)
		lines = out
	}

	res := strings.Join(lines, "\n")
	if len(res) <= maxBytes {
		return res
	}

	// Still too many bytes (very wide lines): keep a head/tail byte window in
	// the same 30/70 proportion, cut at line boundaries.
	headBudget := maxBytes * head / (head + tail)
	tailBudget := maxBytes - headBudget
	h := res[:headBudget]
	if i := strings.LastIndexByte(h, '\n'); i > 0 {
		h = h[:i]
	}
	t := res[len(res)-tailBudget:]
	if i := strings.IndexByte(t, '\n'); i >= 0 && i < len(t)-1 {
		t = t[i+1:]
	}
	omitted := strings.Count(res, "\n") - strings.Count(h, "\n") - strings.Count(t, "\n")
	return h + fmt.Sprintf("\n... [Truncated %d lines / %d bytes of output] ...\n", omitted, len(res)-len(h)-len(t)) + t
}

func hasLongLine(s string) bool {
	if len(s) <= MaxLineBytes {
		return false
	}
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i-start > MaxLineBytes {
				return true
			}
			start = i + 1
		}
	}
	return len(s)-start > MaxLineBytes
}

// cutRunes cuts s to at most n bytes without splitting a UTF-8 sequence.
func cutRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
