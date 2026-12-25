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

func (r *chatCompletionRequest) validate(compat bool) error {
	switch {
	case len(r.Functions) > 0 && len(r.Tools) > 0:
		return openAIInvalid("functions", "do not combine functions with tools")
	case r.N != nil && (*r.N < 1 || (!compat && *r.N != 1) || (compat && *r.N > maxChatChoices)):
		if !compat {
			return openAIUnsupported("n", "n must be 1 (or 1..4 with NATIVE_AGENT_OPENAI_COMPAT=emulate)")
		}
		return openAIInvalid("n", fmt.Sprintf("n must be between 1 and %d", maxChatChoices))
	case r.Logprobs:
		return openAIUnsupported("logprobs", "logprobs are not supported")
	case present(r.Audio):
		return openAIUnsupported("audio", "audio output is not supported")
	}

	return nil
}

func (r *responseRequest) validate() error {
	switch {
	case r.Truncation != "" && r.Truncation != "auto" && r.Truncation != "disabled":
		return openAIInvalid("truncation", "expected auto or disabled")
	case r.PreviousResponseID != "" && present(r.Conversation):
		return openAIInvalid("conversation", "do not combine conversation with previous_response_id")
	}

	return nil
}

func present(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// outputSchema returns the JSON Schema the answer must follow, or jsonObject=true when the client
// requested json_object and compatibility emulation is enabled.
func (f *openAIFormat) outputSchema(param string, compat bool) (schema map[string]any, jsonObject bool, err error) {
	if f == nil || f.Type == "text" {
		return nil, false, nil
	}
	if f.Type == "json_object" {
		if !compat {
			return nil, false, openAIUnsupported(param, "format \"json_object\" requires NATIVE_AGENT_OPENAI_COMPAT=emulate or use json_schema")
		}
		return nil, true, nil
	}
	if f.Type != "json_schema" {
		return nil, false, openAIUnsupported(param, fmt.Sprintf("format %q is not supported; use json_schema with a schema", f.Type))
	}
	schema = f.Schema
	if f.JSONSchema != nil {
		schema = f.JSONSchema.Schema
	}
	if schema == nil {
		return nil, false, openAIInvalid(param, "json_schema needs a schema")
	}

	return schema, false, nil
}
