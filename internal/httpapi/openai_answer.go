package httpapi

import (
	"encoding/json"
	"fmt"
	"strings"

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
	if !a.open && a.messages == 0 {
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
	id, model    string
	created      int64
	includeUsage bool
	stream       *sseStream
	messages     int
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
	return chatCompletion{
		ID: c.id, Object: "chat.completion", Created: c.created, Model: c.model,
		Choices: []chatChoice{{
			Message:      chatMessage{Role: "assistant", Content: strings.Join(messages, "\n\n")},
			FinishReason: "stop",
		}},
		Usage: c.usage(snapshot),
	}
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
	stop := "stop"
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
	response responseObject
	stream   *sseStream
	sequence int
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

	return response
}

// message is the output item of the next message.
func (r *responseWriter) message(status string, content ...responsePart) responseMessage {
	return responseMessage{
		ID:   fmt.Sprintf("msg_%s_%d", strings.TrimPrefix(r.response.ID, openAIResponsePrefix), len(r.response.Output)),
		Type: "message", Status: status, Role: "assistant", Content: append([]responsePart{}, content...),
	}
}

func outputText(text string) responsePart {
	return responsePart{Type: "output_text", Text: text, Annotations: []struct{}{}, Logprobs: []struct{}{}}
}

func (r *responseWriter) whole(snapshot run.Snapshot, messages []string) any {
	for _, text := range messages {
		r.response.Output = append(r.response.Output, r.message("completed", outputText(text)))
	}

	return r.finished(snapshot, "completed")
}

func (r *responseWriter) send(kind string, fields map[string]any) error {
	fields["type"], fields["sequence_number"] = kind, r.sequence
	r.sequence++
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(r.stream.w, "event: %s\ndata: %s\n\n", kind, data)

	return err
}

// sendPart sends an event about the text part of the message in progress.
func (r *responseWriter) sendPart(kind string, fields map[string]any) error {
	fields["item_id"], fields["output_index"], fields["content_index"] = r.message("").ID, len(r.response.Output), 0

	return r.send(kind, fields)
}

func (r *responseWriter) start(stream *sseStream) error {
	r.stream = stream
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
	r.response.Output = append(r.response.Output, item)

	return r.send("response.output_item.done", map[string]any{"output_index": index, "item": item})
}

func (r *responseWriter) complete(snapshot run.Snapshot) error {
	return r.send("response.completed", map[string]any{"response": r.finished(snapshot, "completed")})
}

func (r *responseWriter) fail(failure *openAIError) error {
	response := r.response
	response.Status, response.Error = "failed", &responseError{Code: "server_error", Message: failure.Body.Message}

	return r.send("response.failed", map[string]any{"response": response})
}
