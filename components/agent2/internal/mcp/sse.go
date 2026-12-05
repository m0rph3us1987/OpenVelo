package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"agent-cli/internal/sse"
)

// SSETransport implements the legacy HTTP+SSE transport (protocol revision
// 2024-11-05): a long-lived GET event stream carries server messages and an
// "endpoint" event tells the client where to POST its own messages.
type SSETransport struct {
	baseURL  string
	headers  map[string]string
	client   *http.Client
	endpoint string
	p        *pending
	cancel   context.CancelFunc
	once     sync.Once
}

// NewSSE opens the event stream and waits for the endpoint event.
func NewSSE(ctx context.Context, rawURL string, headers map[string]string, client *http.Client) (*SSETransport, error) {
	if client == nil {
		client = newHTTPClient(false)
	}
	base, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	type dialResult struct {
		res *http.Response
		err error
	}
	dialed := make(chan dialResult, 1)
	go func() {
		res, err := client.Do(req)
		dialed <- dialResult{res, err}
	}()
	var res *http.Response
	select {
	case d := <-dialed:
		if d.err != nil {
			cancel()
			return nil, d.err
		}
		res = d.res
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body.Close()
		cancel()
		return nil, &HTTPStatusError{Code: res.StatusCode, Body: string(b)}
	}

	t := &SSETransport{baseURL: rawURL, headers: headers, client: client, p: newPending(), cancel: cancel}
	endpointCh := make(chan string, 1)
	go func() {
		defer res.Body.Close()
		err := sse.Read(res.Body, func(ev sse.Event) bool {
			switch ev.Name {
			case "endpoint":
				ep, err := base.Parse(strings.TrimSpace(ev.Data))
				if err == nil {
					select {
					case endpointCh <- ep.String():
					default:
					}
				}
			case "", "message":
				var m rpcMessage
				if json.Unmarshal([]byte(ev.Data), &m) != nil {
					return true
				}
				switch {
				case m.isResponse():
					t.p.deliver(&m)
				case m.isRequest():
					go t.postJSON(handleServerRequest(&m))
				}
			}
			return true
		})
		if err == nil {
			err = errors.New("stream ended")
		}
		slog.Debug("mcp sse stream closed", "url", rawURL, "err", err)
		t.p.failAll(fmt.Errorf("MCP SSE stream closed: %v", err))
	}()

	select {
	case ep := <-endpointCh:
		t.endpoint = ep
		return t, nil
	case <-ctx.Done():
		t.Close()
		return nil, fmt.Errorf("waiting for SSE endpoint event: %w", ctx.Err())
	case <-time.After(30 * time.Second):
		t.Close()
		return nil, errors.New("MCP SSE server never sent an endpoint event")
	}
}

func (t *SSETransport) postJSON(msg any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return t.postCtx(ctx, msg)
}

func (t *SSETransport) postCtx(ctx context.Context, msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		return &HTTPStatusError{Code: res.StatusCode, Body: string(b)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	return nil
}

func (t *SSETransport) Send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id, ch, err := t.p.add()
	if err != nil {
		return nil, err
	}
	if err := t.postCtx(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		t.p.remove(id)
		return nil, err
	}
	return t.p.wait(ctx, id, ch)
}

func (t *SSETransport) Notify(ctx context.Context, method string, params any) error {
	return t.postCtx(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
}

func (t *SSETransport) Close() error {
	t.once.Do(func() {
		t.cancel()
		t.p.failAll(errClosed)
	})
	return nil
}
