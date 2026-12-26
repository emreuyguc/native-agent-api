package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/agent/agenttest"
)

const (
	functionSpecJSON = `"name":"lookup","parameters":{"type":"object","properties":{"key":{"type":"string"}},"additionalProperties":false,"required":["key"]},"strict":true`
	lookupTools      = `"tools":[{"type":"function",` + functionSpecJSON + ` }]`
)

func lookupScript(ctx context.Context, s *agenttest.Session) error {
	if len(s.Request.ClientTools) == 0 {
		return talkative(ctx, s)
	}
	n := int64(3)
	return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "reasoning", Reasoning: []agent.Reasoning{{Summary: []string{"search"}, Native: json.RawMessage(`{"type":"reasoning","id":"rs_native_1","encrypted_content":"opaque"}`)}}}), s.Output(agent.Event{Type: "result", Result: &agent.Result{Outcome: agent.OutcomeCompleted, ToolCalls: []agent.ToolCall{{ID: "lookup1", Name: "lookup", Arguments: `{"key":"a"}`}}, Tokens: &agent.Tokens{Output: &n, Reasoning: &n}}}))
}

func TestResponseToolHistory(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: lookupScript}
	base := newServer(t, testConfig(t), fake).URL + "/openai/v1/responses"
	post := func(payload string) []byte {
		resp, data := do(t, http.MethodPost, base, strings.NewReader(payload))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%d %s", resp.StatusCode, data)
		}
		return data
	}
	data := post(`{"model":"sonnet","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YQ=="},{"type":"input_text","text":"look"}]}],"reasoning":{"summary":"auto"},"include":["reasoning.encrypted_content"],"tool_choice":{"type":"function","name":"lookup"},` + lookupTools + `}`)
	var first struct {
		ID     string
		Output []struct{ ID, Type, Arguments string }
	}
	if err := json.Unmarshal(data, &first); err != nil || len(first.Output) != 2 || first.Output[1].Arguments != `{"key":"a"}` || !strings.Contains(string(data), `"encrypted_content":"opaque"`) || !strings.Contains(string(data), `"reasoning_tokens":3`) {
		t.Fatalf("response %s", data)
	}
	if req := fake.LastRequest(); req.ToolName != "lookup" || !req.SingleTool || !req.RequireTool || req.Input[0].Parts[0].Image == nil {
		t.Fatalf("request %+v", req)
	}
	const result = `{"type":"function_call_output","call_id":"lookup1","output":"green"}`
	branch := decode[responseAnswer](t, post(`{"model":"sonnet","previous_response_id":"`+first.ID+`","input":[`+result+`]}`))
	if got := fake.LastRequest().Input; len(got) != 4 || got[2].Call.ID != "lookup1" || got[3].Parts[0].Text != "green" {
		t.Fatalf("history %+v", got)
	}
	post(fmt.Sprintf(`{"model":"sonnet","input":[{"type":"item_reference","id":%q},{"type":"item_reference","id":%q},%s]}`, first.Output[0].ID, first.Output[1].ID, result))
	if got := fake.LastRequest().Input; len(got) != 3 || got[0].Kind != agent.ItemReasoning {
		t.Fatalf("resolved %+v", got)
	}
	// The provider rejects encrypted reasoning that comes back under another ID.
	post(fmt.Sprintf(`{"model":"sonnet","store":false,"input":[{"type":"reasoning","id":%q,"summary":[],"encrypted_content":"opaque"},{"type":"function_call","call_id":"lookup1","name":"lookup","arguments":"{}"},%s],%s}`, first.Output[0].ID, result, lookupTools))
	if got := fake.LastRequest().Input; len(got) != 3 || !strings.Contains(string(got[0].Reasoning.Native), `"id":"rs_native_1"`) {
		t.Fatalf("lost the native reasoning ID: %+v", got)
	}
	list := base + "/" + branch.ID + "/input_items"
	_, data = do(t, http.MethodGet, list+"?order=asc&limit=2", nil)
	page := decode[struct {
		Last string `json:"last_id"`
		More bool   `json:"has_more"`
	}](t, data)
	if !page.More || !strings.Contains(string(data), "input_image") {
		t.Fatalf("page %s", data)
	}
	_, data = do(t, http.MethodGet, list+"?order=asc&after="+page.Last, nil)
	if !strings.Contains(string(data), "function_call_output") || strings.Contains(string(data), "input_image") {
		t.Fatalf("page %s", data)
	}
	_, data = do(t, http.MethodGet, list+"?before="+page.Last+"&limit=1", nil)
	if !strings.Contains(string(data), "function_call") {
		t.Fatalf("before %s", data)
	}
	for _, suffix := range []string{"?after=x", "?after=x&before=y"} {
		if resp, _ := do(t, http.MethodGet, list+suffix, nil); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("unexpected cursor status %d", resp.StatusCode)
		}
	}
	if resp, _ := do(t, http.MethodGet, base+"/"+first.ID+"?stream=true", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("streamed a non-stream response")
	}
	if resp, _ := do(t, http.MethodPost, base+"/"+first.ID+"/cancel", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("cancelled a foreground response")
	}
	if resp, _ := do(t, http.MethodDelete, base+"/"+first.ID, nil); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := do(t, http.MethodGet, base+"/"+first.ID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatal("deleted response visible")
	}
	if resp, _ := do(t, http.MethodGet, base+"/"+branch.ID, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("deletion broke a branch")
	}
}

func TestOpenAIStreamReplay(t *testing.T) {
	t.Parallel()
	base := newServer(t, testConfig(t), &modelAgent{&agenttest.Agent{Script: lookupScript}}).URL + "/openai/v1"
	resp, data := do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"go","background":true,"stream":true,"tool_choice":"required",`+lookupTools+`}`))
	path := base + "/responses/resp_" + resp.Header.Get("X-Run-ID")
	original := sseData(data)
	if len(original) < 6 || !strings.Contains(string(data), "response.function_call_arguments.done") {
		t.Fatalf("stream %s", data)
	}
	_, replay := do(t, http.MethodGet, path+"?stream=true&starting_after=1", nil)
	if !slices.Equal(original[2:], sseData(replay)) {
		t.Fatalf("replay %s", replay)
	}
	if resp, _ := do(t, http.MethodGet, path+"?starting_after=1", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("accepted cursor without stream")
	}
	for _, stream := range []string{"true", "false"} {
		_, data = do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","messages":[{"role":"user","content":"go"}],"stream":`+stream+`,"tools":[{"type":"function","function":{`+functionSpecJSON+`}}],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`))
		if !strings.Contains(string(data), `"finish_reason":"tool_calls"`) || !strings.Contains(string(data), "lookup1") {
			t.Fatalf("chat %s", data)
		}
	}
	for _, path := range []string{"/models/native-model", "/models/missing"} {
		resp, _ = do(t, http.MethodGet, base+path, nil)
		if (resp.StatusCode == http.StatusOK) != strings.HasSuffix(path, "native-model") {
			t.Fatal(resp.StatusCode)
		}
	}
}

func TestBackgroundCancellation(t *testing.T) {
	t.Parallel()
	base := newServer(t, testConfig(t), &agenttest.Agent{Script: func(ctx context.Context, _ *agenttest.Session) error { <-ctx.Done(); return ctx.Err() }}).URL + "/openai/v1/responses"
	_, data := do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":"go","background":true,"store":false}`))
	first := decode[responseAnswer](t, data)
	if first.Status != "in_progress" {
		t.Fatalf("start %s", data)
	}
	path := base + "/" + first.ID
	if resp, _ := do(t, http.MethodDelete, path, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("deleted running response")
	}
	_, data = do(t, http.MethodPost, path+"/cancel", nil)
	if got := decode[responseAnswer](t, data); got.Status != "cancelled" {
		t.Fatalf("cancel %s", data)
	}
}

func TestResponseSocket(t *testing.T) {
	t.Parallel()
	server := newServer(t, testConfig(t), &agenttest.Agent{Script: talkative})
	base := server.URL + "/openai/v1/responses"
	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(base, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	turn := func(previous string) string {
		if err := wsjson.Write(t.Context(), conn, map[string]any{"type": "response.create", "model": "sonnet", "store": false, "input": "hello", "previous_response_id": previous}); err != nil {
			t.Fatal(err)
		}
		for {
			var event struct {
				Type, Code string
				Response   responseAnswer
			}
			if err := wsjson.Read(t.Context(), conn, &event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case "response.completed":
				return event.Response.ID
			case "error":
				return event.Code
			}
		}
	}
	first := turn("")
	if !strings.HasPrefix(first, "resp_") || !strings.HasPrefix(turn(first), "resp_") {
		t.Fatal("continuation failed")
	}
	if turn(first) != "previous_response_not_found" {
		t.Fatal("reused stale socket response")
	}
	if resp, _ := do(t, http.MethodGet, base+"/"+first, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatal("socket leaked private response")
	}
	// Cross-origin WebSocket upgrades are rejected by default (docs/security.md).
	_, resp, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(base, "http"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin websocket: err=%v resp=%v", err, resp)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func TestOpenAISecurityAndToolPolicies(t *testing.T) {
	t.Parallel()
	base := newServer(t, testConfig(t), &agenttest.Agent{Script: talkative}).URL + "/openai/v1/responses"
	// Remote image URLs are rejected so neither gateway nor CLI fetches client-supplied URLs.
	resp, data := do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://169.254.169.254/latest/meta-data/"}]}]}`))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(data), "unsupported_parameter") {
		t.Fatalf("remote image: %d %s", resp.StatusCode, data)
	}
	// strict:true rejects remote $ref and non-closed schemas.
	for _, schema := range []string{
		`{"$ref":"https://evil.example/schema.json"}`,
		`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":true,"required":["a"]}`,
		`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false}`,
	} {
		payload := `{"model":"sonnet","input":"hi","tools":[{"type":"function","name":"f","strict":true,"parameters":` + schema + `}]}`
		resp, data = do(t, http.MethodPost, base, strings.NewReader(payload))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("strict schema %s: %d %s", schema, resp.StatusCode, data)
		}
	}
	// Omitted strict echoes as explicit null to satisfy Open Responses functionToolSchema.
	resp, data = do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":"hi","tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"strict":null`) {
		t.Fatalf("omitted strict: %d %s", resp.StatusCode, data)
	}
	// tool_choice: required fails closed when the model answers with text instead of a tool call.
	resp, data = do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":"hi","tool_choice":"required",`+lookupTools+`}`))
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(data), "tool_choice_not_satisfied") {
		t.Fatalf("required tool_choice: %d %s", resp.StatusCode, data)
	}
	// strict:true rejects invalid tool arguments from the model.
	badArgs := newServer(t, testConfig(t), &agenttest.Agent{Script: func(_ context.Context, s *agenttest.Session) error {
		return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
			Outcome:   agent.OutcomeCompleted,
			ToolCalls: []agent.ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"key":123}`}},
		}}))
	}}).URL + "/openai/v1/responses"
	resp, data = do(t, http.MethodPost, badArgs, strings.NewReader(`{"model":"sonnet","input":"hi",`+lookupTools+`}`))
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(data), "invalid_tool_arguments") {
		t.Fatalf("invalid tool args: %d %s", resp.StatusCode, data)
	}
	// parallel_tool_calls:false rejects multiple calls from the model.
	multiCall := newServer(t, testConfig(t), &agenttest.Agent{Script: func(_ context.Context, s *agenttest.Session) error {
		return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
			Outcome: agent.OutcomeCompleted,
			ToolCalls: []agent.ToolCall{
				{ID: "c1", Name: "lookup", Arguments: `{"key":"a"}`},
				{ID: "c2", Name: "lookup", Arguments: `{"key":"b"}`},
			},
		}}))
	}}).URL + "/openai/v1/responses"
	resp, data = do(t, http.MethodPost, multiCall, strings.NewReader(`{"model":"sonnet","input":"hi","parallel_tool_calls":false,`+lookupTools+`}`))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("parallel_tool_calls=false: %d %s", resp.StatusCode, data)
	}
}
