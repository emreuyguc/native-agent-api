package claude

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

// Files are per-run files written by the adapter and referenced by arguments.
type Files struct {
	// StatelessMCP is the MCP config of a stateless run: empty, or only the client's tools.
	StatelessMCP string
	// ClientMCP holds options.mcp_config when set.
	ClientMCP string
}

// Arguments returns the CLI arguments for a validated request and its parsed options.
//
// Workspace runs use the full native Claude Code experience: built-in tools, skills, hooks,
// MCP and user/project/local settings. Permission prompts are bypassed unless the request
// asks for them (agent.PermissionsAsk). Stateless runs are plain model calls.
func Arguments(r agent.Request, o RequestOptions, sandbox agent.SandboxMode, files Files) []string {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--replay-user-messages",
		"--model", r.Model,
		"--settings", o.settings(sandbox, r.AddDirs),
		"--no-chrome",
		// Partial events are live-only; readers opt in with ?partial=true.
		"--include-partial-messages",
	}
	if r.Effort != "" {
		args = append(args, "--effort", r.Effort)
	}
	if r.ReasoningSummary != "" {
		args = append(args, "--thinking-display", "summarized") // Claude has one form of summary.
	}
	if r.FreshSystemPrompt {
		// By default the CLI records the first prompt and ignores the text of later runs.
		args = append(args, "--system-prompt-snapshot", "off")
	}
	args = append(args, o.flags()...)

	if r.Stateless() {
		// Plain model call: no tools but the client's, no settings and nothing persisted.
		if len(r.ClientTools) > 0 {
			args = append(args, "--allowed-tools", "mcp__"+clientServer)
		}
		return append(args,
			"--restricted",
			"--tools", "",
			"--strict-mcp-config",
			"--mcp-config", files.StatelessMCP,
			"--setting-sources", "",
			"--permission-mode", "dontAsk",
			"--permission-prompts", "none",
			"--no-session-persistence",
		)
	}

	switch {
	case r.Ephemeral && r.SessionMode == agent.SessionFork:
		args = append(args, "--resume", r.ForkFrom, "--fork-session", "--no-session-persistence")
	case r.Ephemeral:
		args = append(args, "--no-session-persistence")
	case r.SessionMode == agent.SessionNew:
		args = append(args, "--session-id", r.SessionID)
	case r.SessionMode == agent.SessionResume:
		args = append(args, "--resume", r.SessionID)
	case r.SessionMode == agent.SessionFork:
		args = append(args, "--resume", r.ForkFrom, "--fork-session", "--session-id", r.SessionID)
	}

	tools := "default"
	if o.Tools != nil {
		tools = strings.Join(*o.Tools, ",")
	}
	args = append(args, "--tools", tools, "--setting-sources", "user,project,local")
	if files.ClientMCP != "" {
		args = append(args, "--mcp-config", files.ClientMCP)
	}
	if o.StrictMCPConfig {
		args = append(args, "--strict-mcp-config")
	}
	// One flag per value: these flags are variadic and would otherwise swallow the next one.
	for _, dir := range r.AddDirs {
		args = append(args, "--add-dir", dir)
	}
	for _, dir := range o.PluginDirs {
		args = append(args, "--plugin-dir", dir)
	}
	for _, url := range o.PluginURLs {
		args = append(args, "--plugin-url", url)
	}
	if r.Permissions == agent.PermissionsAsk {
		// Prompts arrive as control_request messages on stdout; answers go to stdin. Without
		// permission_mode the CLI keeps its own default mode.
		switch {
		case r.HostApproval:
			args = append(args, "--permission-mode", "manual")
		case o.PermissionMode != "":
			args = append(args, "--permission-mode", o.PermissionMode)
		}
		return append(args, "--permission-prompts", "host", "--permission-prompt-tool", "stdio")
	}

	return append(args, "--permission-mode", "bypassPermissions", "--permission-prompts", "none")
}

// Environment returns the complete maintenance-command environment. The gateway's own
// environment (including its API token) is never inherited.
func Environment(opts Options) []string {
	env := []string{
		"PATH=" + opts.Path,
		"HOME=" + opts.HomeDir,
		"TMPDIR=" + opts.TempDir,
		"TERM=dumb",
		"LANG=C.UTF-8",
		"NO_COLOR=1",
		"DISABLE_UPDATES=1",
		"DISABLE_AUTOUPDATER=1",
		"DISABLE_TELEMETRY=1",
		"DISABLE_ERROR_REPORTING=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"USER=" + opts.User,
		// Never set CLAUDE_CODE_SKIP_PROMPT_HISTORY: it also disables session transcripts,
		// which breaks --resume. Stateless runs use --no-session-persistence instead.
	}
	env = append(env, opts.ProxyEnv...)
	// The native profile must not set CLAUDE_CONFIG_DIR, even to ~/.claude: setting it changes
	// the macOS Keychain entry Claude reads its login from.
	if dir, custom, err := opts.profile(); err == nil && custom {
		env = append(env, "CLAUDE_CONFIG_DIR="+dir)
	}

	return env
}

// RunEnvironment adds explicit per-request run settings.
func RunEnvironment(opts Options, r agent.Request, o RequestOptions) []string {
	env := Environment(opts)
	extraBody := map[string]any{}
	if len(r.ClientTools) > 0 {
		if r.RequireTool || r.SingleTool {
			choice := map[string]any{"type": "auto"}
			if r.RequireTool {
				choice["type"] = "any"
			}
			if r.ToolName != "" {
				choice["type"], choice["name"] = "tool", r.ToolName
			}
			if r.SingleTool {
				choice["disable_parallel_tool_use"] = true
			}
			extraBody["tool_choice"] = choice
		}
		env = append(env, "CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1") // The model sees the client's names.
	}
	if r.Temperature != nil {
		extraBody["temperature"] = *r.Temperature
	}
	if r.TopP != nil {
		extraBody["top_p"] = *r.TopP
	}
	if len(r.Stop) > 0 {
		extraBody["stop_sequences"] = r.Stop
	}
	if len(extraBody) > 0 {
		data, _ := json.Marshal(extraBody)
		env = append(env, "CLAUDE_CODE_EXTRA_BODY="+string(data))
	}
	if len(r.Input) > 0 && !r.Truncate {
		env = append(env, "DISABLE_AUTO_COMPACT=1") // A conversation that is too long fails instead.
	}
	if o.MaxOutputTokens > 0 {
		env = append(env, fmt.Sprintf("CLAUDE_CODE_MAX_OUTPUT_TOKENS=%d", o.MaxOutputTokens))
	}
	switch o.FileCheckpointing {
	case "on":
		env = append(env, "CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING=1")
	case "off":
		env = append(env, "CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING=0")
	}

	return env
}
