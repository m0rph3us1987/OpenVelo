// Package tools implements the native tool suite and the registry that
// routes model tool calls to native or MCP implementations.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	ctxengine "agent-cli/internal/context"
	"agent-cli/internal/llm"
)

// Tool is anything the model can call.
type Tool interface {
	Def() llm.ToolDef
	Run(ctx context.Context, args json.RawMessage) (string, error)
}

// ImageTool is a Tool that can also return images (data URLs).
type ImageTool interface {
	RunWithImages(ctx context.Context, args json.RawMessage) (string, []string, error)
}

// Result is the outcome of a dispatched tool call.
type Result struct {
	Text   string
	Images []string // data URLs, attached for the model when vision is enabled
	OK     bool
}

// Unclamped tools manage their own output size (e.g. read_file windows).
type Unclamped interface{ SkipClamp() bool }

// Func adapts a plain function into a Tool.
type Func struct {
	Name        string
	Description string
	Schema      string // JSON schema of the parameters
	NoClamp     bool
	Fn          func(ctx context.Context, args json.RawMessage) (string, error)
}

func (f *Func) Def() llm.ToolDef {
	return llm.ToolDef{Type: "function", Function: llm.FunctionDef{
		Name: f.Name, Description: f.Description, Parameters: json.RawMessage(f.Schema),
	}}
}

func (f *Func) Run(ctx context.Context, args json.RawMessage) (string, error) { return f.Fn(ctx, args) }
func (f *Func) SkipClamp() bool                                               { return f.NoClamp }

// Registry holds every available tool.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool

	// OnCall, if set, runs before every tool call (e.g. to update the
	// agent's visible status).
	OnCall func(name string)
}

func NewRegistry() *Registry { return &Registry{tools: map[string]Tool{}} }

// Register adds (or replaces) a tool.
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Def().Function.Name] = t
}

// Names returns tool names sorted alphabetically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Defs returns all tool definitions in a stable (sorted) order so the request
// prefix stays byte-identical across calls for KV-cache reuse.
func (r *Registry) Defs() []llm.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	defs := make([]llm.ToolDef, 0, len(names))
	for _, n := range names {
		defs = append(defs, r.tools[n].Def())
	}
	return defs
}

// Dispatch runs a tool call and always returns text suitable for a tool
// message: errors are reported to the model rather than aborting the loop.
func (r *Registry) Dispatch(ctx context.Context, name, args string) Result {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return Result{Text: fmt.Sprintf("Error: unknown tool %q. Available tools: %s", name, strings.Join(r.Names(), ", "))}
	}

	if r.OnCall != nil {
		r.OnCall(name)
	}
	args = strings.TrimSpace(args)
	if args == "" {
		args = "{}"
	}
	if !json.Valid([]byte(args)) {
		return Result{Text: fmt.Sprintf("Error: tool arguments are not valid JSON. Re-issue the call with a valid JSON object.\nReceived: %s", ctxengine.ClampTo(args, 20, 2000, 10, 10))}
	}

	var out string
	var images []string
	var err error
	if it, ok := t.(ImageTool); ok {
		out, images, err = it.RunWithImages(ctx, json.RawMessage(args))
	} else {
		out, err = t.Run(ctx, json.RawMessage(args))
	}
	success := err == nil
	if err != nil {
		if errors.Is(err, context.Canceled) {
			out = "[cancelled by user]"
		} else if out == "" {
			out = "Error: " + err.Error()
		} else {
			out = out + "\nError: " + err.Error()
		}
	}
	if u, ok := t.(Unclamped); !ok || !u.SkipClamp() {
		out = ctxengine.Clamp(out)
	}
	if out == "" {
		out = "(no output)"
	}
	return Result{Text: out, Images: images, OK: success}
}

// decode unmarshals tool args into v with a model-friendly error.
func decode(args json.RawMessage, v any) error {
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}
