// Package dock serves tools to AI agents over the Model Context Protocol
// (MCP). It implements the server side of the protocol on the standard
// library: the Streamable HTTP transport as an http.Handler, the stdio
// transport, and the lifecycle, tools, cancellation, progress and pagination
// parts of revisions 2025-03-26, 2025-06-18, 2025-11-25 and 2026-07-28.
//
// Tools are typed: [NewTool] takes an explicit JSON Schema and a handler
// func(ctx, In) (Out, error). Arguments decode strictly into In and are
// checked by In's Validate method, the convention veto rules follow.
//
// Two gates guard every tool. Options.Visible decides which tools a caller
// sees; a hidden tool answers like one that does not exist.
// Options.Authorize decides each call: Allow, Deny, or NeedsApproval, which
// hands the call to the application's [Approvals] store and tells the agent
// it is pending. After a person approves, [Server.Execute] runs exactly the
// stored call, identified by its [Digest], as the right [Principal]. dock
// itself keeps no state.
//
// Middleware wraps executions and Options.Observer sees every outcome, for
// tracing, metrics and audit logs.
package dock
