package agent

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// Item is one entry of a conversation that the client keeps itself. An adapter gives the items to
// the CLI in the CLI's own history format.
type Item struct {
	Kind ItemKind
	// Role is RoleUser or RoleAssistant (ItemMessage).
	Role string
	// Phase is how the model labeled its message, or empty.
	Phase string
	// Parts are the content of a message or of a tool result.
	Parts []Part
	// Call is the tool call; a tool result only has its ID.
	Call ToolCall
	// Reasoning is set for ItemReasoning.
	Reasoning Reasoning
}

// ItemKind is the kind of an Item.
type ItemKind int

// Item kinds.
const (
	ItemMessage ItemKind = iota
	ItemToolCall
	ItemToolResult
	ItemReasoning
)

// Message roles of an Item. Instructions are not items: they are the system prompt.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// MessageSeparator joins the messages of one answer where a format has room for only one.
const MessageSeparator = "\n\n"

// Phases are the values of Item.Phase.
var Phases = []string{"commentary", "final_answer"}

// Part is a piece of content: text, an image, audio, or a file.
type Part struct {
	Text  string
	Image *Image
	Audio *Audio
	File  *File
}

// Audio is inline base64 audio.
type Audio struct {
	MediaType string
	Data      string
}

// URL returns the audio as a data URL.
func (a *Audio) URL() string { return "data:" + a.MediaType + ";base64," + a.Data }

var audioFormats = map[string]string{
	"wav": "audio/wav", "mp3": "audio/mpeg", "mpeg": "audio/mpeg",
	"ogg": "audio/ogg", "webm": "audio/webm", "flac": "audio/flac", "m4a": "audio/mp4",
}

// ParseAudio reads base64 audio data and a format name (wav, mp3, ogg, webm, flac, m4a).
func ParseAudio(data, format string) (*Audio, error) {
	mediaType, ok := audioFormats[strings.ToLower(strings.TrimSpace(format))]
	if !ok {
		return nil, Invalid("unsupported audio format %q", format)
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil || data == "" {
		return nil, Invalid("the audio is not valid base64")
	}

	return &Audio{MediaType: mediaType, Data: data}, nil
}

// ParseAudioURL reads an inline audio data URL.
func ParseAudioURL(url string) (*Audio, error) {
	rest, isData := strings.CutPrefix(url, "data:")
	mediaType, data, isBase64 := strings.Cut(rest, ";base64,")
	if !isData || !isBase64 {
		return nil, Invalid("audio must be base64 data or a data URL")
	}
	for _, allowed := range audioFormats {
		if mediaType == allowed {
			if _, err := base64.StdEncoding.DecodeString(data); err != nil || data == "" {
				return nil, Invalid("the audio is not valid base64")
			}
			return &Audio{MediaType: mediaType, Data: data}, nil
		}
	}

	return nil, Invalid("unsupported audio media type %q", mediaType)
}

// File is an inline file attachment: text/code decoded to Text, or a binary document (PDF) in Data.
type File struct {
	Name      string
	MediaType string
	Data      string
	Text      string
}

// FramedText renders a text file attachment for models that take plain text parts.
func (f *File) FramedText() string {
	name := f.Name
	if name == "" {
		name = "file"
	}

	return "<file name=" + `"` + strings.ReplaceAll(name, `"`, `'`) + `">` + "\n" + f.Text + "\n</file>"
}

// ParseFile reads an inline base64 file (data URL or raw base64) with an optional filename.
func ParseFile(name, data string) (*File, error) {
	mediaType := "text/plain"
	raw := data
	if rest, ok := strings.CutPrefix(data, "data:"); ok {
		mt, payload, isB64 := strings.Cut(rest, ";base64,")
		if !isB64 {
			return nil, Invalid("file_data must be base64 or a base64 data URL")
		}
		if mt != "" {
			mediaType = mt
		}
		raw = payload
	} else if strings.HasSuffix(strings.ToLower(name), ".pdf") {
		mediaType = "application/pdf"
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || raw == "" {
		return nil, Invalid("file_data is not valid base64")
	}
	if mediaType == "application/pdf" {
		return &File{Name: name, MediaType: mediaType, Data: raw}, nil
	}
	if strings.HasPrefix(mediaType, "text/") || slices.Contains([]string{
		"application/json", "application/xml", "application/yaml", "application/x-yaml",
		"application/javascript", "application/toml", "application/csv",
	}, mediaType) {
		return &File{Name: name, MediaType: mediaType, Data: raw, Text: string(decoded)}, nil
	}

	return nil, Invalid("unsupported file media type %q", mediaType)
}

// Image is an inline image. There are no image URLs: the CLIs do not agree on them, and a CLI that
// fetches one reaches the network for the client.
type Image struct {
	MediaType string
	// Data is base64.
	Data string
}

// URL returns the image as a data URL.
func (i *Image) URL() string { return "data:" + i.MediaType + ";base64," + i.Data }

// ParseImage reads a data URL.
func ParseImage(url string) (*Image, error) {
	rest, isData := strings.CutPrefix(url, "data:")
	mediaType, data, isBase64 := strings.Cut(rest, ";base64,")
	if !isData || !isBase64 {
		return nil, Invalid("an image must be a data URL, for example data:image/png;base64,...; the gateway does not fetch images")
	}
	if !slices.Contains(imageTypes, mediaType) {
		return nil, Invalid("the image type %q is not one of %s", mediaType, strings.Join(imageTypes, ", "))
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil || data == "" {
		return nil, Invalid("the image is not valid base64")
	}

	return &Image{MediaType: mediaType, Data: data}, nil
}

var imageTypes = []string{"image/gif", "image/jpeg", "image/png", "image/webp"}

// ToolCall is a call of a client tool.
type ToolCall struct {
	ID   string `json:"call_id"`
	Name string `json:"name"`
	// Arguments is the JSON text the model wrote.
	Arguments string `json:"arguments"`
}

// Reasoning is what the model thought before an answer or a tool call.
type Reasoning struct {
	// Summary is the readable part; often empty.
	Summary []string
	// Native is the agent's own item. Given back in a later request, it lets the model go on with
	// its reasoning.
	Native json.RawMessage
}

// ClientTool is a tool that the client runs. The model sees it, and a call of it ends the turn.
type ClientTool struct {
	Name        string
	Description string
	// Parameters is the JSON Schema of the arguments, always an object schema.
	Parameters map[string]any
}

// MaxClientTools bounds the tools of one request.
const MaxClientTools = 128

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validateTools(tools []ClientTool) error {
	if len(tools) > MaxClientTools {
		return Invalid("tools allows at most %d entries", MaxClientTools)
	}
	names := make(map[string]bool, len(tools))
	for _, tool := range tools {
		switch {
		case !toolNamePattern.MatchString(tool.Name):
			return Invalid("a tool name must have 1-64 letters, digits, _ or -, got %q", tool.Name)
		case names[tool.Name]:
			return Invalid("the tool %q is defined twice", tool.Name)
		case tool.Parameters["type"] != "object":
			return Invalid("the parameters of tool %q must be a JSON Schema of type object", tool.Name)
		}
		names[tool.Name] = true
	}

	return nil
}

// validateInput checks what both providers demand of a conversation: it ends with something to
// answer, and every tool call has its result before the user speaks again.
func validateInput(items []Item) error {
	open, answered := map[string]bool{}, map[string]bool{}
	for i := range items {
		item := items[i]
		switch item.Kind {
		case ItemToolCall:
			if item.Call.ID == "" || open[item.Call.ID] || answered[item.Call.ID] {
				return Invalid("every tool call needs its own call ID, got %q", item.Call.ID)
			}
			if !toolNamePattern.MatchString(item.Call.Name) || !isObject(item.Call.Arguments) {
				return Invalid("the tool call %s needs a valid name and a JSON object as arguments", item.Call.ID)
			}
			open[item.Call.ID] = true
		case ItemToolResult:
			if !open[item.Call.ID] {
				return Invalid("no tool call found for the tool output with call ID %q", item.Call.ID)
			}
			delete(open, item.Call.ID)
			answered[item.Call.ID] = true
		case ItemMessage:
			if item.Role == RoleUser && len(open) > 0 {
				return missingOutput(open)
			}
		case ItemReasoning:
		}
	}
	if len(open) > 0 {
		return missingOutput(open)
	}
	last := items[len(items)-1]
	if last.Kind != ItemToolResult && (last.Kind != ItemMessage || last.Role != RoleUser) {
		return Invalid("the last message must come from the user or be a tool output")
	}

	return nil
}

func isObject(text string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(text), &object) == nil && object != nil
}

func missingOutput(open map[string]bool) error {
	ids := make([]string, 0, len(open))
	for id := range open {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	return Invalid("no tool output found for the tool call %s", strings.Join(ids, ", "))
}
