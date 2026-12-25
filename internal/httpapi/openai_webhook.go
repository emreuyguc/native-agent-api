package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/emreuyguc/native-agent-api/internal/ids"
)

type webhookEvent struct {
	ID      string            `json:"id"`
	Object  string            `json:"object"`
	Type    string            `json:"type"`
	Created int64             `json:"created_at"`
	Data    map[string]string `json:"data"`
}

func (s *Server) deliverWebhook(ctx context.Context, record *responseRecord) {
	response := record.snapshot()
	event := webhookEvent{ID: "evt_" + ids.NewRunID(), Object: "event", Type: "response." + response.Status, Created: time.Now().Unix(), Data: map[string]string{"id": response.ID}}
	payload, _ := json.Marshal(event)
	s.retryWebhook(ctx, record.target, response.ID, event.ID, payload)
}

// retryWebhook stops when the response expires or the operator stops the server.
func (s *Server) retryWebhook(ctx context.Context, target OpenAIWorkspacePath, responseID, eventID string, payload []byte) {
	client := &http.Client{Timeout: s.cfg.Limits.CommandTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for delay := time.Second; s.lookupResponse(responseID, target) != nil; delay = min(2*delay, time.Minute) {
		if postWebhook(ctx, client, s.cfg.WebhookURL, s.cfg.WebhookSecret, eventID, payload) {
			return
		}
		s.log.WarnContext(ctx, "webhook delivery failed", "webhook_id", eventID)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func postWebhook(ctx context.Context, client *http.Client, endpoint string, secret []byte, id string, payload []byte) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(payload)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", timestamp)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}
