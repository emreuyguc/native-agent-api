package httpapi

import (
	"fmt"
	"net/http"
	"time"

	"github.com/emreuyguc/native-agent-api/internal/run"
)

// sseStream is one Server-Sent Events response that follows a run. Streams may outlive the
// server's write timeout; turn and idle timeouts bound them, and streamWriteTimeout bounds each
// write.
type sseStream struct {
	w          http.ResponseWriter
	r          *http.Request
	controller *http.ResponseController
}

// newSSE sends the response headers.
func newSSE(w http.ResponseWriter, r *http.Request, target *run.Run) *sseStream {
	stream := &sseStream{w: w, r: r, controller: http.NewResponseController(w)}
	stream.extend()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Run-ID", target.ID())
	w.WriteHeader(http.StatusOK)
	_ = stream.controller.Flush()

	return stream
}

// extend gives the next write a full streamWriteTimeout.
func (s *sseStream) extend() {
	_ = s.controller.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
}

// follow calls send for every event of target with Seq > after. It returns true when the run has
// finished and every event was sent, and false when the reader left.
func (s *sseStream) follow(target *run.Run, after int64, send func(run.Event) error) bool {
	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()
	cursor := run.CursorAfter(after)
	for {
		events, changed, finished := target.Read(&cursor)
		s.extend()
		for _, event := range events {
			if err := send(event); err != nil {
				return false
			}
		}
		if err := s.controller.Flush(); err != nil {
			return false
		}
		if finished {
			return true
		}
		select {
		case <-changed:
		case <-heartbeat.C:
			s.extend()
			if _, err := fmt.Fprint(s.w, ": ping\n\n"); err != nil {
				return false
			}
		case <-s.r.Context().Done():
			return false
		}
	}
}
