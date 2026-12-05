// Package mcptest is a tiny MCP server (tools: echo, add) used by tests and
// the cmd/mcp-echo binary. It speaks stdio, Streamable HTTP and legacy SSE.
package mcptest

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

var toolList = []map[string]any{
	{
		"name":        "echo",
		"description": "Echo the given text back.",
		"inputSchema": map[string]any{
			"$schema":    "http://json-schema.org/draft-07/schema#",
			"type":       "object",
			"properties": map[string]any{"text": map[string]any{"type": "string"}},
			"required":   []string{"text"},
		},
	},
	{
		"name":        "screenshot",
		"description": "Return a tiny PNG image.",
		"inputSchema": map[string]any{"type": "object"},
	},
	{
		"name":        "add",
		"description": "Add two numbers.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"type": "number"}, "b": map[string]any{"type": "number"},
			},
		},
	},
}

// Handle processes one message and returns the response (nil for notifications).
func Handle(raw []byte) *response {
	var m message
	if err := json.Unmarshal(raw, &m); err != nil {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: map[string]any{"code": -32700, "message": "parse error"}}
	}
	if len(m.ID) == 0 {
		return nil // notification
	}
	r := &response{JSONRPC: "2.0", ID: m.ID}
	switch m.Method {
	case "initialize":
		r.Result = map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mcp-echo", "version": "1.0.0"},
		}
	case "ping":
		r.Result = map[string]any{}
	case "tools/list":
		r.Result = map[string]any{"tools": toolList}
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Text string  `json:"text"`
				A    float64 `json:"a"`
				B    float64 `json:"b"`
			} `json:"arguments"`
		}
		_ = json.Unmarshal(m.Params, &p)
		switch p.Name {
		case "echo":
			r.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": "echo: " + p.Arguments.Text}}}
		case "screenshot":
			r.Result = map[string]any{"content": []map[string]any{
				{"type": "text", "text": "here it is"},
				{"type": "image", "mimeType": "image/png", "data": "iVBORw0KGgo="},
			}}
		case "add":
			r.Result = map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprint(p.Arguments.A + p.Arguments.B)}}}
		default:
			r.Result = map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": "unknown tool " + p.Name}}}
		}
	default:
		r.Error = map[string]any{"code": -32601, "message": "method not found"}
	}
	return r
}

// ServeStdio serves newline-delimited JSON-RPC until r is closed.
func ServeStdio(r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if s := strings.TrimSpace(string(line)); s != "" {
			if resp := Handle([]byte(s)); resp != nil {
				b, _ := json.Marshal(resp)
				if _, werr := w.Write(append(b, '\n')); werr != nil {
					return werr
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// StreamableHandler serves the Streamable HTTP transport. With sseReplies
// the responses are sent as an SSE stream, otherwise as plain JSON. It
// enforces the Mcp-Session-Id round-trip.
func StreamableHandler(sseReplies bool) http.Handler {
	var mu sync.Mutex
	sessions := map[string]bool{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			mu.Lock()
			delete(sessions, r.Header.Get("Mcp-Session-Id"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodPost:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m message
		_ = json.Unmarshal(body, &m)
		if m.Method == "initialize" {
			sid := newID()
			mu.Lock()
			sessions[sid] = true
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", sid)
		} else {
			mu.Lock()
			ok := sessions[r.Header.Get("Mcp-Session-Id")]
			mu.Unlock()
			if !ok {
				http.Error(w, "missing or unknown Mcp-Session-Id", http.StatusBadRequest)
				return
			}
		}
		resp := Handle(body)
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		b, _ := json.Marshal(resp)
		if sseReplies {
			w.Header().Set("Content-Type", "text/event-stream")
			// a notification first, to make sure the client skips it
			fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
}

// LegacySSEHandler serves the 2024-11-05 HTTP+SSE transport:
// GET {prefix}/sse opens the stream, POST {prefix}/messages?sessionId=… sends.
func LegacySSEHandler() http.Handler {
	var mu sync.Mutex
	streams := map[string]chan []byte{}
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		fl, _ := w.(http.Flusher)
		sid := newID()
		ch := make(chan []byte, 16)
		mu.Lock()
		streams[sid] = ch
		mu.Unlock()
		defer func() { mu.Lock(); delete(streams, sid); mu.Unlock() }()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "event: endpoint\ndata: /messages?sessionId=%s\n\n", sid)
		if fl != nil {
			fl.Flush()
		}
		for {
			select {
			case b := <-ch:
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/messages", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ch, ok := streams[r.URL.Query().Get("sessionId")]
		mu.Unlock()
		if !ok {
			http.Error(w, "unknown session", http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		if resp := Handle(body); resp != nil {
			b, _ := json.Marshal(resp)
			ch <- b
		}
	})
	return mux
}
