package dock_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/luminyra/dock"
)

func TestErrorStrings(t *testing.T) {
	if got := dock.RequireApproval("why").Error(); got != "dock: approval required: why" {
		t.Errorf("ApprovalRequired = %q", got)
	}
	if got := dock.Fail("nope").Error(); got != "nope" {
		t.Errorf("ToolError = %q", got)
	}
	if _, _, ok := dock.CallFrom(t.Context()); ok {
		t.Error("CallFrom outside a call")
	}
	if dock.Progress(t.Context(), 1, 0, "") {
		t.Error("Progress outside a call")
	}
	if _, ok := dock.PrincipalFrom(t.Context()); ok {
		t.Error("PrincipalFrom outside a call")
	}
	if _, err := dock.NewCall("x", []byte(`[]`), alice); !errors.Is(err, dock.ErrInvalidCall) {
		t.Errorf("NewCall with array = %v", err)
	}
	// An argument decoding error names the problem.
	tool := dock.NewTool("n", dock.Spec{Input: dock.Object()}, func(context.Context, struct{ N int }) (int, error) { return 0, nil })
	s := newServer(t, dock.Options{}, tool)
	c, _ := dock.NewCall("n", []byte(`{"N":"x"}`), alice)
	res, err := s.Execute(t.Context(), c)
	if err != nil || !res.IsError {
		t.Errorf("Execute = %+v, %v", res, err)
	}
}

// TestConcurrentUse runs calls, listings and registrations at once, for the
// race detector.
func TestConcurrentUse(t *testing.T) {
	s := newServer(t, dock.Options{}, echoTool())
	c := newClient(t, s)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			res := result(t, c.rpc("tools/call", call("echo", map[string]any{"text": fmt.Sprint(i)})))
			if res["isError"] != false {
				t.Errorf("call %d = %v", i, res)
			}
		})
		wg.Go(func() { result(t, c.rpc("tools/list", nil)) })
		wg.Go(func() {
			_ = s.Add(dock.NewTool(fmt.Sprintf("t%d", i), dock.Spec{Input: dock.Object()},
				func(context.Context, struct{}) (string, error) { return "", nil }))
		})
	}
	wg.Wait()
	// Requests reusing an in-flight ID still run.
	for range 5 {
		wg.Go(func() { result(t, c.rpc("tools/call", call("echo", map[string]any{"text": "same id"}))) })
	}
	wg.Wait()
}
