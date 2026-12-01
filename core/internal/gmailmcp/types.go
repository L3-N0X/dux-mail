// Package gmailmcp implements an official Streamable HTTP MCP client and
// multi-account gateway targeting Google Workspace's hosted Gmail MCP server
// (`https://gmailmcp.googleapis.com/mcp/v1` and `/mcp/v1self`).
package gmailmcp

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// EndpointV1 is the primary Google Workspace Gmail MCP endpoint (30 tools,
	// including send_message, reply, forward, and HITL form elicitation).
	EndpointV1 = "https://gmailmcp.googleapis.com/mcp/v1"
	// EndpointV1Self is the self-mode Google Workspace Gmail MCP endpoint
	// (25 tools; omits direct send/reply/forward and sensitive label ops).
	EndpointV1Self = "https://gmailmcp.googleapis.com/mcp/v1self"
	// ProtocolVersion is the MCP protocol version negotiated with gmailmcp.
	ProtocolVersion = "2025-06-18"
)

// ResolveEndpoint converts "", "v1", "v1self"/"self", or an explicit URL
// (in tests) into a concrete Streamable HTTP endpoint URL.
func ResolveEndpoint(spec string) (string, error) {
	trimmed := strings.TrimSpace(spec)
	switch strings.ToLower(trimmed) {
	case "", "v1":
		return EndpointV1, nil
	case "v1self", "self":
		return EndpointV1Self, nil
	default:
		if strings.HasPrefix(trimmed, "https://") ||
			strings.HasPrefix(trimmed, "http://127.0.0.1") ||
			strings.HasPrefix(trimmed, "http://localhost") ||
			strings.HasPrefix(trimmed, "http://[::1]") {
			return trimmed, nil
		}
		return "", fmt.Errorf("invalid Gmail MCP endpoint %q (want v1, v1self, or https:// URL)", spec)
	}
}

// EndpointName returns a concise identifier ("v1", "v1self", or raw URL) for logs/status.
func EndpointName(endpoint string) string {
	switch endpoint {
	case EndpointV1:
		return "v1"
	case EndpointV1Self:
		return "v1self"
	default:
		return endpoint
	}
}

// AddressDisplayName pairs a parsed RFC 5322 display name with an email address.
type AddressDisplayName struct {
	DisplayName  string `json:"displayName"`
	EmailAddress string `json:"emailAddress"`
}

// AttachmentMetadata describes an attachment present on a Gmail message.
type AttachmentMetadata struct {
	ID       string `json:"id"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	PartID   string `json:"partId"`
}

// AttachmentInput represents an outgoing inline or regular attachment encoded in base64.
type AttachmentInput struct {
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Content  string `json:"content"`
	Inline   bool   `json:"inline,omitempty"`
}

// OmittedReasonCount reports security-filtered messages or threads omitted by Gmail MCP.
type OmittedReasonCount struct {
	OmittedCount int    `json:"omittedCount"`
	Reason       string `json:"reason"`
}

// OmittedContentSummary aggregates omitted result counts returned by search/list RPCs.
type OmittedContentSummary struct {
	OmittedReasonCounts []OmittedReasonCount `json:"omittedReasonCounts"`
}

// Message matches Google's Gmail MCP Message output schema.
type Message struct {
	ID                  string               `json:"id"`
	ThreadID            string               `json:"threadId"`
	Subject             string               `json:"subject"`
	Snippet             string               `json:"snippet"`
	Sender              string               `json:"sender"`
	ToRecipients        []string             `json:"toRecipients"`
	CcRecipients        []string             `json:"ccRecipients"`
	BccRecipients       []string             `json:"bccRecipients"`
	AddressDisplayNames []AddressDisplayName `json:"addressDisplayNames"`
	Date                string               `json:"date"`
	InternalDate        string               `json:"internalDate"`
	LabelIDs            []string             `json:"labelIds"`
	PlaintextBody       string               `json:"plaintextBody"`
	HTMLBody            string               `json:"htmlBody"`
	Raw                 string               `json:"raw"`
	AttachmentIDs       []string             `json:"attachmentIds"`
	Attachments         []AttachmentMetadata `json:"attachments"`
	ViewURL             string               `json:"viewUrl"`
	OriginalMessageID   string               `json:"originalMessageId"`
	SizeEstimate        int                  `json:"sizeEstimate"`
	HistoryID           string               `json:"historyId"`
}

// Thread matches Google's Gmail MCP Thread output schema.
type Thread struct {
	ID           string    `json:"id"`
	MessageCount int       `json:"messageCount"`
	Messages     []Message `json:"messages"`
	ViewURL      string    `json:"viewUrl"`
}

// SearchThreadsParams defines inputs for `search_threads`.
type SearchThreadsParams struct {
	Query        string `json:"query,omitempty"`
	PageSize     int    `json:"pageSize,omitempty"`
	PageToken    string `json:"pageToken,omitempty"`
	View         string `json:"view,omitempty"`
	IncludeTrash bool   `json:"includeTrash,omitempty"`
}

// SearchThreadsResponse matches `search_threads` output.
type SearchThreadsResponse struct {
	Threads             []Thread               `json:"threads"`
	NextPageToken       string                 `json:"nextPageToken"`
	ResultCountEstimate string                 `json:"resultCountEstimate"`
	OmittedContent      *OmittedContentSummary `json:"omittedContent,omitempty"`
}

// Draft matches Google's Gmail MCP Draft output schema.
type Draft struct {
	ID            string   `json:"id"`
	MessageID     string   `json:"messageId"`
	ThreadID      string   `json:"threadId"`
	Subject       string   `json:"subject"`
	Snippet       string   `json:"snippet"`
	Sender        string   `json:"sender"`
	ToRecipients  []string `json:"toRecipients"`
	CcRecipients  []string `json:"ccRecipients"`
	BccRecipients []string `json:"bccRecipients"`
	Date          string   `json:"date"`
	LabelIDs      []string `json:"labelIds"`
	PlaintextBody string   `json:"plaintextBody"`
	HTMLBody      string   `json:"htmlBody"`
	Raw           string   `json:"raw"`
	ViewURL       string   `json:"viewUrl"`
}

// ListDraftsResponse matches `list_drafts` output.
type ListDraftsResponse struct {
	Drafts         []Draft                `json:"drafts"`
	NextPageToken  string                 `json:"nextPageToken"`
	OmittedContent *OmittedContentSummary `json:"omittedContent,omitempty"`
}

// CreateDraftParams defines inputs for `create_draft`.
type CreateDraftParams struct {
	To               []string          `json:"to,omitempty"`
	Cc               []string          `json:"cc,omitempty"`
	Bcc              []string          `json:"bcc,omitempty"`
	Subject          string            `json:"subject,omitempty"`
	Body             string            `json:"body,omitempty"`
	HTMLBody         string            `json:"htmlBody,omitempty"`
	ReplyToMessageID string            `json:"replyToMessageId,omitempty"`
	IncludeSignature bool              `json:"includeSignature,omitempty"`
	Attachments      []AttachmentInput `json:"attachments,omitempty"`
}

// UpdateDraftParams defines inputs for `update_draft`.
type UpdateDraftParams struct {
	DraftID     string            `json:"draftId"`
	To          []string          `json:"to,omitempty"`
	Cc          []string          `json:"cc,omitempty"`
	Bcc         []string          `json:"bcc,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	Body        string            `json:"body,omitempty"`
	HTMLBody    string            `json:"htmlBody,omitempty"`
	Attachments []AttachmentInput `json:"attachments,omitempty"`
}

// SendMessageParams defines inputs for `send_message`.
type SendMessageParams struct {
	DraftID          string            `json:"draftId,omitempty"`
	To               []string          `json:"to,omitempty"`
	Cc               []string          `json:"cc,omitempty"`
	Bcc              []string          `json:"bcc,omitempty"`
	Subject          string            `json:"subject,omitempty"`
	Body             string            `json:"body,omitempty"`
	HTMLBody         string            `json:"htmlBody,omitempty"`
	ReplyThreadID    string            `json:"replyThreadId,omitempty"`
	ReplyToMessageID string            `json:"replyToMessageId,omitempty"`
	IncludeSignature bool              `json:"includeSignature,omitempty"`
	Attachments      []AttachmentInput `json:"attachments,omitempty"`
}

// ReplyParams defines inputs for `reply`.
type ReplyParams struct {
	MessageID        string            `json:"messageId"`
	To               []string          `json:"to,omitempty"`
	Cc               []string          `json:"cc,omitempty"`
	Bcc              []string          `json:"bcc,omitempty"`
	Body             string            `json:"body,omitempty"`
	HTMLBody         string            `json:"htmlBody,omitempty"`
	ReplyAll         bool              `json:"replyAll,omitempty"`
	IncludeSignature bool              `json:"includeSignature,omitempty"`
	Attachments      []AttachmentInput `json:"attachments,omitempty"`
}

// ForwardParams defines inputs for `forward`.
type ForwardParams struct {
	MessageID        string            `json:"messageId"`
	To               []string          `json:"to,omitempty"`
	Cc               []string          `json:"cc,omitempty"`
	Bcc              []string          `json:"bcc,omitempty"`
	ForwardText      string            `json:"forwardText,omitempty"`
	HTMLBody         string            `json:"htmlBody,omitempty"`
	IncludeSignature bool              `json:"includeSignature,omitempty"`
	Attachments      []AttachmentInput `json:"attachments,omitempty"`
}

// LabelColor represents Gmail label background/text hex colors.
type LabelColor struct {
	BackgroundColor string `json:"backgroundColor,omitempty"`
	TextColor       string `json:"textColor,omitempty"`
}

// Label matches Google's Gmail MCP Label schema.
type Label struct {
	LabelID               string      `json:"labelId"`
	Name                  string      `json:"name"`
	LabelType             string      `json:"labelType"`
	Color                 *LabelColor `json:"color,omitempty"`
	ColorPreset           string      `json:"colorPreset,omitempty"`
	LabelListVisibility   string      `json:"labelListVisibility,omitempty"`
	MessageListVisibility string      `json:"messageListVisibility,omitempty"`
	MessagesTotal         int         `json:"messagesTotal,omitempty"`
	MessagesUnread        int         `json:"messagesUnread,omitempty"`
	ThreadsTotal          int         `json:"threadsTotal,omitempty"`
	ThreadsUnread         int         `json:"threadsUnread,omitempty"`
}

// ListLabelsResponse matches `list_labels` output.
type ListLabelsResponse struct {
	Labels []Label `json:"labels"`
}

// CreateLabelParams defines inputs for `create_label`.
type CreateLabelParams struct {
	DisplayName            string      `json:"displayName"`
	AutoCreateParentLabels bool        `json:"autoCreateParentLabels,omitempty"`
	ColorPreset            string      `json:"colorPreset,omitempty"`
	Color                  *LabelColor `json:"color,omitempty"`
	LabelListVisibility    string      `json:"labelListVisibility,omitempty"`
	MessageListVisibility  string      `json:"messageListVisibility,omitempty"`
}

// UpdateLabelParams defines inputs for `update_label`.
type UpdateLabelParams struct {
	LabelID               string      `json:"labelId"`
	DisplayName           string      `json:"displayName,omitempty"`
	ColorPreset           string      `json:"colorPreset,omitempty"`
	Color                 *LabelColor `json:"color,omitempty"`
	LabelListVisibility   string      `json:"labelListVisibility,omitempty"`
	MessageListVisibility string      `json:"messageListVisibility,omitempty"`
}

// ToolDescriptor summarizes an upstream tool returned by `tools/list`.
type ToolDescriptor struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// ContentBlock is a single entry inside an MCP `tools/call` response.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// CallToolResult captures the decoded MCP `tools/call` result envelope,
// including HITL `input_required` challenges.
type CallToolResult struct {
	ResultType        string          `json:"resultType,omitempty"`
	Content           []ContentBlock  `json:"content,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
	RequestState      string          `json:"requestState,omitempty"`
	InputRequests     map[string]any  `json:"inputRequests,omitempty"`
	Meta              map[string]any  `json:"_meta,omitempty"`
}

// InputRequiredError indicates the upstream Google MCP server paused a call
// (such as send_message, reply, forward, or DATA_PROTECTION_POLICY reads)
// awaiting human confirmation.
type InputRequiredError struct {
	AccountID     string
	AccountEmail  string
	Endpoint      string
	ToolName      string
	Arguments     map[string]any
	RequestState  string
	InputRequests map[string]any
	PromptMessage string
	QuestionTitle string
	RequestKey    string
	FieldKey      string
	Choices       []string
	ChoiceLabels  []string
}

func (e *InputRequiredError) Error() string {
	msg := strings.TrimSpace(e.PromptMessage)
	if msg == "" {
		msg = fmt.Sprintf("human confirmation required for %s on %s", e.ToolName, e.AccountEmail)
	}
	return msg
}

// MCPError represents a protocol, HTTP, or upstream tool error from gmailmcp.
type MCPError struct {
	HTTPStatus  int
	Code        int
	Message     string
	GoogleError any
	Hint        string
}

func (e *MCPError) Error() string {
	var parts []string
	if e.HTTPStatus > 0 {
		parts = append(parts, fmt.Sprintf("gmailmcp HTTP %d", e.HTTPStatus))
	} else if e.Code != 0 {
		parts = append(parts, fmt.Sprintf("gmailmcp RPC error %d", e.Code))
	} else {
		parts = append(parts, "gmailmcp error")
	}
	if strings.TrimSpace(e.Message) != "" {
		parts = append(parts, strings.TrimSpace(e.Message))
	}
	msg := strings.Join(parts, ": ")
	if e.Hint != "" {
		msg += " (" + e.Hint + ")"
	}
	return msg
}

type presetColorDef struct {
	Preset string
	Bg     string
	Text   string
}

var gmailPresetColors = []presetColorDef{
	{"LABEL_COLOR_PRESET_BLACK", "#000000", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_GRAY", "#434343", "#ffffff"},
	{"LABEL_COLOR_PRESET_GRAY", "#666666", "#ffffff"},
	{"LABEL_COLOR_PRESET_LIGHT_GRAY", "#cccccc", "#000000"},
	{"LABEL_COLOR_PRESET_WHITE", "#ffffff", "#000000"},
	{"LABEL_COLOR_PRESET_RED", "#fb4c2f", "#ffffff"},
	{"LABEL_COLOR_PRESET_ORANGE", "#ffad47", "#000000"},
	{"LABEL_COLOR_PRESET_YELLOW", "#fad165", "#000000"},
	{"LABEL_COLOR_PRESET_GREEN", "#16a765", "#ffffff"},
	{"LABEL_COLOR_PRESET_MINT", "#43d692", "#000000"},
	{"LABEL_COLOR_PRESET_TEAL", "#2da2bb", "#ffffff"},
	{"LABEL_COLOR_PRESET_BLUE", "#4a86e8", "#ffffff"},
	{"LABEL_COLOR_PRESET_PURPLE", "#a479e2", "#ffffff"},
	{"LABEL_COLOR_PRESET_PINK", "#f691b2", "#000000"},
	{"LABEL_COLOR_PRESET_DARK_RED", "#822111", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_ORANGE", "#a46a21", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_GREEN", "#076239", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_BLUE", "#1c4587", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_PURPLE", "#41236d", "#ffffff"},
	{"LABEL_COLOR_PRESET_DARK_PINK", "#83334c", "#ffffff"},
	{"LABEL_COLOR_PRESET_BROWN", "#7a4706", "#ffffff"},
}

// LabelColorPreset returns Google's contrast-safe preset name matching (bg, text),
// or "" if the hex pair is not one of the preset tiles.
func LabelColorPreset(bg, text string) string {
	bg = strings.ToLower(strings.TrimSpace(bg))
	text = strings.ToLower(strings.TrimSpace(text))
	for _, p := range gmailPresetColors {
		if p.Bg == bg && (text == "" || p.Text == text) {
			return p.Preset
		}
	}
	return ""
}

// PresetToHex resolves a Gmail MCP `LABEL_COLOR_PRESET_*` enum into hex colors.
func PresetToHex(preset string) (bg, text string) {
	preset = strings.TrimSpace(preset)
	for _, p := range gmailPresetColors {
		if p.Preset == preset {
			return p.Bg, p.Text
		}
	}
	return "", ""
}
