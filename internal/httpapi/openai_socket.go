package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// A socket keeps only the last successful turn for store:false continuation.
type responseSocket struct{ previous, active *responseRecord }

func (s *Server) responseSocket(w http.ResponseWriter, r *http.Request) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Time{})
	_ = controller.SetWriteDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(s.cfg.Limits.MaxBodyBytes)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.base, cancel) //nolint:contextcheck // Shutdown also closes hijacked connections.
	defer stop()
	frames := make(chan json.RawMessage, 1)
	go func() {
		defer cancel()
		for {
			var frame json.RawMessage
			if wsjson.Read(ctx, conn, &frame) != nil {
				return
			}
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	var socket responseSocket
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.cfg.Limits.RunIdle):
			return
		case frame := <-frames:
			var event struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(frame, &event) != nil || event.Type != "response.create" {
				err = openAIInvalid("type", "expected response.create")
			} else {
				_, err = s.submitResponse(ctx, OpenAIWorkspacePath{}, OpenAIBody{RawBody: frame, ContentType: "application/json"}, &socket)
			}
			socket.previous = nil
			if err != nil {
				problem, _ := openAIProblem(err).(*openAIError)
				if writeWS(ctx, conn, map[string]any{"type": "error", "status": problem.status, "error": problem.Body, "code": problem.Body.Code, "message": problem.Body.Message}) != nil {
					return
				}
				continue
			}
			active := socket.active
			if !active.sendSocket(ctx, conn) {
				active.run.Cancel(errClientGone)
			}
			<-active.done
			response := active.snapshot()
			if !response.Store {
				s.runs.Forget(active.run)
			}
			if response.Status == "completed" {
				socket.previous = active
			}
			socket.active = nil
		}
	}
}

func (record *responseRecord) sendSocket(ctx context.Context, conn *websocket.Conn) bool {
	next := 0
	for {
		record.mu.Lock()
		events, changed := record.events, record.changed
		finished := record.response.Status != "in_progress"
		record.mu.Unlock()
		for next < len(events) {
			_, raw, _ := bytes.Cut(events[next], []byte("\ndata: "))
			if writeWS(ctx, conn, json.RawMessage(raw)) != nil {
				return false
			}
			next++
		}
		if finished {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		case <-record.done:
		}
	}
}
