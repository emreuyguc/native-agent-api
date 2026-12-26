package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

// unlimitedTokens turns off a limit of Codex.
const unlimitedTokens = 1 << 40

// errNotIsolated means that the CLI ignored isolatedDynamicTools, which it does not know before
// 0.179.0. The model would get Codex's own shell tool.
var errNotIsolated = errors.New("this Codex CLI cannot remove its own tools, which a call without a workspace needs; update it")

// isolate makes thread/start a plain model call: the model gets the client's instructions and
// tools, and nothing of Codex or of the owner's profile (built-in tools, skills, MCP servers,
// environment).
func (c *conversation) isolate(params map[string]any) {
	params["ephemeral"] = true
	// Codex would cut a long tool result without telling the model or the client.
	params["config"] = map[string]any{"mcp_servers": map[string]any{}, "tool_output_token_limit": unlimitedTokens}
	params["isolatedDynamicTools"] = true
	params["environments"], params["selectedCapabilityRoots"] = []any{}, []any{}
	// Isolation needs both texts to be explicit. All instructions go into one of them: without
	// tools Codex sends the base instructions twice.
	developer, _ := params["developerInstructions"].(string)
	if system := c.request.SystemPrompt; system != "" && developer != "" {
		developer = system + "\n\n" + developer
	} else if system != "" {
		developer = system
	}
	if c.request.CompatToolDirective && len(c.request.ClientTools) > 0 {
		var directives []string
		switch {
		case c.request.ToolName != "":
			directives = append(directives, fmt.Sprintf("You MUST call the %q function tool in this turn instead of replying with plain text.", c.request.ToolName))
		case c.request.RequireTool:
			directives = append(directives, "You MUST call at least one provided function tool in this turn instead of replying with plain text.")
		}
		if c.request.SingleTool {
			directives = append(directives, "Call at most one function tool in this turn.")
		}
		if len(directives) > 0 {
			note := strings.Join(directives, " ")
			if developer != "" {
				developer += "\n\n" + note
			} else {
				developer = note
			}
		}
	}
	params["baseInstructions"], params["developerInstructions"] = "", developer
	if len(c.request.ClientTools) > 0 {
		tools := make([]map[string]any, 0, len(c.request.ClientTools))
		for _, tool := range c.request.ClientTools {
			if c.request.ToolName != "" && tool.Name != c.request.ToolName {
				continue
			}
			tools = append(tools, map[string]any{
				"type": "function", "name": tool.Name, "description": tool.Description, "inputSchema": tool.Parameters,
			})
		}
		params["dynamicTools"] = tools
	}
	// The raw items of the model's answer carry its tool calls and its reasoning.
	params["experimentalRawEvents"] = len(c.request.Input) > 0
}

// userInput is one part of a turn's input.
type userInput struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
}

// giveHistory puts the client's conversation into the thread and returns the turn's input: the
// last user message, or nothing after a tool result, which the model then goes on from.
func (c *conversation) giveHistory(ctx context.Context, items []agent.Item) ([]userInput, error) {
	input := []userInput{}
	if last := items[len(items)-1]; last.Kind == agent.ItemMessage {
		var err error
		if input, err = turnInput(last.Parts); err != nil {
			return nil, err
		}
		items = items[:len(items)-1]
	}
	if len(items) == 0 {
		return input, nil
	}
	history := make([]any, 0, len(items))
	for i := range items {
		item := items[i]
		native, err := responseItem(item)
		if err != nil {
			return nil, err
		}
		history = append(history, native)
	}
	if _, err := c.call(ctx, "thread/inject_items", map[string]any{"threadId": c.threadID, "items": history}); err != nil {
		return nil, fmt.Errorf("thread/inject_items: %w", err)
	}

	return input, nil
}

func turnInput(parts []agent.Part) ([]userInput, error) {
	input := make([]userInput, 0, len(parts))
	for _, part := range parts {
		switch {
		case part.Image != nil:
			input = append(input, userInput{Type: "image", URL: part.Image.URL()})
		case part.Audio != nil:
			input = append(input, userInput{Type: "audio", URL: part.Audio.URL()})
		case part.File != nil:
			if part.File.Text == "" && part.File.MediaType == "application/pdf" {
				return nil, agent.Invalid("Codex CLI does not support PDF file inputs")
			}
			input = append(input, userInput{Type: "text", Text: part.File.FramedText()})
		default:
			input = append(input, userInput{Type: "text", Text: part.Text})
		}
	}

	return input, nil
}

// reasoningItem is the native reasoning item. Its content is encrypted for the provider, which
// accepts it only under its original ID. Codex gives an item without an ID a new one.
type reasoningItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
}

// responseItem converts an item to the Responses API item that Codex keeps in a thread.
func responseItem(item agent.Item) (any, error) {
	switch item.Kind {
	case agent.ItemToolCall:
		return map[string]string{
			"type": "function_call", "call_id": item.Call.ID, "name": item.Call.Name, "arguments": item.Call.Arguments,
		}, nil
	case agent.ItemToolResult:
		parts, err := contentParts(item.Parts, "input_text")
		if err != nil {
			return nil, err
		}
		var output any = parts
		if len(item.Parts) == 1 && item.Parts[0].Image == nil && item.Parts[0].Audio == nil && item.Parts[0].File == nil {
			output = item.Parts[0].Text
		} else if len(item.Parts) == 0 {
			output = ""
		}
		return map[string]any{"type": "function_call_output", "call_id": item.Call.ID, "output": output}, nil
	case agent.ItemReasoning:
		var native reasoningItem
		if json.Unmarshal(item.Reasoning.Native, &native) != nil || native.Type != "reasoning" || native.EncryptedContent == "" {
			return nil, agent.Invalid("the encrypted reasoning content is not from this agent")
		}
		if len(native.Summary) == 0 || string(native.Summary) == "null" {
			native.Summary = json.RawMessage(`[]`)
		}
		return native, nil
	case agent.ItemMessage:
	}
	kind := "input_text"
	if item.Role == agent.RoleAssistant {
		kind = "output_text"
	}
	parts, err := contentParts(item.Parts, kind)
	if err != nil {
		return nil, err
	}

	message := map[string]any{"type": "message", "role": item.Role, "content": parts}
	if item.Phase != "" {
		message["phase"] = item.Phase
	}

	return message, nil
}

func contentParts(parts []agent.Part, textType string) ([]map[string]string, error) {
	content := make([]map[string]string, 0, len(parts))
	for _, part := range parts {
		switch {
		case part.Image != nil:
			content = append(content, map[string]string{"type": "input_image", "image_url": part.Image.URL()})
		case part.Audio != nil:
			content = append(content, map[string]string{"type": "input_audio", "audio_url": part.Audio.URL()})
		case part.File != nil:
			if part.File.Text == "" && part.File.MediaType == "application/pdf" {
				return nil, agent.Invalid("Codex CLI does not support PDF file inputs")
			}
			content = append(content, map[string]string{"type": textType, "text": part.File.FramedText()})
		default:
			content = append(content, map[string]string{"type": textType, "text": part.Text})
		}
	}

	return content, nil
}

// rawItem looks at one raw item of the model's answer: it remembers a call of a client tool and
// returns finished reasoning.
func (c *conversation) rawItem(params json.RawMessage) []agent.Reasoning {
	var notification struct {
		Item json.RawMessage `json:"item"`
	}
	var item struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Summary   []struct {
			Text string `json:"text"`
		} `json:"summary"`
	}
	if json.Unmarshal(params, &notification) != nil || json.Unmarshal(notification.Item, &item) != nil {
		return nil
	}
	switch item.Type {
	case "function_call":
		if slices.ContainsFunc(c.request.ClientTools, func(tool agent.ClientTool) bool { return tool.Name == item.Name }) {
			call := agent.ToolCall{ID: item.CallID, Name: item.Name, Arguments: item.Arguments}
			c.mu.Lock()
			c.calls = append(c.calls, call)
			c.mu.Unlock()
		}
	case "reasoning":
		reasoning := agent.Reasoning{Native: notification.Item}
		for _, part := range item.Summary {
			reasoning.Summary = append(reasoning.Summary, part.Text)
		}
		return []agent.Reasoning{reasoning}
	}

	return nil
}

// modelStep ends a model call of a client conversation. It returns the run's result when the model
// called client tools; without calls the turn goes on to its end.
func (c *conversation) modelStep(params, raw json.RawMessage) *agent.Result {
	var step struct {
		Usage *nativeTokens `json:"usage"`
	}
	_ = json.Unmarshal(params, &step)
	c.mu.Lock()
	defer c.mu.Unlock()
	if step.Usage != nil {
		if c.tokens == nil {
			c.tokens = &nativeTokens{}
		}
		c.tokens.add(*step.Usage)
	}
	if len(c.calls) == 0 {
		return nil
	}

	return &agent.Result{
		Text: c.text.String(), Outcome: agent.OutcomeCompleted, ToolCalls: c.calls, Tokens: c.turnTokensLocked(),
		Provider: agent.ResultProvider{Provider: agent.NewProvider(Name, ResultFields{Reason: "tool_calls"}, raw)},
	}
}

// compacts reports whether Codex starts to shorten the conversation.
func compacts(params json.RawMessage) bool {
	var started struct {
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
	}

	return json.Unmarshal(params, &started) == nil && started.Item.Type == "contextCompaction"
}

// tooLong is the result of a conversation that Codex could only answer after shortening it.
func tooLong(raw json.RawMessage) *agent.Result {
	return &agent.Result{
		Outcome: agent.OutcomeFailed, Error: "the conversation does not fit the context window of the model", Cause: agent.CauseContext,
		Provider: agent.ResultProvider{Provider: agent.NewProvider(Name, ResultFields{Reason: "context_window"}, raw)},
	}
}

// turnCause reads the native error classification of a failed turn.
func turnCause(native json.RawMessage) agent.Cause {
	var described struct {
		Info json.RawMessage `json:"codexErrorInfo"`
	}
	if json.Unmarshal(native, &described) != nil {
		return ""
	}
	var name string
	if json.Unmarshal(described.Info, &name) == nil {
		return errorCauses[name]
	}
	// The other form names the failure and the provider's HTTP status.
	var failure map[string]struct {
		Status int `json:"httpStatusCode"`
	}
	_ = json.Unmarshal(described.Info, &failure)
	for _, detail := range failure {
		switch detail.Status {
		case 401, 403:
			return agent.CauseLogin
		case 429:
			return agent.CauseRateLimit
		case 503:
			return agent.CauseOverloaded
		}
	}

	return ""
}

var errorCauses = map[string]agent.Cause{
	"unauthorized":       agent.CauseLogin,
	"usageLimitExceeded": agent.CauseUsageLimit,

	"apiKeySpendLimitExceeded":       agent.CauseUsageLimit,
	"projectSpendLimitExceeded":      agent.CauseUsageLimit,
	"organizationSpendLimitExceeded": agent.CauseUsageLimit,

	"rateLimitExceeded":     agent.CauseRateLimit,
	"serverOverloaded":      agent.CauseOverloaded,
	"modelNotFound":         agent.CauseModel,
	"contextWindowExceeded": agent.CauseContext,
	"badRequest":            agent.CauseRequest,
}
var errStepDone = errors.New("codex finished the step")
