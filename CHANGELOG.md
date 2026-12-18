# Changelog

All notable changes to this project are documented in this file. The format
is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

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
