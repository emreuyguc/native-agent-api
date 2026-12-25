package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/emreuyguc/native-agent-api/internal/agent"
	"github.com/emreuyguc/native-agent-api/internal/ids"
)

const openAIConversationPrefix = "conv_"

type conversationRecord struct {
	id          string
	createdAt   int64
	updatedAt   time.Time
	metadata    map[string]string
	items       []agent.Item
	workspaceID string
	sessionID   string
}

type conversationStore struct {
	mu        sync.Mutex
	retention time.Duration
	maxCount  int
	records   map[string]*conversationRecord
}

func newConversationStore(retention time.Duration, maxCount int) *conversationStore {
	if maxCount <= 0 {
		maxCount = 200
	}
	if retention <= 0 {
		retention = time.Hour
	}

	return &conversationStore{retention: retention, maxCount: maxCount, records: make(map[string]*conversationRecord)}
}

func (c *conversationStore) pruneLocked(now time.Time) {
	for id, rec := range c.records {
		if now.Sub(rec.updatedAt) > c.retention {
			delete(c.records, id)
		}
	}
	for len(c.records) > c.maxCount {
		var oldestID string
		var oldest time.Time
		for id, rec := range c.records {
			if oldestID == "" || rec.updatedAt.Before(oldest) {
				oldestID, oldest = id, rec.updatedAt
			}
		}
		delete(c.records, oldestID)
	}
}

func (c *conversationStore) create(metadata map[string]string, items []agent.Item) conversationObject {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	c.pruneLocked(now)
	id := openAIConversationPrefix + ids.NewRunID()
	meta := metadata
	if meta == nil {
		meta = map[string]string{}
	}
	rec := &conversationRecord{
		id:        id,
		createdAt: now.Unix(),
		updatedAt: now,
		metadata:  meta,
		items:     slices.Clone(items),
	}
	c.records[id] = rec

	return conversationObject{ID: rec.id, Object: "conversation", CreatedAt: rec.createdAt, Metadata: rec.metadata}
}

func (c *conversationStore) get(id string) (*conversationRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(time.Now())
	rec, ok := c.records[id]
	if !ok {
		return nil, false
	}
	cp := *rec
	cp.items = slices.Clone(rec.items)

	return &cp, true
}

func (c *conversationStore) delete(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.records[id]; !ok {
		return false
	}
	delete(c.records, id)

	return true
}

func (c *conversationStore) appendStateless(id string, added []agent.Item) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.records[id]
	if !ok {
		return
	}
	rec.items = append(rec.items, added...)
	rec.updatedAt = time.Now()
}

func (c *conversationStore) bindWorkspaceSession(id, workspaceID, sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.records[id]
	if !ok {
		return
	}
	rec.workspaceID, rec.sessionID, rec.updatedAt = workspaceID, sessionID, time.Now()
}

type ConversationPath struct {
	ID string `path:"conversation_id"`
}

type conversationCreateRequest struct {
	_ struct{} `json:"-" additionalProperties:"true"`

	Metadata map[string]string `json:"metadata,omitempty"`
	Items    openAIInput       `json:"items,omitempty"`
}

type conversationObject struct {
	ID        string            `json:"id"`
	Object    string            `json:"object"`
	CreatedAt int64             `json:"created_at"`
	Metadata  map[string]string `json:"metadata"`
}

type conversationDeletion struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}

type conversationItemsQuery struct {
	ConversationPath
	Order  string `query:"order" enum:"asc,desc"`
	Limit  int    `query:"limit" minimum:"1" maximum:"100"`
	After  string `query:"after"`
	Before string `query:"before"`
}

func parseConversationID(raw json.RawMessage) (string, error) {
	if !present(raw) {
		return "", nil
	}
	var id string
	if json.Unmarshal(raw, &id) == nil {
		if !strings.HasPrefix(id, openAIConversationPrefix) {
			return "", openAIInvalid("conversation", "invalid conversation id")
		}
		return id, nil
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &obj) != nil || !strings.HasPrefix(obj.ID, openAIConversationPrefix) {
		return "", openAIInvalid("conversation", "expected a conversation id or {id}")
	}

	return obj.ID, nil
}

func (s *Server) createConversation(ctx context.Context, in *OpenAIBody) (*body[conversationObject], error) {
	var parsed conversationCreateRequest
	if len(in.RawBody) > 0 {
		var err error
		if parsed, _, err = decodeOpenAI[conversationCreateRequest](in.ContentType, in.RawBody); err != nil {
			return nil, err
		}
	}
	if err := s.resolveRemoteMedia(ctx, parsed.Items); err != nil {
		return nil, err
	}
	var items []agent.Item
	if len(parsed.Items) > 0 {
		tmp := agent.Request{}
		if err := s.resolveItems(&tmp, parsed.Items); err != nil {
			return nil, err
		}
		var (
			ignoredInstructions []string
			legacySeq           int
			legacyOpenID        string
		)
		for i := range parsed.Items {
			m := &parsed.Items[i]
			switch {
			case m.resolved != nil:
				items = append(items, *m.resolved)
			case m.Type == "function_call":
				items = append(items, agent.Item{Kind: agent.ItemToolCall, Call: agent.ToolCall{ID: m.CallID, Name: m.Name, Arguments: m.Arguments}})
			case m.Type == "function_call_output":
				items = append(items, agent.Item{Kind: agent.ItemToolResult, Call: agent.ToolCall{ID: m.CallID}, Parts: m.Output})
			case m.Type == "" || m.Type == "message":
				if err := m.appendMessage(&tmp, "items", &ignoredInstructions, &legacySeq, &legacyOpenID); err != nil {
					return nil, err
				}
				items = append(items, tmp.Input...)
				tmp.Input = nil
			default:
				return nil, openAIUnsupported("items", "unsupported conversation item type")
			}
		}
		if err := s.boundHistory(items); err != nil {
			return nil, err
		}
	}

	return reply(s.conversations.create(parsed.Metadata, items)), nil
}

func (s *Server) getConversation(_ context.Context, in *ConversationPath) (*body[conversationObject], error) {
	rec, ok := s.conversations.get(in.ID)
	if !ok {
		return nil, newOpenAIError(http.StatusNotFound, "conversation_not_found", "conversation not found", "conversation_id")
	}

	return reply(conversationObject{ID: rec.id, Object: "conversation", CreatedAt: rec.createdAt, Metadata: rec.metadata}), nil
}

func (s *Server) deleteConversation(_ context.Context, in *ConversationPath) (*body[conversationDeletion], error) {
	if !s.conversations.delete(in.ID) {
		return nil, newOpenAIError(http.StatusNotFound, "conversation_not_found", "conversation not found", "conversation_id")
	}

	return reply(conversationDeletion{ID: in.ID, Object: "conversation.deleted", Deleted: true}), nil
}

func (s *Server) listConversationItems(_ context.Context, in *conversationItemsQuery) (*body[inputList], error) {
	rec, ok := s.conversations.get(in.ID)
	if !ok {
		return nil, newOpenAIError(http.StatusNotFound, "conversation_not_found", "conversation not found", "conversation_id")
	}
	if in.Before != "" && in.After != "" {
		return nil, openAIInvalid("after", "choose one cursor")
	}
	key := strings.TrimPrefix(rec.id, openAIConversationPrefix)
	data := make([]map[string]any, 0, len(rec.items))
	for i := range rec.items {
		data = append(data, inputObject(&rec.items[i], key, i))
	}
	if in.Order != "asc" {
		slices.Reverse(data)
	}
	if in.After != "" || in.Before != "" {
		index := slices.IndexFunc(data, func(item map[string]any) bool { return item["id"] == in.After || item["id"] == in.Before })
		if index < 0 {
			return nil, openAIInvalid("items", "unknown cursor")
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

func (s *Server) registerConversationRoutes(api huma.API, plain string) {
	conv := reflect.TypeFor[conversationObject]()
	base := plain + "/conversations"
	huma.Register(api, s.openAIOperation(api, "createConversation", http.MethodPost, base, "Create a conversation", "", conv), s.createConversation)
	api.OpenAPI().Paths[base].Post.RequestBody.Content["application/json"].Schema = api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[conversationCreateRequest](), true, "")
	huma.Register(api, s.openAIOperation(api, "getConversation", http.MethodGet, base+"/{conversation_id}", "Retrieve a conversation", "", conv), s.getConversation)
	huma.Register(api, s.openAIOperation(api, "deleteConversation", http.MethodDelete, base+"/{conversation_id}", "Delete a conversation", "", reflect.TypeFor[conversationDeletion]()), s.deleteConversation)
	huma.Register(api, s.openAIOperation(api, "listConversationItems", http.MethodGet, base+"/{conversation_id}/items", "List conversation items", "", reflect.TypeFor[inputList]()), s.listConversationItems)
}
