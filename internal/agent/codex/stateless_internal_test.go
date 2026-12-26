package codex

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

func TestClientCallBatch(t *testing.T) {
	t.Parallel()
	var result *agent.Result
	var thoughts []agent.Reasoning
	c := conversation{request: agent.Request{Input: []agent.Item{{Role: "user"}}, ClientTools: []agent.ClientTool{{Name: "lookup"}, {Name: "other"}}, ToolName: "lookup"}, onEvent: func(e agent.Event) error {
		thoughts = append(thoughts, e.Reasoning...)
		result = e.Result
		return nil
	}}
	params := map[string]any{}
	c.isolate(params)
	tools, ok := params["dynamicTools"].([]map[string]any)
	if !ok || len(tools) != 1 || tools[0]["name"] != "lookup" || params["isolatedDynamicTools"] != true || params["ephemeral"] != true {
		t.Fatal(params)
	}
	for _, line := range []string{
		`{"method":"rawResponseItem/completed","params":{"item":{"type":"function_call","name":"lookup","call_id":"old","arguments":"{}"}}}`,
		`{"method":"turn/started","params":{}}`,
		`{"method":"rawResponseItem/completed","params":{"item":{"type":"reasoning","id":"rs_native","summary":[{"text":"plan"}],"encrypted_content":"opaque"}}}`,
		`{"method":"rawResponseItem/completed","params":{"item":{"type":"function_call","name":"lookup","call_id":"one","arguments":"{}"}}}`,
		`{"id":12,"method":"item/tool/call","params":{"callId":"one"}}`,
		`{"method":"rawResponseItem/completed","params":{"item":{"type":"function_call","name":"lookup","call_id":"two","arguments":"{}"}}}`,
	} {
		if err := c.handle(json.RawMessage(line)); err != nil || result != nil {
			t.Fatalf("premature result %v %v", result, err)
		}
	}
	err := c.handle(json.RawMessage(`{"method":"rawResponse/completed","params":{"usage":{"inputTokens":40,"outputTokens":6,"reasoningOutputTokens":4}}}`))
	if !errors.Is(err, errStepDone) || result == nil || len(result.ToolCalls) != 2 || result.ToolCalls[0].ID != "one" || *result.Tokens.Reasoning != 4 || len(thoughts) != 1 || thoughts[0].Summary[0] != "plan" {
		t.Fatalf("result %+v %v", result, err)
	}
	// Without its ID, Codex gives the item a new one and the provider rejects the encrypted content.
	item, err := responseItem(agent.Item{Kind: agent.ItemReasoning, Reasoning: thoughts[0]})
	if err != nil {
		t.Fatal(err)
	}
	if native, ok := item.(reasoningItem); !ok || native.ID != "rs_native" || native.EncryptedContent != "opaque" {
		t.Fatalf("reasoning item %+v", item)
	}
}

func TestCompactionAndCauses(t *testing.T) {
	t.Parallel()
	for _, truncate := range []bool{false, true} {
		var result *agent.Result
		c := conversation{request: agent.Request{Input: []agent.Item{{Role: "user"}}, Truncate: truncate}, onEvent: func(e agent.Event) error { result = e.Result; return nil }}
		err := c.handle(json.RawMessage(`{"method":"item/started","params":{"item":{"type":"contextCompaction"}}}`))
		if truncate && (err != nil || result != nil) || !truncate && (!errors.Is(err, errStepDone) || result.Cause != agent.CauseContext) {
			t.Fatalf("truncate %v: %v %+v", truncate, err, result)
		}
	}
	if turnCause(json.RawMessage(`{"codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":429}}}`)) != agent.CauseRateLimit || turnCause(json.RawMessage(`{"codexErrorInfo":"usageLimitExceeded"}`)) != agent.CauseUsageLimit {
		t.Fatal("lost provider error")
	}
	audio, err := agent.ParseAudio("UklGRg==", "wav")
	if err != nil {
		t.Fatal(err)
	}
	textFile, err := agent.ParseFile("note.txt", "data:text/plain;base64,aGVsbG8=")
	if err != nil {
		t.Fatal(err)
	}
	parts, err := turnInput([]agent.Part{{Audio: audio}, {File: textFile}})
	if err != nil || len(parts) != 2 || parts[0].Type != "audio" || !strings.Contains(parts[1].Text, "hello") {
		t.Fatalf("turnInput: %+v %v", parts, err)
	}
	pdf, _ := agent.ParseFile("doc.pdf", "JVBERi0xLjAK")
	if _, err := turnInput([]agent.Part{{File: pdf}}); err == nil {
		t.Fatal("expected PDF rejection on codex")
	}
	c := conversation{request: agent.Request{Input: []agent.Item{{Role: "user"}}, ClientTools: []agent.ClientTool{{Name: "lookup"}}, RequireTool: true, ToolName: "lookup", SingleTool: true, CompatToolDirective: true}}
	params := map[string]any{}
	c.isolate(params)
	if dev, _ := params["developerInstructions"].(string); !strings.Contains(dev, `MUST call the "lookup"`) {
		t.Fatalf("directive missing: %q", dev)
	}
}
