package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/run"
)

// emulatedParametersHeader names request parameters fulfilled through opt-in gateway emulation
// rather than native provider wire enforcement.
const emulatedParametersHeader = "X-Emulated-Parameters"

// maxChatChoices bounds stateless Chat Completions n>1 fan-out.
const maxChatChoices = 4

const jsonObjectDirective = "Respond with a single valid raw JSON object only, without markdown code fences or surrounding text."

const compactionSystemPrompt = "Compact the conversation into a concise, lossless state summary. Preserve every fact, decision, code word, identifier, constraint, file path, tool outcome and open task verbatim. Reply with the summary text only."

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	templateNamePat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	varPlaceholder  = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}`)
)

// CheckPublicAddr rejects any non-public IP address so remote media fetches cannot reach loopback,
// RFC1918 private networks, CGNAT, link-local / cloud metadata (169.254.169.254), ULA or multicast.
func CheckPublicAddr(addr netip.Addr) error {
	ip := addr.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsUnspecified() || cgnatPrefix.Contains(ip) {
		return errors.New("remote media address is not a public IP")
	}

	return nil
}

func safeMediaClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: min(timeout, 10*time.Second),
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			return CheckPublicAddr(ap.Addr())
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: min(timeout, 10*time.Second),
		DisableKeepAlives:     true,
	}

	return &http.Client{
		Timeout:   min(timeout, 15*time.Second),
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *Server) fetchRemoteBytes(ctx context.Context, rawURL string) (body []byte, contentType, filename string, err error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return nil, "", "", openAIInvalid("content", "remote media URL must be https without credentials or fragment")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, "", "", openAIInvalid("content", "invalid remote media URL")
	}
	resp, err := safeMediaClient(s.cfg.Limits.CommandTimeout).Do(req)
	if err != nil {
		return nil, "", "", openAIInvalid("content", "could not fetch remote media: "+err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", openAIInvalid("content", fmt.Sprintf("remote media returned HTTP %d", resp.StatusCode))
	}
	limit := s.cfg.Limits.MaxBodyBytes
	if limit <= 0 {
		limit = 2 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit || len(data) == 0 {
		return nil, "", "", openAIInvalid("content", "remote media is empty or exceeds the body limit")
	}

	return data, resp.Header.Get("Content-Type"), path.Base(parsed.Path), nil
}

func (s *Server) fetchRemoteImage(ctx context.Context, rawURL string) (*agent.Image, error) {
	if !s.cfg.OpenAIRemoteMedia {
		return nil, openAIUnsupported("content", "an image must be a data URL; set NATIVE_AGENT_OPENAI_REMOTE_MEDIA=public_https to fetch https URLs")
	}
	data, _, _, err := s.fetchRemoteBytes(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	detected := http.DetectContentType(data)
	encoded := base64.StdEncoding.EncodeToString(data)
	img, parseErr := agent.ParseImage("data:" + detected + ";base64," + encoded)
	if parseErr != nil {
		return nil, openAIUnsupported("content", "remote URL is not a supported image type")
	}

	return img, nil
}

func (s *Server) fetchRemoteFile(ctx context.Context, rawURL, name string) (*agent.File, error) {
	if !s.cfg.OpenAIRemoteMedia {
		return nil, openAIUnsupported("content", "file_url requires NATIVE_AGENT_OPENAI_REMOTE_MEDIA=public_https")
	}
	data, headerType, baseName, err := s.fetchRemoteBytes(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = baseName
	}
	mediaType := "text/plain"
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		mediaType = "application/pdf"
	case strings.HasPrefix(headerType, "application/json") || strings.HasSuffix(strings.ToLower(name), ".json"):
		mediaType = "application/json"
	default:
		if semi, _, _ := strings.Cut(headerType, ";"); strings.HasPrefix(semi, "text/") {
			mediaType = semi
		}
	}
	file, parseErr := agent.ParseFile(name, "data:"+mediaType+";base64,"+base64.StdEncoding.EncodeToString(data))
	if parseErr != nil {
		return nil, openAIUnsupported("content", parseErr.Error())
	}

	return file, nil
}

// resolveRemoteMedia replaces deferred remote image/file URLs in decoded messages with inline data.
func (s *Server) resolveRemoteMedia(ctx context.Context, messages []openAIMessage) error {
	for i := range messages {
		if err := s.resolveContentMedia(ctx, messages[i].Content); err != nil {
			return err
		}
		if err := s.resolveContentMedia(ctx, messages[i].Output); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) resolveContentMedia(ctx context.Context, content openAIContent) error {
	for i := range content {
		part := &content[i]
		switch {
		case part.Image != nil && part.Image.MediaType == remoteMediaSentinel:
			img, err := s.fetchRemoteImage(ctx, part.Image.Data)
			if err != nil {
				return err
			}
			part.Image = img
		case part.File != nil && part.File.MediaType == remoteMediaSentinel:
			file, err := s.fetchRemoteFile(ctx, part.File.Data, part.File.Name)
			if err != nil {
				return err
			}
			part.File = file
		}
	}

	return nil
}

const remoteMediaSentinel = "x-gateway-remote-url"

// resolvePromptTemplate loads a local template from NATIVE_AGENT_OPENAI_PROMPT_DIR and renders
// {{variable}} placeholders.
func (s *Server) resolvePromptTemplate(raw json.RawMessage) (string, error) {
	if s.cfg.OpenAIPromptDir == "" {
		return "", openAIUnsupported("prompt", "prompt templates require NATIVE_AGENT_OPENAI_PROMPT_DIR")
	}
	var spec struct {
		ID        string         `json:"id"`
		Variables map[string]any `json:"variables"`
	}
	if json.Unmarshal(raw, &spec) != nil || !templateNamePat.MatchString(spec.ID) {
		return "", openAIInvalid("prompt", "prompt requires a valid template id")
	}
	root, err := os.OpenRoot(s.cfg.OpenAIPromptDir)
	if err != nil {
		return "", openAIInvalid("prompt", "prompt template directory is unavailable")
	}
	defer func() { _ = root.Close() }()
	var content []byte
	for _, candidate := range []string{spec.ID + ".md", spec.ID + "/SKILL.md"} {
		file, openErr := root.Open(candidate)
		if openErr != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(file, agent.MaxSystemPromptBytes+1))
		_ = file.Close()
		if readErr == nil && len(data) <= agent.MaxSystemPromptBytes {
			content = data
			break
		}
	}
	if len(content) == 0 {
		return "", newOpenAIError(http.StatusNotFound, "prompt_not_found", "prompt template not found", "prompt")
	}
	rendered := varPlaceholder.ReplaceAllStringFunc(string(content), func(match string) string {
		sub := varPlaceholder.FindStringSubmatch(match)
		val, ok := spec.Variables[sub[1]]
		if !ok {
			return match
		}
		if text, isStr := val.(string); isStr {
			return text
		}
		encoded, _ := json.Marshal(val)
		return string(encoded)
	})

	return rendered, nil
}

// sealCompaction authenticates a gateway-produced compaction summary so only tokens minted by this
// process are accepted back on future requests.
func (s *Server) sealCompaction(summary string) string {
	payload, _ := json.Marshal(struct {
		S string `json:"s"`
	}{S: summary})
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.compactKey)
	mac.Write([]byte("cmp1."))
	mac.Write([]byte(encoded))

	return "cmp1." + encoded + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) unsealCompaction(token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, "cmp1.")
	if !ok {
		return "", false
	}
	encoded, sig, ok := strings.Cut(rest, ".")
	if !ok || encoded == "" || sig == "" {
		return "", false
	}
	mac := hmac.New(sha256.New, s.compactKey)
	mac.Write([]byte("cmp1."))
	mac.Write([]byte(encoded))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	var decoded struct {
		S string `json:"s"`
	}
	if json.Unmarshal(raw, &decoded) != nil {
		return "", false
	}

	return decoded.S, true
}

func hasJSONKeyword(req *agent.Request) bool {
	contains := func(text string) bool { return strings.Contains(strings.ToLower(text), "json") }
	if contains(req.SystemPrompt) || contains(req.AppendSystemPrompt) || contains(req.Prompt) {
		return true
	}
	for _, p := range req.PromptParts {
		if contains(p.Text) || (p.File != nil && contains(p.File.Text)) {
			return true
		}
	}
	for i := range req.Input {
		for _, p := range req.Input[i].Parts {
			if contains(p.Text) || (p.File != nil && contains(p.File.Text)) {
				return true
			}
		}
	}

	return false
}

// extractJSONObject strips optional markdown code fences and verifies the text is a JSON object.
func extractJSONObject(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		if _, after, ok := strings.Cut(trimmed, "\n"); ok {
			trimmed = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(after), "```"))
		}
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) != nil || obj == nil {
		return "", false
	}

	return trimmed, true
}

func hasCapability(info agent.Info, want agent.Capability) bool {
	return slices.Contains(info.Capabilities, want)
}

func parseStopSequences(raw json.RawMessage) ([]string, error) {
	if !present(raw) {
		return nil, nil
	}
	var single string
	if json.Unmarshal(raw, &single) == nil {
		if single == "" {
			return nil, nil
		}
		return []string{single}, nil
	}
	var list []string
	if json.Unmarshal(raw, &list) != nil || len(list) > 4 {
		return nil, openAIInvalid("stop", "stop must be a string or at most 4 strings")
	}

	return list, nil
}

func (s *Server) applySampling(req *agent.Request, temp, topP *float64, stopRaw json.RawMessage, ignored *[]string) error {
	stops, err := parseStopSequences(stopRaw)
	if err != nil {
		return err
	}
	if hasCapability(s.agent.Info(), agent.CapabilitySampling) {
		req.Temperature, req.TopP, req.Stop = temp, topP, stops
		return nil
	}
	if temp != nil {
		*ignored = append(*ignored, "temperature")
	}
	if topP != nil {
		*ignored = append(*ignored, "top_p")
	}
	if len(stops) > 0 {
		*ignored = append(*ignored, "stop")
	}

	return nil
}

type compactRequest struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Model              string      `json:"model"`
	Input              openAIInput `json:"input,omitempty"`
	Instructions       string      `json:"instructions,omitempty"`
	PreviousResponseID string      `json:"previous_response_id,omitempty"`
}

type compactionItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	EncryptedContent string `json:"encrypted_content"`
}

type compactResource struct {
	ID        string           `json:"id"`
	Object    string           `json:"object"`
	CreatedAt int64            `json:"created_at"`
	Output    []compactionItem `json:"output"`
	Usage     responseUsage    `json:"usage"`
}

// compactResponse implements POST /openai/v1/responses/compact when NATIVE_AGENT_OPENAI_COMPAT=emulate.
func (s *Server) compactResponse(ctx context.Context, in *OpenAIBody) (*huma.StreamResponse, error) {
	body, ignored, err := decodeOpenAI[compactRequest](in.ContentType, in.RawBody)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(body.Model) == "" {
		return nil, openAIInvalid("model", "model is required")
	}
	if !s.cfg.OpenAICompat {
		return nil, openAIUnsupported("compact", "responses/compact requires NATIVE_AGENT_OPENAI_COMPAT=emulate")
	}
	if err := s.resolveRemoteMedia(ctx, body.Input); err != nil {
		return nil, err
	}
	var items []agent.Item
	if body.PreviousResponseID != "" {
		tmp := agent.Request{}
		if err := s.continueResponse(&tmp, body.PreviousResponseID, nil); err != nil {
			return nil, err
		}
		items = append(items, tmp.Input...)
	}
	tmp := agent.Request{Input: items}
	if err := s.resolveItems(&tmp, body.Input); err != nil {
		return nil, err
	}
	// Compact accepts inputs ending with any role (including assistant), so collect items leniently.
	var transcript strings.Builder
	if body.Instructions != "" {
		transcript.WriteString("[instructions]\n")
		transcript.WriteString(body.Instructions)
		transcript.WriteString("\n\n")
	}
	writeItem := func(item *agent.Item) {
		switch item.Kind {
		case agent.ItemMessage:
			fmt.Fprintf(&transcript, "[%s]\n%s\n\n", item.Role, plainText(item.Parts))
		case agent.ItemToolCall:
			fmt.Fprintf(&transcript, "[tool_call %s(%s)]\n%s\n\n", item.Call.Name, item.Call.ID, item.Call.Arguments)
		case agent.ItemToolResult:
			fmt.Fprintf(&transcript, "[tool_result %s]\n%s\n\n", item.Call.ID, plainText(item.Parts))
		case agent.ItemReasoning:
			if len(item.Reasoning.Summary) > 0 {
				fmt.Fprintf(&transcript, "[reasoning]\n%s\n\n", strings.Join(item.Reasoning.Summary, "\n"))
			}
		}
	}
	for i := range tmp.Input {
		writeItem(&tmp.Input[i])
	}
	for i := range body.Input {
		m := &body.Input[i]
		switch {
		case m.resolved != nil:
			writeItem(m.resolved)
		case m.Type == "compaction":
			summary, ok := s.unsealCompaction(m.Encrypted)
			if !ok {
				return nil, openAIInvalid("input", "invalid compaction item")
			}
			fmt.Fprintf(&transcript, "[prior_compaction]\n%s\n\n", summary)
		case m.Type == "function_call":
			fmt.Fprintf(&transcript, "[tool_call %s(%s)]\n%s\n\n", m.Name, m.CallID, m.Arguments)
		case m.Type == "function_call_output":
			fmt.Fprintf(&transcript, "[tool_result %s]\n%s\n\n", m.CallID, plainText(m.Output))
		default:
			role := m.Role
			if role == "" {
				role = "user"
			}
			fmt.Fprintf(&transcript, "[%s]\n%s\n\n", role, plainText(m.Content))
		}
	}
	if strings.TrimSpace(transcript.String()) == "" {
		return nil, openAIInvalid("input", "input or previous_response_id is required")
	}
	req := agent.Request{
		Model:        body.Model,
		NativeEffort: true,
		SystemPrompt: compactionSystemPrompt,
		Prompt:       transcript.String(),
	}
	started, err := s.startRun(ctx, req, runUnattended)
	if err != nil {
		return nil, openAIFailure(err)
	}

	return &huma.StreamResponse{Body: func(hc huma.Context) { //nolint:contextcheck // Request context comes from hc.
		r, w := humago.Unwrap(hc)
		stop := context.AfterFunc(r.Context(), func() { started.Cancel(errClientGone) })
		defer stop()
		w.Header().Set("X-Run-ID", started.ID())
		w.Header().Set(emulatedParametersHeader, "compact")
		if names := ignoredHeader(ignored); names != "" {
			w.Header().Set(ignoredParametersHeader, names)
		}
		select {
		case <-started.Done():
		case <-r.Context().Done():
			return
		}
		snapshot := started.Snapshot()
		if failure := openAIFailureFor(snapshot, callPolicy{}); failure != nil {
			w.Header().Set(shouldRetryHeader, "false")
			writeJSON(w, failure.status, failure)
			return
		}
		var messages answerList
		reader := &answerReader{sink: &messages}
		cursor := run.CursorAfter(0)
		events, _, _ := started.Read(&cursor)
		for _, event := range events {
			_ = reader.event(event)
		}
		_ = reader.finish(resultText(snapshot))
		summary := strings.TrimSpace(strings.Join(messages, "\n\n"))
		var usage responseUsage
		if input, cached, output, ok := openAITokens(snapshot); ok {
			usage = responseUsage{
				InputTokens:        input,
				InputTokensDetails: openAICacheUsage{CachedTokens: cached},
				OutputTokens:       output,
				TotalTokens:        input + output,
			}
			if snapshot.Result.Tokens.Reasoning != nil {
				usage.OutputTokensDetails.ReasoningTokens = *snapshot.Result.Tokens.Reasoning
			}
		}
		writeJSON(w, http.StatusOK, compactResource{
			ID:        openAIResponsePrefix + started.ID(),
			Object:    "response.compaction",
			CreatedAt: time.Now().Unix(),
			Output: []compactionItem{{
				ID:               "cmp_" + started.ID() + "_0",
				Type:             "compaction",
				EncryptedContent: s.sealCompaction(summary),
			}},
			Usage: usage,
		})
	}}, nil
}

func addTokens(a, b *agent.Tokens) *agent.Tokens {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	sum := func(x, y *int64) *int64 {
		if x == nil && y == nil {
			return nil
		}
		var total int64
		if x != nil {
			total += *x
		}
		if y != nil {
			total += *y
		}
		return &total
	}

	return &agent.Tokens{
		Input:         sum(a.Input, b.Input),
		Output:        sum(a.Output, b.Output),
		CacheRead:     sum(a.CacheRead, b.CacheRead),
		CacheCreation: sum(a.CacheCreation, b.CacheCreation),
		Reasoning:     sum(a.Reasoning, b.Reasoning),
	}
}
