package dock

import (
	"context"
	"encoding/json/jsontext"
	"sync"
)

// progressReporter delivers notifications/progress for one request.
type progressReporter struct {
	mu    sync.Mutex
	token jsontext.Value
	send  func(wireNotification) bool
	last  float64
	sent  bool
	done  bool
}

type progressKey struct{}

type progressParams struct {
	ProgressToken jsontext.Value `json:"progressToken"`
	Progress      float64        `json:"progress"`
	Total         float64        `json:"total,omitzero"`
	Message       string         `json:"message,omitzero"`
}

// Progress reports how far the running tool call has come: progress out of
// total, zero when unknown, with an optional message. It sends a
// notifications/progress to the client when the client asked for progress
// and can receive it: on HTTP the client must accept text/event-stream, so
// that the response becomes an event stream; on stdio it always can.
//
// Progress must increase: a value not above the last one is dropped, as is
// anything reported after the call finished. It reports whether the
// notification was sent. It is safe for concurrent use.
func Progress(ctx context.Context, progress, total float64, message string) bool {
	r, ok := ctx.Value(progressKey{}).(*progressReporter)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done || (r.sent && progress <= r.last) {
		return false
	}
	if !r.send(wireNotification{JSONRPC: jsonrpcVersion, Method: notificationProgress, Params: progressParams{
		ProgressToken: r.token, Progress: progress, Total: total, Message: message,
	}}) {
		return false
	}
	r.last, r.sent = progress, true
	return true
}

func (r *progressReporter) finish() {
	r.mu.Lock()
	r.done = true
	r.mu.Unlock()
}

// validToken accepts a progress token that is a string or an integer.
func validToken(t jsontext.Value) bool { return t != nil && validID(t) }
