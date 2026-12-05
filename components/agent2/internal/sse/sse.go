// Package sse implements a minimal Server-Sent Events reader shared by the
// LLM client and the MCP HTTP transports.
package sse

import (
	"bufio"
	"io"
	"strings"
)

// Event is one dispatched SSE event.
type Event struct {
	Name string // "event:" field; empty means the default "message" event
	Data string // all "data:" lines joined with "\n"
	ID   string
}

// Read parses events from r and calls fn for each one. Returning false from
// fn stops reading. Read returns nil on clean EOF.
func Read(r io.Reader, fn func(Event) bool) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var ev Event
	var data []string
	hasData := false

	dispatch := func() bool {
		if !hasData && ev.Name == "" {
			return true
		}
		ev.Data = strings.Join(data, "\n")
		cont := fn(ev)
		ev, data, hasData = Event{}, data[:0], false
		return cont
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 || err == nil {
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if !dispatch() {
					return nil
				}
			case strings.HasPrefix(line, ":"):
				// comment / keep-alive
			default:
				field, value, _ := strings.Cut(line, ":")
				value = strings.TrimPrefix(value, " ")
				switch field {
				case "event":
					ev.Name = value
				case "data":
					data = append(data, value)
					hasData = true
				case "id":
					ev.ID = value
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				dispatch()
				return nil
			}
			return err
		}
	}
}
