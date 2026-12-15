package dock_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/luminyra/dock"
)

// blocking returns a tool that signals started and waits for cancellation.
func blocking(started chan<- struct{}) dock.Tool {
	return dock.NewTool("block", dock.Spec{Input: dock.Object(), Timeout: -1}, func(ctx context.Context, _ struct{}) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	})
}

func TestCancelledNotification(t *testing.T) {
	started := make(chan struct{}, 1)
	outcomes := make(chan dock.Outcome, 1)
	s := newServer(t, dock.Options{Observer: func(_ context.Context, e dock.Event) { outcomes <- e.Outcome }}, blocking(started))
	c := newClient(t, s).legacy(dock.Version20251125)
	done := make(chan reply, 1)
	go func() { done <- c.post(request("req-1", "tools/call", call("block", nil))) }()
	<-started
	// An unknown ID and a malformed notification are ignored.
	c.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"other"}}`)
	c.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":null}}`)
	c.post(`{"jsonrpc":"2.0","method":"notifications/cancelled"}`)
	r := c.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"req-1","reason":"user stopped"}}`)
	if r.status != http.StatusAccepted {
		t.Errorf("cancel: %d", r.status)
	}
	resp := <-done
	if code, _ := rpcError(t, resp.json(t)); code != dock.CodeRequestCancelled {
		t.Errorf("cancelled response code %d", code)
	}
	if o := <-outcomes; o != dock.OutcomeCancelled {
		t.Errorf("outcome %s", o)
	}
}

func TestCancelledStreamSendsNothing(t *testing.T) {
	started := make(chan struct{}, 1)
	tool := dock.NewTool("block", dock.Spec{Input: dock.Object()}, func(ctx context.Context, _ struct{}) (string, error) {
		dock.Progress(ctx, 1, 0, "")
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	})
	c := newClient(t, newServer(t, dock.Options{}, tool)).legacy(dock.Version20251125)
	done := make(chan reply, 1)
	go func() {
		done <- c.post(request(4, "tools/call", map[string]any{"name": "block", "_meta": map[string]any{"progressToken": 1}}))
	}()
	<-started
	c.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":4}}`)
	r := <-done
	events := parseSSE(t, r.body)
	if len(events) != 1 || events[0].data["method"] != "notifications/progress" {
		t.Errorf("events = %v", events)
	}
}

func TestDeleteSessionCancels(t *testing.T) {
	started := make(chan struct{}, 1)
	c := newClient(t, newServer(t, dock.Options{Sessions: dock.NewMemorySessions(0, 0)}, blocking(started)))
	id := c.post(request(1, "initialize", map[string]any{"protocolVersion": dock.Version20251125})).header.Get("Mcp-Session-Id")
	done := make(chan reply, 1)
	go func() { done <- c.post(request(2, "tools/call", call("block", nil)), "Mcp-Session-Id", id) }()
	<-started
	if r := c.do(http.MethodDelete, "", "Mcp-Session-Id", id); r.status != http.StatusNoContent {
		t.Fatalf("delete: %d", r.status)
	}
	if code, _ := rpcError(t, (<-done).json(t)); code != dock.CodeRequestCancelled {
		t.Errorf("code %d", code)
	}
}

func TestModernDisconnectCancels(t *testing.T) {
	started := make(chan struct{}, 1)
	outcomes := make(chan dock.Outcome, 1)
	s := newServer(t, dock.Options{Observer: func(_ context.Context, e dock.Event) { outcomes <- e.Outcome }}, blocking(started))
	c := newClient(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	params := map[string]any{"name": "block", "_meta": modernMeta()}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.url, strings.NewReader(request(1, "tools/call", params)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", dock.Version20260728)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "block")
	errc := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		errc <- err
	}()
	<-started
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("client error %v", err)
	}
	select {
	case o := <-outcomes:
		if o != dock.OutcomeCancelled {
			t.Errorf("outcome %s", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler not cancelled by disconnect")
	}
}

func TestExecuteCancelled(t *testing.T) {
	started := make(chan struct{}, 1)
	s := newServer(t, dock.Options{}, blocking(started))
	ctx, cancel := context.WithCancelCause(t.Context())
	call, _ := dock.NewCall("block", nil, alice)
	go func() { <-started; cancel(errBoom) }()
	if _, err := s.Execute(ctx, call); !errors.Is(err, errBoom) {
		t.Errorf("Execute = %v", err)
	}
}

func TestBatchCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	c := newClient(t, newServer(t, dock.Options{}, blocking(started)))
	done := make(chan reply, 1)
	go func() { done <- c.post("[" + request(1, "tools/call", call("block", nil)) + "]") }()
	<-started
	c.post(`[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}]`)
	r := <-done
	var out []map[string]any
	if err := jsonUnmarshal(r.body, &out); err != nil || len(out) != 1 {
		t.Fatalf("batch = %s", r.body)
	}
	if code, _ := rpcError(t, out[0]); code != dock.CodeRequestCancelled {
		t.Errorf("code %d", code)
	}
}
