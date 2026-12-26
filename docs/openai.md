# OpenAI-compatible API

Existing OpenAI SDKs and tools can call the served agent. Set the SDK base URL and use the gateway
token as the API key. The routes cover Chat Completions, Responses (HTTP, SSE, WebSocket),
Conversations and the model catalog. [The gateway's own API](api.md) exposes every native control.

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/openai/v1", api_key=TOKEN)
answer = client.responses.create(model="sonnet", input="Explain HTTP/2 in one sentence.")
print(answer.output_text)
```

## Base URLs

The base URL decides where the agent works and what it may do. There is no default.

| Base URL | Tools | Conversation |
|---|---|---|
| `/openai/v1` | Client function tools only; native CLI tools are off | Stored in memory per run retention (`previous_response_id`, `conversation`, `item_reference`), or client-managed |
| `/openai/workspaces/{workspace_id}/bypass/v1` | Native tools run without asking | Kept as a native session (or ephemeral when `store: false`) |
| `/openai/workspaces/{workspace_id}/deny/v1` | Native tools that require approval are denied | Kept as a native session (or ephemeral when `store: false`) |

OpenAI clients cannot answer permission requests, so `ask` does not exist here. With `deny`, the
agent is told the request was denied and continues without it.

- `deny` is **not** read-only. What the CLI allows without asking still runs, such as edits inside
  the Codex sandbox or tools allowed by native settings.
- A workspace or session rule granted through the gateway API
  ([permissions](api.md#permissions)) still allows its kind.

Create or attach a workspace first with `POST /v1/workspaces/create` or `/attach`.

## Operations

| Operation | Base URL | Purpose |
|---|---|---|
| `POST …/responses` | Plain, workspace | Create a response (JSON or SSE stream) |
| `POST …/responses/compact` | Plain | Compact a conversation into a gateway-sealed `compaction` item (requires `NATIVE_AGENT_OPENAI_COMPAT=emulate`) |
| `GET …/responses` | Plain | WebSocket mode: send `response.create` frames and stream events |
| `GET …/responses/{response_id}` | Plain | Retrieve a stored response, or resume its stream with `?stream=true&starting_after=N` |
| `DELETE …/responses/{response_id}` | Plain | Delete a terminal stored response |
| `POST …/responses/{response_id}/cancel` | Plain | Cancel an active background response |
| `GET …/responses/{response_id}/input_items` | Plain | List input items of a stored response (`order`, `limit`, `after`, `before`) |
| `POST …/conversations` | Plain | Create a named conversation (`conv_...`) with optional metadata and initial items |
| `GET …/conversations/{conversation_id}` | Plain | Retrieve a conversation |
| `DELETE …/conversations/{conversation_id}` | Plain | Delete a conversation |
| `GET …/conversations/{conversation_id}/items` | Plain | List items stored in a conversation (`order`, `limit`, `after`, `before`) |
| `POST …/chat/completions` | Plain, workspace | Chat Completions (JSON or SSE stream). Each workspace request starts a new session |
| `GET …/models` | Plain, workspace | List models of the CLI |
| `GET …/models/{model}` | Plain, workspace | Retrieve one model by ID |

Stored `/openai/v1` responses and conversations live in memory and expire under
`NATIVE_AGENT_RUN_RETENTION` and `NATIVE_AGENT_MAX_RETAINED_RUNS`.

A chat application often sends helper requests, such as generating a conversation title. Point those
at `/openai/v1` so they do not start an agent in a workspace.

## Request fields

| Field | Behavior |
|---|---|
| `model` | Model ID from `…/models`, or a native model name |
| `messages`, `input` | Messages, `function_call`, `function_call_output`, `reasoning` (`encrypted_content` or stored ID), `compaction` (with `OPENAI_COMPAT=emulate`), `item_reference` (Responses), inline base64 `data:` images, inline `input_audio` (Codex CLI), and inline `input_file` (text/code on both CLIs; base64 PDF natively on Claude Code). History passes to the CLI in its native conversation format |
| System or developer messages, `instructions` | `/openai/v1`: replace the system prompt. Workspace: added to the agent's own system prompt |
| `tools`, `tool_choice`, `parallel_tool_calls` | `/openai/v1` only. `type: "function"` tools run in the client. See [Client tools](#client-tools) |
| `functions`, `function_call`, `role: "function"` | Legacy Chat Completions function calling on `/openai/v1`, mapped to client tools |
| `temperature`, `top_p`, `stop` | Forwarded natively when the adapter advertises `sampling` (Claude Code via `CLAUDE_CODE_EXTRA_BODY`); otherwise listed in `X-Ignored-Parameters` |
| `reasoning_effort`, `reasoning.effort` | One of the model's efforts. Omitted: the CLI decides |
| `reasoning.summary` | `auto`, `concise`, `detailed` or `none` (Responses) |
| `include` | `reasoning.encrypted_content` returns native reasoning data for multi-turn continuation. Send the item back with its `id` unchanged: the content is bound to it. Other values are reported in `X-Ignored-Parameters` |
| `response_format`, `text.format` | `text` or `json_schema`. `json_object` is supported when `NATIVE_AGENT_OPENAI_COMPAT=emulate` |
| `n` | Chat Completions: `1` in strict mode; `1` to `4` on `/openai/v1` (non-streaming) when `NATIVE_AGENT_OPENAI_COMPAT=emulate` |
| `stream`, `stream_options.include_usage` | Server-Sent Events streaming. Responses streams keep stable `sequence_number` values for resume |
| `previous_response_id` | `/openai/v1`: continues or branches from any stored completed response. Workspace: continues the latest response of a session |
| `conversation` | Responses: string `conv_...` or `{"id": "conv_..."}`. Cannot combine with `previous_response_id` |
| `prompt` | Responses: local template `{"id", "variables"}` loaded from `NATIVE_AGENT_OPENAI_PROMPT_DIR` (`<id>.md` or `<id>/SKILL.md`) |
| `store` | Default `true`. `store: false` forgets the response after completion. In workspaces, runs ephemerally (`--no-session-persistence` / `ephemeral: true`) without persisting a session |
| `background` | `/openai/v1` and workspace Responses: returns `in_progress` immediately. Poll with `GET`, follow with `?stream=true`, cancel with `/cancel`, or use [Webhooks](#webhooks) |
| `truncation` | `disabled` (default; fails with `400 context_length_exceeded` instead of compacting) or `auto` |
| `metadata` | Responses only: returned with the response |

`instructions` apply to one response. With Codex in a workspace, earlier instructions stay in the
session and new ones follow them.

Expanded history from `previous_response_id`, `conversation` and `item_reference` is bounded by
`NATIVE_AGENT_MAX_BODY_BYTES`.

## Client tools

On `/openai/v1`, the gateway isolates the CLI so built-in CLI tools, skills and MCP servers are off
and only client-defined `function` tools are exposed. When the model calls one or more tools, the
turn ends and returns the calls to the client.

- `strict: true` validates the parameter schema locally (closed objects, `additionalProperties: false`,
  all properties required, allowlisted keywords, no remote `$ref`) and rejects invalid model arguments
  with `502 invalid_tool_arguments`.
- `tool_choice` accepts `"auto"`, `"none"`, `"required"`, or a named function object.
  - **Claude Code:** forwards `tool_choice` (`any`, named `tool`, `disable_parallel_tool_use`) via
    `CLAUDE_CODE_EXTRA_BODY`. Some models reject forced tool use directly at the provider API.
  - **Codex CLI:** Codex 0.179.0 sends `tool_choice: "auto"` upstream. For a named tool, the gateway
    exposes only that tool. When a call is required, the gateway buffers output and returns
    `502 tool_choice_not_satisfied` if the model does not call the requested tool. With
    `NATIVE_AGENT_OPENAI_COMPAT=emulate`, the gateway adds an explicit developer directive, retries
    once if the first attempt misses, sums token usage, and sets `X-Emulated-Parameters: tool_choice`.
- `parallel_tool_calls: false` rejects multiple calls with `502 server_error`.

## Opt-in compatibility mode

Set explicit startup variables ([configuration](configuration.md#openai-compatibility)) to opt into
gateway-level compatibility features. Whenever emulation fulfills a parameter, the response names it
in the `X-Emulated-Parameters` header.

- **`NATIVE_AGENT_OPENAI_COMPAT=emulate`:**
  - `POST /openai/v1/responses/compact` summarizes the conversation via an isolated CLI turn and
    returns an HMAC-sealed `compaction` item that subsequent HTTP or WebSocket responses unseal.
  - `json_object` requires `"json"` in the prompt/messages, strips accidental markdown fences,
    validates a JSON object, and retries once on invalid output.
  - Codex `tool_choice` (`required` / named) and `parallel_tool_calls: false` add explicit
    developer directives and retry once on miss.
  - Stateless Chat Completions supports `n` from `1` to `4` (non-streaming) via parallel runs.
- **`NATIVE_AGENT_OPENAI_REMOTE_MEDIA=public_https`:** fetches `https://` `input_image` and
  `input_file` `file_url` targets inside the gateway before passing inline data to the CLI. Redirects
  are refused and dial-time IP checks block loopback, private, CGNAT, link-local, metadata
  (`169.254.169.254`), ULA and multicast addresses.
- **`NATIVE_AGENT_OPENAI_PROMPT_DIR=/abs/path`:** resolves `prompt: {"id", "variables"}` from
  `<id>.md` or `<id>/SKILL.md` inside an `os.Root` and substitutes `{{var}}` placeholders.

## WebSocket mode

Connect to `GET /openai/v1/responses` as a WebSocket from the same origin (or a non-browser client).
Send `{"type": "response.create", ...}` frames with standard Responses request fields (including
`compaction` items from `/responses/compact`). The server streams Responses events as JSON frames
and rejects `background: true`.

With `store: false`, the connection remembers only its last completed response for
`previous_response_id` continuation and forgets it after the next turn or disconnect.

## Webhooks

Configure `NATIVE_AGENT_WEBHOOK_URL` and `NATIVE_AGENT_WEBHOOK_SECRET` at startup
([configuration](configuration.md#webhooks)) to receive signed events when a `background: true`
response reaches a terminal state (`response.completed`, `response.failed`, `response.cancelled`).

- Requests carry Standard Webhooks headers: `webhook-id`, `webhook-timestamp` and
  `webhook-signature` (`v1,<base64-hmac-sha256>`), verifiable with `openai.webhooks.unwrap`.
- Payloads contain only `{id, object, type, created_at, data: {id}}`. Prompts and answers are never
  sent.
- Redirects are refused. Failed deliveries retry with exponential backoff up to 1 minute until the
  response expires from retention or the server stops.

### Ignored fields

The CLIs have no setting for fields such as `seed` (or `temperature`, `top_p`, `stop` on adapters
without `sampling`). The gateway ignores every top-level field it does not use (and unknown
`include` entries) and names them in a response header:

```http
X-Ignored-Parameters: max_tokens, seed
```

The header is absent when every field had an effect. It lists at most 32 names.

### Rejected and unsupported features

Fields that cannot be honored accurately fail with `400 unsupported_parameter`:

- `tools` and `tool_choice: "none"` in a workspace.
- `logprobs: true` (neither CLI exposes token log-probabilities).
- `audio` output (CLIs output text only).
- `input_audio` on Claude Code; binary PDF `input_file` on Codex CLI.
- `background: true` over WebSocket.
- `n` above `1` in a workspace, or streaming Chat Completions with `n > 1`.
- Remote media URLs when `NATIVE_AGENT_OPENAI_REMOTE_MEDIA` is off; `json_object`, `/responses/compact`,
  and `n > 1` when `NATIVE_AGENT_OPENAI_COMPAT` is off; `prompt` when `NATIVE_AGENT_OPENAI_PROMPT_DIR`
  is empty.

## Answers

- A chat completion joins assistant messages with blank lines and sets `finish_reason` to
  `tool_calls` (or `function_call` for legacy `functions`). A response holds separate output items
  (`reasoning`, `message`, `function_call`) in model order.
- `usage` sums every model call of the turn. Input counts include cached input;
  `output_tokens_details.reasoning_tokens` reports reasoning tokens when the CLI provides them.
- Disconnecting from a foreground request cancels the run, as with `POST /v1/ask`.

| Header | Content |
|---|---|
| `X-Run-ID` | The run, for the gateway API. The response ID is `resp_` or `chatcmpl-` and this ID |
| `X-Session-ID` | The session, in a workspace (omitted when `store: false`) |
| `X-Ignored-Parameters` | [Ignored fields](#ignored-fields) |
| `X-Emulated-Parameters` | Parameters fulfilled through [opt-in compatibility mode](#opt-in-compatibility-mode) |
| `X-Should-Retry` | `false` after a failed run. The OpenAI SDKs then do not repeat a run that already ran tools |

## Errors

Errors use the OpenAI format: `{"error": {"message", "type", "param", "code"}}`. `code` is a
[gateway error code](api.md#responses-and-errors) or one of these:

| Code | HTTP | Meaning |
|---|---|---|
| `unsupported_parameter` | 400 | The gateway cannot honor the field in `param` |
| `previous_response_not_found` | 400 | `previous_response_id` was not found or is not valid for this scope |
| `context_length_exceeded` | 400 | The conversation exceeds the model's context window (or triggered compaction with `truncation: "disabled"`) |
| `invalid_request_error` | 400 | The provider rejected the request content |
| `response_not_found` | 404 | Stored response ID does not exist or has expired |
| `conversation_not_found` | 404 | Conversation ID does not exist or has expired |
| `prompt_not_found` | 404 | Prompt template ID was not found in `NATIVE_AGENT_OPENAI_PROMPT_DIR` |
| `model_not_found` | 404 | The requested model is unknown or unavailable |
| `rate_limit_exceeded` | 429 | Provider rate limit reached |
| `insufficient_quota` | 429 | Account usage or spend limit reached |
| `provider_authentication_failed` | 502 | Provider rejected the native CLI login |
| `tool_choice_not_satisfied` | 502 | The model did not return the required function call |
| `invalid_tool_arguments` | 502 | The model returned invalid JSON or arguments failing `strict: true` |
| `invalid_json_output` | 502 | The model did not return a valid JSON object for `json_object` |

An invalid request returns 400, as in the OpenAI API. A failure during a stream arrives as an
`error` object (Chat Completions) or a `response.failed` event (Responses).
