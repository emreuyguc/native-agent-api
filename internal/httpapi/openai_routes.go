package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/emreuyguc/native-agent-api/internal/agent"
)

type ResponsePath struct {
	ID string `path:"response_id"`
}
type responseQuery struct {
	ResponsePath
	Stream bool   `query:"stream"`
	After  string `query:"starting_after"`
}
type responseDeletion struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}
type inputQuery struct {
	ResponsePath
	Order  string `query:"order" enum:"asc,desc"`
	Limit  int    `query:"limit" minimum:"1" maximum:"100"`
	After  string `query:"after"`
	Before string `query:"before"`
}
type inputList struct {
	Object string           `json:"object"`
	Data   []map[string]any `json:"data"`
	First  *string          `json:"first_id"`
	Last   *string          `json:"last_id"`
	More   bool             `json:"has_more"`
}

func missingResponse() error {
	return newOpenAIError(404, "response_not_found", "response not found", "response_id")
}

func (s *Server) retrieveResponse(_ context.Context, in *responseQuery) (*huma.StreamResponse, error) {
	record := s.lookupResponse(in.ID, OpenAIWorkspacePath{})
	if record == nil {
		return nil, missingResponse()
	}
	if in.Stream && !record.streamed {
		return nil, openAIInvalid("stream", "the original response did not stream")
	}
	after := -1
	if in.After != "" {
		value, err := strconv.ParseInt(in.After, 10, 32)
		if !in.Stream || err != nil || value < 0 {
			return nil, openAIInvalid("starting_after", "expected a stream cursor")
		}
		after = int(value)
	}
	return &huma.StreamResponse{Body: func(hc huma.Context) {
		r, w := humago.Unwrap(hc)
		if in.Stream {
			record.follow(newSSE(w, r, record.run), after)
			return
		}
		writeJSON(w, 200, record.snapshot())
	}}, nil
}

func (s *Server) deleteResponse(_ context.Context, in *ResponsePath) (*body[responseDeletion], error) {
	record := s.lookupResponse(in.ID, OpenAIWorkspacePath{})
	if record == nil {
		return nil, missingResponse()
	}
	select {
	case <-record.done:
		s.runs.Forget(record.run)
	default:
		return nil, openAIInvalid("response_id", "cancel the active response first")
	}
	return reply(responseDeletion{ID: in.ID, Object: "response.deleted", Deleted: true}), nil
}

func (s *Server) cancelResponse(ctx context.Context, in *ResponsePath) (*body[responseObject], error) {
	record := s.lookupResponse(in.ID, OpenAIWorkspacePath{})
	if record == nil {
		return nil, missingResponse()
	}
	if !record.snapshot().Background {
		return nil, openAIInvalid("response_id", "only background responses can be cancelled")
	}
	record.run.Cancel(errResponseCancelled)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-record.done:
		return reply(record.snapshot()), nil
	}
}

func (s *Server) listInput(_ context.Context, in *inputQuery) (*body[inputList], error) {
	record := s.lookupResponse(in.ID, OpenAIWorkspacePath{})
	if record == nil {
		return nil, missingResponse()
	}
	if in.Before != "" && in.After != "" {
		return nil, openAIInvalid("after", "choose one cursor")
	}
	data := make([]map[string]any, 0, len(record.input))
	for i := range record.input {
		data = append(data, inputObject(&record.input[i], record.run.ID(), i))
	}
	if in.Order != "asc" {
		slices.Reverse(data)
	}
	if in.After != "" || in.Before != "" {
		index := slices.IndexFunc(data, func(item map[string]any) bool { return item["id"] == in.After || item["id"] == in.Before })
		if index < 0 {
			return nil, openAIInvalid("input", "unknown cursor")
		}
		if in.After != "" {
			data = data[index+1:]
		} else {
			data = data[:index]
		}
	}
	limit := in.Limit
	if limit == 0 {
		limit = 20
	}
	list := inputList{Object: "list", Data: data, More: len(data) > limit}
	if list.More {
		if in.Before != "" {
			list.Data = data[len(data)-limit:]
		} else {
			list.Data = data[:limit]
		}
	}
	if len(list.Data) > 0 {
		first, _ := list.Data[0]["id"].(string)
		last, _ := list.Data[len(list.Data)-1]["id"].(string)
		list.First, list.Last = &first, &last
	}
	return reply(list), nil
}

func inputObject(item *agent.Item, key string, index int) map[string]any {
	obj := map[string]any{"id": fmt.Sprintf("in_%s_%d", key, index)}
	parts := []map[string]string{}
	for _, part := range item.Parts {
		switch {
		case part.Image != nil:
			parts = append(parts, map[string]string{"type": "input_image", "image_url": part.Image.URL()})
		case part.Audio != nil:
			parts = append(parts, map[string]string{"type": "input_audio", "audio_url": part.Audio.URL()})
		case part.File != nil:
			parts = append(parts, map[string]string{"type": "input_file", "filename": part.File.Name, "file_data": "data:" + part.File.MediaType + ";base64," + part.File.Data})
		default:
			kind := "input_text"
			if item.Role == agent.RoleAssistant {
				kind = "output_text"
			}
			parts = append(parts, map[string]string{"type": kind, "text": part.Text})
		}
	}
	switch item.Kind {
	case agent.ItemMessage:
		obj["type"], obj["role"], obj["content"] = "message", item.Role, parts
		if item.Phase != "" {
			obj["phase"] = item.Phase
		}
	case agent.ItemToolCall:
		obj["type"], obj["name"], obj["call_id"], obj["arguments"] = "function_call", item.Call.Name, item.Call.ID, item.Call.Arguments
	case agent.ItemToolResult:
		obj["type"], obj["call_id"], obj["output"] = "function_call_output", item.Call.ID, parts
	case agent.ItemReasoning:
		obj["type"], obj["summary"] = "reasoning", []summaryPart{}
	}
	return obj
}

type ModelPath struct {
	Model string `path:"model"`
}

func (s *Server) modelByID(ctx context.Context, in *ModelPath) (*body[openAIModel], error) {
	models, err := s.openAIModelList(ctx)
	if err != nil {
		return nil, err
	}
	for _, model := range models.Body.Data {
		if model.ID == in.Model {
			return reply(model), nil
		}
	}
	return nil, newOpenAIError(404, "model_not_found", "unknown model", "model")
}

func (s *Server) registerResponseRoutes(api huma.API, plain, workspace string) {
	path := plain + "/responses/{response_id}"
	response := reflect.TypeFor[responseObject]()
	huma.Register(api, s.openAIOperation(api, "compactResponse", http.MethodPost, plain+"/responses/compact", "Compact a conversation into a summary item", "Requires NATIVE_AGENT_OPENAI_COMPAT=emulate.", reflect.TypeFor[compactResource]()), s.compactResponse)
	api.OpenAPI().Paths[plain+"/responses/compact"].Post.RequestBody.Content["application/json"].Schema = api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[compactRequest](), true, "")
	huma.Register(api, s.openAIOperation(api, "getResponse", http.MethodGet, path, "Retrieve a stored response", "", response), s.retrieveResponse)
	huma.Register(api, s.openAIOperation(api, "deleteResponse", http.MethodDelete, path, "Delete a stored response", "", reflect.TypeFor[responseDeletion]()), s.deleteResponse)
	huma.Register(api, s.openAIOperation(api, "cancelResponse", http.MethodPost, path+"/cancel", "Cancel a background response", "", response), s.cancelResponse)
	huma.Register(api, s.openAIOperation(api, "listInputItems", http.MethodGet, path+"/input_items", "List response inputs", "", reflect.TypeFor[inputList]()), s.listInput)
	s.registerConversationRoutes(api, plain)
	model := reflect.TypeFor[openAIModel]()
	huma.Register(api, s.openAIOperation(api, "getOpenAIModel", http.MethodGet, plain+"/models/{model}", "Retrieve a model", "", model), s.modelByID)
	huma.Register(api, s.openAIOperation(api, "getWorkspaceOpenAIModel", http.MethodGet, workspace+"/models/{model}", "Retrieve a model in a workspace", "", model), func(ctx context.Context, in *struct {
		OpenAIWorkspacePath
		ModelPath
	},
	) (*body[openAIModel], error) {
		return s.modelByID(ctx, &in.ModelPath)
	})
}
