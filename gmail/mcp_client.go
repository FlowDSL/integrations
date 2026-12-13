package gmail

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flowdsl/integrations/connect"
)

// DefaultMCPURL is Google's Gmail MCP server. DefaultMCPSelfURL is its
// "self" variant, which has no send_message and no forward.
const (
	DefaultMCPURL     = "https://gmailmcp.googleapis.com/mcp/v1"
	DefaultMCPSelfURL = "https://gmailmcp.googleapis.com/mcp/v1self"
)

// JSON-RPC codes Google's Gmail MCP server uses that the client names.
const (
	// CodeHeaderMismatch: a request lacked Mcp-Method (or Mcp-Name on
	// tools/call). The client always sends both, so seeing this is a bug.
	CodeHeaderMismatch = -32020
	// CodeConfirmationRequired: the tool needs a person's confirmation
	// (MCP form elicitation) and the client declared no such capability.
	CodeConfirmationRequired = -32021
)

// ErrConfirmationRequired is what errors.Is matches on an *MCPError with
// code -32021: Google's server asks a person to confirm removing a message
// from the inbox and trashing it, on every call, and this client has no
// person to ask. Nothing was changed.
var ErrConfirmationRequired = errors.New("gmail mcp: the action needs a person's confirmation on every call")

// ErrToolFailed is what errors.Is matches on a *ToolError: the call reached
// the tool and the tool reported an error (isError in the result).
var ErrToolFailed = errors.New("gmail mcp: the tool reported an error")

// ErrNotSupportedOverMCP marks what the Gmail MCP tools cannot do. It is
// returned wrapped, with the reason.
var ErrNotSupportedOverMCP = errors.New("gmail mcp: not possible with Google's Gmail MCP tools")

// MCPError is a JSON-RPC error (or a failed HTTP request that carried no
// JSON-RPC error) from the Gmail MCP server.
type MCPError struct {
	Method string // JSON-RPC method, e.g. tools/call
	Tool   string // tool name for tools/call
	Status int    // HTTP status
	Code   int    // JSON-RPC error code; 0 when there was none
	// Message is the server's message.
	Message string
	// Data is the error's data object as sent, e.g. {"requiredCapabilities": ...}.
	Data json.RawMessage
}

func (e *MCPError) Error() string {
	what := e.Method
	if e.Tool != "" {
		what += " " + e.Tool
	}
	return fmt.Sprintf("gmail mcp: %s: http %d, code %d: %s", what, e.Status, e.Code, e.Message)
}

// Is makes errors.Is(err, ErrConfirmationRequired) true for -32021.
func (e *MCPError) Is(target error) bool {
	return target == ErrConfirmationRequired && e.Code == CodeConfirmationRequired
}

// Unwrap maps a 401 to connect.ErrNeedsReconnect.
func (e *MCPError) Unwrap() error {
	if e.Status == http.StatusUnauthorized {
		return connect.ErrNeedsReconnect
	}
	return nil
}

// RateLimited reports whether the server throttled the request.
func (e *MCPError) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// Temporary reports whether retrying later may succeed.
func (e *MCPError) Temporary() bool { return e.RateLimited() || e.Status >= 500 }

// ToolError is a tool result with isError set.
type ToolError struct {
	Tool string
	Text string
}

func (e *ToolError) Error() string { return "gmail mcp: " + e.Tool + ": " + e.Text }

// Is makes errors.Is(err, ErrToolFailed) true.
func (e *ToolError) Is(target error) bool { return target == ErrToolFailed }

// IsToolNotFound reports whether err is a tool error saying the message,
// thread, draft or label does not exist.
func IsToolNotFound(err error) bool {
	var te *ToolError
	if !errors.As(err, &te) {
		return false
	}
	t := strings.ToLower(te.Text)
	return strings.Contains(t, "not found") || strings.Contains(t, "could not be found") || strings.Contains(t, "does not exist") || strings.Contains(t, "invalid id")
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	ID    json.RawMessage `json:"id"`
	Error *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
	Result json.RawMessage `json:"result"`
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func (r *toolResult) text() string {
	var parts []string
	for _, c := range r.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var rpcSeq atomic.Int64

// rpc sends one JSON-RPC request and returns its result. Every request
// carries Mcp-Method, and a tools/call also Mcp-Name: without them Google
// answers HTTP 400, -32020 "Header mismatch". A throttled request (429, 503)
// is retried like the REST client does.
func (c *MCPClient) rpc(ctx context.Context, method, tool string, params any) (json.RawMessage, error) {
	payload, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: rpcSeq.Add(1), Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("gmail mcp: encode request: %w", err)
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.acct.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Method", method)
		if method == "tools/call" {
			req.Header.Set("Mcp-Name", tool)
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("gmail mcp: %s %s: %w", method, tool, scrub(err))
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("gmail mcp: read response: %w", err)
		}
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			raw = lastSSEData(raw)
		}
		var rr rpcResponse
		jsonErr := json.Unmarshal(raw, &rr)
		if resp.StatusCode >= 400 || (jsonErr == nil && rr.Error != nil) {
			me := &MCPError{Method: method, Tool: tool, Status: resp.StatusCode}
			if jsonErr == nil && rr.Error != nil {
				me.Code, me.Message, me.Data = rr.Error.Code, rr.Error.Message, rr.Error.Data
			}
			if me.Message == "" {
				me.Message = http.StatusText(resp.StatusCode)
			}
			if me.RateLimited() || resp.StatusCode == http.StatusServiceUnavailable {
				if wait, ok := c.retryAfter(resp.Header.Get("Retry-After"), attempt); ok {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
						continue
					}
				}
			}
			return nil, me
		}
		if jsonErr != nil {
			return nil, fmt.Errorf("gmail mcp: decode %s response: %w", method, jsonErr)
		}
		return rr.Result, nil
	}
}

// lastSSEData returns the data of the last event of a text/event-stream body.
func lastSSEData(raw []byte) []byte {
	var last []byte
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for sc.Scan() {
		if d, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
			last = []byte(strings.TrimSpace(d))
		}
	}
	return last
}

func (c *MCPClient) retryAfter(h string, attempt int) (time.Duration, bool) {
	if attempt >= c.maxRetries {
		return 0, false
	}
	wait := time.Duration(1<<attempt) * time.Second
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s >= 0 {
		wait = time.Duration(s) * time.Second
	}
	if wait > c.maxWait {
		return 0, false
	}
	return wait, true
}

// tool calls one MCP tool and decodes its structured result into out (nil
// discards it). A result with isError becomes a *ToolError.
func (c *MCPClient) tool(ctx context.Context, name string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	res, err := c.rpc(ctx, "tools/call", name, map[string]any{"name": name, "arguments": args})
	if err != nil {
		return err
	}
	var tr toolResult
	if err := json.Unmarshal(res, &tr); err != nil {
		return fmt.Errorf("gmail mcp: decode %s result: %w", name, err)
	}
	if tr.IsError {
		return &ToolError{Tool: name, Text: tr.text()}
	}
	if out == nil {
		return nil
	}
	body := []byte(tr.StructuredContent)
	if len(bytes.TrimSpace(body)) == 0 || string(body) == "null" {
		body = []byte(tr.text()) // some results carry the JSON only as text
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("gmail mcp: decode %s output: %w", name, err)
	}
	return nil
}
