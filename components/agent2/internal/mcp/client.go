package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ProtocolVersion is the MCP revision this client requests.
const ProtocolVersion = "2025-06-18"

// ToolInfo is a tool advertised by a server.
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// Client is a transport-agnostic MCP client session.
type Client struct {
	Name        string
	t           Transport
	ServerName  string
	Protocol    string
	CallTimeout time.Duration
}

func NewClient(name string, t Transport) *Client {
	return &Client{Name: name, t: t, CallTimeout: 10 * time.Minute}
}

// Initialize performs the MCP handshake.
func (c *Client) Initialize(ctx context.Context) error {
	raw, err := c.t.Send(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "agent-cli", "version": "1.0.0"},
	})
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("decode initialize result: %w", err)
	}
	c.Protocol = res.ProtocolVersion
	c.ServerName = strings.TrimSpace(res.ServerInfo.Name + " " + res.ServerInfo.Version)
	if ps, ok := c.t.(protocolSetter); ok && res.ProtocolVersion != "" {
		ps.SetProtocolVersion(res.ProtocolVersion)
	}
	return c.t.Notify(ctx, "notifications/initialized", nil)
}

// ListTools fetches all tools, following pagination cursors.
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	var all []ToolInfo
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.t.Send(ctx, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var res struct {
			Tools      []ToolInfo `json:"tools"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("decode tools/list: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// CallTool invokes a tool and renders its result as text plus any images
// (as data URLs). isError reports a tool-level failure (the call itself
// succeeded).
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (Output, error) {
	if c.CallTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.CallTimeout)
		defer cancel()
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	raw, err := c.t.Send(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return Output{}, err
	}
	return renderResult(raw)
}

type contentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
	} `json:"resource"`
}

// Output is a rendered tools/call result.
type Output struct {
	Text    string
	Images  []string
	IsError bool
}

func renderResult(raw json.RawMessage) (Output, error) {
	var res struct {
		Content           []contentItem   `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return Output{}, fmt.Errorf("decode tools/call result: %w", err)
	}
	var parts, images []string
	for _, it := range res.Content {
		switch it.Type {
		case "text":
			parts = append(parts, it.Text)
		case "image":
			parts = append(parts, fmt.Sprintf("[image: %s, attached below]", it.MimeType))
			images = append(images, "data:"+it.MimeType+";base64,"+it.Data)
		case "audio":
			parts = append(parts, fmt.Sprintf("[%s content: %s, %d bytes base64]", it.Type, it.MimeType, len(it.Data)))
		case "resource":
			if it.Resource != nil {
				if it.Resource.Text != "" {
					parts = append(parts, fmt.Sprintf("[resource %s]\n%s", it.Resource.URI, it.Resource.Text))
				} else {
					parts = append(parts, fmt.Sprintf("[binary resource %s (%s)]", it.Resource.URI, it.Resource.MimeType))
				}
			}
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource link: %s %s]", it.Name, it.URI))
		default:
			b, _ := json.Marshal(it)
			parts = append(parts, string(b))
		}
	}
	if len(parts) == 0 && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		parts = append(parts, string(res.StructuredContent))
	}
	out := strings.Join(parts, "\n")
	if res.IsError {
		out = "Tool reported an error:\n" + out
	}
	return Output{Text: out, Images: images, IsError: res.IsError}, nil
}

func (c *Client) Close() error { return c.t.Close() }
