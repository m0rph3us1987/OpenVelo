package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-cli/internal/sse"
)

// HTTPStatusError is a non-2xx answer from an MCP HTTP endpoint.
type HTTPStatusError struct {
	Code int
	Body string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("MCP HTTP %d: %s", e.Code, truncate(strings.TrimSpace(e.Body), 300))
}

// newHTTPClient builds a client for MCP endpoints. No overall timeout:
// SSE streams are long-lived; per-request deadlines come from ctx.
func newHTTPClient(insecure bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in per server
	}
	return &http.Client{Transport: tr}
}

// StreamableHTTPTransport implements the MCP Streamable HTTP transport
// (protocol revision 2025-03-26 and later) over http or https.
type StreamableHTTPTransport struct {
	url     string
	headers map[string]string
	client  *http.Client

	mu        sync.Mutex
	sessionID string
	protocol  string
	nextID    atomic.Int64
}

// NewStreamableHTTP creates the transport. client may be nil.
func NewStreamableHTTP(url string, headers map[string]string, client *http.Client) *StreamableHTTPTransport {
	if client == nil {
		client = newHTTPClient(false)
	}
	return &StreamableHTTPTransport{url: url, headers: headers, client: client}
}

func (t *StreamableHTTPTransport) SetProtocolVersion(v string) {
	t.mu.Lock()
	t.protocol = v
	t.mu.Unlock()
}

func (t *StreamableHTTPTransport) newRequest(ctx context.Context, method string, body []byte) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.url, r)
	if err != nil {
		return nil, err
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	t.mu.Lock()
	if t.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", t.sessionID)
	}
	if t.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", t.protocol)
	}
	t.mu.Unlock()
	return req, nil
}

func (t *StreamableHTTPTransport) post(ctx context.Context, msg any) (*http.Response, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := t.newRequest(ctx, http.MethodPost, body)
	if err != nil {
		return nil, err
	}
	res, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	if sid := res.Header.Get("Mcp-Session-Id"); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body.Close()
		return nil, &HTTPStatusError{Code: res.StatusCode, Body: string(b)}
	}
	return res, nil
}

func (t *StreamableHTTPTransport) Send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	res, err := t.post(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	ct := res.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "text/event-stream"):
		var result *rpcMessage
		err := sse.Read(res.Body, func(ev sse.Event) bool {
			if ev.Name != "" && ev.Name != "message" {
				return true
			}
			var m rpcMessage
			if json.Unmarshal([]byte(ev.Data), &m) != nil {
				return true
			}
			switch {
			case m.isResponse():
				if got, ok := idOf(m.ID); ok && got == id {
					result = &m
					return false
				}
			case m.isRequest():
				go t.reply(handleServerRequest(&m))
			}
			return true
		})
		if result != nil {
			return resultOf(result)
		}
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("MCP server closed the SSE stream without answering %s", method)

	default:
		b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
		if err != nil {
			return nil, err
		}
		b = bytes.TrimSpace(b)
		var msgs []rpcMessage
		if len(b) > 0 && b[0] == '[' {
			err = json.Unmarshal(b, &msgs)
		} else {
			var m rpcMessage
			err = json.Unmarshal(b, &m)
			msgs = []rpcMessage{m}
		}
		if err != nil {
			return nil, fmt.Errorf("decode MCP response: %w", err)
		}
		for i := range msgs {
			if got, ok := idOf(msgs[i].ID); ok && got == id && msgs[i].isResponse() {
				return resultOf(&msgs[i])
			}
		}
		return nil, fmt.Errorf("MCP response to %s did not contain id %d", method, id)
	}
}

func (t *StreamableHTTPTransport) reply(r rpcResponse) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if res, err := t.post(ctx, r); err == nil {
		res.Body.Close()
	}
}

func (t *StreamableHTTPTransport) Notify(ctx context.Context, method string, params any) error {
	res, err := t.post(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	return res.Body.Close()
}

// Close terminates the session (best effort).
func (t *StreamableHTTPTransport) Close() error {
	t.mu.Lock()
	sid := t.sessionID
	t.mu.Unlock()
	if sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := t.newRequest(ctx, http.MethodDelete, nil)
	if err != nil {
		return err
	}
	if res, err := t.client.Do(req); err == nil {
		res.Body.Close()
	}
	return nil
}

// isFallbackStatus reports whether err suggests the server doesn't speak
// Streamable HTTP and the legacy SSE transport should be tried.
func isFallbackStatus(err error) bool {
	var he *HTTPStatusError
	if errors.As(err, &he) {
		return he.Code >= 400 && he.Code < 500 && he.Code != 401 && he.Code != 403
	}
	return false
}
