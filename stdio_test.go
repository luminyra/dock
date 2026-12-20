package dock_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/luminyra/dock"
)

type stdioPeer struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Scanner
	done chan error
}

func startStdio(t *testing.T, ctx context.Context, s *dock.Server) *stdioPeer {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &stdioPeer{t: t, in: inW, out: bufio.NewScanner(outR), done: make(chan error, 1)}
	go func() {
		p.done <- s.ServeStdio(ctx, inR, outW)
		outW.Close()
	}()
	t.Cleanup(func() { inW.Close(); outR.Close() })
	return p
}

func (p *stdioPeer) send(line string) {
	p.t.Helper()
	if _, err := io.WriteString(p.in, line+"\n"); err != nil {
		p.t.Fatal(err)
	}
}

func (p *stdioPeer) read() map[string]any {
	p.t.Helper()
	if !p.out.Scan() {
		p.t.Fatalf("no output: %v", p.out.Err())
	}
	var m map[string]any
	if err := json.Unmarshal(p.out.Bytes(), &m); err != nil {
		p.t.Fatalf("decode %q: %v", p.out.Bytes(), err)
	}
	return m
}

func (p *stdioPeer) readArray() []map[string]any {
	p.t.Helper()
	if !p.out.Scan() {
		p.t.Fatalf("no output: %v", p.out.Err())
	}
	var m []map[string]any
	if err := json.Unmarshal(p.out.Bytes(), &m); err != nil {
		p.t.Fatalf("decode %q: %v", p.out.Bytes(), err)
	}
	return m
}

func TestStdio(t *testing.T) {
	started := make(chan struct{}, 1)
	progress := dock.NewTool("progress", dock.Spec{Input: dock.Object()}, func(ctx context.Context, _ struct{}) (string, error) {
		dock.Progress(ctx, 0.5, 1, "half")
		return "done", nil
	})
	s := newServer(t, dock.Options{}, echoTool(), blocking(started), progress)
	p := startStdio(t, t.Context(), s)

	p.send(request(1, "initialize", map[string]any{"protocolVersion": dock.Version20250618}))
	if res := result(t, p.read()); res["protocolVersion"] != dock.Version20250618 {
		t.Errorf("initialize = %v", res)
	}
	p.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	p.send("")
	p.send(request(2, "tools/call", call("echo", map[string]any{"text": "hi"})))
	if res := result(t, p.read()); res["structuredContent"].(map[string]any)["text"] != "hi" {
		t.Errorf("call = %v", res)
	}
	// Progress is always delivered on stdio.
	p.send(request(3, "tools/call", map[string]any{"name": "progress", "_meta": map[string]any{"progressToken": "tok"}}))
	if n := p.read(); n["method"] != "notifications/progress" || n["params"].(map[string]any)["message"] != "half" {
		t.Errorf("progress = %v", n)
	}
	if res := result(t, p.read()); text(t, res) != "done" {
		t.Errorf("progress result = %v", res)
	}
	// Cancellation sends no response; the next request is answered.
	p.send(request(4, "tools/call", call("block", nil)))
	<-started
	p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":4}}`)
	p.send(request(5, "ping", nil))
	if resp := p.read(); resp["id"] != float64(5) {
		t.Errorf("after cancel = %v", resp)
	}
	// Errors.
	p.send(`{bad`)
	if code, _ := rpcError(t, p.read()); code != dock.CodeParseError {
		t.Errorf("parse error code %d", code)
	}
	p.send(`{"jsonrpc":"2.0"}`)
	if code, _ := rpcError(t, p.read()); code != dock.CodeInvalidRequest {
		t.Errorf("invalid code %d", code)
	}
	p.send(`{"jsonrpc":"2.0","id":6,"method":"initialize","params":[]}`)
	if code, _ := rpcError(t, p.read()); code != dock.CodeInvalidParams {
		t.Errorf("initialize params code %d", code)
	}
	p.send(request(7, "initialize", map[string]any{}))
	if code, _ := rpcError(t, p.read()); code != dock.CodeInvalidParams {
		t.Errorf("initialize without version code %d", code)
	}
	p.send("[" + request(8, "ping", nil) + "]") // 2025-06-18 has no batches
	if code, _ := rpcError(t, p.read()); code != dock.CodeInvalidRequest {
		t.Errorf("batch code %d", code)
	}
	// A 2026-07-28 request on the same connection.
	p.send(request(9, "server/discover", map[string]any{"_meta": modernMeta()}))
	if res := result(t, p.read()); res["resultType"] != "complete" {
		t.Errorf("discover = %v", res)
	}
	meta := modernMeta()
	meta["io.modelcontextprotocol/protocolVersion"] = "2030-01-01"
	p.send(request(10, "tools/list", map[string]any{"_meta": meta}))
	if code, _ := rpcError(t, p.read()); code != dock.CodeUnsupportedVersion {
		t.Errorf("unsupported code %d", code)
	}
	p.send(mustJSON(t, map[string]any{"jsonrpc": "2.0", "method": "notifications/x", "params": map[string]any{"_meta": meta}}))
	p.send(request(11, "ping", nil))
	if resp := p.read(); resp["id"] != float64(11) {
		t.Errorf("after ignored notification = %v", resp)
	}
	p.in.Close()
	if err := <-p.done; err != nil {
		t.Errorf("ServeStdio = %v", err)
	}
}

func TestStdioBatch(t *testing.T) {
	started := make(chan struct{}, 1)
	s := newServer(t, dock.Options{}, echoTool(), blocking(started))
	p := startStdio(t, t.Context(), s) // no initialize: 2025-03-26, which batches
	p.send("[" + request(1, "ping", nil) + `,{"jsonrpc":"2.0","method":"notifications/initialized"},7,` +
		request(2, "initialize", map[string]any{"protocolVersion": dock.Version20250326}) + "]")
	if out := p.readArray(); len(out) != 3 || out[0]["id"] != float64(1) || out[1]["error"] == nil || out[2]["error"] == nil {
		t.Errorf("batch = %v", out)
	}
	p.send("[" + request(3, "tools/call", call("block", nil)) + "]")
	<-started
	p.send(`[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}]`)
	p.send(request(4, "ping", nil))
	if resp := p.read(); resp["id"] != float64(4) {
		t.Errorf("after cancelled batch = %v", resp)
	}
	p.send(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`)
	p.send(request(5, "ping", nil))
	if resp := p.read(); resp["id"] != float64(5) {
		t.Errorf("after notification batch = %v", resp)
	}
}

func TestStdioEnds(t *testing.T) {
	started := make(chan struct{}, 1)
	s := newServer(t, dock.Options{}, blocking(started))
	ctx, cancel := context.WithCancelCause(t.Context())
	p := startStdio(t, ctx, s)
	p.send(request(1, "tools/call", call("block", nil)))
	<-started
	cancel(errBoom)
	if err := <-p.done; !errors.Is(err, errBoom) {
		t.Errorf("ServeStdio = %v", err)
	}

	// An unauthenticated context does not start.
	if err := newServer(t, dock.Options{Identity: dock.Seal}).ServeStdio(t.Context(), nil, io.Discard); !errors.Is(err, dock.ErrUnauthenticated) {
		t.Errorf("unauthenticated = %v", err)
	}
	// A line beyond MaxBodyBytes gets an error and the session goes on.
	s = newServer(t, dock.Options{MaxBodyBytes: 64})
	p = startStdio(t, t.Context(), s)
	p.send(request(1, "ping", map[string]any{"pad": strings.Repeat("x", 100)}))
	if e, _ := p.read()["error"].(map[string]any); e["code"] != float64(dock.CodeInvalidRequest) {
		t.Fatalf("long line answered %v", e)
	}
	p.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if m := p.read(); m["id"] != float64(2) || m["error"] != nil {
		t.Fatalf("after long line %v", m)
	}
	p.in.Close()
	if err := <-p.done; err != nil {
		t.Errorf("ServeStdio = %v", err)
	}
}

// Ending ctx interrupts a read blocked on an *os.File and clears the
// deadline afterwards, so the reading goroutine does not outlive ServeStdio.
func TestStdioInterruptsBlockedRead(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	s := newServer(t, dock.Options{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(ctx, r, io.Discard) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("ServeStdio = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ServeStdio did not return")
	}
	// The deadline is cleared: a later read still waits for data.
	go func() { _, _ = w.Write([]byte("x")) }()
	read := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := r.Read(b[:])
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatalf("read after ServeStdio: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reading goroutine outlived ServeStdio and took the data")
	}
}

func TestReadLine(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader("ab\r\n\n"+strings.Repeat("y", 40)+"\ncd\r\nlast"), 16)
	want := []struct {
		line string
		long bool
	}{{"ab", false}, {"", false}, {"", true}, {"cd", false}, {"last", false}}
	for i, w := range want {
		line, long, err := dock.ReadLine(r, 8)
		if string(line) != w.line || long != w.long {
			t.Fatalf("line %d = %q %v %v, want %q %v", i, line, long, err, w.line, w.long)
		}
		if i == len(want)-1 && err != io.EOF {
			t.Fatalf("last err = %v", err)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errBoom }

func TestStdioWriteFailure(t *testing.T) {
	s := newServer(t, dock.Options{})
	inR, inW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.ServeStdio(t.Context(), inR, failWriter{}) }()
	_, _ = io.WriteString(inW, request(1, "initialize", map[string]any{"protocolVersion": dock.Version20251125})+"\n")
	if err := <-done; !errors.Is(err, errBoom) {
		t.Errorf("ServeStdio = %v", err)
	}
	inW.Close()
}

func invalidUTF8Tools() []dock.Tool {
	return []dock.Tool{
		dock.NewTool("bad_text", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (*dock.Result, error) {
			return dock.TextResult("caf\xe9"), nil
		}),
		dock.NewTool("bad_structured", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (*dock.Result, error) {
			return &dock.Result{Content: []dock.Content{dock.Text("ok")}, Structured: jsontext.Value("{\"a\":\"\xff\"}")}, nil
		}),
	}
}

func TestStdioInvalidUTF8Output(t *testing.T) {
	p := startStdio(t, t.Context(), newServer(t, dock.Options{}, invalidUTF8Tools()...))
	p.send(request(1, "initialize", map[string]any{"protocolVersion": dock.Version20250618}))
	p.read()
	p.send(request(2, "tools/call", call("bad_text", nil)))
	if res := result(t, p.read()); text(t, res) != "caf\uFFFD" {
		t.Errorf("text = %v", res)
	}
	p.send(request(3, "tools/call", call("bad_structured", nil)))
	if code, _ := rpcError(t, p.read()); code != dock.CodeInternalError {
		t.Errorf("structured code %d", code)
	}
	p.send(request(4, "ping", nil))
	if resp := p.read(); resp["id"] != float64(4) {
		t.Errorf("after invalid output = %v", resp)
	}
}
