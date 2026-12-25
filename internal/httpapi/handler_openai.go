package httpapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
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
	request  agent.Request
	ignored  []string
	emulated []string
	stream   bool
	writer   openAIWriter
	policy   callPolicy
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
		err = body.validate(s.cfg.OpenAICompat)
	}
	if err != nil {
		return nil, err
	}
	if body.N != nil && *body.N > 1 && target.WorkspaceID != "" {
		return nil, openAIUnsupported("n", "n above 1 is only supported without a workspace")
	}
	schema, jsonObj, err := body.ResponseFormat.outputSchema("response_format", s.cfg.OpenAICompat)
	if err != nil {
		return nil, err
	}
	if err := s.resolveRemoteMedia(ctx, body.Messages); err != nil {
		return nil, err
	}
	var emulated []string
	writer := &chatWriter{model: body.Model, created: time.Now().Unix()}
	writer.includeUsage = body.StreamOptions != nil && body.StreamOptions.IncludeUsage
	req := target.request(body.Model, body.ReasoningEffort, "", "", schema)
	if err := s.applySampling(&req, body.Temperature, body.TopP, body.Stop, &ignored); err != nil {
		return nil, err
	}
	if err := translateMessages(&req, "messages", body.Messages, nil); err != nil {
		return nil, err
	}
	var policy callPolicy
	if len(body.Functions) > 0 || present(body.FunctionCall) {
		policy, err = configureLegacyFunctions(&req, body.Functions, body.FunctionCall)
		writer.legacyFunctions = true
	} else {
		policy, err = body.configure(&req, true)
	}
	if err != nil {
		return nil, err
	}
	if jsonObj {
		if !hasJSONKeyword(&req) {
			return nil, openAIInvalid("response_format", "messages must contain the word 'json' when using json_object")
		}
		policy.jsonObject = true
		emulated = append(emulated, "response_format.json_object")
		if req.Stateless() {
			req.SystemPrompt = strings.TrimSpace(req.SystemPrompt + "\n\n" + jsonObjectDirective)
		} else {
			req.AppendSystemPrompt = strings.TrimSpace(req.AppendSystemPrompt + "\n\n" + jsonObjectDirective)
		}
	}
	if s.cfg.OpenAICompat && len(req.ClientTools) > 0 && (policy.required || !policy.parallel) && !hasCapability(s.agent.Info(), agent.CapabilityNativeToolChoice) {
		req.CompatToolDirective = true
		policy.retryToolChoice = true
		emulated = append(emulated, "tool_choice")
	}
	if body.N != nil && *body.N > 1 {
		if body.Stream {
			return nil, openAIUnsupported("n", "streaming chat completions require n=1")
		}
		emulated = append(emulated, "n")
		return s.serveChatMulti(ctx, *body.N, req, writer, policy, ignored, emulated)
	}
	translated := openAIRun{request: req, ignored: ignored, emulated: emulated, stream: body.Stream, writer: writer, policy: policy}
	return s.serveOpenAI(ctx, translated, func(runID string) { writer.id = openAIChatPrefix + runID })
}

func (s *Server) serveChatMulti(ctx context.Context, count int, req agent.Request, writer *chatWriter, policy callPolicy, ignored, emulated []string) (*huma.StreamResponse, error) {
	runs := make([]*run.Run, count)
	for i := range count {
		started, err := s.startRun(ctx, req, runUnattended)
		if err != nil {
			for j := range i {
				runs[j].Cancel(errClientGone)
			}
			return nil, openAIFailure(err)
		}
		runs[i] = started
	}
	writer.id = openAIChatPrefix + runs[0].ID()

	return &huma.StreamResponse{Body: func(hc huma.Context) { //nolint:contextcheck // Request context comes from hc.
		r, w := humago.Unwrap(hc)
		stop := context.AfterFunc(r.Context(), func() {
			for _, started := range runs {
				started.Cancel(errClientGone)
			}
		})
		defer stop()
		w.Header().Set("X-Run-ID", runs[0].ID())
		if names := ignoredHeader(ignored); names != "" {
			w.Header().Set(ignoredParametersHeader, names)
		}
		if names := ignoredHeader(emulated); names != "" {
			w.Header().Set(emulatedParametersHeader, names)
		}
		choices := make([]chatChoice, count)
		var (
			mu          sync.Mutex
			totalTokens *agent.Tokens
			firstErr    *openAIError
			wg          sync.WaitGroup
		)
		for i, started := range runs {
			wg.Add(1)
			go func(idx int, item *run.Run) {
				defer wg.Done()
				select {
				case <-item.Done():
				case <-r.Context().Done():
					return
				}
				snap := item.Snapshot()
				fail := openAIFailureFor(snap, policy)
				var msgs answerList
				if fail == nil {
					reader := &answerReader{sink: &msgs, structured: req.OutputSchema != nil}
					cursor := run.CursorAfter(0)
					events, _, _ := item.Read(&cursor)
					for _, ev := range events {
						_ = reader.event(ev)
					}
					_ = reader.finish(resultText(snap))
					if policy.jsonObject {
						cleaned, ok := extractJSONObject(strings.Join(msgs, "\n\n"))
						if !ok {
							fail = newOpenAIError(http.StatusBadGateway, "invalid_json_output", "the model did not return a valid JSON object", "")
						} else {
							msgs = answerList{cleaned}
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if fail != nil && firstErr == nil {
					firstErr = fail
					return
				}
				if snap.Result != nil {
					totalTokens = addTokens(totalTokens, snap.Result.Tokens)
				}
				choices[idx] = writer.buildChoice(idx, snap, msgs)
			}(i, started)
		}
		wg.Wait()
		if r.Context().Err() != nil {
			return
		}
		if firstErr != nil {
			w.Header().Set(shouldRetryHeader, "false")
			writeJSON(w, firstErr.status, firstErr)
			return
		}
		var usage *chatUsage
		if totalTokens != nil {
			usage = writer.usage(run.Snapshot{Result: &agent.Result{Tokens: totalTokens}})
		}
		writeJSON(w, http.StatusOK, chatCompletion{
			ID: writer.id, Object: "chat.completion", Created: writer.created, Model: writer.model,
			Choices: choices, Usage: usage,
		})
	}}, nil
}

func (s *Server) createResponse(ctx context.Context, target OpenAIWorkspacePath, in OpenAIBody) (*huma.StreamResponse, error) {
	return s.submitResponse(ctx, target, in, nil)
}

func (s *Server) submitResponse(ctx context.Context, target OpenAIWorkspacePath, in OpenAIBody, socket *responseSocket) (*huma.StreamResponse, error) {
	body, ignored, err := decodeOpenAI[responseRequest](in.ContentType, in.RawBody)
	if err == nil {
		err = body.validate()
	}
	if err != nil {
		return nil, err
	}
	if socket != nil {
		if body.Background {
			return nil, openAIUnsupported("background", "WebSocket responses run in the foreground")
		}
		body.Stream = true
	}
	var emulated []string
	if present(body.Prompt) {
		rendered, promptErr := s.resolvePromptTemplate(body.Prompt)
		if promptErr != nil {
			return nil, promptErr
		}
		emulated = append(emulated, "prompt")
		if body.Instructions != "" {
			body.Instructions = rendered + "\n\n" + body.Instructions
		} else {
			body.Instructions = rendered
		}
	}
	format := openAIFormat{Type: "text"}
	if body.Text != nil && body.Text.Format != nil {
		format = *body.Text.Format
	}
	schema, jsonObj, err := format.outputSchema("text.format", s.cfg.OpenAICompat)
	if err != nil {
		return nil, err
	}
	effort := ""
	if body.Reasoning != nil {
		effort = body.Reasoning.Effort
	}
	request := target.request(body.Model, effort, body.Instructions, "", schema)
	if err := s.applySampling(&request, body.Temperature, body.TopP, body.Stop, &ignored); err != nil {
		return nil, err
	}
	if !request.Stateless() && body.Store != nil && !*body.Store {
		request.Ephemeral = true
		request.SessionID, request.SessionMode = "", agent.SessionNew
	}
	convID, err := parseConversationID(body.Conversation)
	if err != nil {
		return nil, err
	}
	if convID != "" {
		rec, ok := s.conversations.get(convID)
		if !ok {
			return nil, newOpenAIError(http.StatusNotFound, "conversation_not_found", "conversation not found", "conversation")
		}
		if request.Stateless() {
			request.Input = append(request.Input, rec.items...)
		} else if rec.sessionID != "" {
			if rec.workspaceID != request.WorkspaceID {
				return nil, openAIInvalid("conversation", "conversation belongs to another workspace")
			}
			info, getErr := s.sessions.Get(rec.sessionID)
			if getErr != nil {
				return nil, openAIProblem(s.sessionError(ctx, getErr))
			}
			request.SessionID = info.SessionID
			openSession(&request, info)
		}
	}
	if body.PreviousResponseID != "" {
		if err := s.continueResponse(&request, body.PreviousResponseID, socket); err != nil {
			return nil, err
		}
	}
	if err := s.resolveRemoteMedia(ctx, body.Input); err != nil {
		return nil, err
	}
	if err := s.resolveItems(&request, body.Input); err != nil {
		return nil, err
	}
	priorLen := len(request.Input)
	var unseal func(string) (string, bool)
	if s.cfg.OpenAICompat {
		unseal = s.unsealCompaction
	}
	if err := translateMessages(&request, "input", body.Input, unseal); err != nil {
		return nil, err
	}
	var newInput []agent.Item
	if request.Stateless() && len(request.Input) > priorLen {
		newInput = append([]agent.Item{}, request.Input[priorLen:]...)
	}
	if err := s.boundHistory(request.Input); err != nil {
		return nil, err
	}
	policy, err := body.configure(&request, false)
	if err != nil {
		return nil, err
	}
	if jsonObj {
		if !hasJSONKeyword(&request) {
			return nil, openAIInvalid("text.format", "input or instructions must contain the word 'json' when using json_object")
		}
		policy.jsonObject = true
		emulated = append(emulated, "text.format.json_object")
		if request.Stateless() {
			request.SystemPrompt = strings.TrimSpace(request.SystemPrompt + "\n\n" + jsonObjectDirective)
		} else {
			request.AppendSystemPrompt = strings.TrimSpace(request.AppendSystemPrompt + "\n\n" + jsonObjectDirective)
		}
	}
	if s.cfg.OpenAICompat && len(request.ClientTools) > 0 && (policy.required || !policy.parallel) && !hasCapability(s.agent.Info(), agent.CapabilityNativeToolChoice) {
		request.CompatToolDirective = true
		policy.retryToolChoice = true
		emulated = append(emulated, "tool_choice")
	}
	if body.Reasoning != nil {
		request.ReasoningSummary = body.Reasoning.Summary
	}
	request.Truncate = body.Truncation == "auto"
	if body.Truncation == "" {
		body.Truncation = "disabled"
	}
	encrypted := false
	for _, field := range body.Include {
		if field == "reasoning.encrypted_content" {
			encrypted = true
		} else {
			ignored = append(ignored, "include."+field)
		}
	}
	optional := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	writer := &responseWriter{response: responseObject{
		Temperature: 1, TopP: 1, ServiceTier: "default",
		Object: "response", CreatedAt: time.Now().Unix(), Status: "in_progress", Model: body.Model,
		Instructions: optional(body.Instructions), Metadata: body.Metadata, Output: []responseMessage{},
		PreviousResponseID: optional(body.PreviousResponseID), Reasoning: responseReasoning{Effort: optional(effort), Summary: optional(request.ReasoningSummary)},
		Store: body.Store == nil || *body.Store, Background: body.Background, Text: responseTextEcho{Format: format},
		ToolChoice: policy.choice, ParallelToolCalls: policy.parallel, Tools: append([]functionTool{}, body.Tools...), Truncation: body.Truncation,
	}}
	if writer.response.Metadata == nil {
		writer.response.Metadata = map[string]string{}
	}
	request.EncryptedReasoning = encrypted
	writer.encrypted = encrypted
	return s.serveResponse(ctx, target, request, body, writer, policy, ignored, emulated, convID, newInput, socket)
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
func (s *Server) continueResponse(request *agent.Request, previous string, socket *responseSocket) error {
	const param = "previous_response_id"
	if request.Stateless() {
		record := s.lookupResponse(previous, OpenAIWorkspacePath{})
		if socket != nil && socket.previous != nil && socket.previous.snapshot().ID == previous {
			record = socket.previous
		}
		if record == nil {
			return newOpenAIError(400, openAICodePreviousNotFound, "previous response not found", param)
		}
		previousResponse := record.snapshot()
		if previousResponse.Status != "completed" {
			return openAIInvalid(param, "previous response is not complete")
		}
		request.Input = append(request.Input, record.input...)
		for i := range previousResponse.Output {
			if item := previousResponse.Output[i].native; item != nil {
				request.Input = append(request.Input, *item)
			}
		}
		return nil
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
	if request.Ephemeral {
		request.SessionMode, request.ForkFrom = agent.SessionFork, info.SessionID
		return nil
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
		if emulated := ignoredHeader(in.emulated); emulated != "" {
			w.Header().Set(emulatedParametersHeader, emulated)
		}
		buffered := in.policy.required || in.policy.jsonObject
		reader := &answerReader{sink: in.writer, structured: in.request.OutputSchema != nil}
		// A run that failed to start is an HTTP error, also for a stream.
		if in.stream && started.Snapshot().Error == nil && !buffered {
			streamOpenAI(newSSE(w, r, started), started, in.writer, reader, in.policy)
			return
		}
		select {
		case <-started.Done():
		case <-r.Context().Done():
			return
		}
		activeRun := started
		snapshot := started.Snapshot()
		failure := openAIFailureFor(snapshot, in.policy)
		collectMsgs := func(item *run.Run, snap run.Snapshot) answerList {
			var list answerList
			c := answerReader{sink: &list, structured: in.request.OutputSchema != nil}
			cursor := run.CursorAfter(0)
			events, _, _ := item.Read(&cursor)
			for _, event := range events {
				_ = c.event(event)
			}
			_ = c.finish(resultText(snap))
			return list
		}
		var cleanedJSON string
		if failure == nil && in.policy.jsonObject {
			if cleaned, ok := extractJSONObject(strings.Join(collectMsgs(activeRun, snapshot), "\n\n")); ok {
				cleanedJSON = cleaned
			} else {
				failure = newOpenAIError(http.StatusBadGateway, "invalid_json_output", "the model did not return a valid JSON object", "")
			}
		}
		if snapshot.Error == nil && failure != nil && (in.policy.jsonObject || in.policy.retryToolChoice && in.policy.required) {
			retryReq := in.request
			note := "Your previous reply did not satisfy the required format. "
			if in.policy.jsonObject {
				note += jsonObjectDirective
			} else {
				note += "You MUST invoke the required function tool now instead of replying with text."
			}
			if retryReq.Stateless() {
				retryReq.SystemPrompt = strings.TrimSpace(retryReq.SystemPrompt + "\n\n" + note)
			} else {
				retryReq.AppendSystemPrompt = strings.TrimSpace(retryReq.AppendSystemPrompt + "\n\n" + note)
			}
			if retryRun, retryErr := s.startRun(r.Context(), retryReq, runUnattended); retryErr == nil {
				select {
				case <-retryRun.Done():
				case <-r.Context().Done():
					retryRun.Cancel(errClientGone)
					return
				}
				retrySnap := retryRun.Snapshot()
				if snapshot.Result != nil && retrySnap.Result != nil {
					retrySnap.Result.Tokens = addTokens(snapshot.Result.Tokens, retrySnap.Result.Tokens)
				}
				retryFail := openAIFailureFor(retrySnap, in.policy)
				if retryFail == nil && in.policy.jsonObject {
					if cleaned, ok := extractJSONObject(strings.Join(collectMsgs(retryRun, retrySnap), "\n\n")); ok {
						cleanedJSON = cleaned
					} else {
						retryFail = newOpenAIError(http.StatusBadGateway, "invalid_json_output", "the model did not return a valid JSON object", "")
					}
				}
				activeRun, snapshot, failure = retryRun, retrySnap, retryFail
			}
		}
		if failure != nil {
			w.Header().Set(shouldRetryHeader, "false")
			writeJSON(w, failure.status, failure)
			return
		}
		if in.stream {
			if in.policy.jsonObject {
				stream := newSSE(w, r, activeRun)
				if in.writer.start(stream) == nil && reader.finish(cleanedJSON) == nil && in.writer.complete(snapshot) == nil {
					_ = stream.controller.Flush()
				}
				return
			}
			streamOpenAI(newSSE(w, r, activeRun), activeRun, in.writer, reader, in.policy)
			return
		}
		if in.policy.jsonObject {
			writeJSON(w, http.StatusOK, in.writer.whole(snapshot, []string{cleanedJSON}))
			return
		}
		messages := collectMsgs(activeRun, snapshot)
		writeJSON(w, http.StatusOK, in.writer.whole(snapshot, messages))
	}}, nil
}

func streamOpenAI(stream *sseStream, started *run.Run, writer openAIWriter, reader *answerReader, policy callPolicy) {
	if writer.start(stream) != nil || !stream.follow(started, 0, reader.event) {
		return
	}
	stream.extend()
	snapshot := started.Snapshot()
	var err error
	if failure := openAIFailureFor(snapshot, policy); failure != nil {
		err = writer.fail(failure)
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
		plainNote     = "The client runs function tools. Responses use the run retention limit. " + sending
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
	s.registerResponseRoutes(api, plain, workspace)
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
