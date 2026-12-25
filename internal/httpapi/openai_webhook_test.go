package httpapi_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emreuyguc/native-agent-api/internal/agent/agenttest"
)

func TestSignedBackgroundWebhook(t *testing.T) {
	t.Parallel()
	cfg := testConfig(t)
	cfg.WebhookSecret = []byte(strings.Repeat("k", 32))
	var attempts atomic.Int32
	received := make(chan string, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" {
			t.Error("followed redirect")
			return
		}
		payload, _ := io.ReadAll(r.Body)
		id, stamp := r.Header.Get("Webhook-Id"), r.Header.Get("Webhook-Timestamp")
		mac := hmac.New(sha256.New, cfg.WebhookSecret)
		mac.Write([]byte(id + "." + stamp + "."))
		mac.Write(payload)
		if r.Header.Get("Webhook-Signature") != "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) || r.Header.Get("Authorization") != "" {
			t.Error("invalid delivery headers")
		}
		var event struct {
			ID, Type string
			Data     struct{ ID string }
		}
		if json.Unmarshal(payload, &event) != nil || event.Type != "response.completed" || event.ID != id || strings.Contains(string(payload), "private") {
			t.Error("unexpected event")
		}
		received <- id + ":" + event.Data.ID
		if attempts.Add(1) == 1 {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		}
	}))
	defer receiver.Close()
	cfg.WebhookURL = receiver.URL + "/events"
	server := newServer(t, cfg, &agenttest.Agent{Script: talkative})
	_, data := do(t, http.MethodPost, server.URL+"/openai/v1/responses", strings.NewReader(`{"model":"sonnet","background":true,"input":"private"}`))
	id := decode[responseAnswer](t, data).ID
	var first string
	for range 2 {
		select {
		case got := <-received:
			if !strings.HasSuffix(got, ":"+id) || first != "" && first != got {
				t.Fatalf("unexpected delivery %s", got)
			}
			first = got
		case <-time.After(4 * time.Second):
			t.Fatal("missing retry")
		}
	}
}
