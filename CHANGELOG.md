# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows
[Semantic Versioning](https://semver.org/). Before 1.0.0, a minor version may change the API.

## [Unreleased]

### Fixed

- Codex CLI: a request that gives reasoning back, with `encrypted_content` or a stored ID, no longer
  fails with `invalid_encrypted_content`. The reasoning item keeps its native ID.

## [0.3.0] - 2026-12-25

Full OpenAI API support across Responses (HTTP, SSE, WebSocket), Chat Completions and Conversations,
with client function tools, multimodal inputs, background webhooks and opt-in compatibility mode.
Also upgrades Claude Code to 2.1.358 and Codex CLI to 0.179.0.

### Added

- OpenAI-compatible API: `/openai/v1` and `/openai/workspaces/{workspace_id}/{permissions}/v1` serve
  Chat Completions (including legacy `functions`/`function_call`), Responses (HTTP, SSE and
  WebSocket), Conversations (`/openai/v1/conversations`), client function tools, multi-turn history,
  inline images, native Codex `input_audio`, text/code `input_file` and native Claude PDF documents,
  workspace `store: false` ephemeral runs, native Claude sampling (`temperature`, `top_p`, `stop`),
  `previous_response_id`, `item_reference`, response lifecycle routes (`GET`, `DELETE`, `/cancel`,
  `/input_items`), background responses with Standard Webhooks delivery (`NATIVE_AGENT_WEBHOOK_URL`,
  `NATIVE_AGENT_WEBHOOK_SECRET`), opt-in compatibility mode (`NATIVE_AGENT_OPENAI_COMPAT=emulate`
  for `/responses/compact`, `json_object`, Codex `tool_choice` directive/retry, stateless `n` up to
  4; `NATIVE_AGENT_OPENAI_REMOTE_MEDIA=public_https` for SSRF-hardened remote media fetch;
  `NATIVE_AGENT_OPENAI_PROMPT_DIR` for local prompt templates; `X-Emulated-Parameters` header),
  reasoning summaries, encrypted reasoning pass-through, and model lookup (`GET …/models/{model}`).
  See `docs/openai.md`.
- Releases: `checksums.txt.sigstore.json` holds the signed build provenance of the archives.
  `gh attestation verify <archive> --bundle checksums.txt.sigstore.json` checks it without the
  GitHub attestation API.

### Changed

- Releases: each image builds on a native amd64 or arm64 runner.
- Docker: Claude Code 2.1.358 and Codex CLI 0.179.0 are the new tested and installed versions. The
  base image is Alpine 3.24.4.
- Configuration: `NATIVE_AGENT_WEBHOOK_URL`, `NATIVE_AGENT_WEBHOOK_SECRET`,
  `NATIVE_AGENT_OPENAI_COMPAT`, `NATIVE_AGENT_OPENAI_REMOTE_MEDIA`, and
  `NATIVE_AGENT_OPENAI_PROMPT_DIR` are required environment variables (leave empty for strict native
  mode with webhooks disabled).
- OpenAPI (`api-breaking`): `usage.partial` adds `reasoning` when reasoning tokens are reported on
  some turns; OpenAI Responses `output[]` items make `role` and `content` optional for `reasoning`
  and `function_call` items; Responses `tool_choice` accepts both strings and named-tool objects;
  Chat Completions `messages[].tool_calls[]` uses the typed function-call object schema.

### Fixed

- Host tests: `make test-host` reads the answer from `result.text`.

### Security

- Go 1.27.5, which fixes GO-2026-7052 in `net/http`. The Docker build image is pinned to it.

## [0.2.1] - 2026-11-12

A security release: the images no longer contain the critical zlib vulnerability CVE-2026-4738.
Releases are now published only after every archive and image passes verification.

### Changed

- Releases: the release workflow publishes nothing until every archive and image passes
  verification. It accepts only `vX.Y.Z` and `vX.Y.Z-rc.N` tags on `main`. A release candidate
  becomes a pre-release. The images no longer get a `latest` tag.

### Security

- Images: the build upgrades the Alpine packages of the base image. The 0.2.0 images contain
  zlib 1.3.2-r1 with CVE-2026-4738 (critical); a rebuilt image has 1.4-r0.

## [0.2.0] - 2026-11-11

The first release with downloadable binaries and Docker images, a simpler Docker setup and an
API document that lists every fixed value. A Docker installation of 0.1.0 needs the upgrade
steps in `docker/README.md`.

### Added

- Releases: a version tag publishes the binaries for linux and darwin (amd64, arm64) on GitHub and
  the images on GHCR, with an SBOM and signed build provenance. `docs/releasing.md` describes the
  release steps and `gh attestation verify`.
- Docker: `docker/compose.release.yaml` runs the published agent image of `CONTAINER_RELEASE`
  instead of building it from source.
- `make setup` can run a published Docker image, the fastest way to start. The README quick start
  compares the ways to run the gateway, and the agent table shows the tested CLI version.
- The API document lists every fixed value: an `enum` for request fields (login `method`,
  `provider` options such as `permission_mode` and `reasoning_summary`, `agent.name`), and the
  values with their meaning in the description of `code`, `error.code` and `capabilities`.
  `docs/api.md` has the same tables, and tests keep both equal to the code.
- `make setup` (`scripts/setup.sh`) sets up an installation interactively, on the host or in
  Docker: it writes the env files, creates the client token and can start the gateway.
- Every JSON request body has an example, so clients such as Postman build a minimal valid request
  instead of filling every optional field.

### Changed

- Request fields with fixed values declare them as an `enum` in the API document. The gateway
  already rejected other values, but a client generated from the document can change.
- The API document groups operations by task (`login`, `ask`, `permissions`, `native control`
  are new groups) and names each one in a few words, such as "Start login". The former one-line
  summary starts the description. Operation IDs and paths are unchanged.
- Docker: one Compose file serves one installation. A Docker env file per installation holds the
  Compose and container settings and points to the application env file with
  `CONTAINER_APP_ENV_FILE`. `CONTAINER_AGENT` selects the image, and `COMPOSE_FILE` adds the
  restricted egress overlay. The `compose.<agent>.yaml` overlays, the profiles and the shared
  `docker/.env` are removed. `docker/verify.sh` takes the Docker env file. Volume names stay; see
  the upgrade steps in `docker/README.md`.
- Docker: the env files hold only the choices of an installation. The base images are pinned in
  the Dockerfiles, the build version, commit and date are read from git during the build, and
  `docker/compose.yaml` sets the agent, sandbox mode, listener and directories of the container.
  `GO_IMAGE`, `RUNTIME_IMAGE`, `BUILD_*`, `CONTAINER_IMAGE` and `CONTAINER_EGRESS_ALLOW_FILE` are
  removed. Dependabot updates the base images.
- Docker: the CLI release and its checksums are in `docker/<agent>/Dockerfile` instead of
  `release.env`. A test keeps the version equal to the adapter's tested version.

### Security

- Without a token, the browser guard rejects a malformed `Host` header, such as `[:::` or a
  non-numeric port, instead of reading an IP address from it. A new fuzz test found it.
- Go 1.27.4, which fixes GO-2026-6859 in `net/http`. The Docker build image is pinned to it.

## [0.1.0] - 2026-11-07

First public release.

### Agents

- Claude Code adapter over `stream-json` (one process per run, native control protocol).
- Codex adapter over `codex app-server` v2.
- One gateway process serves one agent, selected with `NATIVE_AGENT_AGENT`.

### API

- `POST /v1/ask` and `/v1/ask/stream`: one question, with a workspace (tools, persisted session)
  or without one (no tools, nothing kept).
- Runs: start, follow over SSE (resumable with `Last-Event-ID`) or WebSocket, send messages,
  interrupt, close, cancel; finished runs are retained for a configurable time.
- Sessions: continue with only a prompt (settings are remembered), fork, list, delete metadata.
  Native transcripts stay owned by the CLI.
- Workspaces: managed directories or attached host directories under `NATIVE_AGENT_ALLOWED_ROOTS`,
  with a file API (upload, ranged download, copy, move, mkdir, delete).
- Tool permissions: `bypass` or `ask`; requests have a common `kind` (`command`, `file_change`,
  `mcp`, `other`) and summary, and allows can be scoped to one request, a session or a workspace.
- Native control requests in both directions, task/subagent/process observations, partial output.
- Common result fields for every agent: `text`, `outcome`, `error`, `tokens` (all model calls of
  the turn, uncached input), `context {window, used}`; run and session usage totals.
- Typed `provider` sections in requests and responses for agent-only data, next to the unmodified
  native document; Claude reports turn and conversation cost.
- Agent endpoints: description, models with reasoning efforts, login (no terminal needed), logout,
  status, subscription usage, diagnostics.
- Generated OpenAPI 3.1 document and reference at `/docs`.

### Security

- Every setting is explicit; there are no configuration defaults.
- Bearer token (plain or SHA-256 digest), required beyond loopback unless explicitly disabled;
  IP allowlist; DNS-rebinding and cross-origin request protection.
- Agent processes get an explicit environment, never the server's; logs are redacted.
- `cli` sandbox mode for both agents, and protection against agent-written MCP, hook and git
  configuration.
- Optional hardened Docker setup per agent, with resource limits and an egress-controlled variant.

[Unreleased]: https://github.com/emreuyguc/native-agent-api/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/emreuyguc/native-agent-api/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/emreuyguc/native-agent-api/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/emreuyguc/native-agent-api/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/emreuyguc/native-agent-api/releases/tag/v0.1.0
