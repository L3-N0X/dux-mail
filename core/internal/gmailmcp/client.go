package gmailmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// Client talks to Google's hosted Gmail MCP endpoint via JSON-RPC 2.0 over
// Streamable HTTP (`application/json` or `text/event-stream`).
type Client struct {
	endpoint   string
	httpClient *http.Client

	sessionMu sync.Mutex
	sessionID string
	reqSeq    atomic.Int64

	onToolCall func(tool string)
}

// NewClient creates a Gmail MCP client bound to endpoint using hc for auth/transport.
func NewClient(endpoint string, hc *http.Client) (*Client, error) {
	resolved, err := ResolveEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{
		endpoint:   resolved,
		httpClient: hc,
	}, nil
}

// Endpoint returns the resolved Streamable HTTP URL this client targets.
func (c *Client) Endpoint() string { return c.endpoint }

// IsSelfMode reports whether this client targets `/mcp/v1self`.
func (c *Client) IsSelfMode() bool {
	return strings.HasSuffix(strings.TrimRight(c.endpoint, "/"), "/v1self")
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (c *Client) postRPC(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.reqSeq.Add(1)
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)

	c.sessionMu.Lock()
	if c.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	c.sessionMu.Unlock()

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		c.sessionMu.Lock()
		c.sessionID = sid
		c.sessionMu.Unlock()
	}

	if resp.StatusCode >= http.StatusBadRequest {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, classifyHTTPError(resp.StatusCode, bodyBytes)
	}

	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	var env rpcEnvelope
	if strings.Contains(ctype, "text/event-stream") {
		env, err = readSSEResponse(resp.Body, id)
		if err != nil {
			return nil, err
		}
	} else {
		bodyBytes, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if rerr != nil {
			return nil, rerr
		}
		if err := json.Unmarshal(bodyBytes, &env); err != nil {
			return nil, fmt.Errorf("gmailmcp invalid JSON-RPC response: %w", err)
		}
	}

	if env.Error != nil {
		return nil, &MCPError{
			Code:    env.Error.Code,
			Message: env.Error.Message,
			Hint:    hintForMessage(0, env.Error.Message),
		}
	}
	return env.Result, nil
}

func readSSEResponse(r io.Reader, wantID int64) (rpcEnvelope, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)

	var dataLines []string
	var lastEnv rpcEnvelope
	haveAny := false

	flushEvent := func() (rpcEnvelope, bool) {
		if len(dataLines) == 0 {
			return rpcEnvelope{}, false
		}
		joined := strings.Join(dataLines, "\n")
		dataLines = nil
		var env rpcEnvelope
		if err := json.Unmarshal([]byte(joined), &env); err != nil {
			return rpcEnvelope{}, false
		}
		haveAny = true
		lastEnv = env
		var gotID int64
		if len(env.ID) > 0 && json.Unmarshal(env.ID, &gotID) == nil && gotID == wantID {
			return env, true
		}
		return rpcEnvelope{}, false
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if env, matched := flushEvent(); matched {
				return env, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if env, matched := flushEvent(); matched {
		return env, nil
	}
	if err := scanner.Err(); err != nil {
		return rpcEnvelope{}, err
	}
	if haveAny {
		return lastEnv, nil
	}
	return rpcEnvelope{}, errors.New("gmailmcp empty SSE response")
}

func classifyHTTPError(status int, body []byte) error {
	raw := strings.TrimSpace(string(body))
	msg := raw
	var apiErr struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &apiErr) == nil && apiErr.Error.Message != "" {
		msg = apiErr.Error.Message
		if apiErr.Error.Status != "" {
			msg = apiErr.Error.Status + ": " + msg
		}
	}
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	return &MCPError{
		HTTPStatus: status,
		Message:    msg,
		Hint:       hintForMessage(status, msg),
	}
}

func hintForMessage(status int, msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case status == http.StatusUnauthorized || strings.Contains(lower, "invalid authentication") || strings.Contains(lower, "unauthenticated"):
		return "run 'dmail mcp auth login' to refresh the AI-agent OAuth token"
	case status == http.StatusForbidden ||
		strings.Contains(lower, "agent") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "has not been used in project") ||
		strings.Contains(lower, "gmailmcp.googleapis.com"):
		return "verify gmailmcp.googleapis.com is enabled in Google Cloud Console and \"Use this client for an AI-powered agent\" is checked on your agent OAuth client"
	default:
		return ""
	}
}

// Initialize sends an MCP `initialize` handshake to the upstream server.
func (c *Client) Initialize(ctx context.Context) (json.RawMessage, error) {
	caps := map[string]any{}
	if !c.IsSelfMode() {
		caps["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	return c.postRPC(ctx, "initialize", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    caps,
		"clientInfo": map[string]any{
			"name":    "dux-mail",
			"version": "phase2",
		},
	})
}

// ListTools queries the upstream server's exposed tool catalog.
func (c *Client) ListTools(ctx context.Context) ([]ToolDescriptor, error) {
	var params any
	if !c.IsSelfMode() {
		params = map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/clientCapabilities": map[string]any{
					"elicitation": map[string]any{"form": map[string]any{}},
				},
			},
		}
	}
	raw, err := c.postRPC(ctx, "tools/list", params)
	if err != nil {
		return nil, err
	}
	var out struct {
		Tools []ToolDescriptor `json:"tools"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("gmailmcp parse tools/list: %w", err)
	}
	return out.Tools, nil
}

// CallTool invokes an upstream Gmail MCP tool by name with JSON arguments.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (*CallToolResult, error) {
	return c.callTool(ctx, name, args, "", nil)
}

// ResumeTool replays a paused `input_required` tool call with the server's
// opaque requestState token and top-level inputResponses.
func (c *Client) ResumeTool(ctx context.Context, name string, args map[string]any, requestState string, inputResponses map[string]any) (*CallToolResult, error) {
	return c.callTool(ctx, name, args, requestState, inputResponses)
}

func (c *Client) callTool(ctx context.Context, name string, args map[string]any, requestState string, inputResponses map[string]any) (*CallToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	params := map[string]any{
		"name":      name,
		"arguments": args,
	}
	if requestState != "" {
		params["requestState"] = requestState
	}
	if len(inputResponses) > 0 {
		params["inputResponses"] = inputResponses
	}
	if !c.IsSelfMode() {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/clientCapabilities": map[string]any{
				"elicitation": map[string]any{"form": map[string]any{}},
			},
		}
	}

	raw, err := c.postRPC(ctx, "tools/call", params)
	if c.onToolCall != nil {
		c.onToolCall(name)
	}
	if err != nil {
		return nil, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("gmailmcp decode tools/call result: %w", err)
	}

	if res.ResultType == "input_required" || (res.RequestState != "" && len(res.InputRequests) > 0) {
		state := res.RequestState
		if state == "" {
			if s, ok := res.InputRequests["requestState"].(string); ok {
				state = s
			}
		}
		prompt, choices := extractElicitationInfo(res.InputRequests)
		return nil, &InputRequiredError{
			Endpoint:      c.endpoint,
			ToolName:      name,
			Arguments:     args,
			RequestState:  state,
			InputRequests: res.InputRequests,
			PromptMessage: prompt,
			Choices:       choices,
		}
	}

	if res.IsError {
		msg := extractToolErrorText(res.Content)
		gErr := res.Meta["google.com/error"]
		if msg == "" && gErr != nil {
			b, _ := json.Marshal(gErr)
			msg = string(b)
		}
		return nil, &MCPError{
			Message:     msg,
			GoogleError: gErr,
			Hint:        hintForMessage(0, msg),
		}
	}

	return &res, nil
}

func extractElicitationInfo(reqs map[string]any) (prompt string, choices []string) {
	if len(reqs) == 0 {
		return "", nil
	}
	// Prefer "approval_choice" entry per Google Workspace HITL documentation.
	keys := make([]string, 0, len(reqs))
	if _, ok := reqs["approval_choice"]; ok {
		keys = append(keys, "approval_choice")
	}
	for k := range reqs {
		if k == "approval_choice" || k == "requestState" {
			continue
		}
		keys = append(keys, k)
	}
	for _, k := range keys {
		entry, ok := reqs[k].(map[string]any)
		if !ok {
			continue
		}
		params, _ := entry["params"].(map[string]any)
		if params == nil {
			params = entry
		}
		if msg, _ := params["message"].(string); msg != "" && prompt == "" {
			prompt = msg
		}
		schema, _ := params["requestedSchema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		for _, rawProp := range props {
			propMap, ok := rawProp.(map[string]any)
			if !ok {
				continue
			}
			if rawEnum, ok := propMap["enum"].([]any); ok {
				for _, item := range rawEnum {
					if s, ok := item.(string); ok && s != "" {
						choices = append(choices, s)
					}
				}
			}
		}
	}
	return prompt, choices
}

func extractToolErrorText(blocks []ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if t := strings.TrimSpace(b.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "; ")
}

// DecodeResult decodes `StructuredContent` (when present) or the first JSON
// text block in `Content` into out. Empty objects `{}` decode cleanly.
func DecodeResult(res *CallToolResult, out any) error {
	if out == nil || res == nil {
		return nil
	}
	if len(bytes.TrimSpace(res.StructuredContent)) > 0 && string(bytes.TrimSpace(res.StructuredContent)) != "null" {
		if err := json.Unmarshal(res.StructuredContent, out); err == nil {
			return nil
		}
	}
	for _, b := range res.Content {
		txt := strings.TrimSpace(b.Text)
		if txt == "" {
			continue
		}
		if txt == "{}" {
			return nil
		}
		return json.Unmarshal([]byte(txt), out)
	}
	return nil
}

func structToMap(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- Typed Gmail MCP operations ---------------------------------------

func (c *Client) SearchThreads(ctx context.Context, p SearchThreadsParams) (SearchThreadsResponse, error) {
	if p.PageSize <= 0 {
		p.PageSize = 25
	} else if p.PageSize > 50 {
		p.PageSize = 50
	}
	if p.View == "" {
		p.View = "THREAD_VIEW_MINIMAL"
	}
	args, err := structToMap(p)
	if err != nil {
		return SearchThreadsResponse{}, err
	}
	res, err := c.CallTool(ctx, "search_threads", args)
	if err != nil {
		return SearchThreadsResponse{}, err
	}
	var out SearchThreadsResponse
	if err := DecodeResult(res, &out); err != nil {
		return SearchThreadsResponse{}, err
	}
	return out, nil
}

func (c *Client) GetThread(ctx context.Context, threadID, messageFormat string) (Thread, error) {
	if messageFormat == "" {
		messageFormat = "PLAIN_TEXT"
	}
	res, err := c.CallTool(ctx, "get_thread", map[string]any{
		"threadId":      threadID,
		"messageFormat": messageFormat,
	})
	if err != nil {
		return Thread{}, err
	}
	var out Thread
	if err := DecodeResult(res, &out); err != nil {
		return Thread{}, err
	}
	return out, nil
}

func (c *Client) GetMessage(ctx context.Context, messageID, messageFormat string) (Message, error) {
	if messageFormat == "" {
		messageFormat = "PLAIN_TEXT"
	}
	res, err := c.CallTool(ctx, "get_message", map[string]any{
		"messageId":     messageID,
		"messageFormat": messageFormat,
	})
	if err != nil {
		return Message{}, err
	}
	var out Message
	if err := DecodeResult(res, &out); err != nil {
		return Message{}, err
	}
	return out, nil
}

func (c *Client) ListDrafts(ctx context.Context, query string, pageSize int, pageToken, view string) (ListDraftsResponse, error) {
	args := map[string]any{}
	if strings.TrimSpace(query) != "" {
		args["query"] = strings.TrimSpace(query)
	}
	if pageSize > 0 {
		if pageSize > 50 {
			pageSize = 50
		}
		args["pageSize"] = pageSize
	}
	if pageToken != "" {
		args["pageToken"] = pageToken
	}
	if view == "" {
		view = "DRAFT_VIEW_FULL"
	}
	args["view"] = view
	res, err := c.CallTool(ctx, "list_drafts", args)
	if err != nil {
		return ListDraftsResponse{}, err
	}
	var out ListDraftsResponse
	if err := DecodeResult(res, &out); err != nil {
		return ListDraftsResponse{}, err
	}
	return out, nil
}

func (c *Client) GetDraft(ctx context.Context, draftID, messageFormat string) (Draft, error) {
	if messageFormat == "" {
		messageFormat = "PLAIN_TEXT"
	}
	res, err := c.CallTool(ctx, "get_draft", map[string]any{
		"draftId":       draftID,
		"messageFormat": messageFormat,
	})
	if err != nil {
		return Draft{}, err
	}
	var out Draft
	if err := DecodeResult(res, &out); err != nil {
		return Draft{}, err
	}
	return out, nil
}

func (c *Client) CreateDraft(ctx context.Context, p CreateDraftParams) (Draft, error) {
	args, err := structToMap(p)
	if err != nil {
		return Draft{}, err
	}
	res, err := c.CallTool(ctx, "create_draft", args)
	if err != nil {
		return Draft{}, err
	}
	var out Draft
	if err := DecodeResult(res, &out); err != nil {
		return Draft{}, err
	}
	return out, nil
}

func (c *Client) UpdateDraft(ctx context.Context, p UpdateDraftParams) (Draft, error) {
	args, err := structToMap(p)
	if err != nil {
		return Draft{}, err
	}
	res, err := c.CallTool(ctx, "update_draft", args)
	if err != nil {
		return Draft{}, err
	}
	var out Draft
	if err := DecodeResult(res, &out); err != nil {
		return Draft{}, err
	}
	return out, nil
}

func (c *Client) SendMessage(ctx context.Context, p SendMessageParams) (Message, error) {
	args, err := structToMap(p)
	if err != nil {
		return Message{}, err
	}
	res, err := c.CallTool(ctx, "send_message", args)
	if err != nil {
		return Message{}, err
	}
	var out Message
	if err := DecodeResult(res, &out); err != nil {
		return Message{}, err
	}
	return out, nil
}

func (c *Client) Reply(ctx context.Context, p ReplyParams) (Message, error) {
	args, err := structToMap(p)
	if err != nil {
		return Message{}, err
	}
	res, err := c.CallTool(ctx, "reply", args)
	if err != nil {
		return Message{}, err
	}
	var out Message
	if err := DecodeResult(res, &out); err != nil {
		return Message{}, err
	}
	return out, nil
}

func (c *Client) Forward(ctx context.Context, p ForwardParams) (Message, error) {
	args, err := structToMap(p)
	if err != nil {
		return Message{}, err
	}
	res, err := c.CallTool(ctx, "forward", args)
	if err != nil {
		return Message{}, err
	}
	var out Message
	if err := DecodeResult(res, &out); err != nil {
		return Message{}, err
	}
	return out, nil
}

func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	res, err := c.CallTool(ctx, "list_labels", map[string]any{})
	if err != nil {
		return nil, err
	}
	var out ListLabelsResponse
	if err := DecodeResult(res, &out); err != nil {
		return nil, err
	}
	return out.Labels, nil
}

func (c *Client) CreateLabel(ctx context.Context, p CreateLabelParams) (Label, error) {
	args, err := structToMap(p)
	if err != nil {
		return Label{}, err
	}
	res, err := c.CallTool(ctx, "create_label", args)
	if err != nil {
		return Label{}, err
	}
	var out Label
	if err := DecodeResult(res, &out); err != nil {
		return Label{}, err
	}
	return out, nil
}

func (c *Client) UpdateLabel(ctx context.Context, p UpdateLabelParams) (Label, error) {
	args, err := structToMap(p)
	if err != nil {
		return Label{}, err
	}
	res, err := c.CallTool(ctx, "update_label", args)
	if err != nil {
		return Label{}, err
	}
	var out Label
	if err := DecodeResult(res, &out); err != nil {
		return Label{}, err
	}
	return out, nil
}

func (c *Client) LabelThread(ctx context.Context, threadID string, labelIDs []string) error {
	_, err := c.CallTool(ctx, "label_thread", map[string]any{
		"threadId": threadID,
		"labelIds": labelIDs,
	})
	return err
}

func (c *Client) UnlabelThread(ctx context.Context, threadID string, labelIDs []string) error {
	_, err := c.CallTool(ctx, "unlabel_thread", map[string]any{
		"threadId": threadID,
		"labelIds": labelIDs,
	})
	return err
}

func (c *Client) TrashThread(ctx context.Context, threadID string) error {
	_, err := c.CallTool(ctx, "trash_thread", map[string]any{"threadId": threadID})
	return err
}

func (c *Client) UntrashThread(ctx context.Context, threadID string) error {
	_, err := c.CallTool(ctx, "untrash_thread", map[string]any{"threadId": threadID})
	return err
}

func (c *Client) MarkThreadSpam(ctx context.Context, threadID string) error {
	_, err := c.CallTool(ctx, "mark_thread_spam", map[string]any{"threadId": threadID})
	return err
}

func (c *Client) UnmarkThreadSpam(ctx context.Context, threadID string) error {
	_, err := c.CallTool(ctx, "unmark_thread_spam", map[string]any{"threadId": threadID})
	return err
}
