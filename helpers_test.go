package dock_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luminyra/dock"
	"github.com/luminyra/veto"
)

var alice = dock.Principal{Subject: "alice", Tenant: "t1", Kind: "user", Scopes: []string{"orders:read"}}

type echoIn struct {
	Text  string `json:"text"`
	Count int    `json:"count,omitzero"`
}

func (e echoIn) Validate() error {
	return veto.All(
		veto.Field("text", e.Text, veto.Required),
		veto.Field("count", e.Count, veto.Between(0, 10)),
	)
}

type echoOut struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

var echoSpec = dock.Spec{
	Title:       "Echo",
	Description: "Echoes text.",
	Input: dock.Object(
		dock.Required("text", dock.String().Describe("What to echo.")),
		dock.Optional("count", dock.Integer().With("minimum", 0)),
	),
	Output:      dock.Object(dock.Required("text", dock.String()), dock.Required("count", dock.Integer())),
	Annotations: dock.Annotations{ReadOnly: dock.Yes, OpenWorld: dock.No},
}

func echoTool() dock.Tool {
	return dock.NewTool("echo", echoSpec, func(_ context.Context, in echoIn) (echoOut, error) {
		return echoOut(in), nil
	})
}

func newServer(t testing.TB, opts dock.Options, tools ...dock.Tool) *dock.Server {
	t.Helper()
	if opts.Identity == nil {
		opts.Identity = dock.Static(alice)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	s, err := dock.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(tools...); err != nil {
		t.Fatal(err)
	}
	return s
}

// client speaks raw JSON-RPC to a dock server over HTTP.
type client struct {
	t       testing.TB
	url     string
	headers http.Header
}

func newClient(t testing.TB, h http.Handler) *client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &client{t: t, url: ts.URL, headers: http.Header{}}
}

// legacy returns a client that sends MCP-Protocol-Version v.
func (c *client) legacy(v string) *client {
	h := c.headers.Clone()
	h.Set("MCP-Protocol-Version", v)
	return &client{t: c.t, url: c.url, headers: h}
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func (r reply) json(t testing.TB) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
	return m
}

func (c *client) do(method string, body string, headers ...string) reply {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header = c.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
			continue
		}
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
			continue
		}
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: data}
}

func (c *client) post(body string, headers ...string) reply {
	c.t.Helper()
	return c.do(http.MethodPost, body, headers...)
}

// rpc sends a request and returns its decoded response.
func (c *client) rpc(method string, params any, headers ...string) map[string]any {
	c.t.Helper()
	r := c.post(request(1, method, params), headers...)
	if r.status != http.StatusOK {
		c.t.Fatalf("%s: status %d: %s", method, r.status, r.body)
	}
	return r.json(c.t)
}

func request(id any, method string, params any) string {
	m := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	data, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func call(name string, args any) map[string]any {
	return map[string]any{"name": name, "arguments": args}
}

// result returns the result member, failing on an error response.
func result(t testing.TB, resp map[string]any) map[string]any {
	t.Helper()
	r, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", resp)
	}
	return r
}

func rpcError(t testing.TB, resp map[string]any) (int, string) {
	t.Helper()
	e, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("no error in %v", resp)
	}
	return int(e["code"].(float64)), e["message"].(string)
}

func text(t testing.TB, res map[string]any) string {
	t.Helper()
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content in %v", res)
	}
	return content[0].(map[string]any)["text"].(string)
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	data, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func modernMeta() map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    dock.Version20260728,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test", "version": "1"},
	}
}

// modern sends a 2026-07-28 request with the required headers.
func (c *client) modern(method string, params map[string]any, headers ...string) reply {
	c.t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	if _, ok := params["_meta"]; !ok {
		params["_meta"] = modernMeta()
	}
	hs := []string{"MCP-Protocol-Version", dock.Version20260728, "Mcp-Method", method}
	if name, ok := params["name"].(string); ok {
		hs = append(hs, "Mcp-Name", name)
	}
	return c.post(request(1, method, params), append(hs, headers...)...)
}

type sseEvent struct {
	event string
	data  map[string]any
}

func parseSSE(t testing.TB, body []byte) []sseEvent {
	t.Helper()
	var events []sseEvent
	for block := range bytes.SplitSeq(bytes.TrimSpace(body), []byte("\n\n")) {
		var e sseEvent
		for line := range strings.SplitSeq(string(block), "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				e.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &e.data); err != nil {
					t.Fatal(err)
				}
			}
		}
		events = append(events, e)
	}
	return events
}

var errBoom = errors.New("boom")

func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

type userKey struct{}

// userIdentity takes the principal's subject from the X-User header, set
// into the context by asUser, defaulting to alice.
type userIdentity struct{}

func (userIdentity) Principal(ctx context.Context) (dock.Principal, error) {
	if u, ok := ctx.Value(userKey{}).(string); ok && u != "" {
		return dock.Principal{Subject: u}, nil
	}
	return alice, nil
}

func (userIdentity) Context(ctx context.Context, p dock.Principal) context.Context {
	return context.WithValue(ctx, userKey{}, p.Subject)
}

func asUser(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, r.Header.Get("X-User"))))
	})
}
