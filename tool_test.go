package dock_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luminyra/dock"
	"github.com/luminyra/errs"
	"github.com/luminyra/veto"
)

func TestCallSuccess(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}, echoTool())).legacy(dock.Version20251125)
	res := result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "hi", "count": 2})))
	if res["isError"] != false || text(t, res) != `{"text":"hi","count":2}` {
		t.Errorf("result = %v", res)
	}
	if sc := res["structuredContent"].(map[string]any); sc["text"] != "hi" || sc["count"] != float64(2) {
		t.Errorf("structuredContent = %v", sc)
	}
	// 2025-03-26 clients do not receive structured content.
	res = result(t, c.legacy(dock.Version20250326).rpc("tools/call", call("echo", map[string]any{"text": "hi"})))
	if _, ok := res["structuredContent"]; ok {
		t.Errorf("2025-03-26 result = %v", res)
	}
}

func TestOutputKinds(t *testing.T) {
	tools := []dock.Tool{
		dock.NewTool("str", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) { return "plain", nil }),
		dock.NewTool("num", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (int, error) { return 7, nil }),
		dock.NewTool("res", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (dock.Result, error) {
			return dock.Result{Content: []dock.Content{dock.Image([]byte{1, 2}, "image/png"), dock.Audio([]byte{3}, "audio/wav")}}, nil
		}),
		dock.NewTool("resptr", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (*dock.Result, error) { return nil, nil }),
		dock.NewTool("badout", dock.Spec{Input: dock.Object(), Output: dock.Object()}, func(context.Context, struct{}) (string, error) { return "x", nil }),
		dock.NewTool("unencodable", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (chan int, error) { return nil, nil }),
	}
	c := newClient(t, newServer(t, dock.Options{}, tools...)).legacy(dock.Version20251125)
	if res := result(t, c.rpc("tools/call", call("str", nil))); text(t, res) != "plain" || res["structuredContent"] != nil {
		t.Errorf("str = %v", res)
	}
	if res := result(t, c.rpc("tools/call", call("num", nil))); text(t, res) != "7" || res["structuredContent"] != nil {
		t.Errorf("num = %v", res)
	}
	res := result(t, c.rpc("tools/call", call("res", nil)))
	content := res["content"].([]any)
	if img := content[0].(map[string]any); img["type"] != "image" || img["data"] != "AQI=" || img["mimeType"] != "image/png" {
		t.Errorf("image = %v", img)
	}
	if res := result(t, c.rpc("tools/call", call("resptr", nil))); len(res["content"].([]any)) != 0 {
		t.Errorf("nil *Result = %v", res)
	}
	for _, name := range []string{"badout", "unencodable"} {
		if res := result(t, c.rpc("tools/call", call(name, nil))); res["isError"] != true {
			t.Errorf("%s = %v", name, res)
		}
	}
}

func TestInvalidArguments(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{}, echoTool())).legacy(dock.Version20251125)
	// Validation failures are tool errors that the model can read.
	res := result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "", "count": 11})))
	sc := res["structuredContent"].(map[string]any)
	vs := sc["violations"].([]any)
	if res["isError"] != true || sc["error"] != "invalid_arguments" || len(vs) != 2 ||
		vs[0].(map[string]any)["reason"] != "REQUIRED" || vs[1].(map[string]any)["field"] != "count" {
		t.Errorf("validation = %v", res)
	}
	for _, args := range []any{
		map[string]any{"text": "hi", "extra": 1}, // unknown member
		map[string]any{"text": 5},                // wrong type
	} {
		res := result(t, c.rpc("tools/call", call("echo", args)))
		if res["isError"] != true || !strings.HasPrefix(text(t, res), `{"error":"invalid_arguments"`) {
			t.Errorf("%v = %v", args, res)
		}
	}
	// Malformed requests are protocol errors.
	for _, params := range []any{
		map[string]any{"arguments": map[string]any{}},
		map[string]any{"name": "echo", "arguments": []any{}},
		map[string]any{"name": 5},
		nil,
	} {
		if code, _ := rpcError(t, c.rpc("tools/call", params)); code != dock.CodeInvalidParams {
			t.Errorf("%v: code %d", params, code)
		}
	}
	// AllowUnknown ignores undeclared members.
	lenient := dock.NewTool("lenient", dock.Spec{Input: dock.Object(), AllowUnknown: true},
		func(context.Context, struct{}) (string, error) { return "ok", nil })
	c = newClient(t, newServer(t, dock.Options{}, lenient))
	if res := result(t, c.rpc("tools/call", call("lenient", map[string]any{"x": 1}))); text(t, res) != "ok" {
		t.Errorf("lenient = %v", res)
	}
}

type ptrIn struct{ N int }

func (p *ptrIn) Validate() error { return veto.Field("N", p.N, veto.Min(1)) }

func TestPointerValidate(t *testing.T) {
	byPtr := dock.NewTool("byptr", dock.Spec{Input: dock.Object()}, func(_ context.Context, in ptrIn) (int, error) { return in.N, nil })
	ptrType := dock.NewTool("ptrtype", dock.Spec{Input: dock.Object()}, func(_ context.Context, in *ptrIn) (int, error) { return in.N, nil })
	c := newClient(t, newServer(t, dock.Options{}, byPtr, ptrType))
	for _, name := range []string{"byptr", "ptrtype"} {
		if res := result(t, c.rpc("tools/call", call(name, map[string]any{"N": 0}))); res["isError"] != true {
			t.Errorf("%s accepted N=0: %v", name, res)
		}
		if res := result(t, c.rpc("tools/call", call(name, map[string]any{"N": 2}))); text(t, res) != "2" {
			t.Errorf("%s = %v", name, res)
		}
	}
}

func TestUnknownAndHiddenTools(t *testing.T) {
	secret := dock.NewTool("secret", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		return "classified", nil
	})
	c := newClient(t, newServer(t, dock.Options{
		Visible: func(_ context.Context, p dock.Principal, tool dock.Tool) bool { return tool.Name() != "secret" },
	}, echoTool(), secret))
	tools := result(t, c.rpc("tools/list", nil))["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "echo" {
		t.Errorf("tools = %v", tools)
	}
	unknown := c.post(request(1, "tools/call", call("nope", nil)))
	hidden := c.post(request(1, "tools/call", call("secret", nil)))
	if strings.Replace(string(hidden.body), "secret", "nope", 1) != string(unknown.body) || hidden.status != unknown.status {
		t.Errorf("hidden %d %s differs from unknown %d %s", hidden.status, hidden.body, unknown.status, unknown.body)
	}
	if code, msg := rpcError(t, unknown.json(t)); code != dock.CodeInvalidParams || msg != "Unknown tool: nope" {
		t.Errorf("unknown = %d %q", code, msg)
	}
}

func TestPagination(t *testing.T) {
	var tools []dock.Tool
	for i := range 7 {
		tools = append(tools, dock.NewTool(fmt.Sprintf("t%d", i), dock.Spec{Input: dock.Object()},
			func(context.Context, struct{}) (string, error) { return "", nil }))
	}
	s := newServer(t, dock.Options{PageSize: 2,
		Visible: func(_ context.Context, _ dock.Principal, tool dock.Tool) bool { return tool.Name() != "t3" }}, tools...)
	c := newClient(t, s)
	var names []string
	params := map[string]any{}
	for range 10 {
		res := result(t, c.rpc("tools/list", params))
		for _, tool := range res["tools"].([]any) {
			names = append(names, tool.(map[string]any)["name"].(string))
		}
		next, _ := res["nextCursor"].(string)
		if next == "" {
			break
		}
		params = map[string]any{"cursor": next}
		if len(names) == 2 { // tools added between pages appear in order
			_ = s.Add(dock.NewTool("t1a", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) { return "", nil }))
		}
	}
	want := []string{"t0", "t1", "t1a", "t2", "t4", "t5", "t6"}
	if !slices.Equal(names, want) {
		t.Errorf("pages = %v, want %v", names, want)
	}
	for _, cursor := range []any{"!!", base64.RawURLEncoding.EncodeToString([]byte{0xff}), strings.Repeat("A", 400), 5} {
		if code, _ := rpcError(t, c.rpc("tools/list", map[string]any{"cursor": cursor})); code != dock.CodeInvalidParams {
			t.Errorf("cursor %v: code %d", cursor, code)
		}
	}
	if res := result(t, c.rpc("tools/list", map[string]any{"cursor": ""})); len(res["tools"].([]any)) != 2 {
		t.Errorf("empty cursor = %v", res)
	}
}

func TestDeny(t *testing.T) {
	var ran atomic.Bool
	tool := dock.NewTool("drop", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		ran.Store(true)
		return "", nil
	})
	var events []dock.Event
	var mu sync.Mutex
	c := newClient(t, newServer(t, dock.Options{
		Authorize: func(_ context.Context, _ dock.Tool, call dock.Call) (dock.Decision, error) {
			if call.Principal.HasScopes("admin") {
				return dock.Decision{}, nil
			}
			return dock.Decision{Effect: dock.Deny, Reason: "only admins drop tables"}, nil
		},
		Observer: func(_ context.Context, e dock.Event) { mu.Lock(); events = append(events, e); mu.Unlock() },
	}, tool))
	res := result(t, c.rpc("tools/call", call("drop", nil)))
	if res["isError"] != true || text(t, res) != "The call to drop was denied: only admins drop tables" || ran.Load() {
		t.Errorf("deny = %v, ran %v", res, ran.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].Outcome != dock.OutcomeDenied || events[0].Reason != "only admins drop tables" ||
		events[0].Principal.Subject != "alice" || events[0].Digest == "" {
		t.Errorf("events = %+v", events)
	}
}

func TestAuthorizeError(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{
		Authorize: func(context.Context, dock.Tool, dock.Call) (dock.Decision, error) { return dock.Decision{}, errBoom },
	}, echoTool()))
	if code, _ := rpcError(t, c.rpc("tools/call", call("echo", map[string]any{"text": "x"}))); code != dock.CodeInternalError {
		t.Errorf("code %d", code)
	}
}

// approvals is an in-memory approval store keyed by principal and digest,
// as an application would build on its database.
type approvals struct {
	mu      sync.Mutex
	tickets map[string]*dock.Ticket
	calls   map[string]dock.Call
	state   dock.TicketState // state of new tickets
	err     error
}

func newApprovals() *approvals {
	return &approvals{tickets: map[string]*dock.Ticket{}, calls: map[string]dock.Call{}}
}

func (a *approvals) Request(_ context.Context, call dock.Call) (dock.Ticket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return dock.Ticket{}, a.err
	}
	key := call.Principal.Subject + "/" + call.Digest
	if t, ok := a.tickets[key]; ok {
		return *t, nil
	}
	t := &dock.Ticket{ID: fmt.Sprintf("tk%d", len(a.tickets)+1), State: a.state, Reason: "approver said no"}
	a.tickets[key] = t
	a.calls[t.ID] = call
	return *t, nil
}

// approve runs the stored call once and records the result.
func (a *approvals) approve(ctx context.Context, s *dock.Server, id string) (*dock.Result, error) {
	a.mu.Lock()
	call := a.calls[id]
	a.mu.Unlock()
	res, err := s.Execute(ctx, call)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.tickets {
		if t.ID == id {
			t.State, t.Result = dock.TicketDone, res
		}
	}
	return res, nil
}

type transfer struct {
	To     string `json:"to"`
	Amount int64  `json:"amount"`
}

func TestNeedsApprovalThenExecuteOnce(t *testing.T) {
	var runs atomic.Int32
	var approvedInHandler atomic.Bool
	tool := dock.NewTool("transfer", dock.Spec{Input: dock.Object(
		dock.Required("to", dock.String()), dock.Required("amount", dock.Integer()))},
		func(ctx context.Context, in transfer) (string, error) {
			runs.Add(1)
			_, approved, _ := dock.CallFrom(ctx)
			approvedInHandler.Store(approved)
			return fmt.Sprintf("sent %d to %s", in.Amount, in.To), nil
		})
	store := newApprovals()
	var events []dock.Event
	var mu sync.Mutex
	s := newServer(t, dock.Options{
		Approvals: store,
		Authorize: func(_ context.Context, _ dock.Tool, call dock.Call) (dock.Decision, error) {
			return dock.Decision{Effect: dock.NeedsApproval, Reason: "transfers need the owner's approval"}, nil
		},
		Observer: func(_ context.Context, e dock.Event) { mu.Lock(); events = append(events, e); mu.Unlock() },
	}, tool)
	c := newClient(t, s).legacy(dock.Version20251125)
	args := map[string]any{"to": "bob", "amount": 12345678901234567}
	res := result(t, c.rpc("tools/call", call("transfer", args)))
	sc := res["structuredContent"].(map[string]any)
	if res["isError"] != false || sc["status"] != "pending_approval" || sc["ticket"] != "tk1" || sc["tool"] != "transfer" ||
		sc["reason"] != "transfers need the owner's approval" || !strings.Contains(sc["message"].(string), "tk1") {
		t.Errorf("pending = %v", res)
	}
	// The same call asked again, with members reordered, finds the ticket.
	res = result(t, c.post(request(2, "tools/call", map[string]any{"name": "transfer",
		"arguments": map[string]any{"amount": 12345678901234567, "to": "bob"}})).json(t))
	if res["structuredContent"].(map[string]any)["ticket"] != "tk1" || len(store.tickets) != 1 {
		t.Errorf("re-request = %v, tickets %d", res, len(store.tickets))
	}
	if runs.Load() != 0 {
		t.Fatal("ran before approval")
	}
	stored := store.calls["tk1"]
	if string(stored.Arguments) != `{"amount":12345678901234567,"to":"bob"}` || stored.Principal.Subject != "alice" ||
		stored.Reason != "transfers need the owner's approval" || stored.Digest != dock.Digest("transfer", stored.Arguments) {
		t.Errorf("stored call = %+v", stored)
	}
	out, err := store.approve(t.Context(), s, "tk1")
	if err != nil || text(t, resultMap(t, out)) != "sent 12345678901234567 to bob" || !approvedInHandler.Load() {
		t.Fatalf("approve = %+v, %v", out, err)
	}
	// Asked again after it ran: the stored result, without running it again.
	res = result(t, c.rpc("tools/call", call("transfer", args)))
	if text(t, res) != "sent 12345678901234567 to bob" || runs.Load() != 1 {
		t.Errorf("replay = %v, runs %d", res, runs.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	outcomes := []dock.Outcome{}
	for _, e := range events {
		outcomes = append(outcomes, e.Outcome)
	}
	if !slices.Equal(outcomes, []dock.Outcome{dock.OutcomePending, dock.OutcomePending, dock.OutcomeOK, dock.OutcomeReplayed}) ||
		!events[2].Approved || events[0].Ticket != "tk1" {
		t.Errorf("outcomes = %v", outcomes)
	}
}

func resultMap(t testing.TB, r *dock.Result) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := jsonUnmarshal([]byte(mustJSON(t, r)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTicketStates(t *testing.T) {
	var runs atomic.Int32
	tool := dock.NewTool("act", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		runs.Add(1)
		return "acted", nil
	})
	needs := func(context.Context, dock.Tool, dock.Call) (dock.Decision, error) {
		return dock.Decision{Effect: dock.NeedsApproval, Reason: "ask"}, nil
	}
	for _, tc := range []struct {
		state   dock.TicketState
		err     error
		isError bool
		text    string
		code    int
	}{
		{state: dock.TicketApproved, text: "acted"},
		{state: dock.TicketDenied, isError: true, text: "The call to act was denied: approver said no"},
		{state: dock.TicketDone, text: "The call to act already ran after approval (ticket tk1)."},
		{state: "weird", code: dock.CodeInternalError},
		{err: errBoom, code: dock.CodeInternalError},
	} {
		store := newApprovals()
		store.state, store.err = tc.state, tc.err
		c := newClient(t, newServer(t, dock.Options{Approvals: store, Authorize: needs}, tool))
		resp := c.rpc("tools/call", call("act", nil))
		if tc.code != 0 {
			if code, _ := rpcError(t, resp); code != tc.code {
				t.Errorf("%s: code %d", tc.state, code)
			}
			continue
		}
		res := result(t, resp)
		if res["isError"] != tc.isError || text(t, res) != tc.text {
			t.Errorf("%s: %v", tc.state, res)
		}
	}
	if runs.Load() != 1 {
		t.Errorf("runs = %d", runs.Load())
	}
	// Without an approval store, needing approval is a refusal.
	c := newClient(t, newServer(t, dock.Options{Authorize: needs}, tool))
	if res := result(t, c.rpc("tools/call", call("act", nil))); res["isError"] != true || text(t, res) != "The call to act was denied: ask" {
		t.Errorf("no store = %v", res)
	}
}

type renameIn struct {
	Agent string `json:"agent"`
}

func TestHandlerRequiresApproval(t *testing.T) {
	var runs atomic.Int32
	tool := dock.NewTool("remove_agent", dock.Spec{Input: dock.Object(dock.Required("agent", dock.String()))},
		func(ctx context.Context, in renameIn) (string, error) {
			if _, approved, _ := dock.CallFrom(ctx); !approved {
				// Resolve the name to an ID so a rename cannot redirect the
				// approved call.
				return "", dock.RequireApprovalWith("removing an agent needs its owner", renameIn{Agent: "id-" + in.Agent})
			}
			runs.Add(1)
			return "removed " + in.Agent, nil
		})
	store := newApprovals()
	s := newServer(t, dock.Options{Approvals: store, PendingText: func(tk dock.Ticket, c dock.Call) string {
		return "wait for " + tk.ID
	}}, tool)
	c := newClient(t, s).legacy(dock.Version20251125)
	res := result(t, c.rpc("tools/call", call("remove_agent", map[string]any{"agent": "pm"})))
	if sc := res["structuredContent"].(map[string]any); sc["message"] != "wait for tk1" {
		t.Errorf("pending = %v", res)
	}
	if got := string(store.calls["tk1"].Arguments); got != `{"agent":"id-pm"}` {
		t.Errorf("stored arguments = %s", got)
	}
	out, err := store.approve(t.Context(), s, "tk1")
	if err != nil || text(t, resultMap(t, out)) != "removed id-pm" || runs.Load() != 1 {
		t.Errorf("approve = %+v, %v", out, err)
	}

	// A handler that asks again after approval gets a tool error.
	again := dock.NewTool("again", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		return "", dock.RequireApproval("always")
	})
	s = newServer(t, dock.Options{}, again)
	call, _ := dock.NewCall("again", []byte(`{}`), alice)
	if res, err := s.Execute(t.Context(), call); err != nil || !res.IsError {
		t.Errorf("approval loop = %+v, %v", res, err)
	}
	// Replacement arguments must be valid arguments of the tool.
	bad := dock.NewTool("bad", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		return "", dock.RequireApprovalWith("x", map[string]any{"unknown": 1})
	})
	unencodable := dock.NewTool("unencodable", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		return "", dock.RequireApprovalWith("x", make(chan int))
	})
	c = newClient(t, newServer(t, dock.Options{Approvals: newApprovals()}, bad, unencodable))
	for _, name := range []string{"bad", "unencodable"} {
		if code, _ := rpcError(t, c.rpc("tools/call", map[string]any{"name": name})); code != dock.CodeInternalError {
			t.Errorf("%s: code %d", name, code)
		}
	}
}

func TestExecuteChecks(t *testing.T) {
	s := newServer(t, dock.Options{Visible: func(_ context.Context, p dock.Principal, _ dock.Tool) bool { return p.Subject == "alice" }}, echoTool())
	call, err := dock.NewCall("echo", []byte(`{"text":"x"}`), alice)
	if err != nil {
		t.Fatal(err)
	}
	tampered := call
	tampered.Arguments = []byte(`{"text":"y"}`)
	if _, err := s.Execute(t.Context(), tampered); !errors.Is(err, dock.ErrInvalidCall) {
		t.Errorf("tampered: %v", err)
	}
	badArgs := call
	badArgs.Arguments = []byte(`[1]`)
	if _, err := s.Execute(t.Context(), badArgs); !errors.Is(err, dock.ErrInvalidCall) {
		t.Errorf("array arguments: %v", err)
	}
	other := call
	other.Principal = dock.Principal{Subject: "mallory"}
	if _, err := s.Execute(t.Context(), other); !errors.Is(err, dock.ErrUnknownTool) {
		t.Errorf("hidden tool: %v", err)
	}
	invalid, _ := dock.NewCall("echo", []byte(`{"text":""}`), alice)
	if res, err := s.Execute(t.Context(), invalid); err != nil || !res.IsError {
		t.Errorf("invalid arguments: %+v, %v", res, err)
	}
	// Execute canonicalizes what it is given.
	loose := call
	loose.Arguments = []byte(` { "text" : "x" } `)
	if res, err := s.Execute(t.Context(), loose); err != nil || res.IsError {
		t.Errorf("non-canonical arguments: %+v, %v", res, err)
	}
}

func TestCanonicalize(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{``, `{}`},
		{`null`, `{}`},
		{`{"b":1,"a":[1.0,"é"],"c":{"y":true,"x":null}}`, `{"a":[1,"é"],"b":1,"c":{"x":null,"y":true}}`},
		{`{"id":123456789012345678901234567890}`, `{"id":123456789012345678901234567890}`},
		{`{"f":1e2}`, `{"f":100}`},
	} {
		got, err := dock.Canonicalize([]byte(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("Canonicalize(%s) = %s, %v; want %s", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{`[1]`, `"x"`, `{"a":1,"a":2}`, `{`} {
		if _, err := dock.Canonicalize([]byte(in)); !errors.Is(err, dock.ErrInvalidCall) {
			t.Errorf("Canonicalize(%s) error = %v", in, err)
		}
	}
	if dock.Digest("a", []byte("b")) == dock.Digest("ab", nil) {
		t.Error("digest does not separate tool and arguments")
	}
}

func TestTimeout(t *testing.T) {
	slow := dock.NewTool("slow", dock.Spec{Input: dock.Object(), Timeout: 20 * time.Millisecond},
		func(ctx context.Context, _ struct{}) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
	late := dock.NewTool("late", dock.Spec{Input: dock.Object(), Timeout: 10 * time.Millisecond},
		func(ctx context.Context, _ struct{}) (string, error) {
			<-ctx.Done()
			return "finished anyway", nil // a result after the deadline still counts
		})
	unbounded := dock.NewTool("unbounded", dock.Spec{Input: dock.Object(), Timeout: -1},
		func(ctx context.Context, _ struct{}) (bool, error) {
			_, ok := ctx.Deadline()
			return ok, nil
		})
	var outcome dock.Outcome
	c := newClient(t, newServer(t, dock.Options{Observer: func(_ context.Context, e dock.Event) { outcome = e.Outcome }}, slow, late, unbounded))
	res := result(t, c.rpc("tools/call", call("slow", nil)))
	if res["isError"] != true || text(t, res) != "slow timed out after 20ms." || outcome != dock.OutcomeTimeout {
		t.Errorf("timeout = %v, outcome %s", res, outcome)
	}
	if res := result(t, c.rpc("tools/call", call("late", nil))); text(t, res) != "finished anyway" {
		t.Errorf("late = %v", res)
	}
	if res := result(t, c.rpc("tools/call", call("unbounded", nil))); text(t, res) != "false" {
		t.Errorf("unbounded = %v", res)
	}
}

func TestPanic(t *testing.T) {
	boom := dock.NewTool("boom", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		panic("kaboom")
	})
	var outcome dock.Outcome
	s := newServer(t, dock.Options{Observer: func(_ context.Context, e dock.Event) { outcome = e.Outcome }}, boom)
	c := newClient(t, s)
	if code, _ := rpcError(t, c.rpc("tools/call", call("boom", nil))); code != dock.CodeInternalError || outcome != dock.OutcomePanic {
		t.Errorf("panic: code %d, outcome %s", code, outcome)
	}
	call, _ := dock.NewCall("boom", nil, alice)
	if _, err := s.Execute(t.Context(), call); !errors.Is(err, dock.ErrPanic) {
		t.Errorf("Execute panic: %v", err)
	}
}

func TestHandlerErrors(t *testing.T) {
	fail := func(err error) func(context.Context, struct{}) (string, error) {
		return func(context.Context, struct{}) (string, error) { return "", err }
	}
	tools := []dock.Tool{
		dock.NewTool("toolerr", dock.Spec{Input: dock.Object()}, fail(dock.Fail("no order 42"))),
		dock.NewTool("withdata", dock.Spec{Input: dock.Object()}, fail(dock.FailWith("no access", map[string]any{"can_request": true}))),
		dock.NewTool("baddata", dock.Spec{Input: dock.Object()}, fail(dock.FailWith("no access", make(chan int)))),
		dock.NewTool("veto", dock.Spec{Input: dock.Object()}, fail(veto.Field("sku", "", veto.Required))),
		dock.NewTool("public", dock.Spec{Input: dock.Object()}, fail(errs.New("db down", errs.Public.Attr("Try again later.")))),
		dock.NewTool("internal", dock.Spec{Input: dock.Object()}, fail(errBoom)),
	}
	c := newClient(t, newServer(t, dock.Options{}, tools...)).legacy(dock.Version20251125)
	for _, tc := range []struct{ name, text, data string }{
		{"toolerr", "no order 42", ""},
		{"withdata", "no access", `{"can_request":true}`},
		{"baddata", "no access", ""},
		{"public", "Try again later.", ""},
		{"internal", "internal failed with an internal error.", ""},
	} {
		res := result(t, c.rpc("tools/call", call(tc.name, nil)))
		if res["isError"] != true || text(t, res) != tc.text {
			t.Errorf("%s = %v", tc.name, res)
		}
		if got, _ := res["structuredContent"]; tc.data != "" && mustJSON(t, got) != tc.data {
			t.Errorf("%s structured = %v", tc.name, got)
		}
	}
	res := result(t, c.rpc("tools/call", call("veto", nil)))
	if sc := res["structuredContent"].(map[string]any); res["isError"] != true || sc["error"] != "invalid" || len(sc["violations"].([]any)) != 1 {
		t.Errorf("veto = %v", res)
	}
	c = newClient(t, newServer(t, dock.Options{ExposeErrors: true}, tools...))
	if res := result(t, c.rpc("tools/call", call("internal", nil))); text(t, res) != "boom" {
		t.Errorf("exposed = %v", res)
	}
}

func TestMiddlewareAndObserver(t *testing.T) {
	var order []string
	var mu sync.Mutex
	record := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	mw := func(name string) dock.Middleware {
		return func(next dock.Handler) dock.Handler {
			return func(ctx context.Context, inv *dock.Invocation) (*dock.Result, error) {
				record(name + ">" + inv.Tool.Name() + "@" + inv.Version)
				res, err := next(ctx, inv)
				record("<" + name)
				return res, err
			}
		}
	}
	var events []dock.Event
	s := newServer(t, dock.Options{
		Middleware: []dock.Middleware{mw("outer"), mw("inner")},
		Observer:   func(_ context.Context, e dock.Event) { mu.Lock(); events = append(events, e); mu.Unlock() },
	}, echoTool())
	c := newClient(t, s).legacy(dock.Version20251125)
	result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "x"})))
	c.rpc("tools/call", call("nope", nil))
	result(t, c.rpc("tools/call", call("echo", map[string]any{})))
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"outer>echo@2025-11-25", "inner>echo@2025-11-25", "<inner", "<outer"}; !slices.Equal(order, want) {
		t.Errorf("order = %v", order)
	}
	if len(events) != 3 || events[0].Outcome != dock.OutcomeOK || events[1].Outcome != dock.OutcomeUnknownTool ||
		events[2].Outcome != dock.OutcomeInvalid || events[0].Version != dock.Version20251125 || events[0].Duration <= 0 {
		t.Errorf("events = %+v", events)
	}
}

func TestToolErrorResultOutcome(t *testing.T) {
	tool := dock.NewTool("soft", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (*dock.Result, error) {
		return dock.ErrorResult("soft failure"), nil
	})
	var outcome dock.Outcome
	c := newClient(t, newServer(t, dock.Options{Observer: func(_ context.Context, e dock.Event) { outcome = e.Outcome }}, tool))
	if res := result(t, c.rpc("tools/call", call("soft", nil))); res["isError"] != true || outcome != dock.OutcomeToolError {
		t.Errorf("soft = %v, %s", res, outcome)
	}
}

func TestAddValidation(t *testing.T) {
	s := newServer(t, dock.Options{}, echoTool())
	noop := func(context.Context, struct{}) (string, error) { return "", nil }
	for name, tool := range map[string]dock.Tool{
		"nil":          nil,
		"empty name":   dock.NewTool("", dock.Spec{Input: dock.Object()}, noop),
		"bad name":     dock.NewTool("a b", dock.Spec{Input: dock.Object()}, noop),
		"long name":    dock.NewTool(strings.Repeat("a", 129), dock.Spec{Input: dock.Object()}, noop),
		"no input":     dock.NewTool("x", dock.Spec{}, noop),
		"array input":  dock.NewTool("x", dock.Spec{Input: dock.Array(dock.String())}, noop),
		"array output": dock.NewTool("x", dock.Spec{Input: dock.Object(), Output: dock.String()}, noop),
		"bad schema":   dock.NewTool("x", dock.Spec{Input: dock.Object().With("x", make(chan int))}, noop),
		"duplicate":    echoTool(),
	} {
		if err := s.Add(tool); !errors.Is(err, dock.ErrInvalidTool) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Add(dock.NewTool("a.b-c_D9", dock.Spec{Input: dock.Object()}, noop)); err != nil {
		t.Error(err)
	}
	if _, err := dock.NewServer(dock.Options{PageSize: -1}); !errors.Is(err, dock.ErrInvalidOptions) {
		t.Errorf("negative PageSize: %v", err)
	}
}

func TestEffectString(t *testing.T) {
	for e, want := range map[dock.Effect]string{dock.Allow: "allow", dock.Deny: "deny", dock.NeedsApproval: "needs_approval", 9: "Effect(9)"} {
		if e.String() != want {
			t.Errorf("%d: %s", e, e.String())
		}
	}
	var unknown dock.Effect = 9 // an unknown effect denies
	c := newClient(t, newServer(t, dock.Options{Authorize: func(context.Context, dock.Tool, dock.Call) (dock.Decision, error) {
		return dock.Decision{Effect: unknown}, nil
	}}, echoTool()))
	if res := result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "x"}))); text(t, res) != "The call to echo was denied." {
		t.Errorf("unknown effect = %v", res)
	}
}

func TestAnnotationsAndIcons(t *testing.T) {
	tool := dock.NewTool("a", dock.Spec{Input: dock.Object(), Icons: []dock.Icon{{Src: "https://x/a.png", Sizes: []string{"48x48"}}},
		Annotations: dock.Annotations{Title: "A", ReadOnly: dock.No, Destructive: dock.Yes, Idempotent: dock.Yes}},
		func(context.Context, struct{}) (string, error) { return "", nil })
	c := newClient(t, newServer(t, dock.Options{}, tool))
	got := result(t, c.legacy(dock.Version20251125).rpc("tools/list", nil))["tools"].([]any)[0].(map[string]any)
	if mustJSON(t, got["annotations"]) != `{"destructiveHint":true,"idempotentHint":true,"readOnlyHint":false,"title":"A"}` {
		t.Errorf("annotations = %v", got["annotations"])
	}
	if got["icons"] == nil {
		t.Errorf("icons missing: %v", got)
	}
	got = result(t, c.legacy(dock.Version20250618).rpc("tools/list", nil))["tools"].([]any)[0].(map[string]any)
	if got["icons"] != nil {
		t.Errorf("2025-06-18 icons: %v", got)
	}
	_ = http.StatusOK
}

func TestObserverContextNotCancelled(t *testing.T) {
	var ctxErr error
	observed := false
	c := newClient(t, newServer(t, dock.Options{Observer: func(ctx context.Context, _ dock.Event) {
		observed, ctxErr = true, ctx.Err()
	}}, echoTool()))
	result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "x"})))
	if !observed || ctxErr != nil {
		t.Errorf("observed = %t, ctx.Err() = %v", observed, ctxErr)
	}
}

// A panicking Observer is logged and does not affect the response, nor
// crash a stdio server whose requests run in their own goroutines.
func TestObserverPanic(t *testing.T) {
	c := newClient(t, newServer(t, dock.Options{Observer: func(context.Context, dock.Event) { panic("audit down") }}, echoTool()))
	res := result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "hi"})))
	if res["isError"] != false {
		t.Errorf("result = %v", res)
	}
}
