package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

// clientServer is the MCP server name of the client's tools. The CLI reaches it over its own
// protocol stream (an SDK server), so the gateway starts no process and opens no port for it.
const clientServer = "client"

// errToolCalls ends the process after a model step that called the client's tools.
var errToolCalls = errors.New("claude called client tools")

// inputLine is one stdin line of a conversation. A history line of the user is not answered; the
// CLI acknowledges it with an empty result.
type inputLine struct {
	Type    string `json:"type"`
	Message struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"message"`
	ShouldQuery *bool `json:"shouldQuery,omitempty"`
}

func newLine(role string, content any) inputLine {
	line := inputLine{Type: role}
	line.Message.Role, line.Message.Content = role, content

	return line
}

// inputLines converts a conversation to stdin lines. Claude's messages alternate, so everything one
// side said in a row becomes one line.
func inputLines(items []agent.Item) ([]inputLine, error) {
	var lines []inputLine
	var blocks []any
	role := ""
	flush := func() {
		if len(blocks) > 0 {
			lines = append(lines, newLine(role, blocks))
		}
		blocks = nil
	}
	for i := range items {
		item := items[i]
		side := agent.RoleAssistant
		if item.Kind == agent.ItemToolResult || item.Kind == agent.ItemMessage && item.Role == agent.RoleUser {
			side = agent.RoleUser
		}
		if side != role {
			flush()
			role = side
		}
		converted, err := contentBlocks(item)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, converted...)
	}
	flush()
	if len(lines) == 0 || lines[len(lines)-1].Type != agent.RoleUser {
		return nil, agent.Invalid("the last message is empty")
	}
	query := false
	for i := range lines[:len(lines)-1] {
		if lines[i].Type == agent.RoleUser {
			lines[i].ShouldQuery = &query
		}
	}

	return lines, nil
}

func contentBlocks(item agent.Item) ([]any, error) {
	switch item.Kind {
	case agent.ItemToolCall:
		return []any{map[string]any{
			"type": "tool_use", "id": toolUseID(item.Call.ID), "name": item.Call.Name, "input": json.RawMessage(item.Call.Arguments),
		}}, nil
	case agent.ItemToolResult:
		parts, err := partBlocks(item.Parts)
		if err != nil {
			return nil, err
		}
		return []any{map[string]any{
			"type": "tool_result", "tool_use_id": toolUseID(item.Call.ID), "content": append([]any{}, parts...),
		}}, nil
	case agent.ItemReasoning:
		var native thinkingBlock
		if json.Unmarshal(item.Reasoning.Native, &native) != nil || !native.valid() {
			return nil, agent.Invalid("the encrypted reasoning content is not from this agent")
		}
		return []any{native}, nil
	case agent.ItemMessage:
	}

	return partBlocks(item.Parts)
}

// partBlocks converts content parts. Claude rejects a text block without text.
func partBlocks(parts []agent.Part) ([]any, error) {
	var blocks []any
	for _, part := range parts {
		switch {
		case part.Image != nil:
			blocks = append(blocks, map[string]any{"type": "image", "source": map[string]string{
				"type": "base64", "media_type": part.Image.MediaType, "data": part.Image.Data,
			}})
		case part.Audio != nil:
			return nil, agent.Invalid("Claude Code does not support audio inputs")
		case part.File != nil:
			if part.File.MediaType == "application/pdf" {
				blocks = append(blocks, map[string]any{"type": "document", "source": map[string]string{
					"type": "base64", "media_type": "application/pdf", "data": part.File.Data,
				}})
			} else {
				blocks = append(blocks, map[string]string{"type": "text", "text": part.File.FramedText()})
			}
		case strings.TrimSpace(part.Text) != "":
			blocks = append(blocks, map[string]string{"type": "text", "text": part.Text})
		}
	}

	return blocks, nil
}

var toolUseIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// toolUseID is the call ID in a form Claude accepts. Other models use other characters.
func toolUseID(id string) string {
	if toolUseIDPattern.MatchString(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))

	return "toolu_" + hex.EncodeToString(sum[:12])
}

// thinkingBlock is Claude's native reasoning. The provider checks the signature.
type thinkingBlock struct {
	Type      string  `json:"type"`
	Thinking  *string `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`
	Data      string  `json:"data,omitempty"`
}

func (b *thinkingBlock) valid() bool {
	return b.Type == "thinking" && b.Thinking != nil && b.Signature != "" || b.Type == "redacted_thinking" && b.Data != ""
}

// open writes the conversation of the request. The CLI keeps the order of history lines only when
// each line of the user is acknowledged before the next line is written.
func (c *conversation) open(ctx context.Context, lines []inputLine) error {
	for _, line := range lines {
		if err := c.write(line); err != nil {
			return err
		}
		if line.ShouldQuery == nil {
			continue
		}
		select {
		case <-c.acknowledged:
		case <-c.ended:
			return errConversationEnded
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return nil
}

// historyTurns is how many native turns the lines open: one for each line of the user.
func historyTurns(lines []inputLine) int {
	if len(lines) < 2 {
		return 0 // No history: nothing to skip.
	}
	turns := 0
	for _, line := range lines {
		if line.Type == agent.RoleUser {
			turns++
		}
	}

	return turns
}

// loading reports whether the event belongs to the history lines. The CLI echoes them and opens a
// turn for each line of the user; only the last turn is the agent's own work.
func (c *conversation) loading(native *nativeEvent) bool {
	switch {
	case c.skipTurns == 0 || native.Type == "control_request" || native.Type == "control_response":
		return false
	case native.Type == "system" && native.Subtype == "init":
		c.skipTurns--
		return c.skipTurns > 0
	case native.Type == "result" && native.IsError != nil && *native.IsError:
		c.skipTurns = 0
		return false
	case native.Type == "result":
		c.acknowledged <- struct{}{}
	}

	return true
}

// mcpRequest is a message of the CLI to the client's tool server.
type mcpRequest struct {
	Subtype    string `json:"subtype"`
	ServerName string `json:"server_name"`
	Message    struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"params"`
	} `json:"message"`
}

// answerTools answers the CLI's MCP messages about the client's tools and reports whether the
// request was one. A call is not answered: the model step that made it ends the process.
func (c *conversation) answerTools(native *nativeEvent) (handled, called bool) {
	var request mcpRequest
	if len(c.tools) == 0 || json.Unmarshal(native.Request, &request) != nil ||
		request.Subtype != "mcp_message" || request.ServerName != clientServer {
		return false, false
	}
	var result any = map[string]any{}
	switch request.Message.Method {
	case "initialize":
		result = map[string]any{
			"protocolVersion": request.Message.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{"name": clientServer, "version": "0"},
		}
	case "tools/list":
		tools := make([]map[string]any, 0, len(c.tools))
		for _, tool := range c.tools {
			tools = append(tools, map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": tool.Parameters})
		}
		result = map[string]any{"tools": tools}
	case "tools/call":
		return true, true
	}
	response := map[string]any{"jsonrpc": "2.0", "result": result, "id": 0}
	if len(request.Message.ID) > 0 {
		response["id"] = request.Message.ID
	}
	// A write fails only when the process ends, which its exit reports.
	_ = c.write(controlResponse(native.RequestID, map[string]any{"mcp_response": response}))

	return true, false
}

// modelStep follows the main agent's current model call: its client tool calls and its usage.
type modelStep struct {
	streaming bool
	text      string
	calls     []agent.ToolCall
	usage     nativeTokenUsage
}

// stream records a stream event and reports whether it ended a step that called client tools.
func (s *modelStep) stream(native *nativeEvent) bool {
	switch native.Event.Type {
	case "message_start":
		*s = modelStep{streaming: true, usage: native.Event.Message.Usage}
	case "message_delta":
		s.usage.update(native.Event.Usage)
	case "message_stop":
		s.streaming = false
		return len(s.calls) > 0
	}

	return false
}

// record reads the content of an assistant event: client tool calls and finished reasoning.
func (s *modelStep) record(native *nativeEvent, tools []agent.ClientTool) []agent.Reasoning {
	var blocks []json.RawMessage
	if native.Message == nil || json.Unmarshal(native.Message.Content, &blocks) != nil {
		return nil
	}
	var reasoning []agent.Reasoning
	for _, raw := range blocks {
		var block struct {
			Type     string          `json:"type"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Thinking string          `json:"thinking"`
			Text     string          `json:"text"`
		}
		_ = json.Unmarshal(raw, &block)
		switch block.Type {
		case "tool_use":
			if slices.ContainsFunc(tools, func(tool agent.ClientTool) bool { return tool.Name == block.Name }) {
				s.calls = append(s.calls, agent.ToolCall{ID: block.ID, Name: block.Name, Arguments: string(block.Input)})
			}
		case "thinking", "redacted_thinking":
			finished := agent.Reasoning{Native: bytes.Clone(raw)}
			if block.Thinking != "" {
				finished.Summary = []string{block.Thinking}
			}
			reasoning = append(reasoning, finished)
		case "text":
			s.text += block.Text
		}
	}

	return reasoning
}

// result is the turn's result when the step called client tools.
func (s *modelStep) result(raw json.RawMessage) *agent.Result {
	return &agent.Result{
		Text: s.text, Outcome: agent.OutcomeCompleted, ToolCalls: s.calls, Tokens: s.usage.common(),
		Provider: agent.ResultProvider{Provider: agent.NewProvider(Name, ResultFields{Reason: "tool_use"}, raw)},
	}
}

// errorCauses maps the native error of an assistant event.
var errorCauses = map[string]agent.Cause{
	"authentication_failed": agent.CauseLogin,
	"oauth_org_not_allowed": agent.CauseLogin,
	"billing_error":         agent.CauseUsageLimit,
	"rate_limit":            agent.CauseRateLimit,
	"overloaded":            agent.CauseOverloaded,
	"model_not_found":       agent.CauseModel,
	"invalid_request":       agent.CauseRequest,
}

// failureCause classifies a failed result by the error events before it.
func (c *conversation) failureCause(native *nativeEvent) agent.Cause {
	switch {
	case native.TerminalReason == "prompt_too_long":
		return agent.CauseContext
	case c.limitReached:
		return agent.CauseUsageLimit
	default:
		return errorCauses[c.lastError]
	}
}
