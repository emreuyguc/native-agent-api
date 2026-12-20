# OpenAI-compatible API

Existing OpenAI SDKs and tools can call the served agent: set their base URL and use the gateway
token as the API key. The routes cover a subset of the Chat Completions and Responses formats.
[The gateway's own API](api.md) has every feature.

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
| `/openai/v1` | None | Nothing is kept; the client sends the history |
| `/openai/workspaces/{workspace_id}/bypass/v1` | Run without asking | Kept as a session |
| `/openai/workspaces/{workspace_id}/deny/v1` | What the agent must ask for is denied | Kept as a session |

OpenAI clients cannot answer a permission request, so `ask` does not exist here. With `deny` the
agent is told that the request was denied, and it continues without it.

- `deny` is **not** read-only. What the CLI allows without asking still runs, such as edits inside
  the Codex sandbox, or tools that the owner's native settings allow.
- A workspace or session rule granted through the gateway API
  ([permissions](api.md#permissions)) still allows its kind.

Create or attach the workspace first with `POST /v1/workspaces/create` or `/attach`.

## Operations

| Operation | Use it for |
|---|---|
| `POST …/responses` | New clients. In a workspace, `previous_response_id` continues the native conversation |
| `POST …/chat/completions` | Clients that know only this format. Each request in a workspace starts a new session |
| `GET …/models` | The model list of the CLI |

A chat application also sends small requests, for example for a conversation title. Point those at
`/openai/v1`, so they do not start an agent in the workspace.

## Request fields

| Field | Behavior |
|---|---|
| `model` | Model ID from `…/models`, or a native model name |
| `messages`, `input` | Text only; the last message must come from `user`. Earlier messages go to the CLI as JSON in front of it |
| System or developer messages, `instructions` | `/openai/v1`: replace the system prompt. Workspace: added to the agent's own system prompt |
| `reasoning_effort`, `reasoning.effort` | One of the model's efforts. Omitted: the CLI decides |
| `response_format`, `text.format` | `text` or `json_schema`. The answer is then only the final result |
| `stream`, `stream_options.include_usage` | As in the OpenAI API |
| `previous_response_id` | Workspace only: the latest response of a conversation, or its latest successful one |
| `metadata` | Responses only: returned, not stored |

`instructions` apply to one response. With Codex, earlier instructions also stay in the
conversation, and new ones follow them.

### Ignored fields

The CLIs have no setting for fields such as `temperature`, `top_p`, `max_tokens`, `stop` or `seed`.
The gateway ignores every field it does not use and names them in a response header:

```http
X-Ignored-Parameters: max_tokens, temperature
```

The header is absent when every field had an effect. It lists at most 32 names.

### Rejected fields

Some fields change what the client must do with the answer. The gateway rejects them with 400
`unsupported_parameter` instead of ignoring them:

- `tools` and `functions` with entries, and tool messages. The agent uses its own tools.
- Images, audio and files in messages, and `audio`.
- `n` above 1 and `logprobs: true`.
- The `json_object` format. Send a `json_schema`.
- `background: true`, `conversation` and `prompt` templates.

## Answers

- A chat completion holds every message of the agent's turn, separated by blank lines. A response
  holds one output item per message. Tool use is not shown; follow it with
  `GET /v1/runs/{run_id}/events`.
- `usage` adds up every model call of the turn. Input counts include cached input.
- Disconnecting cancels the run, as with `POST /v1/ask`.

| Header | Content |
|---|---|
| `X-Run-ID` | The run, for the gateway API. The response ID is `resp_` or `chatcmpl-` and this ID |
| `X-Session-ID` | The session, in a workspace. Continue it with `POST /v1/sessions/{session_id}/continue` |
| `X-Ignored-Parameters` | [Ignored fields](#ignored-fields) |
| `X-Should-Retry` | `false` after a failed run. The OpenAI SDKs then do not repeat a run that already used tools |

## Errors

Errors use the OpenAI format: `{"error": {"message", "type", "param", "code"}}`. `code` is a
[gateway error code](api.md#responses-and-errors) or one of these:

| Code | Meaning |
|---|---|
| `unsupported_parameter` | The gateway cannot honor the field in `param` |
| `previous_response_not_found` | `previous_response_id` is not the latest response of a conversation in this workspace |

An invalid request is a 400, as in the OpenAI API. A failure during a stream arrives as an `error`
object (Chat Completions) or a `response.failed` event (Responses).
