package claude

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

func TestClientToolConversation(t *testing.T) {
	t.Parallel()
	req := agent.Request{Input: []agent.Item{
		{Role: "user", Parts: []agent.Part{{Text: "go"}}},
		{Kind: agent.ItemReasoning, Reasoning: agent.Reasoning{Native: json.RawMessage(`{"type":"thinking","thinking":"plan","signature":"sig"}`)}},
		{Kind: agent.ItemToolCall, Call: agent.ToolCall{ID: "a", Name: "read_page", Arguments: "{}"}},
		{Kind: agent.ItemToolResult, Call: agent.ToolCall{ID: "a"}, Parts: []agent.Part{{Image: &agent.Image{MediaType: "image/png", Data: "YQ=="}}}},
	}, RequireTool: true, ToolName: "read_page", SingleTool: true, ClientTools: []agent.ClientTool{{Name: "read_page"}}}
	lines, err := inputLines(req.Input)
	if err != nil || len(lines) != 3 || *lines[0].ShouldQuery || lines[2].ShouldQuery != nil || historyTurns(lines) != 2 {
		t.Fatalf("history %+v %v", lines, err)
	}
	data, _ := json.Marshal(lines)
	for _, want := range []string{"tool_use", "tool_result", "image/png", "signature"} {
		if !strings.Contains(string(data), want) {
			t.Fatal(string(data))
		}
	}
	env := strings.Join(RunEnvironment(Options{ProfileDir: "native"}, req, RequestOptions{}), "\n")
	for _, want := range []string{"CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1", "DISABLE_AUTO_COMPACT=1", `CLAUDE_CODE_EXTRA_BODY={"tool_choice":{"disable_parallel_tool_use":true,"name":"read_page","type":"tool"}}`} {
		if !strings.Contains(env, want) {
			t.Fatal(want)
		}
	}
	temp, topP := 0.2, 0.9
	samplingEnv := strings.Join(RunEnvironment(Options{ProfileDir: "native"}, agent.Request{Temperature: &temp, TopP: &topP, Stop: []string{"END"}}, RequestOptions{}), "\n")
	if !strings.Contains(samplingEnv, `"temperature":0.2`) || !strings.Contains(samplingEnv, `"top_p":0.9`) || !strings.Contains(samplingEnv, `"stop_sequences":["END"]`) {
		t.Fatalf("sampling env: %s", samplingEnv)
	}
	pdf, err := agent.ParseFile("doc.pdf", "JVBERi0xLjAK")
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := partBlocks([]agent.Part{{File: pdf}, {Text: "summarize"}})
	if err != nil || len(blocks) != 2 {
		t.Fatalf("pdf blocks: %+v %v", blocks, err)
	}
	if _, err := partBlocks([]agent.Part{{Audio: &agent.Audio{MediaType: "audio/wav", Data: "UklGRg=="}}}); err == nil {
		t.Fatal("expected audio rejection on claude")
	}
	ephemeralArgs := strings.Join(Arguments(agent.Request{Model: "sonnet", WorkspaceID: "ws", Permissions: agent.PermissionsBypass, Ephemeral: true}, RequestOptions{}, agent.SandboxCLI, Files{}), " ")
	if !strings.Contains(ephemeralArgs, "--no-session-persistence") || strings.Contains(ephemeralArgs, "--session-id") {
		t.Fatalf("ephemeral args: %s", ephemeralArgs)
	}
	var event nativeEvent
	if err := json.Unmarshal([]byte(`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"tool_use","id":"one","name":"read_page","input":{}}]}}`), &event); err != nil {
		t.Fatal(err)
	}
	var step modelStep
	thoughts := step.record(&event, req.ClientTools)
	if len(thoughts) != 1 || len(step.calls) != 1 || step.calls[0].ID != "one" {
		t.Fatalf("step %+v", step)
	}
}
