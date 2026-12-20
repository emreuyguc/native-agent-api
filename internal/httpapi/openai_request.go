package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// openAIPrefix is the base of every OpenAI-compatible route. The gateway's own routes never use
// it, so the two error formats and the two meanings of "models" cannot mix.
const openAIPrefix = "/openai/"

func isOpenAIPath(path string) bool { return strings.HasPrefix(path, openAIPrefix) }

// Codes that only the OpenAI-compatible routes use; docs/openai.md lists them.
const (
	openAICodeUnsupported      = "unsupported_parameter"
	openAICodePreviousNotFound = "previous_response_not_found"
)

// openAIError is the error format of the OpenAI API.
type openAIError struct {
	status int

	Body openAIErrorBody `json:"error"`
}

type openAIErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type" doc:"invalid_request_error, rate_limit_error or server_error."`
	Param   *string `json:"param" doc:"The request field, when one is to blame."`
	Code    string  `json:"code" doc:"Stable gateway error code."`
}

func (e *openAIError) Error() string  { return e.Body.Message }
func (e *openAIError) GetStatus() int { return e.status }

func newOpenAIError(status int, code, message, param string) *openAIError {
	kind := "invalid_request_error"
	switch {
	case status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case status >= http.StatusInternalServerError:
		kind = "server_error"
	}
	converted := &openAIError{status: status, Body: openAIErrorBody{Message: message, Type: kind, Code: code}}
	if param != "" {
		converted.Body.Param = &param
	}

	return converted
}

func openAIInvalid(param, message string) error {
	return newOpenAIError(http.StatusBadRequest, codeInvalidRequest.name, message, param)
}

func openAIUnsupported(param, message string) error {
	return newOpenAIError(http.StatusBadRequest, openAICodeUnsupported, message, param)
}

// openAIProblem converts an error of the gateway API. OpenAI answers an invalid request with 400,
// the gateway API with 422.
func openAIProblem(err error) huma.StatusError {
	if converted, ok := errors.AsType[*openAIError](err); ok {
		return converted
	}
	var problem *apiError
	if !errors.As(err, &problem) {
		return newOpenAIError(http.StatusInternalServerError, codeInternalError.name, "Internal server error.", "")
	}
	messages := []string{problem.Detail}
	for _, field := range problem.Errors {
		messages = append(messages, strings.TrimPrefix(field.Location+": ", ": ")+field.Message)
	}
	status := problem.Status
	if status == http.StatusUnprocessableEntity {
		status = http.StatusBadRequest
	}

	return newOpenAIError(status, problem.Code, strings.Join(messages, "; "), "")
}

// openAIFailure is openAIProblem for a handler's return value: it keeps response headers.
func openAIFailure(err error) error {
	converted := openAIProblem(err)
	if headers, ok := errors.AsType[huma.HeadersError](err); ok {
		return huma.ErrorWithHeaders(converted, headers.GetHeaders())
	}

	return converted
}

// decodeOpenAI reads a request body leniently: clients of the OpenAI API send many fields, and
// the names of those the gateway does not use are returned instead of being rejected.
func decodeOpenAI[T any](contentType string, raw []byte) (request T, ignored []string, err error) {
	if media, _, parseErr := mime.ParseMediaType(contentType); parseErr != nil || media != "application/json" {
		return request, nil, newOpenAIError(http.StatusUnsupportedMediaType, codeUnsupportedMediaType.name, "Content-Type must be application/json.", "")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return request, nil, openAIInvalid("", "The body must be a JSON object.")
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		var (
			converted *openAIError
			mismatch  *json.UnmarshalTypeError
		)
		switch {
		case errors.As(err, &converted):
			return request, nil, converted
		case errors.As(err, &mismatch):
			return request, nil, openAIInvalid(mismatch.Field, fmt.Sprintf("%s has the wrong type: %s", mismatch.Field, mismatch.Value))
		default:
			return request, nil, openAIInvalid("", "The body is not valid.")
		}
	}
	known := jsonFields(reflect.TypeFor[T]())
	for name, value := range fields {
		if !slices.Contains(known, name) && string(value) != "null" {
			ignored = append(ignored, name)
		}
	}

	return request, ignored, nil
}

// jsonFields returns the JSON names of the fields of a struct type, embedded structs included.
func jsonFields(t reflect.Type) []string {
	var names []string
	for _, field := range reflect.VisibleFields(t) {
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "" && name != "-" {
			names = append(names, name)
		}
	}

	return names
}

// ignoredNamePattern limits what a client-chosen name can put into a response header.
var ignoredNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.]{1,64}$`)

// maxIgnoredNames bounds the X-Ignored-Parameters header.
const maxIgnoredNames = 32

// ignoredHeader is the value of X-Ignored-Parameters.
func ignoredHeader(names []string) string {
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !ignoredNamePattern.MatchString(name) })
	slices.Sort(names)

	return strings.Join(names[:min(len(names), maxIgnoredNames)], ", ")
}

func (r *openAIRejected) validate() error {
	if len(r.Tools) > 0 {
		return openAIUnsupported("tools", "tools are not supported: the agent uses its own tools, in a workspace")
	}

	return nil
}

func (r *chatCompletionRequest) validate() error {
	if err := r.openAIRejected.validate(); err != nil {
		return err
	}
	switch {
	case len(r.Functions) > 0:
		return openAIUnsupported("functions", "functions are not supported: the agent uses its own tools, in a workspace")
	case r.N != nil && *r.N != 1:
		return openAIUnsupported("n", "n must be 1")
	case r.Logprobs:
		return openAIUnsupported("logprobs", "logprobs are not supported")
	case present(r.Audio):
		return openAIUnsupported("audio", "audio output is not supported")
	}

	return nil
}

func (r *responseRequest) validate() error {
	if err := r.openAIRejected.validate(); err != nil {
		return err
	}
	switch {
	case r.Background:
		return openAIUnsupported("background", "background responses are not supported; use POST /v1/runs/start")
	case present(r.Conversation):
		return openAIUnsupported("conversation", "conversation is not supported; use previous_response_id")
	case present(r.Prompt):
		return openAIUnsupported("prompt", "prompt templates are not supported; send input")
	}

	return nil
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// outputSchema returns the JSON Schema the answer must follow, or nil for text.
func (f *openAIFormat) outputSchema(param string) (map[string]any, error) {
	if f == nil || f.Type == "text" {
		return nil, nil //nolint:nilnil // No schema is a valid result.
	}
	if f.Type != "json_schema" {
		return nil, openAIUnsupported(param, fmt.Sprintf("format %q is not supported; use json_schema with a schema", f.Type))
	}
	schema := f.Schema
	if f.JSONSchema != nil {
		schema = f.JSONSchema.Schema
	}
	if schema == nil {
		return nil, openAIInvalid(param, "json_schema needs a schema")
	}

	return schema, nil
}

// openAIPrompt turns a conversation into the one prompt a native CLI takes. System messages are
// returned apart. Earlier messages go in front of the last one as JSON, so no message can imitate
// the turns of another.
func openAIPrompt(param string, messages []openAIMessage) (system, prompt string, err error) {
	var instructions []string
	turns := make([]map[string]string, 0, len(messages))
	for _, message := range messages {
		if len(message.ToolCalls) > 0 {
			return "", "", openAIUnsupported(param, "messages with tool_calls are not supported")
		}
		switch message.Role {
		case "system", "developer":
			instructions = append(instructions, string(message.Content))
		case "user", "assistant":
			turns = append(turns, map[string]string{"role": message.Role, "content": string(message.Content)})
		default:
			return "", "", openAIUnsupported(param, fmt.Sprintf("message role %q is not supported", message.Role))
		}
	}
	if len(turns) == 0 || turns[len(turns)-1]["role"] != "user" {
		return "", "", openAIInvalid(param, "the last message must have the role user")
	}
	system, prompt = strings.Join(instructions, "\n\n"), turns[len(turns)-1]["content"]
	if earlier := turns[:len(turns)-1]; len(earlier) > 0 {
		var history strings.Builder
		encoder := json.NewEncoder(&history)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(earlier); err != nil {
			return "", "", err
		}
		prompt = "Earlier messages of this conversation, as JSON:\n" + history.String() +
			"\nThe user's next message, which you answer now:\n" + prompt
	}

	return system, prompt, nil
}
