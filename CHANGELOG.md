# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.1] - 2026-12-29

Released as `v0.3.1`.

### Dependencies

- [`dock`](https://github.com/luminyra/dock/compare/v0.3.0...v0.3.1) updates its Go module dependencies, including `seal v0.11.0`, `veto v0.4.1`.

## [0.3.0] - 2026-12-23

Released as `v0.3.0`.

### Removed

- **Breaking:** remove `CodeMissingCapability` (-32021), which dock never sent. A program that needs MCP's code for another server declares it itself.

## [0.2.0] - 2026-12-20

Released as `v0.2.0`.

### Changed

- A JSON-RPC batch holds at most 100 messages, and at most 8 of its requests run at once, over HTTP and stdio. A larger batch is refused with `-32600` (HTTP 400). Before, a 4 MiB body could start tens of thousands of tool calls at once.
- `ServeStdio` answers a line longer than `Options.MaxBodyBytes` with `-32600` and keeps serving, instead of ending the session with an error.
- `NewMemorySessions` keeps at most 100 sessions per subject and tenant; a new one beyond that replaces the caller's own oldest, so one principal can no longer push out every other session.

### Fixed

- A panic in `Options.Observer` is logged instead of crashing a stdio server or aborting the HTTP response.
- When ctx ends, `ServeStdio` interrupts a read blocked on an input that supports `SetReadDeadline`, such as a `net.Conn` or a pipe from `os.Pipe`, so its reading goroutine does not outlive it; the deadline is cleared before returning.

## [0.1.1] - 2026-12-18

Released as `v0.1.1`.

### Fixed

- `Options.Observer` receives the request's context for `tools/call` instead of one already cancelled.
- Tool output that JSON cannot carry no longer panics the server: invalid UTF-8 in text blocks is replaced with U+FFFD, and a result that still does not encode, such as structured content with invalid UTF-8, is answered with an internal error.

## [0.1.0] - 2026-12-15

Released as `v0.1.0`.

### Added

- `Server`, an MCP server for tools, serving the Streamable HTTP transport as an `http.Handler` and the stdio transport with `ServeStdio`.
- Protocol revisions 2025-03-26, 2025-06-18, 2025-11-25 and 2026-07-28: `initialize` negotiation, stateless 2026-07-28 requests with `_meta` and header validation, `server/discover`, `ping`, `tools/list` with cursor pagination and `tools/call`, with fields each revision does not know left out.
- Optional legacy sessions through `SessionStore` and `NewMemorySessions`; Origin and Host checks against cross-site requests and DNS rebinding.
- `NewTool[In, Out]` with explicit schemas, schema builders, strict argument decoding and the `Validate() error` convention, annotations, icons and per-tool timeouts.
- Visibility filter and per-call authorization with `Allow`, `Deny` and `NeedsApproval`.
- `Approvals`, `Call`, `Canonicalize`, `Digest`, `Ticket` and `Server.Execute` for running a call after approval, with idempotent re-requests; `RequireApproval` and `RequireApprovalWith` for handlers.
- Cancellation, progress notifications over event streams and stdio, timeouts and recovered panics.
- `Middleware` around executions and `Options.Observer` for every outcome.
- `Identity` with the default `Seal` and `Static`.
