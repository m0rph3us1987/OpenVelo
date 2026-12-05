// Package mcp implements a Model Context Protocol client over stdio,
// Streamable HTTP and legacy HTTP+SSE transports.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Transport moves JSON-RPC messages to and from one MCP server.
type Transport interface {
	// Send issues a request and waits for its result.
	Send(ctx context.Context, method string, params any) (json.RawMessage, error)
	// Notify sends a notification (no response expected).
	Notify(ctx context.Context, method string, params any) error
	Close() error
}

// protocolSetter is implemented by HTTP transports that must echo the
// negotiated protocol version in a header.
type protocolSetter interface{ SetProtocolVersion(v string) }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcMessage is any incoming message: response, request or notification.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

func (m *rpcMessage) isResponse() bool {
	return m.Method == "" && len(m.ID) > 0 && (m.Result != nil || m.Error != nil)
}

func (m *rpcMessage) isRequest() bool {
	return m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null"
}

// idOf decodes a numeric (or numeric-string) JSON-RPC id.
func idOf(raw json.RawMessage) (int64, bool) {
	s := strings.Trim(string(raw), `"`)
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

var errClosed = errors.New("MCP transport closed")

// pending tracks in-flight requests awaiting responses.
type pending struct {
	next    atomic.Int64
	mu      sync.Mutex
	waiters map[int64]chan *rpcMessage
	err     error
}

func newPending() *pending { return &pending{waiters: map[int64]chan *rpcMessage{}} }

func (p *pending) add() (int64, chan *rpcMessage, error) {
	id := p.next.Add(1)
	ch := make(chan *rpcMessage, 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return 0, nil, p.err
	}
	p.waiters[id] = ch
	return id, ch, nil
}

func (p *pending) remove(id int64) {
	p.mu.Lock()
	delete(p.waiters, id)
	p.mu.Unlock()
}

func (p *pending) deliver(m *rpcMessage) bool {
	id, ok := idOf(m.ID)
	if !ok {
		return false
	}
	p.mu.Lock()
	ch, ok := p.waiters[id]
	delete(p.waiters, id)
	p.mu.Unlock()
	if ok {
		ch <- m
	}
	return ok
}

// failAll aborts all in-flight and future requests with err.
func (p *pending) failAll(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		p.err = err
	}
	for id, ch := range p.waiters {
		close(ch)
		delete(p.waiters, id)
	}
}

func (p *pending) closedErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	return errClosed
}

// wait blocks until the response for id arrives.
func (p *pending) wait(ctx context.Context, id int64, ch chan *rpcMessage) (json.RawMessage, error) {
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, p.closedErr()
		}
		return resultOf(m)
	case <-ctx.Done():
		p.remove(id)
		return nil, ctx.Err()
	}
}

func resultOf(m *rpcMessage) (json.RawMessage, error) {
	if m.Error != nil {
		return nil, m.Error
	}
	return m.Result, nil
}

// handleServerRequest answers server-initiated requests. We advertise no
// client capabilities, so only ping is supported.
func handleServerRequest(m *rpcMessage) rpcResponse {
	if m.Method == "ping" {
		return rpcResponse{JSONRPC: "2.0", ID: m.ID, Result: map[string]any{}}
	}
	return rpcResponse{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: -32601, Message: "method not supported by client: " + m.Method}}
}
