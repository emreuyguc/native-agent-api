package httpapi

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

type summaryPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}
type chatFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type chatCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type FunctionSpec struct {
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      *bool          `json:"strict"`
}
type functionTool struct {
	Type string `json:"type"`
	FunctionSpec
	Function *FunctionSpec `json:"function,omitempty"`
}

type callPolicy struct {
	choice          any
	required        bool
	name            string
	parallel        bool
	legacyFunctions bool
	jsonObject      bool
	retryToolChoice bool
	schemas         map[string]*jsonschema.Schema
}

// configureLegacy maps deprecated Chat Completions functions and function_call onto tools.
func configureLegacyFunctions(req *agent.Request, functions []FunctionSpec, functionCall json.RawMessage) (callPolicy, error) {
	noParallel := false
	opts := functionOptions{Parallel: &noParallel}
	for i := range functions {
		spec := functions[i]
		opts.Tools = append(opts.Tools, functionTool{Type: "function", Function: &spec})
	}
	if present(functionCall) {
		var mode string
		if json.Unmarshal(functionCall, &mode) == nil {
			switch mode {
			case "auto", "none":
				opts.ToolChoice = functionCall
			default:
				return callPolicy{}, openAIUnsupported("function_call", "expected auto, none or {name}")
			}
		} else {
			var named struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(functionCall, &named) != nil || named.Name == "" {
				return callPolicy{}, openAIInvalid("function_call", "expected auto, none or {name}")
			}
			raw, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]string{"name": named.Name}})
			opts.ToolChoice = raw
		}
	}
	policy, err := opts.configure(req, true)
	policy.legacyFunctions = true

	return policy, err
}

func (f functionOptions) configure(req *agent.Request, chat bool) (callPolicy, error) {
	p := callPolicy{choice: "auto", parallel: f.Parallel == nil || *f.Parallel, schemas: make(map[string]*jsonschema.Schema)}
	if present(f.ToolChoice) {
		var choice string
		if json.Unmarshal(f.ToolChoice, &choice) == nil {
			switch choice {
			case "required":
				p.required = true
			case "auto", "none":
			default:
				return p, openAIUnsupported("tool_choice", "expected auto, none, required or a named function")
			}
			p.choice = choice
		} else {
			var named functionTool
			if json.Unmarshal(f.ToolChoice, &named) != nil || named.Type != "function" || chat != (named.Function != nil) {
				return p, openAIUnsupported("tool_choice", "expected a named function")
			}
			name := named.Name
			if chat {
				name = named.Function.Name
			}
			if name == "" {
				return p, openAIInvalid("tool_choice", "missing function name")
			}
			p.required, p.name, p.choice = true, name, map[string]string{"type": "function", "name": name}
		}

	}
	if !req.Stateless() && (len(f.Tools) > 0 || p.choice == "none") {
		return p, openAIUnsupported("tools", "workspace runs use native tools")
	}
	req.RequireTool, req.ToolName, req.SingleTool = p.required, p.name, !p.parallel || p.name != ""
	for _, tool := range f.Tools {
		if tool.Type != "function" || chat != (tool.Function != nil) {
			return p, openAIUnsupported("tools", "expected a function tool")
		}
		spec := tool.FunctionSpec
		if chat {
			spec = *tool.Function
		}
		if spec.Parameters == nil {
			spec.Parameters = map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
		}
		if spec.Strict != nil && *spec.Strict {
			schema, err := strictSchema(spec.Parameters)
			if err != nil {
				return p, err
			}
			p.schemas[spec.Name] = schema
		}
		if p.choice != "none" {
			req.ClientTools = append(req.ClientTools, agent.ClientTool{Name: spec.Name, Description: spec.Description, Parameters: spec.Parameters})
		}
	}
	return p, nil
}

// strictSchema never resolves references outside the supplied document.
func strictSchema(params map[string]any) (*jsonschema.Schema, error) {
	invalid := openAIInvalid("tools", "strict functions require closed objects with all properties required and a supported schema")
	if !closedSchema(params, 0) {
		return nil, invalid
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(jsonschema.SchemeURLLoader{})
	const uri = "urn:gateway:function"
	if c.AddResource(uri, params) != nil {
		return nil, invalid
	}
	schema, err := c.Compile(uri)
	if err != nil {
		return nil, invalid
	}
	return schema, nil
}

func closedSchema(v map[string]any, depth int) bool {
	if depth > 10 {
		return false
	}
	for k := range v {
		switch k {
		case "type", "description", "properties", "required", "additionalProperties", "enum", "items", "title":
		default:
			return false
		}
	}
	switch v["type"] {
	case "object":
		props, _ := v["properties"].(map[string]any)
		required, _ := v["required"].([]any)
		if v["additionalProperties"] != false || len(required) != len(props) {
			return false
		}
		for name, child := range props {
			sub, _ := child.(map[string]any)
			if !slices.Contains(required, any(name)) || !closedSchema(sub, depth+1) {
				return false
			}
		}
		return true
	case "array":
		sub, _ := v["items"].(map[string]any)
		return closedSchema(sub, depth+1)
	case "string", "boolean", "integer", "number", "null":
		return true
	}
	return false
}

func (p callPolicy) check(result *agent.Result) *openAIError {
	if result == nil {
		return nil
	}
	if p.required && len(result.ToolCalls) == 0 || p.name != "" && (len(result.ToolCalls) != 1 || result.ToolCalls[0].Name != p.name) {
		return newOpenAIError(502, "tool_choice_not_satisfied", "the model did not return the required function call", "tool_choice")
	}
	if !p.parallel && len(result.ToolCalls) > 1 {
		return newOpenAIError(502, "server_error", "the CLI returned multiple calls with parallel_tool_calls disabled", "")
	}
	for _, call := range result.ToolCalls {
		var obj map[string]any
		schema := p.schemas[call.Name]
		if call.ID == "" || json.Unmarshal([]byte(call.Arguments), &obj) != nil || obj == nil || schema != nil && schema.Validate(obj) != nil {
			return newOpenAIError(502, "invalid_tool_arguments", "the model returned invalid function arguments", "")
		}
	}
	return nil
}

func translateMessages(req *agent.Request, param string, messages []openAIMessage, unseal func(string) (string, bool)) error {
	var instructions []string
	if req.SystemPrompt != "" {
		instructions = append(instructions, req.SystemPrompt)
	}
	if req.AppendSystemPrompt != "" {
		instructions = append(instructions, req.AppendSystemPrompt)
	}
	start := len(req.Input)
	legacySeq := 0
	var legacyOpenID string
	for i := range messages {
		m := &messages[i]
		if m.resolved != nil {
			req.Input = append(req.Input, *m.resolved)
			continue
		}
		if param == "messages" && m.Type != "" {
			return openAIUnsupported(param, "expected chat messages")
		}
		switch m.Type {
		case "function_call":
			req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolCall, Call: agent.ToolCall{ID: m.CallID, Name: m.Name, Arguments: m.Arguments}})
		case "function_call_output":
			req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolResult, Call: agent.ToolCall{ID: m.CallID}, Parts: m.Output})
		case "compaction":
			if unseal == nil {
				return openAIUnsupported(param, "compaction items require NATIVE_AGENT_OPENAI_COMPAT=emulate")
			}
			summary, ok := unseal(m.Encrypted)
			if !ok {
				return openAIInvalid(param, "invalid or expired compaction item")
			}
			req.Input = append(req.Input, agent.Item{
				Kind:  agent.ItemMessage,
				Role:  agent.RoleAssistant,
				Parts: []agent.Part{{Text: "[Compacted prior conversation summary]\n" + summary}},
			})
		case "reasoning":
			if m.Encrypted == "" {
				return openAIInvalid(param, "reasoning needs encrypted_content or a stored item ID")
			}
			native := map[string]any{"type": "reasoning", "encrypted_content": m.Encrypted, "summary": m.Summary}
			if id := nativeItemID(m.ID); id != "" {
				native["id"] = id
			}
			data, _ := json.Marshal(native)
			req.Input = append(req.Input, agent.Item{Kind: agent.ItemReasoning, Reasoning: agent.Reasoning{Native: data}})
		case "", "message":
			if err := m.appendMessage(req, param, &instructions, &legacySeq, &legacyOpenID); err != nil {
				return err
			}
		default:
			return openAIUnsupported(param, "unsupported input item type")
		}
	}
	if len(req.Input) == start {
		return openAIInvalid(param, "expected a user message or tool output")
	}
	last := req.Input[len(req.Input)-1]
	if last.Kind != agent.ItemToolResult && last.Role != agent.RoleUser {
		return openAIInvalid(param, "the last message must come from the user or be a tool output")
	}
	system := strings.Join(instructions, agent.MessageSeparator)
	if req.Stateless() {
		req.SystemPrompt = system
		return nil
	}
	if len(req.Input) != 1 || last.Kind != agent.ItemMessage {
		return openAIUnsupported(param, "send one user message in a workspace and continue with previous_response_id")
	}
	hasRich := slices.ContainsFunc(last.Parts, func(p agent.Part) bool { return p.Image != nil || p.Audio != nil || p.File != nil })
	if hasRich {
		req.PromptParts, req.Prompt = last.Parts, ""
	} else {
		req.Prompt, req.PromptParts = plainText(last.Parts), nil
	}
	req.AppendSystemPrompt, req.Input = system, nil
	return nil
}

func plainText(parts []agent.Part) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.File != nil && part.File.Text != "" {
			texts = append(texts, part.File.FramedText())
		} else if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (m *openAIMessage) appendMessage(req *agent.Request, param string, instructions *[]string, legacySeq *int, legacyOpenID *string) error {
	for _, part := range m.Content {
		if (part.Image != nil || part.Audio != nil || part.File != nil) && m.Role != "user" {
			return openAIUnsupported(param, "media and file attachments require a user message")
		}
	}
	if (len(m.ToolCalls) > 0 || m.FunctionCall != nil) && (m.Role != "assistant" || param != "messages") {
		return openAIInvalid(param, "tool_calls and function_call require an assistant chat message")
	}
	switch m.Role {
	case "system", "developer":
		*instructions = append(*instructions, plainText(m.Content))
	case "tool":
		if m.ToolCallID == "" || param != "messages" {
			return openAIUnsupported(param, "a chat tool message needs tool_call_id")
		}
		req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolResult, Call: agent.ToolCall{ID: m.ToolCallID}, Parts: m.Content})
	case "function":
		if param != "messages" || m.Name == "" || *legacyOpenID == "" {
			return openAIInvalid(param, "a chat function message needs name matching the previous function_call")
		}
		req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolResult, Call: agent.ToolCall{ID: *legacyOpenID}, Parts: m.Content})
		*legacyOpenID = ""
	case "user", "assistant":
		if m.Phase != "" && (m.Role != "assistant" || !slices.Contains(agent.Phases, m.Phase)) {
			return openAIInvalid(param, "invalid assistant phase")
		}
		if len(m.Content) > 0 {
			req.Input = append(req.Input, agent.Item{Role: m.Role, Parts: m.Content, Phase: m.Phase})
		} else if len(m.ToolCalls) == 0 && m.FunctionCall == nil {
			return openAIInvalid(param, "missing message content")
		}
		if m.FunctionCall != nil {
			*legacySeq++
			callID := fmt.Sprintf("legacy_fn_%d", *legacySeq)
			*legacyOpenID = callID
			req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolCall, Call: agent.ToolCall{ID: callID, Name: m.FunctionCall.Name, Arguments: m.FunctionCall.Arguments}})
		}
		for _, call := range m.ToolCalls {
			if call.Type != "function" {
				return openAIUnsupported(param, "only function calls are supported")
			}
			req.Input = append(req.Input, agent.Item{Kind: agent.ItemToolCall, Call: agent.ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}})
		}
	default:
		return openAIUnsupported(param, "unsupported message role")
	}
	return nil
}
