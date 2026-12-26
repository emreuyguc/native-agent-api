package httpapi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/emreuyguc/native-agent-api/internal/agent"

	"github.com/emreuyguc/native-agent-api/internal/run"
)

// answerSink receives the assistant messages of a turn, piece by piece.
type answerSink interface {
	begin() error
	delta(text string) error
	end(message string) error
}

// answerReader turns the events of a run into assistant messages. Live readers get the partial
// text; what they missed, and what readers of a finished run get, comes from the complete
// message.
type answerReader struct {
	sink answerSink
	// structured answers follow a JSON Schema: only the final result is the answer.
	structured bool

	open     bool
	current  strings.Builder
	messages int
}

func (a *answerReader) event(event run.Event) error {
	if writer, ok := a.sink.(*responseWriter); ok && event.Details != nil {
		for _, reason := range event.Details.Reasoning {
			writer.reasoning(reason)
		}
		writer.phase = event.Details.Phase
	}
	if event.Text == "" || a.structured {
		return nil
	}
	switch event.Type {
	case run.EventPartial:
		if event.Offset != a.current.Len() {
			return nil // An earlier piece was missed: wait for the complete message.
		}
		return a.write(event.Text)
	case run.EventAgent:
		if rest, ok := strings.CutPrefix(event.Text, a.current.String()); ok && rest != "" {
			if err := a.write(rest); err != nil {
				return err
			}
		}
		return a.close()
	}

	return nil
}

// finish ends the answer of a successful run. A turn without messages, such as a native slash
// command, still has a result text.
func (a *answerReader) finish(result string) error {
	if !a.open && a.messages == 0 && result != "" {
		if err := a.write(result); err != nil {
			return err
		}
	}

	return a.close()
}

func (a *answerReader) write(text string) error {
	if !a.open {
		a.open = true
		if err := a.sink.begin(); err != nil {
			return err
		}
	}
	a.current.WriteString(text)

	return a.sink.delta(text)
}

func (a *answerReader) close() error {
	if !a.open {
		return nil
	}
	message := a.current.String()
	a.open = false
	a.messages++
	a.current.Reset()

	return a.sink.end(message)
}

// answerList collects the messages of a finished run.
type answerList []string

func (*answerList) begin() error       { return nil }
func (*answerList) delta(string) error { return nil }
func (l *answerList) end(message string) error {
	*l = append(*l, message)
	return nil
}

func resultText(snapshot run.Snapshot) string {
	if snapshot.Result == nil {
		return ""
	}

	return snapshot.Result.Text
}

// openAITokens adds up a turn's counts as OpenAI does: cached input is part of the input.
func openAITokens(snapshot run.Snapshot) (input, cached, output int64, ok bool) {
	if snapshot.Result == nil || snapshot.Result.Tokens == nil {
		return 0, 0, 0, false
	}
	count := func(value *int64) int64 {
		if value == nil {
			return 0
		}
		return *value
	}
	tokens := *snapshot.Result.Tokens
	cached = count(tokens.CacheRead)

	return count(tokens.Input) + cached + count(tokens.CacheCreation), cached, count(tokens.Output), true
}

// chatWriter writes a chat completion, streamed or whole.
type chatWriter struct {
	id, model       string
	created         int64
	includeUsage    bool
	legacyFunctions bool
	stream          *sseStream
	messages        int
}

func (c *chatWriter) usage(snapshot run.Snapshot) *chatUsage {
	input, cached, output, ok := openAITokens(snapshot)
	if !ok {
		return nil
	}

	return &chatUsage{
		PromptTokens: input, CompletionTokens: output, TotalTokens: input + output,
		PromptTokensDetails: openAICacheUsage{CachedTokens: cached},
	}
}

func (c *chatWriter) whole(snapshot run.Snapshot, messages []string) any {
	choice := c.buildChoice(0, snapshot, messages)
	return chatCompletion{
		ID: c.id, Object: "chat.completion", Created: c.created, Model: c.model,
		Choices: []chatChoice{choice},
		Usage:   c.usage(snapshot),
	}
}

func (c *chatWriter) buildChoice(index int, snapshot run.Snapshot, messages []string) chatChoice {
	calls, finish := chatCalls(snapshot, false)
	msg := chatMessage{Role: "assistant", Content: strings.Join(messages, "\n\n")}
	if c.legacyFunctions && len(calls) > 0 {
		fn := calls[0].Function
		msg.FunctionCall = &fn
		finish = "function_call"
	} else {
		msg.ToolCalls = calls
	}

	return chatChoice{Index: index, Message: msg, FinishReason: finish}
}

func (c *chatWriter) send(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.stream.w, "data: %s\n\n", data)

	return err
}

func (c *chatWriter) chunk(delta chatDelta, finish *string) error {
	chunk := chatChunk{
		ID: c.id, Object: "chat.completion.chunk", Created: c.created, Model: c.model,
		Choices: []chatChunkChoice{{Delta: delta, FinishReason: finish}},
	}
	if c.includeUsage {
		chunk.Usage = json.RawMessage("null")
	}

	return c.send(chunk)
}

func (c *chatWriter) start(stream *sseStream) error {
	c.stream = stream
	empty := ""

	return c.chunk(chatDelta{Role: "assistant", Content: &empty}, nil)
}

func (c *chatWriter) begin() error {
	c.messages++
	if c.messages == 1 {
		return nil
	}

	return c.delta("\n\n")
}

func (c *chatWriter) delta(text string) error { return c.chunk(chatDelta{Content: &text}, nil) }
func (*chatWriter) end(string) error          { return nil }

func (c *chatWriter) complete(snapshot run.Snapshot) error {
	calls, stop := chatCalls(snapshot, true)
	if len(calls) > 0 {
		if c.legacyFunctions {
			fn := calls[0].Function
			if err := c.chunk(chatDelta{FunctionCall: &fn}, nil); err != nil {
				return err
			}
			stop = "function_call"
		} else if err := c.chunk(chatDelta{ToolCalls: calls}, nil); err != nil {
			return err
		}
	}
	if err := c.chunk(chatDelta{}, &stop); err != nil {
		return err
	}
	if usage := c.usage(snapshot); c.includeUsage && usage != nil {
		if err := c.send(chatChunk{
			ID: c.id, Object: "chat.completion.chunk", Created: c.created, Model: c.model,
			Choices: []chatChunkChoice{}, Usage: usage,
		}); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(c.stream.w, "data: [DONE]\n\n")

	return err
}

func (c *chatWriter) fail(failure *openAIError) error { return c.send(failure) }

// responseWriter writes a response object, streamed or whole.
type responseWriter struct {
	response  responseObject
	record    *responseRecord
	phase     string
	encrypted bool
	sequence  int
}

func (r *responseWriter) finished(snapshot run.Snapshot, status string) responseObject {
	response := r.response
	response.Status = status
	if finished := snapshot.Times.FinishedAt; finished != nil && status == "completed" {
		at := finished.Unix()
		response.CompletedAt = &at
	}
	if input, cached, output, ok := openAITokens(snapshot); ok {
		response.Usage = &responseUsage{
			InputTokens: input, InputTokensDetails: openAICacheUsage{CachedTokens: cached},
			OutputTokens: output, TotalTokens: input + output,
		}
	}

	if response.Usage != nil && snapshot.Result.Tokens.Reasoning != nil {
		response.Usage.OutputTokensDetails.ReasoningTokens = *snapshot.Result.Tokens.Reasoning
	}
	return response
}

// message is the output item of the next message.
func (r *responseWriter) message(status string, content ...responsePart) responseMessage {
	parts := append([]responsePart{}, content...)
	return responseMessage{
		ID:   fmt.Sprintf("msg_%s_%d", strings.TrimPrefix(r.response.ID, openAIResponsePrefix), len(r.response.Output)),
		Type: "message", Status: status, Role: "assistant", Content: &parts, Phase: r.phase,
	}
}

func outputText(text string) responsePart {
	return responsePart{Type: "output_text", Text: text, Annotations: []struct{}{}, Logprobs: []struct{}{}}
}

func (r *responseWriter) send(kind string, fields map[string]any) error {
	fields["type"], fields["sequence_number"] = kind, r.sequence
	r.sequence++
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	r.record.publish(kind, data)
	return nil
}

// sendPart sends an event about the text part of the message in progress.
func (r *responseWriter) sendPart(kind string, fields map[string]any) error {
	fields["item_id"], fields["output_index"], fields["content_index"] = r.message("").ID, len(r.response.Output), 0

	return r.send(kind, fields)
}

func (r *responseWriter) start() error {
	if err := r.send("response.created", map[string]any{"response": r.response}); err != nil {
		return err
	}

	return r.send("response.in_progress", map[string]any{"response": r.response})
}

func (r *responseWriter) begin() error {
	if err := r.send("response.output_item.added", map[string]any{
		"output_index": len(r.response.Output), "item": r.message("in_progress"),
	}); err != nil {
		return err
	}

	return r.sendPart("response.content_part.added", map[string]any{"part": outputText("")})
}

func (r *responseWriter) delta(text string) error {
	return r.sendPart("response.output_text.delta", map[string]any{"delta": text, "logprobs": []struct{}{}})
}

func (r *responseWriter) end(text string) error {
	if err := r.sendPart("response.output_text.done", map[string]any{"text": text, "logprobs": []struct{}{}}); err != nil {
		return err
	}
	if err := r.sendPart("response.content_part.done", map[string]any{"part": outputText(text)}); err != nil {
		return err
	}
	item := r.message("completed", outputText(text))
	index := len(r.response.Output)
	item.native = &agent.Item{Role: agent.RoleAssistant, Phase: r.phase, Parts: []agent.Part{{Text: text}}}
	r.phase = ""
	r.response.Output = append(r.response.Output, item)

	return r.send("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func chatCalls(snapshot run.Snapshot, stream bool) ([]chatCall, string) {
	if snapshot.Result == nil || len(snapshot.Result.ToolCalls) == 0 {
		return nil, "stop"
	}
	var calls []chatCall
	for i, c := range snapshot.Result.ToolCalls {
		call := chatCall{ID: c.ID, Type: "function", Function: chatFunction{Name: c.Name, Arguments: c.Arguments}}
		if stream {
			call.Index = &i
		}
		calls = append(calls, call)
	}
	return calls, "tool_calls"
}

func (r *responseWriter) itemID(prefix string) string {
	return fmt.Sprintf("%s_%s_%d", prefix, strings.TrimPrefix(r.response.ID, openAIResponsePrefix), len(r.response.Output))
}

// nativeItemID returns the agent's own ID at the end of a reasoning item ID,
// rs_<run ID>_<index>_<native ID>, or empty.
func nativeItemID(id string) string {
	parts := strings.SplitN(id, "_", 4)
	if len(parts) < 4 {
		return ""
	}

	return parts[3]
}

func (r *responseWriter) reasoning(value agent.Reasoning) {
	parts := []summaryPart{}
	id, encrypted := r.itemID("rs"), ""
	if r.encrypted {
		var native struct {
			ID        string `json:"id"`
			Encrypted string `json:"encrypted_content"`
		}
		_ = json.Unmarshal(value.Native, &native)
		encrypted = native.Encrypted
		// The client keeps this item, so its ID carries the native one that the content is bound to.
		if native.ID != "" {
			id += "_" + native.ID
		}
	}
	item := responseMessage{ID: id, Type: "reasoning", Status: "in_progress", Summary: &parts, native: &agent.Item{Kind: agent.ItemReasoning, Reasoning: value}}
	index := len(r.response.Output)
	_ = r.send("response.output_item.added", map[string]any{"output_index": index, "item": item})
	if r.response.Reasoning.Summary != nil {
		for i, text := range value.Summary {
			part := summaryPart{Type: "summary_text"}
			fields := map[string]any{"output_index": index, "item_id": item.ID, "summary_index": i, "part": part}
			_ = r.send("response.reasoning_summary_part.added", fields)
			delete(fields, "part")
			fields["delta"] = text
			_ = r.send("response.reasoning_summary_text.delta", fields)
			delete(fields, "delta")
			fields["text"] = text
			_ = r.send("response.reasoning_summary_text.done", fields)
			delete(fields, "text")
			part.Text = text
			fields["part"] = part
			_ = r.send("response.reasoning_summary_part.done", fields)
			parts = append(parts, part)
		}
	}
	item.Encrypted, item.Status = encrypted, "completed"
	r.response.Output = append(r.response.Output, item)
	_ = r.send("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func (r *responseWriter) function(call agent.ToolCall) {
	empty := ""
	item := responseMessage{ID: r.itemID("fc"), Type: "function_call", Status: "in_progress", Name: call.Name, CallID: call.ID, Arguments: &empty, native: &agent.Item{Kind: agent.ItemToolCall, Call: call}}
	index := len(r.response.Output)
	_ = r.send("response.output_item.added", map[string]any{"output_index": index, "item": item})
	_ = r.send("response.function_call_arguments.delta", map[string]any{"output_index": index, "item_id": item.ID, "delta": call.Arguments})
	_ = r.send("response.function_call_arguments.done", map[string]any{"output_index": index, "item_id": item.ID, "arguments": call.Arguments, "name": call.Name})
	item.Status, item.Arguments = "completed", &call.Arguments
	r.response.Output = append(r.response.Output, item)
	_ = r.send("response.output_item.done", map[string]any{"output_index": index, "item": item})
}
