package dock_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/dock"
	"github.com/luminyra/seal"
)

func TestInitializeNegotiatesVersion(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{Name: "hub", Title: "Hub", Version: "1.2.3",
		Description: "d", Instructions: "Use echo.", Icons: []dock.Icon{{Src: "https://x/i.png"}}}, echoTool()))
	for _, tc := range []struct{ requested, want string }{
		{dock.Version20250326, dock.Version20250326},
		{dock.Version20250618, dock.Version20250618},
		{dock.Version20251125, dock.Version20251125},
		{dock.Version20260728, dock.Version20251125}, // initialize selects legacy semantics
		{"2024-11-05", dock.Version20251125},
	} {
		res := result(t, c.rpc("initialize", map[string]any{"protocolVersion": tc.requested,
			"capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "c", "version": "1"}}))
		if res["protocolVersion"] != tc.want {
			t.Errorf("requested %s: got %v, want %s", tc.requested, res["protocolVersion"], tc.want)
		}
		info := res["serverInfo"].(map[string]any)
		if info["name"] != "hub" || info["version"] != "1.2.3" {
			t.Errorf("serverInfo = %v", info)
		}
		if _, ok := info["title"]; ok != (tc.want >= dock.Version20250618) {
			t.Errorf("%s: title present = %v", tc.want, ok)
		}
		if _, ok := info["icons"]; ok != (tc.want >= dock.Version20251125) {
			t.Errorf("%s: icons present = %v", tc.want, ok)
		}
		if res["instructions"] != "Use echo." {
			t.Errorf("instructions = %v", res["instructions"])
		}
		if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
			t.Errorf("capabilities = %v", res["capabilities"])
		}
	}
	code, _ := rpcError(t, c.rpc("initialize", map[string]any{}))
	if code != dock.CodeInvalidParams {
		t.Errorf("initialize without version: code %d", code)
	}
}

func TestStatelessLegacy(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}, echoTool()))
	// Without MCP-Protocol-Version a client is assumed to speak 2025-03-26,
	// which knows neither titles nor output schemas.
	tools := result(t, c.rpc("tools/list", nil))["tools"].([]any)
	if tool := tools[0].(map[string]any); tool["title"] != nil || tool["outputSchema"] != nil {
		t.Errorf("2025-03-26 tool = %v", tool)
	}
	tools = result(t, c.legacy(dock.Version20250618).rpc("tools/list", nil))["tools"].([]any)
	if tool := tools[0].(map[string]any); tool["title"] != "Echo" || tool["outputSchema"] == nil {
		t.Errorf("2025-06-18 tool = %v", tool)
	}
	if res := result(t, c.legacy(dock.Version20251125).rpc("ping", nil)); len(res) != 0 {
		t.Errorf("ping = %v", res)
	}
	for _, v := range []string{"1999-01-01", dock.Version20260728} {
		r := c.legacy(v).post(request(1, "tools/list", nil))
		if r.status != http.StatusBadRequest {
			t.Errorf("header %s: status %d", v, r.status)
		}
	}
	code, _ := rpcError(t, c.legacy(dock.Version20251125).rpc("resources/list", nil))
	if code != dock.CodeMethodNotFound {
		t.Errorf("unknown method code %d", code)
	}
}

func TestSessions(t *testing.T) {
	s := newServer(t, dock.Options{Identity: userIdentity{}, Sessions: dock.NewMemorySessions(0, 0)}, echoTool())
	c := newClient(t, asUser(s))
	r := c.post(request(1, "initialize", map[string]any{"protocolVersion": dock.Version20250618}))
	id := r.header.Get("Mcp-Session-Id")
	if r.status != http.StatusOK || len(id) != 52 {
		t.Fatalf("initialize: %d, session %q", r.status, id)
	}
	if r := c.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "Mcp-Session-Id", id); r.status != http.StatusAccepted {
		t.Errorf("initialized: %d", r.status)
	}
	if r := c.post(request(2, "tools/list", nil)); r.status != http.StatusBadRequest {
		t.Errorf("no session id: %d", r.status)
	}
	if r := c.post(request(2, "tools/list", nil), "Mcp-Session-Id", "nope"); r.status != http.StatusNotFound {
		t.Errorf("unknown session: %d", r.status)
	}
	if r := c.post(request(2, "tools/list", nil), "Mcp-Session-Id", id, "MCP-Protocol-Version", dock.Version20251125); r.status != http.StatusBadRequest {
		t.Errorf("version differing from session: %d", r.status)
	}
	res := result(t, c.rpc("tools/list", nil, "Mcp-Session-Id", id))
	if tool := res["tools"].([]any)[0].(map[string]any); tool["title"] != "Echo" {
		t.Errorf("session version not applied: %v", tool)
	}
	// Another principal cannot use the session.
	if r := c.post(request(2, "tools/list", nil), "Mcp-Session-Id", id, "X-User", "bob"); r.status != http.StatusNotFound {
		t.Errorf("foreign session: %d", r.status)
	}
	if r := c.do(http.MethodDelete, "", "Mcp-Session-Id", id, "X-User", "bob"); r.status != http.StatusNotFound {
		t.Errorf("foreign delete: %d", r.status)
	}
	if r := c.do(http.MethodDelete, ""); r.status != http.StatusBadRequest {
		t.Errorf("delete without id: %d", r.status)
	}
	if r := c.do(http.MethodDelete, "", "Mcp-Session-Id", id); r.status != http.StatusNoContent {
		t.Errorf("delete: %d", r.status)
	}
	if r := c.post(request(3, "tools/list", nil), "Mcp-Session-Id", id); r.status != http.StatusNotFound {
		t.Errorf("after delete: %d", r.status)
	}
	if r := c.do(http.MethodGet, ""); r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != "POST, DELETE" {
		t.Errorf("GET: %d %q", r.status, r.header.Get("Allow"))
	}
}

func TestMemorySessionsExpireAndEvict(t *testing.T) {
	ctx := t.Context()
	store := dock.NewMemorySessions(time.Hour, 2)
	now := time.Now()
	dock.SetSessionClock(store, func() time.Time { return now })
	for _, id := range []string{"a", "b", "c"} {
		if err := store.Create(ctx, dock.Session{ID: id, Created: now}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, _ := store.Get(ctx, "a"); ok {
		t.Error("oldest session not evicted")
	}
	if _, ok, _ := store.Get(ctx, "c"); !ok {
		t.Error("newest session missing")
	}
	now = now.Add(2 * time.Hour)
	if _, ok, _ := store.Get(ctx, "c"); ok {
		t.Error("expired session returned")
	}
	for i := range 10 {
		id := string(rune('d' + i))
		_ = store.Create(ctx, dock.Session{ID: id, Created: now})
		_ = store.Delete(ctx, id)
	}
	if _, ok, _ := store.Get(ctx, "m"); ok {
		t.Error("deleted session returned")
	}
}

// One subject replaces its own oldest session once it holds 100, rather
// than evicting other subjects' sessions from the shared limit.
func TestMemorySessionsPerSubject(t *testing.T) {
	ctx := t.Context()
	store := dock.NewMemorySessions(time.Hour, 150)
	for _, who := range []struct{ id, subject, tenant string }{{"bob", "bob", ""}, {"bob-t", "bob", "t"}} {
		if err := store.Create(ctx, dock.Session{ID: who.id, Subject: who.subject, Tenant: who.tenant, Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 200 {
		if err := store.Create(ctx, dock.Session{ID: fmt.Sprint("m", i), Subject: "mallory", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"bob", "bob-t", "m199", "m100"} {
		if _, ok, _ := store.Get(ctx, id); !ok {
			t.Errorf("session %s evicted", id)
		}
	}
	if _, ok, _ := store.Get(ctx, "m99"); ok {
		t.Error("subject kept more than 100 sessions")
	}
}

func TestStatelessDeleteAndGet(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}))
	for _, m := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		if r := c.do(m, ""); r.status != http.StatusMethodNotAllowed || r.header.Get("Allow") != "POST" {
			t.Errorf("%s: %d %q", m, r.status, r.header.Get("Allow"))
		}
	}
}

func TestModernRevision(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{Name: "hub", Instructions: "hi", ListTTL: 30 * time.Second}, echoTool()))
	r := c.modern("server/discover", nil)
	res := result(t, r.json(t))
	if res["resultType"] != "complete" || res["ttlMs"] != float64(30000) || res["cacheScope"] != "public" ||
		res["instructions"] != "hi" || len(res["supportedVersions"].([]any)) != 4 {
		t.Errorf("discover = %v", res)
	}
	if info := res["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any); info["name"] != "hub" {
		t.Errorf("serverInfo = %v", info)
	}
	res = result(t, c.modern("tools/list", nil).json(t))
	if res["resultType"] != "complete" || res["ttlMs"] != float64(30000) || res["cacheScope"] != "public" {
		t.Errorf("tools/list = %v", res)
	}
	r = c.modern("tools/call", call("echo", map[string]any{"text": "hi"}))
	res = result(t, r.json(t))
	if res["resultType"] != "complete" || res["isError"] != false || res["structuredContent"].(map[string]any)["text"] != "hi" {
		t.Errorf("tools/call = %v", res)
	}
	// Header mismatches.
	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{"version", []string{"MCP-Protocol-Version", dock.Version20251125}},
		{"missing version", []string{"MCP-Protocol-Version", ""}},
		{"method", []string{"Mcp-Method", "tools/list"}},
		{"name", []string{"Mcp-Name", "other"}},
	} {
		r := c.modern("tools/call", call("echo", map[string]any{"text": "hi"}), tc.headers...)
		if code, _ := rpcError(t, r.json(t)); r.status != http.StatusBadRequest || code != dock.CodeHeaderMismatch {
			t.Errorf("%s: %d %d", tc.name, r.status, code)
		}
	}
	// Base64-encoded header values.
	r = c.modern("tools/call", call("echo", map[string]any{"text": "hi"}), "Mcp-Name", "=?base64?ZWNobw==?=")
	if r.status != http.StatusOK {
		t.Errorf("base64 Mcp-Name: %d %s", r.status, r.body)
	}
	// Unsupported version and missing capabilities.
	meta := modernMeta()
	meta["io.modelcontextprotocol/protocolVersion"] = "2099-01-01"
	r = c.modern("tools/list", map[string]any{"_meta": meta})
	resp := r.json(t)
	if code, _ := rpcError(t, resp); r.status != http.StatusBadRequest || code != dock.CodeUnsupportedVersion {
		t.Errorf("unsupported version: %d %d", r.status, code)
	}
	if data := resp["error"].(map[string]any)["data"].(map[string]any); data["requested"] != "2099-01-01" {
		t.Errorf("data = %v", data)
	}
	meta = modernMeta()
	delete(meta, "io.modelcontextprotocol/clientCapabilities")
	r = c.modern("tools/list", map[string]any{"_meta": meta})
	if code, _ := rpcError(t, r.json(t)); r.status != http.StatusBadRequest || code != dock.CodeInvalidParams {
		t.Errorf("missing capabilities: %d %d", r.status, code)
	}
	// ping is gone in 2026-07-28; unknown methods answer 404.
	r = c.modern("ping", nil)
	if code, _ := rpcError(t, r.json(t)); r.status != http.StatusNotFound || code != dock.CodeMethodNotFound {
		t.Errorf("ping: %d %d", r.status, code)
	}
	// Notifications get 202.
	body := mustJSON(t, map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled",
		"params": map[string]any{"requestId": 9, "_meta": modernMeta()}})
	if r := c.post(body, "MCP-Protocol-Version", dock.Version20260728); r.status != http.StatusAccepted {
		t.Errorf("notification: %d", r.status)
	}
}

func TestModernListIsPrivateWithVisibility(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{ListTTL: -1,
		Visible: func(context.Context, dock.Principal, dock.Tool) bool { return true }}, echoTool()))
	res := result(t, c.modern("tools/list", nil).json(t))
	if res["cacheScope"] != "private" || res["ttlMs"] != float64(0) {
		t.Errorf("tools/list = %v", res)
	}
}

func TestTransportErrors(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{MaxBodyBytes: 64}, echoTool()))
	for _, tc := range []struct {
		name    string
		body    string
		headers []string
		status  int
		code    int
	}{
		{"parse error", `{"jsonrpc":`, nil, http.StatusBadRequest, dock.CodeParseError},
		{"empty body", ``, nil, http.StatusBadRequest, dock.CodeParseError},
		{"not an object", `42`, nil, http.StatusBadRequest, dock.CodeInvalidRequest},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, nil, http.StatusBadRequest, dock.CodeInvalidRequest},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, nil, http.StatusBadRequest, dock.CodeInvalidRequest},
		{"params array", `{"jsonrpc":"2.0","id":1,"method":"ping","params":[]}`, nil, http.StatusOK, dock.CodeInvalidParams},
		{"content type", `{}`, []string{"Content-Type", "text/plain"}, http.StatusUnsupportedMediaType, dock.CodeInvalidRequest},
		{"accept", `{}`, []string{"Accept", "text/html"}, http.StatusNotAcceptable, dock.CodeInvalidRequest},
		{"too large", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("x", 100) + `"}}`, nil, http.StatusRequestEntityTooLarge, dock.CodeInvalidRequest},
	} {
		r := c.post(tc.body, tc.headers...)
		if r.status != tc.status {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, r.status, tc.status, r.body)
			continue
		}
		if code, _ := rpcError(t, r.json(t)); code != tc.code {
			t.Errorf("%s: code %d, want %d", tc.name, code, tc.code)
		}
	}
	if r := c.post(`{"jsonrpc":"2.0","id":1,"result":{}}`); r.status != http.StatusAccepted {
		t.Errorf("response: %d", r.status)
	}
	// Without Accept, JSON is assumed.
	if r := c.post(request(1, "ping", nil), "Accept", ""); r.status != http.StatusOK {
		t.Errorf("no Accept: %d", r.status)
	}
}

func TestOriginAndHostChecks(t *testing.T) {
	s := newServer(t, dock.Options{}, echoTool())
	c := newClient(t, s)
	host := strings.TrimPrefix(c.url, "http://")
	for _, tc := range []struct {
		origin string
		status int
	}{
		{"", http.StatusOK},
		{"http://" + host, http.StatusOK},
		{"http://evil.example", http.StatusForbidden},
		{"null", http.StatusForbidden},
		{"http://" + host + "/path", http.StatusForbidden},
	} {
		r := c.post(request(1, "ping", nil), "Origin", tc.origin)
		if r.status != tc.status {
			t.Errorf("origin %q: %d, want %d", tc.origin, r.status, tc.status)
		}
	}
	// DNS rebinding: a loopback server only answers loopback host names.
	r := c.post(request(1, "ping", nil), "Host", "evil.example:80")
	if r.status != http.StatusForbidden {
		t.Errorf("rebinding host: %d", r.status)
	}
	if code, _ := rpcError(t, r.json(t)); code != dock.CodeInvalidRequest {
		t.Errorf("rebinding code %d", code)
	}
	for _, h := range []string{"localhost", "app.localhost:1", "[::1]:8080"} {
		if r := c.post(request(1, "ping", nil), "Host", h); r.status != http.StatusOK {
			t.Errorf("host %s: %d", h, r.status)
		}
	}

	s = newServer(t, dock.Options{AllowedOrigins: []string{"https://App.example"}, AllowedHosts: []string{"mcp.example"}})
	c = newClient(t, s)
	if r := c.post(request(1, "ping", nil), "Host", "mcp.example", "Origin", "https://app.example"); r.status != http.StatusOK {
		t.Errorf("allowed origin: %d", r.status)
	}
	if r := c.post(request(1, "ping", nil), "Host", "mcp.example", "Origin", "https://mcp.example"); r.status != http.StatusForbidden {
		t.Errorf("same origin outside the list: %d", r.status)
	}
	if r := c.post(request(1, "ping", nil), "Host", "other.example"); r.status != http.StatusForbidden {
		t.Errorf("host outside the list: %d", r.status)
	}
	if _, err := dock.NewServer(dock.Options{AllowedOrigins: []string{"app.example"}}); err == nil {
		t.Error("invalid origin accepted")
	}
}

func TestBatch(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}, echoTool()))
	batch := "[" + request(1, "ping", nil) + "," + request(2, "tools/call", call("echo", map[string]any{"text": "x"})) +
		`,{"jsonrpc":"2.0","method":"notifications/initialized"},42,` +
		request(3, "initialize", map[string]any{"protocolVersion": dock.Version20250326}) + "]"
	r := c.post(batch) // no MCP-Protocol-Version: 2025-03-26, which allows batches
	if r.status != http.StatusOK {
		t.Fatalf("batch: %d %s", r.status, r.body)
	}
	var out []map[string]any
	if err := jsonUnmarshal(r.body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 4 {
		t.Fatalf("batch responses = %v", out)
	}
	if out[0]["id"] != float64(1) || out[1]["id"] != float64(2) || out[2]["id"] != nil || out[3]["id"] != float64(3) {
		t.Errorf("batch order = %v", out)
	}
	if _, ok := out[3]["error"]; !ok {
		t.Errorf("batched initialize accepted: %v", out[3])
	}
	if r := c.post(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`); r.status != http.StatusAccepted {
		t.Errorf("notification batch: %d", r.status)
	}
	if r := c.post(`[]`); r.status != http.StatusBadRequest {
		t.Errorf("empty batch: %d", r.status)
	}
	if r := c.post(`[1,`); r.status != http.StatusBadRequest {
		t.Errorf("malformed batch: %d", r.status)
	}
	for _, v := range []string{dock.Version20250618, dock.Version20251125} {
		r := c.legacy(v).post("[" + request(1, "ping", nil) + "]")
		if code, _ := rpcError(t, r.json(t)); r.status != http.StatusBadRequest || code != dock.CodeInvalidRequest {
			t.Errorf("%s batch: %d %d", v, r.status, code)
		}
	}
	if r := c.legacy("bogus").post("[" + request(1, "ping", nil) + "]"); r.status != http.StatusBadRequest {
		t.Errorf("batch with bad version: %d", r.status)
	}
}

func TestSSEProgress(t *testing.T) {
	slow := dock.NewTool("slow", dock.Spec{Input: dock.Object()}, func(ctx context.Context, _ struct{}) (string, error) {
		for i := 1; i <= 3; i++ {
			dock.Progress(ctx, float64(i), 3, "step")
		}
		dock.Progress(ctx, 2, 3, "backwards") // dropped: progress must increase
		return "done", nil
	})
	c := newClient(t, newServer(t, dock.Options{}, slow))
	params := map[string]any{"name": "slow", "arguments": map[string]any{}, "_meta": map[string]any{"progressToken": "p1"}}
	for _, v := range []string{dock.Version20251125, dock.Version20260728} {
		var r reply
		if v == dock.Version20260728 {
			params["_meta"].(map[string]any)["io.modelcontextprotocol/protocolVersion"] = v
			params["_meta"].(map[string]any)["io.modelcontextprotocol/clientCapabilities"] = map[string]any{}
			r = c.modern("tools/call", params)
		} else {
			r = c.legacy(v).post(request(7, "tools/call", params))
		}
		if ct := r.header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("%s: content type %q: %s", v, ct, r.body)
		}
		events := parseSSE(t, r.body)
		if len(events) != 4 {
			t.Fatalf("%s: events = %v", v, events)
		}
		for i, e := range events[:3] {
			p := e.data["params"].(map[string]any)
			if e.event != "message" || e.data["method"] != "notifications/progress" || p["progressToken"] != "p1" ||
				p["progress"] != float64(i+1) || p["total"] != float64(3) || p["message"] != "step" {
				t.Errorf("%s: event %d = %v", v, i, e)
			}
		}
		if text(t, result(t, events[3].data)) != "done" {
			t.Errorf("%s: final = %v", v, events[3].data)
		}
	}
	// A client that accepts only JSON gets the result without progress.
	params = map[string]any{"name": "slow", "_meta": map[string]any{"progressToken": 5}}
	r := c.legacy(dock.Version20251125).post(request(8, "tools/call", params), "Accept", "application/json")
	if r.header.Get("Content-Type") != "application/json" || text(t, result(t, r.json(t))) != "done" {
		t.Errorf("JSON-only: %s", r.body)
	}
	// A client that accepts only event streams gets one even without
	// progress.
	r = c.legacy(dock.Version20251125).post(request(9, "tools/list", nil), "Accept", "text/event-stream")
	if events := parseSSE(t, r.body); r.header.Get("Content-Type") != "text/event-stream" || len(events) != 1 {
		t.Errorf("SSE-only: %s", r.body)
	}
}

func TestSealIdentity(t *testing.T) {
	var seen dock.Principal
	whoami := dock.NewTool("whoami", dock.Spec{Input: dock.Object()}, func(ctx context.Context, _ struct{}) (string, error) {
		seen, _ = dock.PrincipalFrom(ctx)
		if err := seal.RequireScopes(ctx, "orders:read"); err != nil {
			return "", err
		}
		return "ok", nil
	})
	s := newServer(t, dock.Options{Identity: dock.Seal}, whoami)
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			s.ServeHTTP(w, r)
			return
		}
		ctx := seal.WithClaims(r.Context(), &seal.Claims{Subject: "u1", Tenant: "t", Scopes: []string{"orders:read"}})
		s.ServeHTTP(w, r.WithContext(ctx))
	})
	c := newClient(t, authed)
	if r := c.post(request(1, "ping", nil)); r.status != http.StatusUnauthorized {
		t.Errorf("without claims: %d", r.status)
	}
	res := result(t, c.rpc("tools/call", call("whoami", nil), "Authorization", "Bearer x"))
	if text(t, res) != "ok" || seen.Subject != "u1" || seen.Tenant != "t" || !seen.HasScopes("orders:read") || seen.HasScopes("x") {
		t.Errorf("result %v, principal %+v", res, seen)
	}
	// Execute rebuilds seal claims from the principal.
	c2, err := dock.NewCall("whoami", nil, dock.Principal{Subject: "u2", Scopes: []string{"orders:read"}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Execute(t.Context(), c2)
	if err != nil || out.IsError || seen.Subject != "u2" {
		t.Errorf("Execute = %+v, %v, principal %+v", out, err, seen)
	}
}

func TestIdentityFailure(t *testing.T) {
	s := newServer(t, dock.Options{Identity: failingIdentity{}})
	r := newClient(t, s).post(request(1, "ping", nil))
	if r.status != http.StatusInternalServerError {
		t.Errorf("identity failure: %d", r.status)
	}
	s = newServer(t, dock.Options{Identity: failingIdentity{}, Sessions: dock.NewMemorySessions(0, 0)})
	if r := newClient(t, s).do(http.MethodDelete, "", "Mcp-Session-Id", "x"); r.status != http.StatusInternalServerError {
		t.Errorf("identity failure on delete: %d", r.status)
	}
}

type failingIdentity struct{}

func (failingIdentity) Principal(context.Context) (dock.Principal, error) {
	return dock.Principal{}, errBoom
}
func (failingIdentity) Context(ctx context.Context, _ dock.Principal) context.Context {
	return ctx
}

type failingSessions struct{ get, create, del error }

func (f failingSessions) Create(context.Context, dock.Session) error { return f.create }
func (f failingSessions) Get(_ context.Context, id string) (dock.Session, bool, error) {
	return dock.Session{ID: id, Subject: alice.Subject, Tenant: alice.Tenant, Version: dock.Version20251125}, true, f.get
}
func (f failingSessions) Delete(context.Context, string) error { return f.del }

func TestSessionStoreFailures(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{Sessions: failingSessions{create: errBoom}}))
	if r := c.post(request(1, "initialize", map[string]any{"protocolVersion": dock.Version20251125})); r.status != http.StatusInternalServerError {
		t.Errorf("create failure: %d", r.status)
	}
	c = newClient(t, newServer(t, dock.Options{Sessions: failingSessions{get: errBoom}}))
	if r := c.post(request(1, "ping", nil), "Mcp-Session-Id", "x"); r.status != http.StatusInternalServerError {
		t.Errorf("get failure: %d", r.status)
	}
	c = newClient(t, newServer(t, dock.Options{Sessions: failingSessions{del: errBoom}}))
	if r := c.do(http.MethodDelete, "", "Mcp-Session-Id", "x"); r.status != http.StatusInternalServerError {
		t.Errorf("delete failure: %d", r.status)
	}
	if r := c.post(request(1, "ping", nil), "Mcp-Session-Id", "x"); r.status != http.StatusOK {
		t.Errorf("session ok: %d %s", r.status, r.body)
	}
}

func TestInitializeInvalidParams(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}))
	r := c.post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":[1]}`)
	if code, _ := rpcError(t, r.json(t)); code != dock.CodeInvalidParams {
		t.Errorf("initialize with array params: %d", code)
	}
}

func TestHandlerWithoutLoopbackConn(t *testing.T) {
	// A request served without a connection, as in a unit test or behind a
	// custom listener, skips the loopback host check.
	s := newServer(t, dock.Options{})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://evil.example/", strings.NewReader(request(1, "ping", nil)))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
}

func TestInvalidUTF8Output(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}, invalidUTF8Tools()...)).legacy(dock.Version20250618)
	if res := result(t, c.rpc("tools/call", call("bad_text", nil))); text(t, res) != "caf\uFFFD" {
		t.Errorf("text = %v", res)
	}
	if code, _ := rpcError(t, c.rpc("tools/call", call("bad_structured", nil))); code != dock.CodeInternalError {
		t.Errorf("structured code %d", code)
	}
}

// A batch holds at most 100 messages and runs at most 8 of its requests at
// once, so that one body cannot start thousands of tool calls.
func TestBatchLimits(t *testing.T) {
	var active, peak atomic.Int32
	full := make(chan struct{})
	var once sync.Once
	limit := func(next dock.Handler) dock.Handler {
		return func(ctx context.Context, inv *dock.Invocation) (*dock.Result, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			if n == 8 {
				once.Do(func() { close(full) })
			}
			select {
			case <-full:
			case <-time.After(5 * time.Second):
			}
			return next(ctx, inv)
		}
	}
	c := newClient(t, newServer(t, dock.Options{Middleware: []dock.Middleware{limit}}, echoTool()))
	var msgs []string
	for i := range 20 {
		msgs = append(msgs, request(i, "tools/call", call("echo", map[string]any{"text": "x"})))
	}
	r := c.post("[" + strings.Join(msgs, ",") + "]")
	var out []map[string]any
	if err := jsonUnmarshal(r.body, &out); err != nil || len(out) != 20 {
		t.Fatalf("batch: %d %s %v", r.status, r.body, err)
	}
	if p := peak.Load(); p != 8 {
		t.Errorf("peak concurrency %d, want 8", p)
	}
	for len(msgs) <= 100 {
		msgs = append(msgs, request(len(msgs), "ping", nil))
	}
	r = c.post("[" + strings.Join(msgs, ",") + "]")
	if code, _ := rpcError(t, r.json(t)); r.status != http.StatusBadRequest || code != dock.CodeInvalidRequest {
		t.Errorf("batch of %d: %d %d", len(msgs), r.status, code)
	}
}
