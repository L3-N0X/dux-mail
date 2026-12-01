package gmailmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	zkeyring "github.com/zalando/go-keyring"

	"github.com/arqueon/dux-mail/core/internal/oauth"
)

func TestClientJSONSSEAndEmptyResponses(t *testing.T) {
	var seenProto, seenSession, seenInitCap, seenCallCap, seenMetaProto string
	var seenMethods, seenNames []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenProto = r.Header.Get("MCP-Protocol-Version")
		if m := r.Header.Get("Mcp-Method"); m != "" {
			seenMethods = append(seenMethods, m)
		}
		if n := r.Header.Get("Mcp-Name"); n != "" {
			seenNames = append(seenNames, n)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
			seenSession = sid
		}
		if params, _ := req["params"].(map[string]any); params != nil {
			if caps, _ := params["capabilities"].(map[string]any); caps != nil {
				if _, ok := caps["elicitation"]; ok {
					seenInitCap = "form"
				}
			}
			if meta, _ := params["_meta"].(map[string]any); meta != nil {
				if pv, _ := meta["io.modelcontextprotocol/protocolVersion"].(string); pv != "" {
					seenMetaProto = pv
				}
				if caps, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any); caps != nil {
					if _, ok := caps["elicitation"]; ok {
						seenCallCap = "form"
					}
				}
			}
		}

		switch req["method"] {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-abc")
			w.Header().Set("Content-Type", "application/json")
			// Simulate a Stateless HTTP 2026-07-28 server returning -32601 for initialize.
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"error":{"code":-32601,"message":"Method not supported"}}`))
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"tools":[{"name":"search_threads","description":"search"}]}}`))
		case "tools/call":
			params := req["params"].(map[string]any)
			switch params["name"] {
			case "search_threads":
				// SSE stream response with empty {} thread list.
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(": keepalive\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + mustJSON(req["id"]) + ",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"{}\"}]}}\n\n"))
			case "list_labels":
				// structuredContent takes precedence.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"structuredContent":{"labels":[{"labelId":"Label_1","name":"Work","labelType":"USER"}]}}}`))
			}
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	initRaw, err := c.Initialize(context.Background())
	if err != nil || string(initRaw) != "{}" {
		t.Fatalf("Initialize (-32601 stateless no-op): raw=%s err=%v", initRaw, err)
	}
	if seenProto != "2026-07-28" || seenInitCap != "form" {
		t.Fatalf("proto=%q initCap=%q", seenProto, seenInitCap)
	}

	tools, err := c.ListTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "search_threads" {
		t.Fatalf("ListTools = %+v, err=%v", tools, err)
	}

	sr, err := c.SearchThreads(context.Background(), SearchThreadsParams{Query: "is:unread"})
	if err != nil {
		t.Fatalf("SearchThreads empty SSE: %v", err)
	}
	if len(sr.Threads) != 0 || seenSession != "sess-abc" || seenCallCap != "form" || seenMetaProto != "2026-07-28" {
		t.Fatalf("threads=%v seenSession=%q callCap=%q metaProto=%q", sr.Threads, seenSession, seenCallCap, seenMetaProto)
	}

	labels, err := c.ListLabels(context.Background())
	if err != nil || len(labels) != 1 || labels[0].Name != "Work" {
		t.Fatalf("ListLabels = %+v, err=%v", labels, err)
	}
	if !slices.Equal(seenMethods, []string{"initialize", "tools/list", "tools/call", "tools/call"}) ||
		!slices.Equal(seenNames, []string{"search_threads", "list_labels"}) {
		t.Fatalf("SEP-2243 headers: methods=%v names=%v", seenMethods, seenNames)
	}
}

func TestClientInputRequiredAndResumeTopLevelParams(t *testing.T) {
	var sawTopLevelResume bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		params := req["params"].(map[string]any)
		w.Header().Set("Content-Type", "application/json")

		if rs, ok := params["requestState"].(string); !ok || rs == "" {
			_, _ = w.Write([]byte(`{
				"jsonrpc":"2.0",
				"id":` + mustJSON(req["id"]) + `,
				"result":{
					"resultType":"input_required",
					"requestState":"state-tok-9",
					"inputRequests":{
						"approval_choice":{
							"method":"elicitation/create",
							"params":{
								"mode":"form",
								"message":"Confirm sending email to bob@example.org?",
								"requestedSchema":{
									"type":"object",
									"properties":{
										"approval_choice":{
											"type":"string",
											"enum":["ALLOW_ONCE","DENY_ONCE"]
										}
									}
								}
							}
						}
					}
				}
			}`))
			return
		}

		// Verify Google rule: requestState & inputResponses live at top level of params, NOT inside _meta.
		meta, _ := params["_meta"].(map[string]any)
		if _, leaked := meta["requestState"]; leaked {
			t.Fatal("requestState must not be inside _meta")
		}
		if _, leaked := meta["inputResponses"]; leaked {
			t.Fatal("inputResponses must not be inside _meta")
		}
		if ir, ok := params["inputResponses"].(map[string]any); ok && params["requestState"] == "state-tok-9" {
			sawTopLevelResume = ir["approval_choice"] != nil
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"structuredContent":{"id":"msg-9","threadId":"th-9"}}}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.SendMessage(context.Background(), SendMessageParams{
		To:      []string{"bob@example.org"},
		Subject: "Hello",
		Body:    "World",
	})
	var ireq *InputRequiredError
	if !errors.As(err, &ireq) {
		t.Fatalf("expected *InputRequiredError, got %v", err)
	}
	if ireq.RequestState != "state-tok-9" || !slices.Equal(ireq.Choices, []string{"ALLOW_ONCE", "DENY_ONCE"}) {
		t.Fatalf("unexpected InputRequiredError: %+v", ireq)
	}

	res, err := c.ResumeTool(context.Background(), ireq.ToolName, ireq.Arguments, ireq.RequestState, map[string]any{
		"approval_choice": map[string]any{
			"action": "accept",
			"content": map[string]any{
				"approval_choice": "ALLOW_ONCE",
			},
		},
	})
	if err != nil || !sawTopLevelResume {
		t.Fatalf("ResumeTool err=%v sawTopLevelResume=%v", err, sawTopLevelResume)
	}
	var sent Message
	if err := DecodeResult(res, &sent); err != nil || sent.ID != "msg-9" {
		t.Fatalf("sent = %+v, err=%v", sent, err)
	}
}

func TestClientLiveWrappedInputRequiredResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		params := req["params"].(map[string]any)
		w.Header().Set("Content-Type", "application/json")

		toolName, _ := params["name"].(string)
		rs, _ := params["requestState"].(string)
		if rs != "" {
			ir, _ := params["inputResponses"].(map[string]any)
			ac, _ := ir["approval_choice"].(map[string]any)
			content, _ := ac["content"].(map[string]any)
			if content["approval_choice"] == "ALLOW_TOOL_ALWAYS" {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"structuredContent":{"id":"th-live-1","messageCount":1}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"structuredContent":{"threads":[{"id":"th-live-1"}]}}}`))
			return
		}

		wrapped := map[string]any{
			"inputRequiredResult": map[string]any{
				"resultType":   "RESULT_TYPE_INPUT_REQUIRED",
				"requestState": "opaque-live-state-123",
				"metadata": map[string]any{
					"isConfirmation": true,
					"title":          "Use this data?",
				},
				"inputRequests": map[string]any{
					"approval_choice": map[string]any{
						"elicitRequest": map[string]any{
							"message": `This agent wants to read **"External Subject"** from an external user. Do you want to allow this?`,
							"requestedSchema": map[string]any{
								"approval_choice": map[string]any{
									"enumSchema": map[string]any{
										"enumList":  []string{"ALLOW_ONCE", "ALLOW_RESOURCE_ALWAYS", "ALLOW_TOOL_ALWAYS", "DENY_ONCE"},
										"enumNames": []string{"Allow once", "Always allow for this email", "Always allow this tool", "Don't allow"},
										"singleSelect": map[string]any{
											"defaultItem": "DENY_ONCE",
										},
										"title": "Allow this app to use " + toolName + " for this email?",
									},
								},
							},
							"requiredFields": []string{"approval_choice"},
						},
					},
				},
			},
		}

		if toolName == "search_threads" {
			// Live Google /mcp/v1 puts wrapped JSON in both structuredContent and content[0].text.
			b, _ := json.Marshal(wrapped)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"structuredContent":` + string(b) + `,"content":[{"type":"text","text":` + mustJSON(string(b)) + `}]}}`))
			return
		}

		// Also verify fallback when only content[0].text carries inputRequiredResult.
		b, _ := json.Marshal(wrapped)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + mustJSON(req["id"]) + `,"result":{"content":[{"type":"text","text":` + mustJSON(string(b)) + `}]}}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	// 1. SearchThreads triggers live wrapped inputRequiredResult via structuredContent.
	_, err = c.SearchThreads(context.Background(), SearchThreadsParams{Query: "in:inbox"})
	var ireq *InputRequiredError
	if !errors.As(err, &ireq) {
		t.Fatalf("expected *InputRequiredError from SearchThreads, got %v", err)
	}
	wantChoices := []string{"ALLOW_ONCE", "ALLOW_RESOURCE_ALWAYS", "ALLOW_TOOL_ALWAYS", "DENY_ONCE"}
	wantLabels := []string{"Allow once", "Always allow for this email", "Always allow this tool", "Don't allow"}
	if ireq.RequestState != "opaque-live-state-123" ||
		ireq.RequestKey != "approval_choice" ||
		ireq.FieldKey != "approval_choice" ||
		ireq.QuestionTitle != "Allow this app to use search_threads for this email?" ||
		!slices.Equal(ireq.Choices, wantChoices) ||
		!slices.Equal(ireq.ChoiceLabels, wantLabels) ||
		!strings.Contains(ireq.PromptMessage, "External Subject") {
		t.Fatalf("unexpected SearchThreads InputRequiredError: %+v", ireq)
	}

	resSearch, err := c.ResumeTool(context.Background(), ireq.ToolName, ireq.Arguments, ireq.RequestState, map[string]any{
		ireq.RequestKey: map[string]any{
			"action":  "accept",
			"content": map[string]any{ireq.FieldKey: "ALLOW_ONCE"},
		},
	})
	if err != nil {
		t.Fatalf("ResumeTool search_threads failed: %v", err)
	}
	var sr SearchThreadsResponse
	if err := DecodeResult(resSearch, &sr); err != nil || len(sr.Threads) != 1 || sr.Threads[0].ID != "th-live-1" {
		t.Fatalf("decoded SearchThreadsResponse = %+v, err=%v", sr, err)
	}

	// 2. GetThread parses wrapped inputRequiredResult from content[0].text too.
	_, err = c.GetThread(context.Background(), "th-live-1", "PLAIN_TEXT")
	var ireq2 *InputRequiredError
	if !errors.As(err, &ireq2) {
		t.Fatalf("expected *InputRequiredError from GetThread, got %v", err)
	}
	resThread, err := c.ResumeTool(context.Background(), ireq2.ToolName, ireq2.Arguments, ireq2.RequestState, map[string]any{
		ireq2.RequestKey: map[string]any{
			"action":  "accept",
			"content": map[string]any{ireq2.FieldKey: "ALLOW_TOOL_ALWAYS"},
		},
	})
	if err != nil {
		t.Fatalf("ResumeTool get_thread failed: %v", err)
	}
	var th Thread
	if err := DecodeResult(resThread, &th); err != nil || th.ID != "th-live-1" {
		t.Fatalf("decoded Thread = %+v, err=%v", th, err)
	}

	// 3. DecodeResult surfaces StructuredContent error when Content has no JSON fallback.
	if err := DecodeResult(&CallToolResult{StructuredContent: json.RawMessage(`"not-an-object"`)}, &th); err == nil {
		t.Fatal("expected DecodeResult to return StructuredContent unmarshal error when Content is empty")
	}
}

func TestClientHTTPErrorAndGoogleErrorMeta(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		params := req["params"].(map[string]any)
		if params["name"] == "trash_thread" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"jsonrpc":"2.0",
				"id":` + mustJSON(req["id"]) + `,
				"result":{
					"isError":true,
					"content":[{"type":"text","text":"UserDeniedAction"}],
					"_meta":{"google.com/error":{"reason":"USER_DENIED"}}
				}
			}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"status":"PERMISSION_DENIED","message":"OAuth client is not configured as an AI agent"}}`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	err = c.TrashThread(context.Background(), "th-1")
	var mcpErr *MCPError
	if !errors.As(err, &mcpErr) || mcpErr.GoogleError == nil || !strings.Contains(mcpErr.Message, "UserDeniedAction") {
		t.Fatalf("expected structured MCPError, got %v", err)
	}

	_, err = c.ListLabels(context.Background())
	if !errors.As(err, &mcpErr) || mcpErr.HTTPStatus != 403 || !strings.Contains(mcpErr.Hint, "AI-powered agent") {
		t.Fatalf("expected HTTP 403 hint, got %+v (%v)", mcpErr, err)
	}
}

func TestHelpersUsageAndGatewayStatus(t *testing.T) {
	zkeyring.MockInit()
	if got := BuildSearchQuery("inbox", "Auto/Compras", `from:alice@example.com since:2026-11-01 before:2026-11-30 "since:2020-01-01" has:attachments`); got != `in:inbox label:"Auto/Compras" from:alice@example.com after:2026/11/01 before:2026/11/30 "since:2020-01-01" has:attachment` {
		t.Fatalf("BuildSearchQuery = %q", got)
	}
	if got := BuildSearchQuery("archived", "", ""); got != "in:archive" {
		t.Fatalf("BuildSearchQuery(archived) = %q", got)
	}

	sid := FormatScopedID("Ruben@Example.org", "19a01")
	email, pid, ok := ParseScopedID(sid)
	if !ok || email != "ruben@example.org" || pid != "19a01" {
		t.Fatalf("ParseScopedID = %q %q %v", email, pid, ok)
	}

	if preset := LabelColorPreset("#16a765", "#ffffff"); preset != "LABEL_COLOR_PRESET_GREEN" {
		t.Fatalf("LabelColorPreset = %q", preset)
	}
	if bg, tx := PresetToHex("LABEL_COLOR_PRESET_DARK_BLUE"); bg != "#1c4587" || tx != "#ffffff" {
		t.Fatalf("PresetToHex = %q %q", bg, tx)
	}

	tm := ParseMessageTime("Mon, 30 Nov 2026 10:00:00 -0600", "")
	if tm.IsZero() || tm.Hour() != 16 {
		t.Fatalf("ParseMessageTime = %v", tm)
	}

	tr := NewUsageTracker()
	cur := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return cur }
	tr.Record("a@example.org", "search_threads")
	tr.Record("a@example.org", "get_thread")
	tr.Record("b@example.org", "list_drafts")
	snap := tr.Snapshot()
	if snap.Total.Calls != 3 || snap.Total.WeightedRequests != 21 {
		t.Fatalf("unexpected UsageSnapshot: %+v", snap)
	}

	gw := NewGateway(Options{
		AccountLister: func() ([]oauth.AgentAccount, error) {
			return []oauth.AgentAccount{{AccountID: "acct-1", Email: "a@example.org", Endpoint: "v1self"}}, nil
		},
		ClientConfiguredCheck: func() bool { return false },
	})
	st := gw.AccountStatus("acct-1", "a@example.org")
	if st.Ready || st.Status != "missing_agent_client" {
		t.Fatalf("AccountStatus = %+v", st)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
