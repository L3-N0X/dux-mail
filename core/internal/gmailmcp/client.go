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
	"sort"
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

func (c *Client) postRPC(ctx context.Context, method, toolName string, params any) (json.RawMessage, error) {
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
	req.Header.Set("Mcp-Method", method)
	if toolName != "" {
		req.Header.Set("Mcp-Name", toolName)
	}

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

func (c *Client) baseMeta() map[string]any {
	caps := map[string]any{}
	if !c.IsSelfMode() {
		caps["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion": ProtocolVersion,
		"io.modelcontextprotocol/clientInfo": map[string]any{
			"name":    "dux-mail",
			"version": "phase2",
		},
		"io.modelcontextprotocol/clientCapabilities": caps,
	}
}

// Initialize sends an MCP `initialize` handshake when targeting pre-2026-07-28
// servers; Stateless HTTP `2026-07-28` servers return -32601 which is treated
// as a clean stateless no-op.
func (c *Client) Initialize(ctx context.Context) (json.RawMessage, error) {
	caps := map[string]any{}
	if !c.IsSelfMode() {
		caps["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	raw, err := c.postRPC(ctx, "initialize", "", map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    caps,
		"clientInfo": map[string]any{
			"name":    "dux-mail",
			"version": "phase2",
		},
	})
	if err != nil {
		var mcpErr *MCPError
		if errors.As(err, &mcpErr) && mcpErr.Code == -32601 {
			return json.RawMessage("{}"), nil
		}
		return nil, err
	}
	return raw, nil
}

// ListTools queries the upstream server's exposed tool catalog.
func (c *Client) ListTools(ctx context.Context) ([]ToolDescriptor, error) {
	params := map[string]any{
		"_meta": c.baseMeta(),
	}
	raw, err := c.postRPC(ctx, "tools/list", "", params)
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
		"_meta":     c.baseMeta(),
	}
	if requestState != "" {
		params["requestState"] = requestState
	}
	if len(inputResponses) > 0 {
		params["inputResponses"] = inputResponses
	}

	raw, err := c.postRPC(ctx, "tools/call", name, params)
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

	if state, reqs, metaTitle, ok := parseInputRequired(&res); ok {
		prompt, title, reqKey, fieldKey, choices, choiceLabels := extractElicitationInfo(reqs, metaTitle)
		return nil, &InputRequiredError{
			Endpoint:      c.endpoint,
			ToolName:      name,
			Arguments:     args,
			RequestState:  state,
			InputRequests: reqs,
			PromptMessage: prompt,
			QuestionTitle: title,
			RequestKey:    reqKey,
			FieldKey:      fieldKey,
			Choices:       choices,
			ChoiceLabels:  choiceLabels,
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

func parseInputRequired(res *CallToolResult) (state string, reqs map[string]any, metaTitle string, ok bool) {
	if res == nil {
		return "", nil, "", false
	}
	if strings.EqualFold(res.ResultType, "input_required") ||
		strings.EqualFold(res.ResultType, "RESULT_TYPE_INPUT_REQUIRED") ||
		(res.RequestState != "" && len(res.InputRequests) > 0) {
		state = res.RequestState
		if state == "" {
			if s, ok := res.InputRequests["requestState"].(string); ok {
				state = s
			}
		}
		return state, res.InputRequests, "", true
	}

	decodeWrapped := func(raw []byte) (string, map[string]any, string, bool) {
		var wrapped struct {
			InputRequiredResult *struct {
				ResultType    string         `json:"resultType"`
				RequestState  string         `json:"requestState"`
				Metadata      map[string]any `json:"metadata"`
				InputRequests map[string]any `json:"inputRequests"`
			} `json:"inputRequiredResult"`
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil || wrapped.InputRequiredResult == nil {
			return "", nil, "", false
		}
		ir := wrapped.InputRequiredResult
		if !strings.EqualFold(ir.ResultType, "RESULT_TYPE_INPUT_REQUIRED") &&
			!strings.EqualFold(ir.ResultType, "input_required") &&
			(ir.RequestState == "" || len(ir.InputRequests) == 0) {
			return "", nil, "", false
		}
		st := ir.RequestState
		if st == "" {
			if s, ok := ir.InputRequests["requestState"].(string); ok {
				st = s
			}
		}
		title, _ := ir.Metadata["title"].(string)
		return st, ir.InputRequests, title, true
	}

	if sc := bytes.TrimSpace(res.StructuredContent); len(sc) > 0 && string(sc) != "null" {
		if st, rqs, title, ok := decodeWrapped(sc); ok {
			return st, rqs, title, true
		}
	}
	for _, b := range res.Content {
		txt := strings.TrimSpace(b.Text)
		if !strings.HasPrefix(txt, "{") {
			continue
		}
		if st, rqs, title, ok := decodeWrapped([]byte(txt)); ok {
			return st, rqs, title, true
		}
	}
	return "", nil, "", false
}

func sortedMapKeys(m map[string]any, prefer ...string) []string {
	keys := make([]string, 0, len(m))
	seen := make(map[string]bool, len(prefer)+1)
	seen["requestState"] = true
	for _, p := range prefer {
		if p != "" && !seen[p] {
			if _, ok := m[p]; ok {
				keys = append(keys, p)
				seen[p] = true
			}
		}
	}
	var rest []string
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

func extractStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func extractElicitationInfo(reqs map[string]any, metaTitle string) (prompt, title, reqKey, fieldKey string, choices, choiceLabels []string) {
	if len(reqs) == 0 {
		return "", metaTitle, "approval_choice", "approval_choice", nil, nil
	}
	keys := sortedMapKeys(reqs, "approval_choice")
	for _, k := range keys {
		entry, ok := reqs[k].(map[string]any)
		if !ok {
			continue
		}
		if reqKey == "" {
			reqKey = k
		}
		params, ok := entry["params"].(map[string]any)
		if !ok {
			if elicitReq, ok2 := entry["elicitRequest"].(map[string]any); ok2 {
				params = elicitReq
			} else {
				params = entry
			}
		}
		if msg, _ := params["message"].(string); msg != "" && prompt == "" {
			prompt = msg
		}
		schema, _ := params["requestedSchema"].(map[string]any)
		if props, ok := schema["properties"].(map[string]any); ok && len(props) > 0 {
			for _, propKey := range sortedMapKeys(props, k, "approval_choice") {
				propMap, ok := props[propKey].(map[string]any)
				if !ok {
					continue
				}
				if fieldKey == "" {
					fieldKey = propKey
				}
				if t, _ := propMap["title"].(string); t != "" && title == "" {
					title = t
				}
				if c := extractStringSlice(propMap["enum"]); len(c) > 0 {
					choices = c
					choiceLabels = extractStringSlice(propMap["enumNames"])
					reqKey = k
					fieldKey = propKey
					break
				}
				if rawOneOf, ok := propMap["oneOf"].([]any); ok {
					var c, lbls []string
					for _, rawOpt := range rawOneOf {
						opt, ok := rawOpt.(map[string]any)
						if !ok {
							continue
						}
						if val, _ := opt["const"].(string); val != "" {
							c = append(c, val)
							lbl, _ := opt["title"].(string)
							lbls = append(lbls, lbl)
						}
					}
					if len(c) > 0 {
						choices = c
						choiceLabels = lbls
						reqKey = k
						fieldKey = propKey
						break
					}
				}
			}
		} else if len(schema) > 0 {
			for _, sKey := range sortedMapKeys(schema, k, "approval_choice") {
				if sKey == "type" || sKey == "properties" || sKey == "required" {
					continue
				}
				fieldMap, ok := schema[sKey].(map[string]any)
				if !ok {
					continue
				}
				enumSchema, ok := fieldMap["enumSchema"].(map[string]any)
				if !ok {
					continue
				}
				if t, _ := enumSchema["title"].(string); t != "" && title == "" {
					title = t
				}
				if c := extractStringSlice(enumSchema["enumList"]); len(c) > 0 {
					choices = c
					choiceLabels = extractStringSlice(enumSchema["enumNames"])
					reqKey = k
					fieldKey = sKey
					break
				}
			}
		}
		if len(choices) > 0 {
			break
		}
	}
	if title == "" {
		title = metaTitle
	}
	if reqKey == "" {
		reqKey = "approval_choice"
	}
	if fieldKey == "" {
		fieldKey = "approval_choice"
	}
	if len(choiceLabels) != len(choices) {
		choiceLabels = nil
	}
	return prompt, title, reqKey, fieldKey, choices, choiceLabels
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
	var scErr error
	if sc := bytes.TrimSpace(res.StructuredContent); len(sc) > 0 && string(sc) != "null" {
		scErr = json.Unmarshal(sc, out)
		if scErr == nil {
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
	return scErr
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
