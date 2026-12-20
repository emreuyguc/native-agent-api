package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// The types below are the part of the OpenAI API format that the gateway implements
// (docs/openai.md). A request field that is not listed here is accepted, ignored and reported in
// the X-Ignored-Parameters header.

// jsonNull is a field of the format that the gateway never fills.
type jsonNull struct{}

// MarshalJSON implements json.Marshaler.
func (jsonNull) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// Schema implements huma.SchemaProvider.
func (jsonNull) Schema(huma.Registry) *huma.Schema { return &huma.Schema{Type: "null"} }

// openAIContent is the text of a message: a string, or a list of text parts joined by newlines.
type openAIContent string

// UnmarshalJSON implements json.Unmarshaler.
func (c *openAIContent) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '[' {
		var text *string
		if json.Unmarshal(data, &text) != nil {
			return openAIInvalid("content", "content must be a string or a list of text parts")
		}
		*c = ""
		if text != nil {
			*c = openAIContent(*text)
		}

		return nil
	}
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	}
	if json.Unmarshal(data, &parts) != nil {
		return openAIInvalid("content", "content must be a string or a list of text parts")
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text":
			texts = append(texts, part.Text)
		case "refusal":
			texts = append(texts, part.Refusal)
		default:
			return openAIUnsupported("content", fmt.Sprintf("content part type %q is not supported; send text", part.Type))
		}
	}
	*c = openAIContent(strings.Join(texts, "\n"))

	return nil
}

// Schema implements huma.SchemaProvider.
func (openAIContent) Schema(huma.Registry) *huma.Schema {
	part := &huma.Schema{
		Type: huma.TypeObject, AdditionalProperties: true, Required: []string{"type"},
		Properties: map[string]*huma.Schema{
			"type": {Type: huma.TypeString, Description: "`text`, `input_text` or `output_text`."},
			"text": {Type: huma.TypeString},
		},
	}

	return &huma.Schema{
		Description: "A string, or a list of text parts. Images, audio and files are rejected.",
		OneOf:       []*huma.Schema{{Type: huma.TypeString}, {Type: huma.TypeArray, Items: part}},
	}
}

// openAIMessage is one message of a conversation.
type openAIMessage struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Type      string            `json:"type,omitempty" doc:"Responses input only: message, or absent."`
	Role      string            `json:"role"           doc:"system, developer, user or assistant."`
	Content   openAIContent     `json:"content"`
	ToolCalls []json.RawMessage `json:"tool_calls,omitempty" doc:"Rejected: see tools."`
}

// openAIInput is the input of a response: one user message as a string, or a list of messages.
type openAIInput []openAIMessage

// UnmarshalJSON implements json.Unmarshaler.
func (i *openAIInput) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) == nil {
		*i = openAIInput{{Role: "user", Content: openAIContent(text)}}
		return nil
	}
	var items []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &items) != nil {
		return openAIInvalid("input", "input must be a string or a list of messages")
	}
	for _, item := range items {
		if item.Type != "" && item.Type != "message" {
			return openAIUnsupported("input", fmt.Sprintf("input item type %q is not supported; send messages with their text", item.Type))
		}
	}

	return json.Unmarshal(data, (*[]openAIMessage)(i))
}

// Schema implements huma.SchemaProvider.
func (openAIInput) Schema(registry huma.Registry) *huma.Schema {
	return &huma.Schema{
		Description: "One user message as a string, or a list of messages.",
		OneOf:       []*huma.Schema{{Type: huma.TypeString}, huma.SchemaFromType(registry, openAIMessagesType)},
	}
}

// openAIFormat selects the output format: Chat Completions nests the schema in json_schema, the
// Responses API puts it next to type.
type openAIFormat struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Type       string         `json:"type" doc:"text or json_schema. json_object is rejected: send a schema."`
	Schema     map[string]any `json:"schema,omitempty" doc:"Responses only: the JSON Schema of the answer."`
	JSONSchema *struct {
		_ struct{} `json:"-" additionalProperties:"true"`

		Schema map[string]any `json:"schema,omitempty" doc:"JSON Schema of the answer."`
	} `json:"json_schema,omitempty" doc:"Chat Completions only."`
}

// chatCompletionRequest is the body of POST …/chat/completions.
type chatCompletionRequest struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Model           string          `json:"model" doc:"Model ID from GET …/models (or a native model name)." example:"sonnet"`
	Messages        []openAIMessage `json:"messages" doc:"The conversation; the last message must come from the user."`
	Stream          bool            `json:"stream,omitempty" doc:"Stream chat.completion.chunk objects as Server-Sent Events."`
	StreamOptions   *chatStreamOpts `json:"stream_options,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty" doc:"One of the model's efforts from GET /v1/agent/models. Omitted: the CLI decides."`
	ResponseFormat  *openAIFormat   `json:"response_format,omitempty"`
	openAIRejected
	Logprobs  bool              `json:"logprobs,omitempty" doc:"true is rejected."`
	N         *int              `json:"n,omitempty" doc:"Only 1."`
	Audio     json.RawMessage   `json:"audio,omitempty" doc:"Rejected."`
	Functions []json.RawMessage `json:"functions,omitempty" doc:"Rejected: see tools."`
}

type chatStreamOpts struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	IncludeUsage bool `json:"include_usage,omitempty" doc:"Send the token usage in a last chunk."`
}

// openAIRejected are the fields of both operations that the gateway cannot honor and that change
// what the client must do with the answer, so they are an error instead of an ignored field.
type openAIRejected struct {
	Tools []json.RawMessage `json:"tools,omitempty" doc:"A non-empty list is rejected: the agent uses its own tools, in a workspace."`
}

// responseRequest is the body of POST …/responses.
type responseRequest struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Model              string            `json:"model" doc:"Model ID from GET …/models (or a native model name)." example:"sonnet"`
	Input              openAIInput       `json:"input"`
	Instructions       string            `json:"instructions,omitempty" doc:"System message of this response only."`
	PreviousResponseID string            `json:"previous_response_id,omitempty" doc:"Continue the native conversation of this response. Needs a workspace, and the latest response of its conversation."`
	Stream             bool              `json:"stream,omitempty" doc:"Stream response events as Server-Sent Events."`
	Reasoning          *responseEffort   `json:"reasoning,omitempty"`
	Text               *responseText     `json:"text,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty" doc:"Returned in the response; not stored."`
	openAIRejected
	Background   bool            `json:"background,omitempty" doc:"true is rejected: use POST /v1/runs/start."`
	Conversation json.RawMessage `json:"conversation,omitempty" doc:"Rejected: use previous_response_id."`
	Prompt       json.RawMessage `json:"prompt,omitempty" doc:"Rejected: prompt templates are stored at OpenAI."`
}

type responseEffort struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Effort string `json:"effort,omitempty" doc:"One of the model's efforts from GET /v1/agent/models. Omitted: the CLI decides."`
}

type responseText struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Format *openAIFormat `json:"format,omitempty"`
}

// chatCompletion is the answer of POST …/chat/completions.
type chatCompletion struct {
	ID      string       `json:"id" doc:"chatcmpl- and the run ID."`
	Object  string       `json:"object" doc:"chat.completion."`
	Created int64        `json:"created" doc:"Unix time in seconds."`
	Model   string       `json:"model" doc:"The requested model."`
	Choices []chatChoice `json:"choices" doc:"Always one."`
	Usage   *chatUsage   `json:"usage,omitempty" doc:"Absent when the CLI reports no token counts."`
}

type chatChoice struct {
	Index        int         `json:"index"`
	Message      chatMessage `json:"message"`
	Logprobs     jsonNull    `json:"logprobs" doc:"Always null."`
	FinishReason string      `json:"finish_reason" doc:"stop."`
}

type chatMessage struct {
	Role    string  `json:"role" doc:"assistant."`
	Content string  `json:"content" doc:"Every message of the agent's turn, separated by blank lines."`
	Refusal *string `json:"refusal" doc:"Always null."`
}

type chatUsage struct {
	PromptTokens        int64            `json:"prompt_tokens" doc:"Input of every model call of the turn, cached input included."`
	CompletionTokens    int64            `json:"completion_tokens"`
	TotalTokens         int64            `json:"total_tokens"`
	PromptTokensDetails openAICacheUsage `json:"prompt_tokens_details"`
}

type openAICacheUsage struct {
	CachedTokens int64 `json:"cached_tokens"`
}

// chatChunk is one event of a streamed chat completion.
type chatChunk struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Created int64             `json:"created"`
	Model   string            `json:"model"`
	Choices []chatChunkChoice `json:"choices"`
	// Usage is absent unless the client asked for it; then it is null before the last chunk.
	Usage any `json:"usage,omitempty"`
}

type chatChunkChoice struct {
	Index        int       `json:"index"`
	Delta        chatDelta `json:"delta"`
	Logprobs     jsonNull  `json:"logprobs"`
	FinishReason *string   `json:"finish_reason"`
}

type chatDelta struct {
	Role    string  `json:"role,omitempty"`
	Content *string `json:"content,omitempty"`
}

// responseObject is the answer of POST …/responses. Settings the gateway does not control are
// null.
type responseObject struct {
	ID                 string            `json:"id" doc:"resp_ and the run ID."`
	Object             string            `json:"object" doc:"response."`
	CreatedAt          int64             `json:"created_at" doc:"Unix time in seconds."`
	CompletedAt        *int64            `json:"completed_at"`
	Status             string            `json:"status" doc:"in_progress, completed or failed."`
	Background         bool              `json:"background"`
	Error              *responseError    `json:"error"`
	IncompleteDetails  jsonNull          `json:"incomplete_details"`
	Instructions       *string           `json:"instructions"`
	MaxOutputTokens    *int              `json:"max_output_tokens"`
	Metadata           map[string]string `json:"metadata"`
	Model              string            `json:"model" doc:"The requested model."`
	Output             []responseMessage `json:"output" doc:"The messages of the agent's turn, in order."`
	ParallelToolCalls  bool              `json:"parallel_tool_calls"`
	PreviousResponseID *string           `json:"previous_response_id"`
	Reasoning          responseReasoning `json:"reasoning"`
	Store              bool              `json:"store" doc:"true in a workspace: the conversation can be continued."`
	Temperature        *float64          `json:"temperature"`
	Text               responseTextEcho  `json:"text"`
	ToolChoice         string            `json:"tool_choice"`
	Tools              []struct{}        `json:"tools"`
	TopP               *float64          `json:"top_p"`
	Truncation         string            `json:"truncation"`
	Usage              *responseUsage    `json:"usage"`
}

// TransformSchema implements huma.SchemaTransformer: Huma cannot mark an object field nullable.
func (responseObject) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	for _, name := range []string{"error", "usage"} {
		schema.Properties[name] = &huma.Schema{OneOf: []*huma.Schema{schema.Properties[name], jsonNull{}.Schema(nil)}}
	}

	return schema
}

type responseError struct {
	Code    string `json:"code" doc:"server_error."`
	Message string `json:"message"`
}

type responseMessage struct {
	ID      string         `json:"id"`
	Type    string         `json:"type" doc:"message."`
	Status  string         `json:"status" doc:"in_progress or completed."`
	Role    string         `json:"role" doc:"assistant."`
	Content []responsePart `json:"content"`
}

type responsePart struct {
	Type        string     `json:"type" doc:"output_text."`
	Text        string     `json:"text"`
	Annotations []struct{} `json:"annotations"`
	Logprobs    []struct{} `json:"logprobs"`
}

type responseReasoning struct {
	Effort  *string `json:"effort"`
	Summary *string `json:"summary"`
}

type responseTextEcho struct {
	Format openAIFormat `json:"format"`
}

type responseUsage struct {
	InputTokens         int64            `json:"input_tokens" doc:"Input of every model call of the turn, cached input included."`
	InputTokensDetails  openAICacheUsage `json:"input_tokens_details"`
	OutputTokens        int64            `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens" doc:"Always 0: the CLIs do not report it in a common form."`
	} `json:"output_tokens_details"`
	TotalTokens int64 `json:"total_tokens"`
}

// openAIModels is the answer of GET …/models.
type openAIModels struct {
	Object string        `json:"object" doc:"list."`
	Data   []openAIModel `json:"data"`
}

type openAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object" doc:"model."`
	Created int64  `json:"created" doc:"Always 0: the CLIs do not report it."`
	OwnedBy string `json:"owned_by" doc:"Vendor of the CLI."`
}
