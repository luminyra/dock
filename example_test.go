package dock_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/luminyra/dock"
	"github.com/luminyra/veto"
)

type weatherIn struct {
	City string `json:"city"`
}

func (w weatherIn) Validate() error {
	return veto.Field("city", w.City, veto.Required, veto.MaxRunes(80))
}

type weatherOut struct {
	City    string  `json:"city"`
	Celsius float64 `json:"celsius"`
}

// A server with one typed tool, called over Streamable HTTP with raw
// JSON-RPC.
func Example() {
	weather := dock.NewTool("get_weather", dock.Spec{
		Title:       "Weather",
		Description: "Current temperature in a city.",
		Input:       dock.Object(dock.Required("city", dock.String().Describe("City name"))),
		Output:      dock.Object(dock.Required("city", dock.String()), dock.Required("celsius", dock.Number())),
		Annotations: dock.Annotations{ReadOnly: dock.Yes},
	}, func(ctx context.Context, in weatherIn) (weatherOut, error) {
		return weatherOut{City: in.City, Celsius: 21.5}, nil
	})

	srv, err := dock.NewServer(dock.Options{Name: "weather", Identity: dock.Static(dock.Principal{Subject: "demo"})})
	if err != nil {
		panic(err)
	}
	if err := srv.Add(weather); err != nil {
		panic(err)
	}
	ts := httptest.NewServer(srv) // in production: mux.Handle("/mcp", verifier.HTTP(srv))
	defer ts.Close()

	post := func(body string) string {
		req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			panic(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return string(out)
	}
	fmt.Println(post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_weather","arguments":{"city":"Oslo"}}}`))
	fmt.Println(post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_weather","arguments":{"city":""}}}`))
	// Output:
	// {"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"city\":\"Oslo\",\"celsius\":21.5}"}],"structuredContent":{"city":"Oslo","celsius":21.5},"isError":false}}
	// {"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\"error\":\"invalid_arguments\",\"message\":\"Invalid arguments: city is required\",\"violations\":[{\"field\":\"city\",\"reason\":\"REQUIRED\",\"message\":\"is required\"}]}"}],"structuredContent":{"error":"invalid_arguments","message":"Invalid arguments: city is required","violations":[{"field":"city","reason":"REQUIRED","message":"is required"}]},"isError":true}}
}

// memoryApprovals keeps pending calls in memory; an application keeps them
// in its database, keyed by principal and digest.
type memoryApprovals struct {
	calls map[string]dock.Call
}

func (m *memoryApprovals) Request(_ context.Context, c dock.Call) (dock.Ticket, error) {
	id := "ticket-" + c.Digest[:8]
	m.calls[id] = c
	return dock.Ticket{ID: id, State: dock.TicketPending}, nil
}

type refundIn struct {
	Order  string `json:"order"`
	Amount int    `json:"amount"`
}

// A call that needs approval is stored by the application and executed
// after a person approves it.
func ExampleServer_Execute() {
	refund := dock.NewTool("refund", dock.Spec{
		Input:       dock.Object(dock.Required("order", dock.String()), dock.Required("amount", dock.Integer())),
		Annotations: dock.Annotations{Destructive: dock.Yes},
	}, func(ctx context.Context, in refundIn) (string, error) {
		p, _ := dock.PrincipalFrom(ctx)
		return fmt.Sprintf("refunded %d on %s as %s", in.Amount, in.Order, p.Subject), nil
	})
	store := &memoryApprovals{calls: map[string]dock.Call{}}
	srv, _ := dock.NewServer(dock.Options{
		Identity:  dock.Static(dock.Principal{Subject: "agent-7", Kind: "agent"}),
		Approvals: store,
		Authorize: func(ctx context.Context, t dock.Tool, c dock.Call) (dock.Decision, error) {
			if c.Principal.Kind == "agent" {
				return dock.Decision{Effect: dock.NeedsApproval, Reason: "refunds by agents need the owner"}, nil
			}
			return dock.Decision{Effect: dock.Allow}, nil
		},
	})
	_ = srv.Add(refund)

	// The agent's call over MCP...
	ts := httptest.NewServer(srv)
	defer ts.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund","arguments":{"order":"A-1","amount":30}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		panic(err)
	}
	var reply struct {
		Result struct {
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.UnmarshalRead(resp.Body, &reply)
	resp.Body.Close()
	ticket := reply.Result.StructuredContent["ticket"].(string)
	fmt.Println(reply.Result.StructuredContent["status"])

	// ...and, once the owner approves, the stored call runs exactly as sent.
	call := store.calls[ticket]
	fmt.Println(string(call.Arguments))
	res, err := srv.Execute(context.Background(), call)
	if err != nil {
		panic(err)
	}
	fmt.Println(res.Content[0].Text)
	// Output:
	// pending_approval
	// {"amount":30,"order":"A-1"}
	// refunded 30 on A-1 as agent-7
}

// Schemas are declared, not derived from Go types.
func ExampleObject() {
	s := dock.Object(
		dock.Required("query", dock.String().Describe("Search terms")),
		dock.Optional("limit", dock.Integer().With("minimum", 1).With("maximum", 50)),
		dock.Optional("sort", dock.Enum("newest", "relevance")),
		dock.Optional("tags", dock.Array(dock.String())),
		dock.Optional("exact", dock.Boolean()),
		dock.Optional("score", dock.Number()),
	)
	out, _ := json.Marshal(s, json.Deterministic(true))
	fmt.Println(string(out))
	// Output:
	// {"additionalProperties":false,"properties":{"exact":{"type":"boolean"},"limit":{"maximum":50,"minimum":1,"type":"integer"},"query":{"description":"Search terms","type":"string"},"score":{"type":"number"},"sort":{"enum":["newest","relevance"],"type":"string"},"tags":{"items":{"type":"string"},"type":"array"}},"required":["query"],"type":"object"}
}

func ExampleParseSchema() {
	s, err := dock.ParseSchema([]byte(`{"type":"object","properties":{"id":{"type":"string","format":"uuid"}}}`))
	fmt.Println(s["type"], err)
	_, err = dock.ParseSchema([]byte(`[1]`))
	fmt.Println(err != nil)
	// Output:
	// object <nil>
	// true
}
