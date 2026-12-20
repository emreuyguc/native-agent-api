package httpapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/ids"
	"github.com/emreuyguc/native-agent-api/internal/run"
	"github.com/emreuyguc/native-agent-api/internal/session"
)

// ID prefixes in front of the run ID.
const (
	openAIChatPrefix     = "chatcmpl-"
	openAIResponsePrefix = "resp_"
)

// Headers that only the OpenAI-compatible routes send.
const (
	// ignoredParametersHeader names the request fields that had no effect.
	ignoredParametersHeader = "X-Ignored-Parameters"
	sessionIDHeader         = "X-Session-ID"
	// shouldRetryHeader stops the automatic retry of the OpenAI SDKs: a failed run may already
	// have used tools.
	shouldRetryHeader = "X-Should-Retry"
)

// permissionsDeny is the base URL value that denies what the agent asks for. OpenAI clients
// cannot answer a permission request, so `ask` does not exist here.
const permissionsDeny = "deny"

var openAIMessagesType = reflect.TypeFor[[]openAIMessage]()

// OpenAIBody is the input of an operation without a workspace.
type OpenAIBody struct {
	ContentType string `header:"Content-Type" hidden:"true"`
	RawBody     []byte `contentType:"application/json"`
}

// OpenAIWorkspacePath is the part of the base URL that selects a workspace. Huma reads embedded
// parameters only from exported types.
type OpenAIWorkspacePath struct {
	WorkspaceID string `path:"workspace_id" doc:"Workspace the agent works in."`
	Permissions string `path:"permissions"  doc:"bypass: tools run without asking; deny: what the agent must ask for is denied, unless a workspace rule allows it." enum:"bypass,deny"`
}

type openAIWorkspaceBody struct {
	OpenAIWorkspacePath
	OpenAIBody
}

// openAIRun is one request in the OpenAI format, translated.
type openAIRun struct {
	request agent.Request
	ignored []string
	stream  bool
	writer  openAIWriter
}

// openAIWriter formats the answer of one operation.
type openAIWriter interface {
	answerSink
	start(stream *sseStream) error
	whole(snapshot run.Snapshot, messages []string) any
	complete(snapshot run.Snapshot) error
	fail(failure *openAIError) error
}

func (s *Server) chatCompletion(ctx context.Context, target OpenAIWorkspacePath, in OpenAIBody) (*huma.StreamResponse, error) {
	body, ignored, err := decodeOpenAI[chatCompletionRequest](in.ContentType, in.RawBody)
	if err == nil {
		err = body.validate()
	}
	if err != nil {
		return nil, err
	}
	system, prompt, err := openAIPrompt("messages", body.Messages)
	if err != nil {
		return nil, err
	}
	schema, err := body.ResponseFormat.outputSchema("response_format")
	if err != nil {
		return nil, err
	}
	writer := &chatWriter{model: body.Model, created: time.Now().Unix()}
	writer.includeUsage = body.StreamOptions != nil && body.StreamOptions.IncludeUsage
	translated := openAIRun{
		request: target.request(body.Model, body.ReasoningEffort, system, prompt, schema),
		ignored: ignored, stream: body.Stream, writer: writer,
	}

	return s.serveOpenAI(ctx, translated, func(runID string) { writer.id = openAIChatPrefix + runID })
}

func (s *Server) createResponse(ctx context.Context, target OpenAIWorkspacePath, in OpenAIBody) (*huma.StreamResponse, error) {
	body, ignored, err := decodeOpenAI[responseRequest](in.ContentType, in.RawBody)
	if err == nil {
		err = body.validate()
	}
	if err != nil {
		return nil, err
	}
	system, prompt, err := openAIPrompt("input", body.Input)
	if err != nil {
		return nil, err
	}
	if body.Instructions != "" {
		system = strings.TrimSpace(body.Instructions + "\n\n" + system)
	}
	format := openAIFormat{Type: "text"}
	if body.Text != nil && body.Text.Format != nil {
		format = *body.Text.Format
	}
	schema, err := format.outputSchema("text.format")
	if err != nil {
		return nil, err
	}
	effort := ""
	if body.Reasoning != nil {
		effort = body.Reasoning.Effort
	}
	request := target.request(body.Model, effort, system, prompt, schema)
	if body.PreviousResponseID != "" {
		if err := s.continueResponse(&request, body.PreviousResponseID); err != nil {
			return nil, err
		}
	}
	optional := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	writer := &responseWriter{response: responseObject{
		Object: "response", CreatedAt: time.Now().Unix(), Status: "in_progress", Model: body.Model,
		Instructions: optional(body.Instructions), Metadata: body.Metadata, Output: []responseMessage{},
		PreviousResponseID: optional(body.PreviousResponseID), Reasoning: responseReasoning{Effort: optional(effort)},
		Store: !request.Stateless(), Text: responseTextEcho{Format: format},
		ToolChoice: "auto", Tools: []struct{}{}, Truncation: "disabled",
	}}
	if writer.response.Metadata == nil {
		writer.response.Metadata = map[string]string{}
	}
	translated := openAIRun{request: request, ignored: ignored, stream: body.Stream, writer: writer}

	return s.serveOpenAI(ctx, translated, func(runID string) { writer.response.ID = openAIResponsePrefix + runID })
}

// request builds the native request. In a workspace the client's system message is added to the
// agent's own system prompt, which explains its tools; a call without tools gets only the client's.
func (w OpenAIWorkspacePath) request(model, effort, system, prompt string, schema map[string]any) agent.Request {
	request := agent.Request{Prompt: prompt, Model: model, Effort: effort, NativeEffort: true, OutputSchema: schema}
	if w.WorkspaceID == "" {
		request.SystemPrompt = system
		return request
	}
	request.AppendSystemPrompt, request.FreshSystemPrompt = system, true
	request.WorkspaceID, request.SessionID, request.SessionMode = w.WorkspaceID, ids.NewSessionID(), agent.SessionNew
	request.Permissions = agent.PermissionsBypass
	if w.Permissions == permissionsDeny {
		// The run is unattended, so every question that reaches the gateway is denied.
		request.Permissions, request.HostApproval = agent.PermissionsAsk, true
	}

	return request
}

// continueResponse makes request the next run of the session that gave an earlier response.
func (s *Server) continueResponse(request *agent.Request, previous string) error {
	const param = "previous_response_id"
	if request.Stateless() {
		return openAIUnsupported(param, "previous_response_id needs a workspace base URL; without a workspace nothing is kept, so send the earlier messages in input")
	}
	runID, ok := strings.CutPrefix(previous, openAIResponsePrefix)
	info, err := s.sessions.FindByRun(request.WorkspaceID, runID)
	if !ok || errors.Is(err, session.ErrNotFound) {
		return newOpenAIError(http.StatusBadRequest, openAICodePreviousNotFound,
			"previous_response_id is not the latest response of a conversation in this workspace", param)
	}
	if err != nil {
		return openAIProblem(err)
	}
	request.SessionID = info.SessionID
	openSession(request, info)

	return nil
}

// serveOpenAI starts the run and answers with it. As with an ask, the run is tied to the HTTP
// request: disconnecting cancels it.
func (s *Server) serveOpenAI(ctx context.Context, in openAIRun, identify func(runID string)) (*huma.StreamResponse, error) {
	started, err := s.startRun(ctx, in.request, runUnattended)
	if err != nil {
		return nil, openAIFailure(err)
	}
	identify(started.ID())
	names := ignoredHeader(in.ignored)
	if names != "" {
		s.log.DebugContext(ctx, "request parameters ignored", "run_id", started.ID(), "parameters", names)
	}

	return &huma.StreamResponse{Body: func(hc huma.Context) { //nolint:contextcheck // The stream uses the request context from hc.
		r, w := humago.Unwrap(hc)
		stop := context.AfterFunc(r.Context(), func() { started.Cancel(errClientGone) })
		defer stop()
		w.Header().Set("X-Run-ID", started.ID())
		if !in.request.Stateless() {
			w.Header().Set(sessionIDHeader, in.request.SessionID)
		}
		if names != "" {
			w.Header().Set(ignoredParametersHeader, names)
		}
		reader := &answerReader{sink: in.writer, structured: in.request.OutputSchema != nil}
		// A run that failed to start is an HTTP error, also for a stream.
		if in.stream && started.Snapshot().Error == nil {
			streamOpenAI(newSSE(w, r, started), started, in.writer, reader)
			return
		}
		select {
		case <-started.Done():
		case <-r.Context().Done():
			return
		}
		snapshot := started.Snapshot()
		if snapshot.Error != nil {
			failure := openAIRunError(snapshot.Error)
			w.Header().Set(shouldRetryHeader, "false")
			writeJSON(w, failure.status, failure)
			return
		}
		var messages answerList
		reader.sink = &messages
		cursor := run.CursorAfter(0)
		events, _, _ := started.Read(&cursor)
		for _, event := range events {
			_ = reader.event(event) // A list never fails.
		}
		_ = reader.finish(resultText(snapshot))
		writeJSON(w, http.StatusOK, in.writer.whole(snapshot, messages))
	}}, nil
}

func streamOpenAI(stream *sseStream, started *run.Run, writer openAIWriter, reader *answerReader) {
	if writer.start(stream) != nil || !stream.follow(started, 0, reader.event) {
		return
	}
	stream.extend()
	snapshot := started.Snapshot()
	var err error
	if snapshot.Error != nil {
		err = writer.fail(openAIRunError(snapshot.Error))
	} else if err = reader.finish(resultText(snapshot)); err == nil {
		err = writer.complete(snapshot)
	}
	if err == nil {
		_ = stream.controller.Flush()
	}
}

func openAIRunError(failure *run.ErrorInfo) *openAIError {
	status := http.StatusBadGateway
	if failure.Code == run.ErrorTimeout {
		status = http.StatusGatewayTimeout
	}

	return newOpenAIError(status, string(failure.Code), failure.Message, "")
}

func (s *Server) openAIModelList(ctx context.Context) (*body[openAIModels], error) {
	models, err := s.models.refresh(ctx, s.agent)
	if err != nil {
		return nil, openAIFailure(agentError(err))
	}
	list := openAIModels{Object: "list", Data: make([]openAIModel, 0, len(models))}
	for _, model := range models {
		list.Data = append(list.Data, openAIModel{ID: model.ID, Object: "model", OwnedBy: s.agent.Info().Provider})
	}

	return reply(list), nil
}

// registerOpenAI registers the OpenAI-compatible operations under both base URLs.
func (s *Server) registerOpenAI(api huma.API) {
	const (
		plain     = openAIPrefix + "v1"
		workspace = openAIPrefix + "workspaces/{workspace_id}/{permissions}/v1"
		sending   = "Request fields without an equivalent in the CLI are ignored and named in the `" + ignoredParametersHeader +
			"` response header. Disconnecting cancels the run. See docs/openai.md."
		plainNote     = "The model answers without tools and nothing is kept. " + sending
		workspaceNote = "The agent works in the workspace with its own tools. The client cannot answer permission requests, so " +
			"the base URL decides. " + sending
	)
	type handler = func(context.Context, OpenAIWorkspacePath, OpenAIBody) (*huma.StreamResponse, error)
	for _, operation := range []struct {
		id, path, summary string
		request, response reflect.Type
		handle            handler
	}{
		{
			"Chat", "/chat/completions", "Answer a conversation in the OpenAI Chat Completions format",
			reflect.TypeFor[chatCompletionRequest](), reflect.TypeFor[chatCompletion](), s.chatCompletion,
		},
		{
			"Response", "/responses", "Answer in the OpenAI Responses format",
			reflect.TypeFor[responseRequest](), reflect.TypeFor[responseObject](), s.createResponse,
		},
	} {
		handle := operation.handle
		huma.Register(api, s.openAIOperation(api, "openai"+operation.id, http.MethodPost, plain+operation.path, operation.summary, plainNote, operation.response),
			func(ctx context.Context, in *OpenAIBody) (*huma.StreamResponse, error) {
				return handle(ctx, OpenAIWorkspacePath{}, *in)
			})
		huma.Register(api, s.openAIOperation(api, "openaiWorkspace"+operation.id, http.MethodPost, workspace+operation.path, operation.summary+", in a workspace", workspaceNote, operation.response),
			func(ctx context.Context, in *openAIWorkspaceBody) (*huma.StreamResponse, error) {
				return handle(ctx, in.OpenAIWorkspacePath, in.OpenAIBody)
			})
		// The handlers read the raw body leniently; the document shows its schema.
		schema := api.OpenAPI().Components.Schemas.Schema(operation.request, true, "")
		for _, base := range []string{plain, workspace} {
			api.OpenAPI().Paths[base+operation.path].Post.RequestBody.Content["application/json"].Schema = schema
		}
	}
	models := reflect.TypeFor[openAIModels]()
	huma.Register(api, s.openAIOperation(api, "openaiModels", http.MethodGet, plain+"/models", "Models of the native CLI in the OpenAI format", "", models),
		func(ctx context.Context, _ *struct{}) (*body[openAIModels], error) { return s.openAIModelList(ctx) })
	huma.Register(api, s.openAIOperation(api, "openaiWorkspaceModels", http.MethodGet, workspace+"/models", "The same model list under the workspace base URL", "", models),
		func(ctx context.Context, _ *OpenAIWorkspacePath) (*body[openAIModels], error) {
			return s.openAIModelList(ctx)
		})
}

func (s *Server) openAIOperation(api huma.API, id, method, path, summary, description string, response reflect.Type) huma.Operation {
	schemas := api.OpenAPI().Components.Schemas
	text := func(description string) *huma.Param {
		return &huma.Param{Description: description, Schema: &huma.Schema{Type: huma.TypeString}}
	}
	operation := huma.Operation{
		OperationID: id, Method: method, Path: path, Summary: summary, Description: description,
		MaxBodyBytes: s.cfg.Limits.MaxBodyBytes,
		// decodeOpenAI checks the body: a strict check would reject the fields it ignores.
		SkipValidateBody: true,
		Responses: map[string]*huma.Response{
			"200": {
				Description: "The answer.",
				Content:     map[string]*huma.MediaType{"application/json": {Schema: schemas.Schema(response, true, "")}},
			},
			"default": {
				Description: "Error in the OpenAI format.",
				Content:     map[string]*huma.MediaType{"application/json": {Schema: schemas.Schema(reflect.TypeFor[openAIError](), true, "")}},
			},
		},
	}
	if method == http.MethodPost {
		answer := operation.Responses["200"]
		answer.Description = "The answer, or an event stream with `stream: true`."
		answer.Content["text/event-stream"] = &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString}}
		answer.Headers = map[string]*huma.Param{
			"X-Run-ID":              text("The run, for GET /v1/runs/{run_id}."),
			sessionIDHeader:         text("The session, in a workspace."),
			ignoredParametersHeader: text("Comma-separated request fields that had no effect; absent when there are none."),
		}
	}

	return operation
}
