package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/agent/agenttest"
	"github.com/emreuyguc/native-agent-api/internal/config"
)

// talkative answers with two messages and reports tokens; the first is streamed in pieces, the
// second arrives only complete, as for a reader that missed its pieces.
func talkative(ctx context.Context, s *agenttest.Session) error {
	for {
		in, ok := s.Next(ctx)
		if !ok {
			return ctx.Err()
		}
		if in.Kind == agenttest.InputClose {
			return nil
		}
		one, two, three, four := int64(1), int64(2), int64(3), int64(4)
		if err := errors.Join(
			s.StartTurn(), s.Partial("I will "), s.Partial("look."), s.Message("I will look."),
			s.Emit("tool", `{"type":"tool"}`), s.Message("It is blue."),
			s.FinishWithUsage("It is blue.", false, &agent.Tokens{Input: &one, Output: &two, CacheRead: &three, CacheCreation: &four}),
		); err != nil {
			return err
		}
	}
}

type chatAnswer struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Prompt  int `json:"prompt_tokens"`
		Output  int `json:"completion_tokens"`
		Total   int `json:"total_tokens"`
		Details struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

type responseAnswer struct {
	ID       string  `json:"id"`
	Status   string  `json:"status"`
	Store    bool    `json:"store"`
	Previous *string `json:"previous_response_id"`
	Output   []struct {
		Status  string `json:"status"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type openAIFailure struct {
	Error struct {
		Message string  `json:"message"`
		Type    string  `json:"type"`
		Param   *string `json:"param"`
		Code    string  `json:"code"`
	} `json:"error"`
}

// sseData returns the data of every event.
func sseData(body []byte) []string {
	var data []string
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
			data = append(data, value)
		}
	}

	return data
}

func TestOpenAIChatCompletion(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: talkative}
	server := newServer(t, testConfig(t), fake)

	resp, body := do(t, http.MethodPost, server.URL+"/openai/v1/chat/completions", strings.NewReader(`{
		"model":"sonnet","temperature":0.2,"seed":null,"x-bad name":1,"max_tokens":5,
		"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"Hi <b>"},
			{"role":"assistant","content":"Hello"},{"role":"user","content":[{"type":"text","text":"Which"},{"type":"text","text":"color?"}]}]}`))
	answer := decode[chatAnswer](t, body)
	if resp.StatusCode != http.StatusOK || answer.Object != "chat.completion" || len(answer.Choices) != 1 ||
		answer.Choices[0].Message.Content != "I will look.\n\nIt is blue." || *answer.Choices[0].FinishReason != "stop" {
		t.Fatalf("chat: %d %s", resp.StatusCode, body)
	}
	if u := answer.Usage; u == nil || u.Prompt != 8 || u.Output != 2 || u.Total != 10 || u.Details.Cached != 3 {
		t.Fatalf("usage: %s", body)
	}
	if got := resp.Header.Get("X-Ignored-Parameters"); got != "max_tokens, temperature" {
		t.Fatalf("ignored = %q", got)
	}
	if answer.ID != "chatcmpl-"+resp.Header.Get("X-Run-ID") || resp.Header.Get("X-Session-ID") != "" {
		t.Fatalf("ids: %s %v", answer.ID, resp.Header)
	}
	got := fake.LastRequest()
	if !got.Stateless() || got.SystemPrompt != "Be brief." || got.Effort != "" ||
		len(got.Input) != 3 || got.Input[0].Parts[0].Text != "Hi <b>" || got.Input[1].Role != "assistant" || got.Input[1].Parts[0].Text != "Hello" || len(got.Input[2].Parts) != 2 || got.Input[2].Parts[1].Text != "color?" || got.Prompt != "" {
		t.Fatalf("request: %+v", got)
	}
}

func TestOpenAIChatStream(t *testing.T) {
	t.Parallel()
	server := newServer(t, testConfig(t), &agenttest.Agent{Script: talkative})

	resp, body := do(t, http.MethodPost, server.URL+"/openai/v1/chat/completions", strings.NewReader(
		`{"model":"sonnet","stream":true,"stream_options":{"include_usage":true},"top_p":1,"messages":[{"role":"user","content":"hi"}]}`))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("X-Ignored-Parameters") != "top_p" {
		t.Fatalf("stream: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	data := sseData(body)
	if data[len(data)-1] != "[DONE]" {
		t.Fatalf("no [DONE]: %s", body)
	}
	var text strings.Builder
	for _, raw := range data[:len(data)-2] {
		chunk := decode[chatAnswer](t, []byte(raw))
		if chunk.Object != "chat.completion.chunk" || len(chunk.Choices) != 1 || !strings.Contains(raw, `"usage":null`) {
			t.Fatalf("chunk %s", raw)
		}
		text.WriteString(chunk.Choices[0].Delta.Content)
	}
	if text.String() != "I will look.\n\nIt is blue." {
		t.Fatalf("text %q", text.String())
	}
	if last := decode[chatAnswer](t, []byte(data[len(data)-2])); len(last.Choices) != 0 || last.Usage == nil || last.Usage.Total != 10 {
		t.Fatalf("usage chunk %s", data[len(data)-2])
	}
}

func TestOpenAIResponseStream(t *testing.T) {
	t.Parallel()
	server := newServer(t, testConfig(t), &agenttest.Agent{Script: talkative})

	_, body := do(t, http.MethodPost, server.URL+"/openai/v1/responses", strings.NewReader(`{"model":"sonnet","stream":true,"input":"hi"}`))
	var (
		kinds []string
		text  strings.Builder
	)
	var last struct {
		Response responseAnswer `json:"response"`
	}
	for i, raw := range sseData(body) {
		event := decode[struct {
			Type     string `json:"type"`
			Sequence int    `json:"sequence_number"`
			Delta    string `json:"delta"`
		}](t, []byte(raw))
		if event.Sequence != i {
			t.Fatalf("event %d has sequence_number %d", i, event.Sequence)
		}
		text.WriteString(event.Delta)
		kinds = append(kinds, strings.TrimPrefix(event.Type, "response."))
		if event.Type == "response.completed" {
			last = decode[struct {
				Response responseAnswer `json:"response"`
			}](t, []byte(raw))
		}
	}
	// How many pieces a message arrives in depends on timing; their sum does not.
	kinds = slices.Compact(kinds)
	const message = "output_item.added content_part.added output_text.delta output_text.done content_part.done output_item.done "
	if got, want := strings.Join(kinds, " "), "created in_progress "+message+message+"completed"; got != want {
		t.Fatalf("events\n got %s\nwant %s", got, want)
	}
	if text.String() != "I will look.It is blue." {
		t.Fatalf("deltas %q", text.String())
	}
	if output := last.Response.Output; len(output) != 2 || output[0].Content[0].Text != "I will look." || output[1].Content[0].Text != "It is blue." {
		t.Fatalf("output %+v", output)
	}
}

// TestOpenAIResponseContinues: previous_response_id continues the native conversation of the
// session, also after a failed attempt, but never from an older response or another workspace.
func TestOpenAIResponseContinues(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: func(ctx context.Context, s *agenttest.Session) error {
		if strings.Contains(s.Request.Prompt, "fail") {
			return errors.New("broken")
		}
		return agenttest.Echo(ctx, s)
	}}
	server := newServer(t, testConfig(t), fake)
	id, other := newWorkspace(t, server.URL), newWorkspace(t, server.URL)
	ask := func(workspaceID, input, previous string) (*http.Response, []byte) {
		payload, _ := json.Marshal(map[string]any{"model": "sonnet", "input": input, "previous_response_id": previous, "instructions": "Be brief."})
		return do(t, http.MethodPost, server.URL+"/openai/workspaces/"+workspaceID+"/bypass/v1/responses", strings.NewReader(string(payload)))
	}

	resp, body := ask(id, "one", "")
	first := decode[responseAnswer](t, body)
	session := resp.Header.Get("X-Session-ID")
	if first.Status != "completed" || !first.Store || first.Output[0].Content[0].Text != "echo: one" || session == "" {
		t.Fatalf("first: %d %s", resp.StatusCode, body)
	}
	if got := fake.LastRequest(); got.SessionMode != agent.SessionNew || got.AppendSystemPrompt != "Be brief." || !got.FreshSystemPrompt || got.SystemPrompt != "" || got.Permissions != agent.PermissionsBypass {
		t.Fatalf("first request: %+v", got)
	}
	if resp, body = ask(id, "fail", first.ID); resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("failed run: %d %v %s", resp.StatusCode, resp.Header, body)
	}
	resp, body = ask(id, "two", first.ID)
	second := decode[responseAnswer](t, body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Session-ID") != session || second.Previous == nil || *second.Previous != first.ID {
		t.Fatalf("second: %d %s", resp.StatusCode, body)
	}
	if got := fake.LastRequest(); got.SessionMode != agent.SessionResume || got.SessionID != session || got.Prompt != "two" {
		t.Fatalf("second request: %+v", got)
	}
	for name, previous := range map[string][2]string{
		"older response": {id, first.ID}, "another workspace": {other, second.ID}, "unknown": {id, "resp_x"},
	} {
		resp, body = ask(previous[0], "three", previous[1])
		if failure := decode[openAIFailure](t, body); resp.StatusCode != http.StatusBadRequest || failure.Error.Code != "previous_response_not_found" {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
}

// TestOpenAISessionContinuesNatively: a session from an OpenAI client stays usable in the gateway
// API, with the remembered choice to leave the effort to the CLI.
func TestOpenAISessionContinuesNatively(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{}
	server := newServer(t, testConfig(t), fake)
	id := newWorkspace(t, server.URL)
	resp, _ := do(t, http.MethodPost, server.URL+"/openai/workspaces/"+id+"/deny/v1/responses", strings.NewReader(`{"model":"sonnet","input":"one"}`))
	session := resp.Header.Get("X-Session-ID")
	resp, body := do(t, http.MethodPost, server.URL+"/v1/sessions/"+session+"/continue", strings.NewReader(`{"prompt":"two"}`))
	if got := fake.LastRequest(); resp.StatusCode != http.StatusAccepted || got.Prompt != "two" || got.Effort != "" || got.SessionMode != agent.SessionResume {
		t.Fatalf("continue: %d %s %+v", resp.StatusCode, body, got)
	}
}

// TestOpenAIWorkspacePermissions covers docs/security.md F-10: the base URL decides what the
// agent may do, and deny never waits for an answer that cannot come.
func TestOpenAIWorkspacePermissions(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: agenttest.Permission}
	server := newServer(t, testConfig(t), fake)
	id := newWorkspace(t, server.URL)
	chat := func(base string) (*http.Response, string) {
		resp, body := do(t, http.MethodPost, server.URL+"/openai/"+base+"/chat/completions",
			strings.NewReader(`{"model":"sonnet","messages":[{"role":"user","content":"write"}]}`))
		if resp.StatusCode != http.StatusOK {
			return resp, string(body)
		}
		return resp, decode[chatAnswer](t, body).Choices[0].Message.Content
	}

	if _, answer := chat("workspaces/" + id + "/deny/v1"); !strings.HasPrefix(answer, "allow=false message=Denied") {
		t.Fatalf("deny: %s", answer)
	}
	if got := fake.LastRequest(); got.Permissions != agent.PermissionsAsk || !got.HostApproval {
		t.Fatalf("deny runs with permissions %q, host approval %v", got.Permissions, got.HostApproval)
	}
	// A rule the owner granted through the gateway API still allows its kind.
	resp, body := do(t, http.MethodPost, server.URL+"/v1/runs/start", strings.NewReader(
		`{"workspace_id":"`+id+`","prompt":"write",`+modelJSON+`,"tools":{"permissions":"ask"}}`))
	runID := decode[struct {
		ID string `json:"run_id"`
	}](t, body).ID
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start: %s", body)
	}
	allow := server.URL + "/v1/runs/" + runID + "/permissions/perm-1/allow"
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if resp, body = do(t, http.MethodPost, allow, strings.NewReader(`{"scope":"workspace"}`)); resp.StatusCode == http.StatusAccepted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("allow: %d %s", resp.StatusCode, body)
		}
	}
	if _, answer := chat("workspaces/" + id + "/deny/v1"); !strings.HasPrefix(answer, "allow=true") {
		t.Fatalf("deny with a rule: %s", answer)
	}
	for _, base := range []string{"workspaces/" + id + "/ask/v1", "workspaces/" + id + "/v1", "workspaces/nope/bypass/v1"} {
		if resp, answer := chat(base); resp.StatusCode < 400 || resp.StatusCode >= 500 || !strings.Contains(answer, `"error":{`) {
			t.Errorf("%s: %d %s", base, resp.StatusCode, answer)
		}
	}
}

// TestOpenAIControlRequestIsRejected: nobody can answer a native control request either.
func TestOpenAIControlRequestIsRejected(t *testing.T) {
	t.Parallel()
	server := newServer(t, testConfig(t), &agenttest.Agent{Script: agenttest.Hook})
	_, body := do(t, http.MethodPost, server.URL+"/openai/v1/responses", strings.NewReader(`{"model":"sonnet","input":"hi"}`))
	if answer := decode[responseAnswer](t, body); answer.Status != "completed" || !strings.Contains(answer.Output[0].Content[0].Text, "error=No client can answer") {
		t.Fatalf("answer: %s", body)
	}
}

func TestOpenAIRejectsWhatItCannotHonor(t *testing.T) {
	t.Parallel()
	server := newServer(t, testConfig(t), &agenttest.Agent{})
	const user = `"model":"sonnet","messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct{ name, path, body, param, code string }{
		{"tools", "chat/completions", `{` + user + `,"tools":[{"type":"function"}]}`, "tools", "unsupported_parameter"},
		{"functions", "chat/completions", `{` + user + `,"functions":[{}],"tools":[{"type":"function"}]}`, "functions", "invalid_request"},
		{"n", "chat/completions", `{` + user + `,"n":2}`, "n", "unsupported_parameter"},
		{"logprobs", "chat/completions", `{` + user + `,"logprobs":true}`, "logprobs", "unsupported_parameter"},
		{"audio", "chat/completions", `{` + user + `,"audio":{}}`, "audio", "unsupported_parameter"},
		{"json_object", "chat/completions", `{` + user + `,"response_format":{"type":"json_object"}}`, "response_format", "unsupported_parameter"},
		{"schema missing", "chat/completions", `{` + user + `,"response_format":{"type":"json_schema"}}`, "response_format", "invalid_request"},
		{"image", "chat/completions", `{"model":"sonnet","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, "content", "unsupported_parameter"},
		{"tool role", "chat/completions", `{"model":"sonnet","messages":[{"role":"tool","content":"x"}]}`, "messages", "unsupported_parameter"},
		{"tool calls", "chat/completions", `{"model":"sonnet","messages":[{"role":"assistant","content":null,"tool_calls":[{}]},{"role":"user","content":"x"}]}`, "messages", "unsupported_parameter"},
		{"assistant last", "chat/completions", `{"model":"sonnet","messages":[{"role":"assistant","content":"x"}]}`, "messages", "invalid_request"},
		{"no messages", "chat/completions", `{"model":"sonnet"}`, "messages", "invalid_request"},
		{"no model", "chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, "", "invalid_request"},
		{"effort", "chat/completions", `{` + user + `,"reasoning_effort":"huge"}`, "", "invalid_request"},
		{"wrong type", "chat/completions", `{` + user + `,"stream":"yes"}`, "stream", "invalid_request"},
		{"not an object", "chat/completions", `[]`, "", "invalid_request"},
		{"background", "responses", `{"model":"sonnet","input":"hi","background":"yes"}`, "background", "invalid_request"},
		{"conversation", "responses", `{"model":"sonnet","input":"hi","conversation":"c"}`, "conversation", "invalid_request"},
		{"prompt", "responses", `{"model":"sonnet","input":"hi","prompt":{"id":"p"}}`, "prompt", "unsupported_parameter"},
		{"input item", "responses", `{"model":"sonnet","input":[{"type":"item_reference","id":"x"}]}`, "input", "unsupported_parameter"},
		{"stateless previous", "responses", `{"model":"sonnet","input":"hi","previous_response_id":"resp_x"}`, "previous_response_id", "previous_response_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, body := do(t, http.MethodPost, server.URL+"/openai/v1/"+tc.path, strings.NewReader(tc.body), "Content-Type", "application/json")
			failure := decode[openAIFailure](t, body).Error
			param := ""
			if failure.Param != nil {
				param = *failure.Param
			}
			if resp.StatusCode != http.StatusBadRequest || failure.Type != "invalid_request_error" || failure.Code != tc.code || param != tc.param || failure.Message == "" {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
		})
	}
	resp, body := do(t, http.MethodPost, server.URL+"/openai/v1/responses", strings.NewReader(`{"model":"sonnet","input":"hi"}`), "Content-Type", "text/plain")
	if resp.StatusCode != http.StatusUnsupportedMediaType || decode[openAIFailure](t, body).Error.Code != "unsupported_media_type" {
		t.Fatalf("text/plain: %d %s", resp.StatusCode, body)
	}
}

// TestOpenAIErrorFormat: errors outside the handlers use the OpenAI format under /openai/ only.
func TestOpenAIErrorFormat(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	token := strings.Repeat("t", 32)
	cfg.Auth = config.Auth{Enabled: true, TokenHash: config.HashToken(token)}
	cfg.Limits.MaxBodyBytes = 64
	server := newServer(t, cfg, &modelAgent{&agenttest.Agent{}})
	bearer := []string{"Authorization", "Bearer " + token}

	for _, tc := range []struct {
		name, method, path, body string
		headers                  []string
		status                   int
		code                     string
	}{
		{"no token", http.MethodGet, "/openai/v1/models", "", nil, http.StatusUnauthorized, "unauthorized"},
		{"unknown path", http.MethodGet, "/openai/v1/embeddings", "", bearer, http.StatusNotFound, "not_found"},
		{"large body", http.MethodPost, "/openai/v1/responses", `{"input":"` + strings.Repeat("x", 100) + `"}`, bearer, http.StatusRequestEntityTooLarge, "request_too_large"},
	} {
		resp, body := do(t, tc.method, server.URL+tc.path, strings.NewReader(tc.body), tc.headers...)
		if resp.StatusCode != tc.status || resp.Header.Get("Content-Type") != "application/json" || decode[openAIFailure](t, body).Error.Code != tc.code {
			t.Errorf("%s: %d %v %s", tc.name, resp.StatusCode, resp.Header, body)
		}
	}
	if _, body := do(t, http.MethodGet, server.URL+"/v1/agent", nil); !strings.Contains(string(body), `"title":"Unauthorized"`) {
		t.Errorf("native error changed: %s", body)
	}
	resp, body := do(t, http.MethodGet, server.URL+"/openai/v1/models", nil, bearer...)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `{"object":"list","data":[{"id":"native-model","object":"model","created":0,"owned_by":"Test"}]}`) {
		t.Errorf("models: %d %s", resp.StatusCode, body)
	}
}

func TestOpenAIRunFailures(t *testing.T) {
	t.Parallel()
	// The run fails once the client has the response headers, so the failure is part of the stream.
	streaming := make(chan struct{})
	server := newServer(t, testConfig(t), &agenttest.Agent{Script: func(ctx context.Context, s *agenttest.Session) error {
		if err := errors.Join(s.StartTurn(), s.Partial("half")); err != nil {
			return err
		}
		select {
		case <-streaming:
			return errors.New("broken")
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	const chat = `{"model":"sonnet","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	last := func(path, body string) string {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		streaming <- struct{}{}
		events, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("stream: %d %v %s", resp.StatusCode, err, events)
		}
		data := sseData(events)

		return data[len(data)-1]
	}

	if failure := decode[openAIFailure](t, []byte(last("/openai/v1/chat/completions", chat))).Error; failure.Code != "agent_run_failed" || failure.Type != "server_error" {
		t.Fatalf("chat stream: %+v", failure)
	}
	if event := last("/openai/v1/responses", `{"model":"sonnet","stream":true,"input":"hi"}`); !strings.Contains(event, `"type":"response.failed"`) || !strings.Contains(event, `"status":"failed"`) {
		t.Fatalf("response stream: %s", event)
	}

	dead := newServer(t, testConfig(t), &agenttest.Agent{StartErr: errors.New("no CLI")})
	resp, body := do(t, http.MethodPost, dead.URL+"/openai/v1/chat/completions", strings.NewReader(chat))
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Should-Retry") != "false" || decode[openAIFailure](t, body).Error.Code != "agent_start_failed" {
		t.Fatalf("start failure: %d %s", resp.StatusCode, body)
	}
}

// TestOpenAIStructuredOutput: with a schema only the final result is the answer.
func TestOpenAIStructuredOutput(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: talkative}
	server := newServer(t, testConfig(t), fake)
	for path, body := range map[string]string{
		"chat/completions": `{"model":"sonnet","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":{"type":"object"}}}}`,
		"responses":        `{"model":"sonnet","input":"hi","text":{"format":{"type":"json_schema","name":"a","schema":{"type":"object"}}}}`,
	} {
		_, answer := do(t, http.MethodPost, server.URL+"/openai/v1/"+path, strings.NewReader(body))
		if !strings.Contains(string(answer), `"It is blue."`) || strings.Contains(string(answer), "I will look") || fake.LastRequest().OutputSchema["type"] != "object" {
			t.Errorf("%s: %s", path, answer)
		}
	}
}

// TestOpenAIDisconnectCancels: like an ask, the run ends with its only reader.
func TestOpenAIDisconnectCancels(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	started := make(chan agent.Request, 1)
	server := newServer(t, testConfig(t), &agenttest.Agent{Started: started, Script: func(ctx context.Context, s *agenttest.Session) error {
		_ = s.StartTurn()
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	}})
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/openai/v1/responses", strings.NewReader(`{"model":"sonnet","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	go func() { <-started; cancel() }()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the run kept going")
	}
}
