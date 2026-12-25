package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/agent/agenttest"
	"github.com/emreuyguc/native-agent-api/internal/httpapi"
)

type samplingAgent struct{ *agenttest.Agent }

func (s *samplingAgent) Info() agent.Info {
	info := s.Agent.Info()
	info.Capabilities = append(info.Capabilities, agent.CapabilitySampling)
	return info
}

func TestLegacyFunctionsAndMultimodal(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: lookupScript}
	base := newServer(t, testConfig(t), fake).URL + "/openai/v1"

	// Legacy Chat Completions functions + function_call (non-stream + stream).
	const reqBody = `{"model":"sonnet","messages":[{"role":"user","content":"go"}],"functions":[{` + functionSpecJSON + `}],"function_call":{"name":"lookup"}}`
	for _, stream := range []string{"false", "true"} {
		body := strings.Replace(reqBody, `"model"`, `"stream":`+stream+`,"model"`, 1)
		resp, data := do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(body))
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"finish_reason":"function_call"`) || !strings.Contains(string(data), `"function_call"`) {
			t.Fatalf("legacy functions stream=%s: %d %s", stream, resp.StatusCode, data)
		}
	}
	// Follow-up with assistant function_call + role: "function" result.
	follow := `{"model":"sonnet","messages":[{"role":"user","content":"go"},{"role":"assistant","content":null,"function_call":{"name":"lookup","arguments":"{\"key\":\"a\"}"}},{"role":"function","name":"lookup","content":"green"}]}`
	resp, data := do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(follow))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy follow-up: %d %s", resp.StatusCode, data)
	}
	if got := fake.LastRequest().Input; len(got) != 3 || got[1].Kind != agent.ItemToolCall || got[2].Kind != agent.ItemToolResult {
		t.Fatalf("legacy history: %+v", got)
	}

	// Audio + inline text file inputs.
	mediaBody := `{"model":"sonnet","input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="},{"type":"input_file","filename":"a.txt","file_data":"data:text/plain;base64,aGVsbG8="}]}]}`
	resp, data = do(t, http.MethodPost, base+"/responses", strings.NewReader(mediaBody))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media input: %d %s", resp.StatusCode, data)
	}
	if parts := fake.LastRequest().Input[0].Parts; len(parts) != 2 || parts[0].Audio == nil || parts[1].File == nil || parts[1].File.Text != "hello" {
		t.Fatalf("media parts: %+v", parts)
	}
}

func TestWorkspaceEphemeralAndRichPrompt(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: talkative}
	srv := newServer(t, testConfig(t), &samplingAgent{fake})
	_, wsData := do(t, http.MethodPost, srv.URL+"/v1/workspaces/create", nil)
	wsID := decode[struct {
		ID string `json:"workspace_id"`
	}](t, wsData).ID

	base := srv.URL + "/openai/workspaces/" + wsID + "/bypass/v1"
	payload := `{"model":"sonnet","store":false,"temperature":0.2,"top_p":0.9,"stop":["HALT"],"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YQ=="},{"type":"input_text","text":"inspect"}]}]}`
	resp, data := do(t, http.MethodPost, base+"/responses", strings.NewReader(payload))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ephemeral workspace: %d %s", resp.StatusCode, data)
	}
	if resp.Header.Get("X-Session-ID") != "" {
		t.Fatalf("ephemeral workspace leaked session header: %q", resp.Header.Get("X-Session-ID"))
	}
	if strings.Contains(resp.Header.Get("X-Ignored-Parameters"), "temperature") {
		t.Fatalf("sampling agent ignored temperature: %q", resp.Header.Get("X-Ignored-Parameters"))
	}
	req := fake.LastRequest()
	if !req.Ephemeral || len(req.PromptParts) != 2 || req.PromptParts[0].Image == nil || req.Temperature == nil || *req.Temperature != 0.2 || len(req.Stop) != 1 {
		t.Fatalf("unexpected workspace req: %+v", req)
	}
	_, listData := do(t, http.MethodGet, srv.URL+"/v1/sessions", nil)
	if strings.Contains(string(listData), wsID) {
		t.Fatalf("ephemeral run persisted a session: %s", listData)
	}
}

func TestConversationsLifecycle(t *testing.T) {
	t.Parallel()
	fake := &agenttest.Agent{Script: talkative}
	base := newServer(t, testConfig(t), fake).URL + "/openai/v1"

	resp, data := do(t, http.MethodPost, base+"/conversations", strings.NewReader(`{"metadata":{"app":"demo"},"items":[{"role":"user","content":"seed"}]}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create conv: %d %s", resp.StatusCode, data)
	}
	conv := decode[struct {
		ID string `json:"id"`
	}](t, data)
	if !strings.HasPrefix(conv.ID, "conv_") {
		t.Fatalf("conv id: %q", conv.ID)
	}
	resp, data = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","conversation":"`+conv.ID+`","input":"follow"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conv response: %d %s", resp.StatusCode, data)
	}
	if got := fake.LastRequest().Input; len(got) != 2 || got[0].Parts[0].Text != "seed" || got[1].Parts[0].Text != "follow" {
		t.Fatalf("conv history: %+v", got)
	}
	resp, data = do(t, http.MethodGet, base+"/conversations/"+conv.ID+"/items?order=asc&limit=10", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "follow") {
		t.Fatalf("conv items: %d %s", resp.StatusCode, data)
	}
	resp, _ = do(t, http.MethodGet, base+"/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get conv: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodDelete, base+"/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete conv: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodGet, base+"/conversations/"+conv.ID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted conv still found: %d", resp.StatusCode)
	}
}

func TestOpenAICompatCompactionAndEmulation(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	cfg.OpenAICompat = true
	promptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(promptDir, "greet.md"), []byte("Be concise for {{user}}."), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.OpenAIPromptDir = promptDir

	var attempts atomic.Int32
	fake := &agenttest.Agent{Script: func(_ context.Context, s *agenttest.Session) error {
		n := int64(5)
		if strings.Contains(s.Request.SystemPrompt, "Compact the conversation") {
			return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
				Outcome: agent.OutcomeCompleted, Text: "Code word is slate.", Tokens: &agent.Tokens{Input: &n, Output: &n},
			}}))
		}
		if len(s.Request.ClientTools) > 0 && s.Request.RequireTool {
			if attempts.Add(1) == 1 {
				return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
					Outcome: agent.OutcomeCompleted, Text: "plain text miss", Tokens: &agent.Tokens{Output: &n},
				}}))
			}
			return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
				Outcome: agent.OutcomeCompleted, ToolCalls: []agent.ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"key":"a"}`}}, Tokens: &agent.Tokens{Output: &n},
			}}))
		}
		if strings.Contains(s.Request.SystemPrompt, "single valid raw JSON object") {
			if attempts.Add(1) == 1 {
				return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
					Outcome: agent.OutcomeCompleted, Text: "not json", Tokens: &agent.Tokens{Output: &n},
				}}))
			}
			return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
				Outcome: agent.OutcomeCompleted, Text: "```json\n{\"ok\":true}\n```", Tokens: &agent.Tokens{Output: &n},
			}}))
		}
		return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
			Outcome: agent.OutcomeCompleted, Text: "done", Tokens: &agent.Tokens{Input: &n, Output: &n},
		}}))
	}}
	base := newServer(t, cfg, fake).URL + "/openai/v1"

	// 1. /responses/compact missing model -> 400.
	resp, _ := do(t, http.MethodPost, base+"/responses/compact", strings.NewReader(`{"input":"hi"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("compact missing model: %d", resp.StatusCode)
	}
	// 2. /responses/compact -> sealed compaction item -> WebSocket continuation.
	resp, data := do(t, http.MethodPost, base+"/responses/compact", strings.NewReader(`{"model":"sonnet","input":[{"role":"user","content":"code word: slate"},{"role":"assistant","content":"ok"}]}`))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Emulated-Parameters") != "compact" {
		t.Fatalf("compact: %d %s", resp.StatusCode, data)
	}
	var compacted struct {
		Object string `json:"object"`
		Output []struct {
			Type      string `json:"type"`
			Encrypted string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(data, &compacted); err != nil || compacted.Object != "response.compaction" || len(compacted.Output) != 1 || compacted.Output[0].Type != "compaction" {
		t.Fatalf("compact payload: %s", data)
	}
	// Tampered compaction token is rejected.
	resp, _ = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":[{"type":"compaction","encrypted_content":"cmp1.bad.sig"},{"role":"user","content":"word?"}]}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("tampered compaction accepted: %d", resp.StatusCode)
	}
	// Valid compaction item works over WebSocket.
	conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(base, "http")+"/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if err := wsjson.Write(t.Context(), conn, map[string]any{
		"type": "response.create", "model": "sonnet", "store": false,
		"input": []any{
			map[string]any{"type": "compaction", "encrypted_content": compacted.Output[0].Encrypted},
			map[string]any{"type": "message", "role": "user", "content": "What was the code word?"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for {
		var ev struct{ Type string }
		if err := wsjson.Read(t.Context(), conn, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "response.completed" {
			break
		}
	}
	if got := fake.LastRequest().Input; len(got) != 2 || !strings.Contains(got[0].Parts[0].Text, "Code word is slate.") {
		t.Fatalf("unsealed compaction missing: %+v", got)
	}

	// 3. json_object requires "json" keyword, retries once, strips fences, sums tokens.
	resp, _ = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"hi","text":{"format":{"type":"json_object"}}}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("json_object without json keyword: %d", resp.StatusCode)
	}
	attempts.Store(0)
	resp, data = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"return json","text":{"format":{"type":"json_object"}}}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `\"ok\":true`) || !strings.Contains(string(data), `"output_tokens":10`) || !strings.Contains(resp.Header.Get("X-Emulated-Parameters"), "json_object") {
		t.Fatalf("json_object retry: %d %s", resp.StatusCode, data)
	}

	// 4. Codex tool_choice corrective retry + summed tokens.
	attempts.Store(0)
	resp, data = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"go","tool_choice":"required",`+lookupTools+`}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"name":"lookup"`) || !strings.Contains(string(data), `"output_tokens":10`) || !strings.Contains(resp.Header.Get("X-Emulated-Parameters"), "tool_choice") {
		t.Fatalf("tool_choice retry: %d %s", resp.StatusCode, data)
	}

	// 5. Stateless Chat n=2 fan-out.
	resp, data = do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","n":2,"messages":[{"role":"user","content":"hi"}]}`))
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Emulated-Parameters") != "n" {
		t.Fatalf("chat n=2: %d %s", resp.StatusCode, data)
	}
	var multi struct {
		Choices []struct{ Index int } `json:"choices"`
	}
	if err := json.Unmarshal(data, &multi); err != nil || len(multi.Choices) != 2 || multi.Choices[1].Index != 1 {
		t.Fatalf("chat n=2 payload: %s", data)
	}

	// 6. Local prompt template resolution + traversal rejection.
	resp, data = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"hi","prompt":{"id":"greet","variables":{"user":"Emre"}}}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(fake.LastRequest().SystemPrompt, "Be concise for Emre.") || resp.Header.Get("X-Emulated-Parameters") != "prompt" {
		t.Fatalf("prompt template: %d %s prompt=%q", resp.StatusCode, data, fake.LastRequest().SystemPrompt)
	}
	resp, _ = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"hi","prompt":{"id":"../etc/passwd"}}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("prompt traversal allowed: %d", resp.StatusCode)
	}
}

func TestRemoteMediaSSRFGuard(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "::ffff:169.254.169.254", "100.64.0.1", "fc00::1", "224.0.0.1", "0.0.0.0",
	}
	for _, raw := range blocked {
		if err := httpapi.CheckPublicAddr(netip.MustParseAddr(raw)); err == nil {
			t.Fatalf("expected non-public IP %s to be rejected", raw)
		}
	}
	for _, raw := range []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"} {
		if err := httpapi.CheckPublicAddr(netip.MustParseAddr(raw)); err != nil {
			t.Fatalf("expected public IP %s to be allowed: %v", raw, err)
		}
	}

	cfg := testConfig(t)
	cfg.OpenAIRemoteMedia = true
	base := newServer(t, cfg, &agenttest.Agent{Script: talkative}).URL + "/openai/v1/responses"
	for _, url := range []string{"http://example.com/a.png", "https://127.0.0.1/a.png", "https://user@example.com/a.png"} {
		resp, _ := do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":[{"role":"user","content":[{"type":"input_image","image_url":"`+url+`"}]}]}`))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("remote URL %s was not rejected: %d", url, resp.StatusCode)
		}
	}
	resp, _ := do(t, http.MethodPost, base, strings.NewReader(`{"model":"sonnet","input":[{"role":"user","content":[{"type":"input_file","filename":"a.txt","file_url":"https://127.0.0.1/a.txt"}]}]}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("remote file URL was not rejected: %d", resp.StatusCode)
	}
}

func TestOpenAICompatChatAndWorkspaceConversations(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	cfg.OpenAICompat = true
	promptDir := t.TempDir()
	skillDir := filepath.Join(promptDir, "research")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("Limit={{limit}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.OpenAIPromptDir = promptDir

	var attempts atomic.Int32
	fake := &agenttest.Agent{Script: func(_ context.Context, s *agenttest.Session) error {
		n := int64(4)
		if strings.Contains(s.Request.SystemPrompt, "Compact the conversation") {
			return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
				Outcome: agent.OutcomeCompleted, Text: "Compacted again.", Tokens: &agent.Tokens{Input: &n, Output: &n},
			}}))
		}
		if strings.Contains(s.Request.SystemPrompt, "single valid raw JSON object") {
			if attempts.Add(1) == 1 {
				return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
					Outcome: agent.OutcomeCompleted, Text: "invalid", Tokens: &agent.Tokens{Output: &n},
				}}))
			}
			return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
				Outcome: agent.OutcomeCompleted, Text: `{"chat":true}`, Tokens: &agent.Tokens{Output: &n},
			}}))
		}
		return errors.Join(s.StartTurn(), s.Output(agent.Event{Type: "result", Result: &agent.Result{
			Outcome: agent.OutcomeCompleted, Text: "ok", Tokens: &agent.Tokens{Input: &n, Output: &n},
		}}))
	}}
	srv := newServer(t, cfg, fake)
	base := srv.URL + "/openai/v1"

	// Chat json_object with retry + streaming + non-streaming.
	attempts.Store(0)
	resp, data := do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","stream":true,"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"return json"}]}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `\"chat\":true`) {
		t.Fatalf("chat json_object stream: %d %s", resp.StatusCode, data)
	}
	attempts.Store(1)
	resp, data = do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"return json"}]}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `\"chat\":true`) {
		t.Fatalf("chat json_object whole: %d %s", resp.StatusCode, data)
	}
	// Chat input_audio.{data,format} + stop string + n>1 stream rejection.
	resp, _ = do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","stop":"END","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat input_audio: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodPost, base+"/chat/completions", strings.NewReader(`{"model":"sonnet","n":2,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chat n=2 stream: %d", resp.StatusCode)
	}

	// SKILL.md template with numeric variable + missing template 404.
	resp, _ = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"hi","prompt":{"id":"research","variables":{"limit":5}}}`))
	if resp.StatusCode != http.StatusOK || !strings.Contains(fake.LastRequest().SystemPrompt, "Limit=5") {
		t.Fatalf("skill template: %d %q", resp.StatusCode, fake.LastRequest().SystemPrompt)
	}
	resp, _ = do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"hi","prompt":{"id":"missing"}}`))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing template: %d", resp.StatusCode)
	}

	// Compaction with instructions + previous_response_id + nested compaction item.
	_, r1Data := do(t, http.MethodPost, base+"/responses", strings.NewReader(`{"model":"sonnet","input":"first"}`))
	r1 := decode[responseAnswer](t, r1Data)
	_, c1Data := do(t, http.MethodPost, base+"/responses/compact", strings.NewReader(`{"model":"sonnet","instructions":"keep","previous_response_id":"`+r1.ID+`","input":[{"type":"message","role":"user","content":"second"}]}`))
	var c1 struct {
		Output []struct {
			Encrypted string `json:"encrypted_content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(c1Data, &c1); err != nil || len(c1.Output) != 1 {
		t.Fatalf("c1: %s", c1Data)
	}
	resp, _ = do(t, http.MethodPost, base+"/responses/compact", strings.NewReader(`{"model":"sonnet","input":[{"type":"compaction","encrypted_content":"`+c1.Output[0].Encrypted+`"},{"role":"user","content":"more"}]}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-compact: %d", resp.StatusCode)
	}

	// Conversation object form + pagination + workspace session binding.
	_, ws1Data := do(t, http.MethodPost, srv.URL+"/v1/workspaces/create", nil)
	ws1 := decode[struct {
		ID string `json:"workspace_id"`
	}](t, ws1Data).ID
	_, ws2Data := do(t, http.MethodPost, srv.URL+"/v1/workspaces/create", nil)
	ws2 := decode[struct {
		ID string `json:"workspace_id"`
	}](t, ws2Data).ID

	_, convData := do(t, http.MethodPost, base+"/conversations", strings.NewReader(`{"items":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`))
	convID := decode[struct {
		ID string `json:"id"`
	}](t, convData).ID
	_, page1 := do(t, http.MethodGet, base+"/conversations/"+convID+"/items?order=asc&limit=1", nil)
	p1 := decode[struct {
		Last string `json:"last_id"`
		More bool   `json:"has_more"`
	}](t, page1)
	if !p1.More {
		t.Fatalf("expected has_more: %s", page1)
	}
	resp, _ = do(t, http.MethodGet, base+"/conversations/"+convID+"/items?order=asc&after="+p1.Last+"&limit=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conv after: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodGet, base+"/conversations/"+convID+"/items?before="+p1.Last+"&limit=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conv before: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodGet, base+"/conversations/"+convID+"/items?after=bad", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d", resp.StatusCode)
	}

	// Workspace conversation binding + cross-workspace rejection.
	_, wconvData := do(t, http.MethodPost, base+"/conversations", strings.NewReader(`{}`))
	wconvID := decode[struct {
		ID string `json:"id"`
	}](t, wconvData).ID
	wsBase1 := srv.URL + "/openai/workspaces/" + ws1 + "/bypass/v1"
	wsBase2 := srv.URL + "/openai/workspaces/" + ws2 + "/bypass/v1"
	resp, _ = do(t, http.MethodPost, wsBase1+"/responses", strings.NewReader(`{"model":"sonnet","conversation":{"id":"`+wconvID+`"},"input":"step 1"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ws conv 1: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodPost, wsBase1+"/responses", strings.NewReader(`{"model":"sonnet","conversation":"`+wconvID+`","input":"step 2"}`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ws conv 2: %d", resp.StatusCode)
	}
	resp, _ = do(t, http.MethodPost, wsBase2+"/responses", strings.NewReader(`{"model":"sonnet","conversation":"`+wconvID+`","input":"wrong ws"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-ws conv allowed: %d", resp.StatusCode)
	}
	// Workspace chat n>1 rejected.
	resp, _ = do(t, http.MethodPost, wsBase1+"/chat/completions", strings.NewReader(`{"model":"sonnet","n":2,"messages":[{"role":"user","content":"hi"}]}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ws chat n=2 allowed: %d", resp.StatusCode)
	}
}
