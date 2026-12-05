package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Todo is one item of an agent's todo list (todo_write).
type Todo struct {
	Content  string `json:"content"`
	Status   string `json:"status"`   // pending, in_progress, completed, cancelled
	Priority string `json:"priority"` // high, medium, low
}

// TodoTool returns todo_write: the agent replaces its whole todo list, and
// set receives the normalized list (shown to the user as the job plan).
func TodoTool(set func([]Todo)) Tool {
	return &Func{
		Name: "todo_write",
		Description: "Create or update your todo list for the current task; it is shown to the user as the live plan. " +
			"Send the COMPLETE list every time (it replaces the previous one). Use it for multi-step work: add the steps " +
			"up front, mark exactly one item in_progress while you work on it, and mark items completed as soon as they " +
			"are done (cancelled if no longer needed). Skip it for trivial one-step tasks.",
		Schema: `{"type":"object","properties":{"todos":{"type":"array","items":{"type":"object","properties":{
"content":{"type":"string","description":"short imperative description of the step"},
"status":{"type":"string","enum":["pending","in_progress","completed","cancelled"]},
"priority":{"type":"string","enum":["high","medium","low"]}
},"required":["content","status"]}}},"required":["todos"]}`,
		Fn: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var a struct {
				Todos []Todo `json:"todos"`
			}
			if err := decode(raw, &a); err != nil {
				return "", err
			}
			list := make([]Todo, 0, len(a.Todos))
			counts := map[string]int{}
			for _, t := range a.Todos {
				t.Content = strings.TrimSpace(t.Content)
				if t.Content == "" {
					continue
				}
				switch t.Status {
				case "pending", "in_progress", "completed", "cancelled":
				default:
					return "", fmt.Errorf("todo %q: unknown status %q (use pending, in_progress, completed or cancelled)", t.Content, t.Status)
				}
				switch t.Priority {
				case "high", "medium", "low":
				default:
					t.Priority = "medium"
				}
				counts[t.Status]++
				list = append(list, t)
			}
			set(list)
			return fmt.Sprintf("Todo list updated: %d items (%d pending, %d in progress, %d completed, %d cancelled).",
				len(list), counts["pending"], counts["in_progress"], counts["completed"], counts["cancelled"]), nil
		},
	}
}
