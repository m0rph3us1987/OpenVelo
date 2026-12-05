package orchestrator

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"agent-cli/internal/events"
)

// UI renders agent activity to the terminal and, when Events is set, also
// publishes it as structured events (for the SSE stream).
type UI struct {
	Out     io.Writer
	Color   bool
	Verbose bool
	// ShowReasoning prints the model's reasoning (thinking) text, dimmed and
	// marked, so the job log shows what the model said and not only the tool
	// calls it made.
	ShowReasoning bool
	Events        *events.Bus // nil = terminal only
	Agent         string      // label in events: "coordinator", "w1", ...
	mu            sync.Mutex
	midLine       bool
	reasoningLine bool // the open output line is a reasoning line
}

// maxEventOutput bounds the tool output carried by a tool_result event.
const maxEventOutput = 8000

// reasonMark prefixes every reasoning line.
const reasonMark = "💭 "

func (u *UI) publish(typ string, data map[string]any) {
	if u.Events == nil {
		return
	}
	data["agent"] = u.Agent
	u.Events.Publish(typ, data)
}

// NewUI writes to stdout, with colors when it is a terminal.
func NewUI(verbose bool) *UI {
	color := false
	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == "" {
		color = true
	}
	return &UI{Out: os.Stdout, Color: color, Verbose: verbose, ShowReasoning: verbose}
}

const (
	cReset  = "\x1b[0m"
	cDim    = "\x1b[2m"
	cBold   = "\x1b[1m"
	cCyan   = "\x1b[36m"
	cGreen  = "\x1b[32m"
	cRed    = "\x1b[31m"
	cYellow = "\x1b[33m"
)

func (u *UI) c(code, s string) string {
	if !u.Color {
		return s
	}
	return code + s + cReset
}

// Stream prints assistant text deltas as they arrive.
func (u *UI) Stream(s string) {
	u.publish(events.Delta, map[string]any{"text": s})
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endStreamLocked() // the reasoning (if any) never shares a line with the text
	u.reasoningLine = false
	fmt.Fprint(u.Out, s)
	u.midLine = !strings.HasSuffix(s, "\n")
}

// EndStream terminates a streamed line.
func (u *UI) EndStream() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endStreamLocked()
}

// endStreamLocked closes an open line (the caller holds the lock).
func (u *UI) endStreamLocked() {
	if u.midLine {
		fmt.Fprintln(u.Out)
		u.midLine = false
		u.reasoningLine = false
	}
}

// Thinking shows the model's reasoning text. It is always published as an
// event and printed when ShowReasoning (or Verbose) is set: the reasoning is
// what a reasoning model says instead of an answer, so hiding it leaves the
// log with nothing but the tool calls.
func (u *UI) Thinking(s string) {
	u.publish(events.Thinking, map[string]any{"text": s})
	if !u.ShowReasoning && !u.Verbose {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endStreamLocked()
	u.writeReasoningLocked(s)
	u.midLine = !strings.HasSuffix(s, "\n")
}

// writeReasoningLocked prints reasoning text, marking the start of every
// non-empty line so it is distinguishable from the assistant's text and the
// tool lines.
func (u *UI) writeReasoningLocked(s string) {
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			if s == "" {
				return
			}
			if !u.reasoningLine {
				fmt.Fprint(u.Out, u.c(cDim, reasonMark))
				u.reasoningLine = true
			}
			fmt.Fprint(u.Out, s)
			return
		}
		if s[:i] != "" && !u.reasoningLine {
			fmt.Fprint(u.Out, u.c(cDim, reasonMark))
			u.reasoningLine = true
		}
		fmt.Fprint(u.Out, s[:i+1])
		u.reasoningLine = false
		s = s[i+1:]
	}
}

// ToolCall announces a tool invocation.
func (u *UI) ToolCall(id, name, args string) {
	u.publish(events.ToolCall, map[string]any{"call_id": id, "name": name, "args": args})
	u.EndStream()
	u.mu.Lock()
	defer u.mu.Unlock()
	summary := summarizeArgs(args)
	if !u.Verbose && len(summary) > 160 {
		summary = summary[:160] + "…"
	}
	fmt.Fprintf(u.Out, "%s %s(%s)\n", u.c(cCyan, "⏺"), u.c(cBold, name), summary)
}

// ToolResult shows a short preview (or the full output in verbose mode).
func (u *UI) ToolResult(id, name, out string, ok bool) {
	ev := out
	if len(ev) > maxEventOutput {
		ev = ev[:maxEventOutput] + fmt.Sprintf("\n… (%d more bytes)", len(out)-maxEventOutput)
	}
	u.publish(events.ToolResult, map[string]any{"call_id": id, "name": name, "ok": ok, "output": ev})
	u.mu.Lock()
	defer u.mu.Unlock()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	mark := u.c(cGreen, "⎿")
	if !ok {
		mark = u.c(cRed, "⎿")
	}
	if u.Verbose {
		for i, l := range lines {
			prefix := "   "
			if i == 0 {
				prefix = " " + mark + " "
			}
			fmt.Fprintf(u.Out, "%s%s\n", prefix, u.c(cDim, l))
		}
		return
	}
	preview := lines
	if len(preview) > 3 {
		preview = preview[:3]
	}
	for i, l := range preview {
		if len(l) > 160 {
			l = l[:160] + "…"
		}
		prefix := "   "
		if i == 0 {
			prefix = " " + mark + " "
		}
		fmt.Fprintf(u.Out, "%s%s\n", prefix, u.c(cDim, l))
	}
	if len(lines) > 3 {
		fmt.Fprintf(u.Out, "   %s\n", u.c(cDim, fmt.Sprintf("… (%d more lines)", len(lines)-3)))
	}
}

// Info prints a dim status line.
func (u *UI) Info(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	u.publish(events.Notice, map[string]any{"level": "info", "message": msg})
	u.EndStream()
	u.mu.Lock()
	defer u.mu.Unlock()
	fmt.Fprintln(u.Out, u.c(cDim, msg))
}

// Warn prints a highlighted status line.
func (u *UI) Warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	u.publish(events.Notice, map[string]any{"level": "warn", "message": msg})
	u.EndStream()
	u.mu.Lock()
	defer u.mu.Unlock()
	fmt.Fprintln(u.Out, u.c(cYellow, msg))
}

// Prompt returns the REPL prompt string.
func (u *UI) Prompt() string { return u.c(cBold+cCyan, "> ") }

func summarizeArgs(args string) string {
	s := strings.Join(strings.Fields(args), " ")
	return strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
}
