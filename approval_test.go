package dock_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/luminyra/dock"
)

// policyStore answers approval requests with state(arguments).
type policyStore struct {
	mu    sync.Mutex
	asked []string
	state func(args string) dock.TicketState
}

func (s *policyStore) Request(_ context.Context, c dock.Call) (dock.Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, string(c.Arguments))
	return dock.Ticket{ID: "tk", State: s.state(string(c.Arguments)), Reason: "no"}, nil
}

// TestApprovalStaysWithItsCall sends one batch in which only some calls get
// approved, by the policy or by the handler: nothing else may run, and the
// handler must see which of them an approval covers.
func TestApprovalStaysWithItsCall(t *testing.T) {
	var mu sync.Mutex
	ran := map[string]bool{} // call to whether it was approved
	act := func(ctx context.Context, in renameIn) (string, error) {
		_, approved, _ := dock.CallFrom(ctx)
		if strings.HasPrefix(in.Agent, "ask-") && !approved {
			return "", dock.RequireApprovalWith("ask", renameIn{Agent: strings.TrimPrefix(in.Agent, "ask-")})
		}
		mu.Lock()
		defer mu.Unlock()
		ran[in.Agent] = approved
		return "ran " + in.Agent, nil
	}
	store := &policyStore{state: func(args string) dock.TicketState {
		switch {
		case strings.Contains(args, "yes"):
			return dock.TicketApproved
		case strings.Contains(args, "no"):
			return dock.TicketDenied
		case strings.Contains(args, "done"):
			return dock.TicketDone
		}
		return dock.TicketPending
	}}
	s := newServer(t, dock.Options{
		Approvals: store,
		Authorize: func(_ context.Context, _ dock.Tool, c dock.Call) (dock.Decision, error) {
			if strings.Contains(string(c.Arguments), "policy-") {
				return dock.Decision{Effect: dock.NeedsApproval, Reason: "policy"}, nil
			}
			return dock.Decision{}, nil
		},
		// A middleware that claims approval must not grant it.
		Middleware: []dock.Middleware{func(next dock.Handler) dock.Handler {
			return func(ctx context.Context, inv *dock.Invocation) (*dock.Result, error) {
				inv.Approved = true
				return next(ctx, inv)
			}
		}},
	}, dock.NewTool("act", dock.Spec{Input: dock.Object(dock.Required("agent", dock.String()))}, act))
	agents := []string{"free", "policy-yes", "policy-no", "policy-wait", "policy-done", "ask-yes", "ask-no", "ask-wait", "ask-done"}
	msgs := make([]string, len(agents))
	for i, a := range agents {
		msgs[i] = request(i, "tools/call", call("act", renameIn{Agent: a}))
	}
	r := newClient(t, s).post("[" + strings.Join(msgs, ",") + "]")
	var out []map[string]any
	if err := jsonUnmarshal(r.body, &out); err != nil || len(out) != len(agents) {
		t.Fatalf("%s: %v", r.body, err)
	}
	want := map[string]bool{"free": false, "policy-yes": true, "yes": true}
	if len(ran) != len(want) {
		t.Errorf("ran %v, want %v", ran, want)
	}
	for agent, approved := range want {
		if got, ok := ran[agent]; !ok || got != approved {
			t.Errorf("%s: ran %v, approved %v, want approved %v", agent, ok, got, approved)
		}
	}
	if len(store.asked) != len(agents)-1 {
		t.Errorf("asked the store for %v", store.asked)
	}
}

// TestApprovedCallAsksAgain checks that a call whose ticket was approved
// neither loops nor runs when its handler still asks for approval.
func TestApprovedCallAsksAgain(t *testing.T) {
	handled := 0
	tool := dock.NewTool("again", dock.Spec{Input: dock.Object()}, func(context.Context, struct{}) (string, error) {
		handled++
		return "", dock.RequireApproval("always")
	})
	store := &policyStore{state: func(string) dock.TicketState { return dock.TicketApproved }}
	var event dock.Event
	c := newClient(t, newServer(t, dock.Options{Approvals: store, Observer: func(_ context.Context, e dock.Event) { event = e }}, tool))
	res := result(t, c.rpc("tools/call", call("again", nil)))
	if res["isError"] != true || !strings.Contains(text(t, res), "asked for approval again") {
		t.Errorf("result = %v", res)
	}
	if handled != 2 || len(store.asked) != 1 {
		t.Errorf("handled %d times, asked %d times", handled, len(store.asked))
	}
	if event.Outcome != dock.OutcomeDenied || !event.Approved || event.Ticket != "tk" || event.Reason != "always" {
		t.Errorf("event = %+v", event)
	}
}

// TestBatchCancelledMember cancels one member of a batch: over HTTP it gets
// error -32800, over stdio no response, as single requests do.
func TestBatchCancelledMember(t *testing.T) {
	batch := "[" + request(1, "ping", nil) + "," + request(2, "tools/call", call("block", nil)) + "," + request(3, "ping", nil) + "]"
	const cancel = `[{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}]`
	summary := func(out []map[string]any) string {
		var b strings.Builder
		for _, m := range out {
			fmt.Fprint(&b, m["id"])
			if m["error"] != nil {
				code, _ := rpcError(t, m)
				fmt.Fprintf(&b, "(%d)", code)
			}
			b.WriteByte(' ')
		}
		return b.String()
	}
	t.Run("http", func(t *testing.T) {
		started := make(chan struct{}, 1)
		c := newClient(t, newServer(t, dock.Options{}, blocking(started)))
		done := make(chan reply, 1)
		go func() { done <- c.post(batch) }()
		<-started
		c.post(cancel)
		var out []map[string]any
		if err := jsonUnmarshal((<-done).body, &out); err != nil {
			t.Fatal(err)
		}
		if got := summary(out); got != "1 2(-32800) 3 " {
			t.Errorf("responses = %s", got)
		}
	})
	t.Run("stdio", func(t *testing.T) {
		started := make(chan struct{}, 1)
		p := startStdio(t, t.Context(), newServer(t, dock.Options{}, blocking(started)))
		p.send(batch)
		<-started
		p.send(cancel)
		if got := summary(p.readArray()); got != "1 3 " {
			t.Errorf("responses = %s", got)
		}
	})
}
