package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/run"
)

// responseRecord has one writer. Readers share the exact bytes of each streaming event.
type responseRecord struct {
	target         OpenAIWorkspacePath
	run            *run.Run
	input          []agent.Item
	newInput       []agent.Item
	conversationID string
	streamed       bool
	done           chan struct{}
	mu             sync.Mutex
	response       responseObject
	failure        *openAIError
	events         [][]byte
	changed        chan struct{}
}

func (r *responseRecord) snapshot() responseObject {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.response
}

func (r *responseRecord) publish(kind string, data []byte) {
	if !r.streamed {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, fmt.Appendf(nil, "event: %s\ndata: %s\n\n", kind, data))
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *responseRecord) follow(stream *sseStream, after int) {
	next := after + 1
	for {
		r.mu.Lock()
		events, changed := r.events, r.changed
		finished := r.response.Status != "in_progress"
		r.mu.Unlock()
		stream.extend()
		for next < len(events) {
			if _, err := stream.w.Write(events[next]); err != nil {
				return
			}
			next++
		}
		if stream.controller.Flush() != nil || finished {
			return
		}
		select {
		case <-changed:
		case <-r.done:
		case <-stream.r.Context().Done():
			return
		}
	}
}

func (s *Server) lookupResponse(id string, target OpenAIWorkspacePath) *responseRecord {
	key, ok := strings.CutPrefix(id, openAIResponsePrefix)
	if !ok {
		return nil
	}
	started, err := s.runs.Get(key)
	if err != nil {
		return nil
	}
	record, _ := started.Response().(*responseRecord)
	if record == nil || record.target != target {
		return nil
	}
	return record
}

func (s *Server) resolveItems(req *agent.Request, items openAIInput) error {
	var size int64
	for i := range items {
		m := &items[i]
		if m.Type != "item_reference" && (m.Type != "reasoning" || m.Encrypted != "" || m.ID == "") {
			continue
		}
		_, rest, _ := strings.Cut(m.ID, "_")
		key, _, ok := strings.Cut(rest, "_")
		if !ok || !req.Stateless() {
			return openAIUnsupported("input", "expected a stored output item ID without a workspace")
		}
		record := s.lookupResponse(openAIResponsePrefix+key, OpenAIWorkspacePath{})
		if record != nil {
			output := record.snapshot().Output
			for j := range output {
				if output[j].ID == m.ID {
					m.resolved = output[j].native
					break
				}
			}
		}
		if m.resolved == nil {
			return openAIInvalid("input", "stored item not found")
		}
		data, _ := json.Marshal(m.resolved)
		size += int64(len(data))
		if size > s.cfg.Limits.MaxBodyBytes {
			return openAIInvalid("input", "referenced items exceed the body limit")
		}
	}
	return nil
}

func (s *Server) boundHistory(items []agent.Item) error {
	var size int64
	for i := range items {
		data, _ := json.Marshal(&items[i])
		size += int64(len(data))
		if size > s.cfg.Limits.MaxBodyBytes {
			return openAIInvalid("input", "expanded conversation exceeds the body limit")
		}
	}
	return nil
}

func openAIFailureFor(snapshot run.Snapshot, policy callPolicy) *openAIError {
	if snapshot.Error == nil {
		return policy.check(snapshot.Result)
	}
	if snapshot.Result != nil {
		var status int
		var code string
		switch snapshot.Result.Cause {
		case agent.CauseContext:
			status, code = 400, "context_length_exceeded"
		case agent.CauseModel:
			status, code = 404, "model_not_found"
		case agent.CauseRequest:
			status, code = 400, "invalid_request_error"
		case agent.CauseLogin:
			status, code = 502, "provider_authentication_failed"
		case agent.CauseUsageLimit:
			status, code = 429, "insufficient_quota"
		case agent.CauseRateLimit:
			status, code = 429, "rate_limit_exceeded"
		case agent.CauseOverloaded:
			status, code = 503, "server_error"
		case "":
		}
		if status != 0 {
			return newOpenAIError(status, code, snapshot.Error.Message, "")
		}
	}
	return openAIRunError(snapshot.Error)
}

func (s *Server) produceResponse(ctx context.Context, w *responseWriter, req agent.Request, policy callPolicy) {
	record := w.record
	buffered := policy.required || policy.jsonObject
	reader := answerReader{sink: w, structured: req.OutputSchema != nil}
	_ = w.start()
	if !buffered {
		_ = record.run.Stream(ctx, run.CursorAfter(0), reader.event)
	}
	<-record.run.Done()
	snapshot := record.run.Snapshot()
	failure := openAIFailureFor(snapshot, policy)
	finalText := ""
	collectText := func(r *run.Run, snap run.Snapshot) string {
		var msgs answerList
		collector := answerReader{sink: &msgs, structured: req.OutputSchema != nil}
		cursor := run.CursorAfter(0)
		events, _, _ := r.Read(&cursor)
		for _, ev := range events {
			_ = collector.event(ev)
		}
		_ = collector.finish(resultText(snap))
		return strings.Join(msgs, "\n\n")
	}
	activeRun := record.run
	if failure == nil && policy.jsonObject {
		cleaned, ok := extractJSONObject(collectText(activeRun, snapshot))
		if ok {
			finalText = cleaned
		} else {
			failure = newOpenAIError(http.StatusBadGateway, "invalid_json_output", "the model did not return a valid JSON object", "")
		}
	}
	// Single corrective retry for opt-in emulated json_object or Codex tool_choice.
	canRetry := snapshot.Error == nil && failure != nil && (policy.jsonObject || policy.retryToolChoice && policy.required)
	if canRetry {
		retryReq := req
		note := "Your previous reply did not satisfy the required format. "
		if policy.jsonObject {
			note += jsonObjectDirective
		} else {
			note += "You MUST invoke the required function tool now instead of replying with text."
		}
		if retryReq.Stateless() {
			if retryReq.SystemPrompt != "" {
				retryReq.SystemPrompt += "\n\n" + note
			} else {
				retryReq.SystemPrompt = note
			}
		} else {
			if retryReq.AppendSystemPrompt != "" {
				retryReq.AppendSystemPrompt += "\n\n" + note
			} else {
				retryReq.AppendSystemPrompt = note
			}
		}
		if retryRun, err := s.startRun(ctx, retryReq, runUnattended); err == nil {
			<-retryRun.Done()
			retrySnap := retryRun.Snapshot()
			if snapshot.Result != nil && retrySnap.Result != nil {
				retrySnap.Result.Tokens = addTokens(snapshot.Result.Tokens, retrySnap.Result.Tokens)
			}
			retryFailure := openAIFailureFor(retrySnap, policy)
			if retryFailure == nil && policy.jsonObject {
				if cleaned, ok := extractJSONObject(collectText(retryRun, retrySnap)); ok {
					finalText = cleaned
				} else {
					retryFailure = newOpenAIError(http.StatusBadGateway, "invalid_json_output", "the model did not return a valid JSON object", "")
				}
			}
			snapshot, failure, activeRun = retrySnap, retryFailure, retryRun
		}
	}
	status := "completed"
	switch {
	case snapshot.Status == run.StatusCancelled && record.response.Background:
		status = "cancelled"
	case failure != nil:
		status = "failed"
		w.response.Error = &responseError{Code: failure.Body.Code, Message: failure.Body.Message}
	default:
		if policy.jsonObject {
			_ = reader.finish(finalText)
		} else {
			if buffered {
				_ = activeRun.Stream(ctx, run.CursorAfter(0), reader.event)
			}
			_ = reader.finish(resultText(snapshot))
		}
		if snapshot.Result != nil {
			for _, call := range snapshot.Result.ToolCalls {
				w.function(call)
			}
		}
	}
	final := w.finished(snapshot, status)
	_ = w.send("response."+status, map[string]any{"response": final})
	if status == "completed" && record.conversationID != "" && req.Stateless() {
		added := append([]agent.Item{}, record.newInput...)
		for i := range final.Output {
			if item := final.Output[i].native; item != nil {
				added = append(added, *item)
			}
		}
		s.conversations.appendStateless(record.conversationID, added)
	}
	record.mu.Lock()
	record.response, record.failure = final, failure
	close(record.done)
	record.mu.Unlock()
}

func (s *Server) serveResponse(ctx context.Context, target OpenAIWorkspacePath, req agent.Request, body responseRequest, writer *responseWriter, policy callPolicy, ignored, emulated []string, convID string, newInput []agent.Item, socket *responseSocket) (*huma.StreamResponse, error) {
	started, err := s.startRun(ctx, req, runUnattended)
	if err != nil {
		return nil, openAIFailure(err)
	}
	writer.response.ID = openAIResponsePrefix + started.ID()
	record := &responseRecord{
		run: started, input: req.Input, newInput: newInput, conversationID: convID,
		target: target, response: writer.response, streamed: body.Stream,
		done: make(chan struct{}), changed: make(chan struct{}),
	}
	writer.record = record
	if writer.response.Store || body.Background {
		started.SetResponse(record)
	}
	if convID != "" && !req.Stateless() && !req.Ephemeral {
		s.conversations.bindWorkspaceSession(convID, req.WorkspaceID, req.SessionID)
	}
	initial := writer.response
	go func() {
		s.produceResponse(s.base, writer, req, policy)
		if initial.Background && s.cfg.WebhookURL != "" {
			s.deliverWebhook(s.base, record)
		}
	}()
	if socket != nil {
		socket.active = record
		return &huma.StreamResponse{}, nil
	}
	return &huma.StreamResponse{Body: func(hc huma.Context) {
		r, w := humago.Unwrap(hc)
		w.Header().Set("X-Run-ID", started.ID())
		if !req.Stateless() && !req.Ephemeral {
			w.Header().Set(sessionIDHeader, req.SessionID)
		}
		if names := ignoredHeader(ignored); names != "" {
			w.Header().Set(ignoredParametersHeader, names)
		}
		if names := ignoredHeader(emulated); names != "" {
			w.Header().Set(emulatedParametersHeader, names)
		}
		if !body.Background {
			defer func() {
				select {
				case <-record.done:
				default:
					started.Cancel(errClientGone)
				}
				if !initial.Store {
					<-record.done
					s.runs.Forget(started)
				}
			}()
		}
		if started.Snapshot().Error == nil || body.Background {
			if body.Stream {
				record.follow(newSSE(w, r, started), -1)
				return
			}
			if body.Background {
				writeJSON(w, http.StatusOK, initial)
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-record.done:
		}
		if record.failure != nil {
			w.Header().Set(shouldRetryHeader, "false")
			writeJSON(w, record.failure.status, record.failure)
			return
		}
		writeJSON(w, http.StatusOK, record.snapshot())
	}}, nil
}

var errResponseCancelled = errors.New("response cancelled by client")
