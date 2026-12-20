<img align="right" src="https://images.luminyra.dev/luminyra/github/dock/logo-v5.webp" alt="A wooden tool caddy holding a wrench and a screwdriver." width="96" height="96">

# dock

[![Go Reference](https://pkg.go.dev/badge/github.com/luminyra/dock.svg)](https://pkg.go.dev/github.com/luminyra/dock)
[![CI](https://github.com/luminyra/dock/actions/workflows/ci.yml/badge.svg)](https://github.com/luminyra/dock/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/luminyra/dock)](https://goreportcard.com/report/github.com/luminyra/dock)
[![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/doc/devel/release)

dock serves your service's actions to AI agents as [Model Context Protocol](https://modelcontextprotocol.io) (MCP) tools. Agents come alongside and pick up their tools: you declare typed tools, decide who may see and call each one, and let a person approve the risky calls. dock implements the server side of MCP itself, on the standard library, as an `http.Handler` and over stdio.

- **Typed tools.** `NewTool[In, Out]` takes an explicit JSON Schema and a `func(ctx, In) (Out, error)`. Arguments decode strictly into `In`, and `In`'s `Validate` method, the convention [veto](https://github.com/luminyra/veto) rules follow, checks them.
- **Two gates.** A visibility filter decides which tools a caller sees; a hidden tool answers exactly like one that does not exist. An authorizer decides every call: allow, deny, or needs approval.
- **Approval without state.** A call that needs approval goes to your `Approvals` store with its canonical arguments, a SHA-256 digest and the caller; the agent is told it is pending. After a person approves, `Execute` runs exactly that call as the right principal. Asking again for the same call returns the same ticket, or the stored result.
- **The whole protocol you need.** Revisions 2025-03-26, 2025-06-18, 2025-11-25 and the current 2026-07-28, negotiated per client; Streamable HTTP with event streams for progress, sessions or stateless, Origin and DNS-rebinding protection; stdio; cancellation, progress, pagination, timeouts and recovered panics.
- **Observable.** Middleware wraps every execution for tracing and metrics, and an observer sees every outcome, from unknown tools to pending approvals, for audit logs.
- **seal-ready.** The caller comes from [seal](https://github.com/luminyra/seal)'s verified claims by default, through an `Identity` interface that any authentication can implement.

<p align="center"><img src="https://images.luminyra.dev/luminyra/github/dock/cover.webp" alt="A wrench and a red-handled screwdriver sit in a blue toolbox." width="640"></p>

## Contents

- [When to use it](#when-to-use-it) · [Install](#install) · [Getting started](#getting-started)
- [Common tasks](#common-tasks) · [How it works](#how-it-works) · [Protocol support](#protocol-support) · [Guarantees and limits](#guarantees-and-limits) · [API at a glance](#api-at-a-glance)

## When to use it

Use dock when a Go service should expose actions, such as "create a task", "refund an order" or "list my approvals", to agents and MCP clients (Claude, ChatGPT connectors, IDE assistants, your own agent runtime), and those actions need the same authentication, authorization and audit as the rest of your API.

dock is the server side only. It serves tools; it does not offer resources, prompts, sampling or elicitation (see [Protocol support](#protocol-support)), and it contains no MCP client. Approval policy, who approves, and how pending calls are stored belong to your application; dock defines the seams.

## Install

```sh
go get github.com/luminyra/dock
```

dock requires Go 1.27 or later. It depends on the standard library and on [errs](https://github.com/luminyra/errs), [seal](https://github.com/luminyra/seal) and [veto](https://github.com/luminyra/veto).

## Getting started

```go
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

weather := dock.NewTool("get_weather", dock.Spec{
	Title:       "Weather",
	Description: "Current temperature in a city.",
	Input:       dock.Object(dock.Required("city", dock.String().Describe("City name"))),
	Output:      dock.Object(dock.Required("city", dock.String()), dock.Required("celsius", dock.Number())),
	Annotations: dock.Annotations{ReadOnly: dock.Yes},
}, func(ctx context.Context, in weatherIn) (weatherOut, error) {
	return weatherOut{City: in.City, Celsius: forecast(in.City)}, nil
})

srv, err := dock.NewServer(dock.Options{Name: "weather", Version: "1.0.0"})
if err != nil {
	return err
}
if err := srv.Add(weather); err != nil {
	return err
}
mux.Handle("/mcp", verifier.HTTP(srv)) // seal verifies the bearer token first
```

A client's `tools/call` of `get_weather` with `{"city": "Oslo"}` receives the structured result and, for clients that only read text, the same JSON as a text block:

```json
{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"city\":\"Oslo\",\"celsius\":21.5}"}],"structuredContent":{"city":"Oslo","celsius":21.5},"isError":false}}
```

With `{"city": ""}` the handler does not run, and the model reads why, so it can fix the call:

```json
{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"{\"error\":\"invalid_arguments\",…}"}],"structuredContent":{"error":"invalid_arguments","message":"Invalid arguments: city is required","violations":[{"field":"city","reason":"REQUIRED","message":"is required"}]},"isError":true}}
```

See [example_test.go](example_test.go) for this program, an approval round trip and the schema builders.

## Common tasks

### Declare schemas

dock never derives a schema from a Go type. Build one with the helpers, or parse JSON:

```go
input := dock.Object(
	dock.Required("query", dock.String().Describe("Search terms")),
	dock.Optional("limit", dock.Integer().With("minimum", 1).With("maximum", 50)),
	dock.Optional("sort", dock.Enum("newest", "relevance")),
	dock.Optional("tags", dock.Array(dock.String())),
)
output := dock.MustParseSchema(`{"type":"object","properties":{"hits":{"type":"array"}}}`)
```

`Object` sets `"additionalProperties": false`, matching dock's strict decoding. `Object()` is the schema of a tool without parameters. `With` adds any other JSON Schema 2020-12 keyword and, like `Describe`, returns a copy. Input and output schemas must have `"type": "object"`; `Add` rejects anything else.

dock passes schemas to clients and does not evaluate them. What protects your handler is the decoding and `Validate`: keep the schema and the input type in agreement, and put the real rules in `Validate`, where veto reports every violation with a stable reason.

### Decode and validate arguments

Arguments decode into `In` with `encoding/json/v2`: names match field names or `json` tags exactly, duplicate members are invalid, and so are members `In` does not declare, unless `Spec.AllowUnknown` is set. Rejecting unknown members keeps what the agent sent, what an approver sees and what runs the same. Then `Validate() error` runs, on a value or pointer receiver. A failure of either is a tool error (`isError: true`) with the violations as structured content; the handler never sees invalid input. Malformed requests, such as a missing tool name or arguments that are not an object, are JSON-RPC errors (`-32602`).

### Return results and errors

| Handler returns | The model receives |
| --- | --- |
| A struct or map (JSON object) | `structuredContent` plus the same JSON as a text block |
| `string` | One text block |
| Another JSON value | Its JSON as a text block |
| `*dock.Result` or `dock.Result` | Exactly that: text, image and audio blocks, structured content, `IsError` |
| `dock.Fail(msg)`, `dock.FailWith(msg, data)` | A tool error with `msg`, and `data` as structured content |
| A veto error | A tool error listing the violations |
| An error with an `errs.Public` message | A tool error with that message |
| Any other error | "`<tool>` failed with an internal error.", and the error is logged; `Options.ExposeErrors` shows its text instead |
| `dock.RequireApproval(reason)` | The approval flow, below |

A tool with an `Output` schema must return a JSON object conforming to it. A panic in a handler or middleware becomes JSON-RPC error `-32603`, logged with its stack. Tool errors are results the model reads and recovers from; JSON-RPC errors mean the request itself was wrong.

### Show each caller only their tools

```go
srv, _ := dock.NewServer(dock.Options{
	Visible: func(ctx context.Context, p dock.Principal, t dock.Tool) bool {
		return !strings.HasPrefix(t.Name(), "admin_") || p.HasScopes("admin")
	},
})
```

`Visible` filters `tools/list`, and a call of a hidden tool gets the same `-32602 Unknown tool: <name>` as a name that does not exist, so a caller cannot probe for tools. Visibility is not permission: `Authorize` still decides each call.

### Authorize each call

```go
Authorize: func(ctx context.Context, t dock.Tool, c dock.Call) (dock.Decision, error) {
	switch {
	case t.Spec().Annotations.ReadOnly == dock.Yes:
		return dock.Decision{Effect: dock.Allow}, nil
	case c.Principal.Kind == "agent":
		return dock.Decision{Effect: dock.NeedsApproval, Reason: "changes by agents need the owner's approval"}, nil
	case !c.Principal.HasScopes("orders:write"):
		return dock.Decision{Effect: dock.Deny, Reason: "you cannot change orders"}, nil
	}
	return dock.Decision{Effect: dock.Allow}, nil
},
```

`Authorize` runs after the arguments decoded and validated, so `c.Arguments` is what will run. `Deny` returns a tool error with the reason; an error from `Authorize` fails the request with `-32603`. Write reasons for the model and the approver, and leave out what the caller may not know. dock never trusts tool annotations for decisions; your policy may.

### Require approval

<p align="center"><a href="https://images.luminyra.dev/luminyra/github/dock/demo.webp"><img src="https://images.luminyra.dev/luminyra/github/dock/demo.webp" alt="Agent-7 requests a refund of 30 on order A-1. After a person approves, Server.Execute runs the saved call with the original arguments." width="760"></a></p>

When `Authorize` returns `NeedsApproval`, or a handler returns `dock.RequireApproval(reason)` before changing anything, dock asks `Options.Approvals`:

```go
type Approvals interface {
	Request(ctx context.Context, call Call) (Ticket, error)
}
```

`Call` is plain data to store: the tool, its canonical arguments, their `Digest`, the caller's `Principal` and the reason. The ticket's state decides what the model reads:

| `Ticket.State` | dock |
| --- | --- |
| `TicketPending` (or empty) | Returns a normal result: `{"status":"pending_approval","ticket":"…","tool":"…","reason":"…","message":"…"}`, telling the model not to repeat the call |
| `TicketApproved` | Runs the call at once, for example inside a time window the approver opened |
| `TicketDenied` | Returns a tool error with the ticket's reason |
| `TicketDone` | Returns the ticket's stored `Result` without running anything |

Agents repeat themselves. `Request` is called again for the same call, so look it up by principal and digest and return the existing ticket, pending, denied or done, rather than open a second one. When the person approves, run the stored call:

```go
func (a *App) approve(ctx context.Context, ticketID string) error {
	t, call, err := a.claim(ctx, ticketID) // e.g. UPDATE … SET state='running' WHERE state='pending'
	if err != nil {
		return err
	}
	res, err := a.mcp.Execute(ctx, call)
	if err != nil {
		return err
	}
	return a.finish(ctx, t, res) // state='done', result=res; Request now returns it
}
```

`Execute` checks the digest against the tool and arguments (`ErrInvalidCall`), checks that the tool exists and is visible to `call.Principal` (`ErrUnknownTool`), skips `Authorize` because the approval is the authorization, and runs the handler through middleware with the principal in the context, including seal claims under the default identity. Replace `call.Principal` first to run the call as the approver; the digest does not cover the principal. Inside the handler, `dock.CallFrom(ctx)` reports `approved`, so a handler that asks for approval itself can tell the second run from the first. `Result` encodes to JSON and back without loss, for the store.

A handler that resolves names before asking, so that a rename cannot redirect the approved call, stores the resolved arguments with `dock.RequireApprovalWith(reason, resolved)`; they must be valid arguments of the same tool. Without an `Approvals` store, a call that needs approval is refused with the reason. dock keeps no state between `Request` and `Execute`: running the call exactly once is your store's part, typically by claiming the ticket in a transaction.

### Report progress

```go
func(ctx context.Context, in importIn) (importOut, error) {
	for i, row := range in.Rows {
		dock.Progress(ctx, float64(i+1), float64(len(in.Rows)), "importing")
		…
	}
}
```

When the request carries `_meta.progressToken` and the client accepts `text/event-stream`, the first progress turns the response into an event stream: the progress notifications, then the response. Progress must increase; dock drops a value that does not, and anything after the call finished. Without a token or stream, `Progress` does nothing and returns false. Over stdio progress is always delivered.

### Bound and cancel calls

Each execution has a timeout: `Spec.Timeout`, else `Options.Timeout` (one minute), negative for none. When the handler fails after its deadline, the model reads "`<tool>` timed out after 30s."; a handler that finishes anyway still returns its result, since the work happened. dock waits for the handler rather than abandon it, so honor `ctx`.

Cancellation follows the revision. A 2026-07-28 client cancels by closing the connection, which cancels the handler's context. Older clients send `notifications/cancelled` naming the request ID, which cancels the context of that client's request; a request so cancelled gets error `-32800` as JSON, or nothing on an event stream. A legacy client's disconnect does not cancel, as those revisions ask. Over stdio `notifications/cancelled` works in every revision. `DELETE` of a session cancels its running requests.

### Log, measure and audit

```go
srv, _ := dock.NewServer(dock.Options{
	Middleware: []dock.Middleware{tracing},
	Observer: func(ctx context.Context, e dock.Event) {
		audit.Record(ctx, e.Principal.Subject, e.Tool, e.Digest, string(e.Outcome), e.Reason, e.Ticket)
		calls.WithLabelValues(e.Tool, string(e.Outcome)).Observe(e.Duration.Seconds())
	},
})

func tracing(next dock.Handler) dock.Handler {
	return func(ctx context.Context, inv *dock.Invocation) (*dock.Result, error) {
		ctx, span := tracer.Start(ctx, "tool "+inv.Tool.Name())
		defer span.End()
		return next(ctx, inv)
	}
}
```

Middleware runs only around calls that execute, the first outermost, and sees the handler's raw error. The observer runs once per call with one of these outcomes: `ok`, `tool_error`, `invalid`, `unknown_tool`, `denied`, `pending`, `replayed`, `timeout`, `cancelled`, `panic`, `error`. `Execute` reports to both with `Approved` set. A panic in the observer is logged and does not change the response.

### Use your own authentication

The default `dock.Seal` identity reads `seal.FromContext`: `Subject`, `Tenant` and `Scopes` come from the verified claims, and a request without claims gets 401. Implement `Identity` for anything else:

```go
type Identity interface {
	Principal(ctx context.Context) (Principal, error)       // ErrUnauthenticated answers 401
	Context(ctx context.Context, p Principal) context.Context // for Execute, outside the request
}
```

`Principal` has `Subject`, `Tenant`, `Kind` (such as "user" or "agent"), `Scopes` and free-form `Attrs`, and encodes to JSON for the approval store. Handlers read it with `dock.PrincipalFrom(ctx)`. `dock.Static(p)` serves every request as `p`, for a local stdio server or tests.

### Keep sessions

Stateless is the default: a legacy client's version comes from its `MCP-Protocol-Version` header on every request, and no session ID is minted. Set `Options.Sessions` to give legacy HTTP clients sessions: `initialize` returns an `Mcp-Session-Id`, later requests without one get 400, an unknown or ended one 404, and `DELETE` ends it with 204. A session is bound to the subject and tenant that opened it; another caller presenting its ID gets 404. `NewMemorySessions(ttl, limit)` keeps them in the process, at most 100 per subject and tenant, so that a new session beyond that replaces the caller's own oldest instead of pushing out other callers'; implement `SessionStore` over a shared database or cache when several replicas serve the same clients. 2026-07-28 clients never use sessions.

### Serve over stdio

```go
srv, _ := dock.NewServer(dock.Options{Identity: dock.Static(dock.Principal{Subject: os.Getenv("USER")})})
_ = srv.Add(tools...)
if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
	log.Fatal(err)
}
```

Messages are newline-delimited. Requests run concurrently. A line longer than `Options.MaxBodyBytes` is skipped and answered with error `-32600`. `ServeStdio` returns nil when input ends, after running requests finish, and the cause of `ctx` when it ends first, after cancelling them. Log to stderr.

## How it works

**Telling revisions apart.** A request whose params carry `_meta["io.modelcontextprotocol/protocolVersion"]` is a 2026-07-28 request, served statelessly; an `initialize` request selects the legacy revisions, as the specification's dual-era rules prescribe. `initialize` answers the requested revision when it is 2025-03-26, 2025-06-18 or 2025-11-25, and 2025-11-25 otherwise, including for a client asking for 2026-07-28 through `initialize`. Other legacy requests take their revision from the session, else from `MCP-Protocol-Version`, else 2025-03-26, as the transport specification says. An unsupported version gets HTTP 400.

**2026-07-28 requests.** dock checks that `_meta` names a supported version (else `-32022` with the supported list, HTTP 400) and carries `clientCapabilities` (else `-32602`, 400), and that the `MCP-Protocol-Version`, `Mcp-Method` and, for `tools/call`, `Mcp-Name` headers match the body (else `-32020`, 400), decoding `=?base64?…?=` values. Results carry `resultType: "complete"`; `tools/list` and `server/discover` carry `ttlMs` (`Options.ListTTL`, one minute by default) and `cacheScope`, which is `"private"` when a visibility filter makes lists differ per caller. `server/discover` returns the supported versions, capabilities, instructions and `_meta` server info. Unknown methods, including `ping`, get `-32601` with HTTP 404.

**Versions shape what clients see.** 2025-03-26 clients receive no titles, output schemas or structured content, which they do not know; clients before 2025-11-25 receive no icons or server description. Tools are listed sorted by name, `Options.PageSize` (50) at a time, with an opaque cursor that resumes after the last name, so pages stay consistent while tools are added; an invalid cursor gets `-32602`.

**HTTP.** `POST` takes one JSON-RPC message (`Content-Type: application/json`, at most `Options.MaxBodyBytes`, 4 MiB by default). Notifications and client responses get 202. A request gets `application/json`, or `text/event-stream` once a call reports progress, or always when the client accepts only event streams. JSON-RPC batches are accepted only from 2025-03-26 clients, the one revision that has them; `initialize` may not be batched, a batch holds at most 100 messages, and at most 8 of its requests run at once, over HTTP and stdio alike. `GET`, which would open a stream for server-initiated messages, gets 405, since dock sends none. Every request first passes the Host and Origin checks: with `AllowedHosts` empty, a server reached on a loopback address answers only loopback host names, which defeats DNS rebinding; a present `Origin` must be in `AllowedOrigins`, or same-origin with `Host` when the list is empty, else 403.

**Digests.** `Canonicalize` applies the JSON Canonicalization Scheme (RFC 8785) to the arguments, except that integers keep every digit, so IDs beyond 2⁵³ survive. `Digest` is the hexadecimal SHA-256 of the tool name, a zero byte and the canonical arguments. Equal calls have equal digests whatever their member order or whitespace.

**Concurrency.** A `Server` is safe for concurrent use. `Add` swaps in a new registry atomically, so tools can be added while serving. Requests, including the members of a batch, run concurrently.

## Protocol support

| Revision | Lifecycle | Notes |
| --- | --- | --- |
| 2026-07-28 (current) | Stateless, `_meta` per request, `server/discover` | `resultType`, `ttlMs`/`cacheScope`, header validation, disconnect cancels |
| 2025-11-25 | `initialize`, optional sessions | icons, 403 for invalid Origin, input validation as tool errors |
| 2025-06-18 | `initialize`, optional sessions | titles, output schemas, structured content |
| 2025-03-26 | `initialize`, optional sessions | JSON-RPC batches |

Supported in every revision: `tools/list` with pagination, `tools/call` with text, image and audio content, structured content where the revision has it, tool annotations, progress notifications, cancellation, `ping` (legacy) and the stdio transport.

Not supported: resources, prompts, completion, logging, sampling, roots, elicitation, tasks, multi-round-trip `input_required` results, `subscriptions/listen` and the legacy `GET` stream (so no `notifications/tools/list_changed`; `listChanged` is false), SSE resumability with `Last-Event-ID`, `x-mcp-header` parameters, and the HTTP+SSE transport of 2024-11-05. dock does not evaluate JSON Schemas.

## Guarantees and limits

- A hidden tool and a nonexistent one are indistinguishable to the caller, in `tools/list` and `tools/call`; `Execute` treats them alike too.
- A handler runs only with arguments that decoded strictly and passed `Validate`, and, unless approved, only after `Authorize` allowed the call.
- A call that needs approval does nothing until `Execute` or an approved ticket runs it, with the stored arguments, checked against their digest. Exactly-once execution is the approval store's responsibility.
- dock waits for handlers: after a timeout or cancellation the handler's context is done, but its result, if it returns one, still counts.
- In stateless legacy mode, `notifications/cancelled` is matched by request ID among the requests of the same principal; two connections of one principal reusing request IDs can cancel each other's requests. Use sessions or 2026-07-28 to avoid that.
- Visible runs once per listed tool and must be cheap; dock does not cache its answers.
- dock keeps no state except optional in-memory sessions.

## API at a glance

| | API |
| --- | --- |
| Server | `NewServer`, `Options`, `Server.Add`, `ServeHTTP`, `ServeStdio`, `Execute` |
| Tools | `NewTool`, `Tool`, `Spec`, `Annotations`, `Hint` (`Unset`, `Yes`, `No`), `Icon` |
| Schemas | `Schema`, `Object`, `Required`, `Optional`, `String`, `Integer`, `Number`, `Boolean`, `Array`, `Enum`, `ParseSchema`, `MustParseSchema` |
| Results | `Result`, `Content`, `Text`, `Image`, `Audio`, `TextResult`, `ErrorResult`, `ToolError`, `Fail`, `FailWith` |
| Callers | `Principal`, `Identity`, `Seal`, `Static`, `PrincipalFrom` |
| Authorization | `Decision`, `Effect` (`Allow`, `Deny`, `NeedsApproval`) |
| Approval | `Approvals`, `Call`, `NewCall`, `Canonicalize`, `Digest`, `Ticket`, `TicketState`, `ApprovalRequired`, `RequireApproval`, `RequireApprovalWith`, `CallFrom` |
| Progress | `Progress` |
| Observing | `Middleware`, `Handler`, `Invocation`, `Event`, `Outcome` |
| Sessions | `Session`, `SessionStore`, `NewMemorySessions` |
| Protocol | `Versions`, `Version20260728` … `Version20250326`, `Code*` error codes |
| Errors | `ErrInvalidTool`, `ErrInvalidOptions`, `ErrUnknownTool`, `ErrInvalidCall`, `ErrUnauthenticated`, `ErrPanic` |

Run `go doc -all .` to view the API.

## Works with

- [seal](https://github.com/luminyra/seal) authenticates callers; its claims are dock's default principal.
- [veto](https://github.com/luminyra/veto) rules validate tool input through `Validate`, and its violations reach the model.
- [errs](https://github.com/luminyra/errs) public messages are shown to the model; dock's errors carry `DOCK_*` codes.

## Versioning

dock follows [Semantic Versioning](https://semver.org). Before 1.0, minor versions may change the API; [CHANGELOG.md](CHANGELOG.md) says what changed.

## Contributing

Issues and pull requests are welcome. Run `make check` before sending a change, and `go test -fuzz FuzzDecodeBody` after touching the JSON-RPC decoder.
