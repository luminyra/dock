package dock

import (
	"context"
	"time"
)

// Invocation is a tool call about to run, as middleware sees it: decoded,
// validated and authorized.
type Invocation struct {
	// Tool is the tool being called.
	Tool Tool
	// Call is the call, with canonical arguments, digest and principal.
	Call Call
	// Approved is true when the call runs after approval.
	Approved bool
	// Version is the protocol revision of the request, or empty for
	// [Server.Execute].
	Version string

	run func(context.Context) (*Result, error)
}

// Handler runs an invocation. A tool error, such as a [Fail], comes back as
// the error; dock turns it into a result after the middleware returns.
type Handler func(ctx context.Context, inv *Invocation) (*Result, error)

// Middleware wraps the execution of every tool call, for tracing, metrics
// or logging that needs to surround the handler. Middleware runs only for
// calls that execute; use Options.Observer to see every outcome, including
// unknown tools, invalid arguments, denials and pending approvals. The
// first middleware in Options.Middleware is the outermost.
type Middleware func(next Handler) Handler

// Outcome is how a tool call ended.
type Outcome string

// Outcomes.
const (
	// OutcomeOK: the tool ran and returned a result.
	OutcomeOK Outcome = "ok"
	// OutcomeToolError: the tool ran and failed; the model got a tool
	// error.
	OutcomeToolError Outcome = "tool_error"
	// OutcomeInvalid: the arguments did not decode or validate.
	OutcomeInvalid Outcome = "invalid"
	// OutcomeUnknownTool: no such tool is visible to the caller.
	OutcomeUnknownTool Outcome = "unknown_tool"
	// OutcomeDenied: authorization or the approver refused.
	OutcomeDenied Outcome = "denied"
	// OutcomePending: the call waits for approval.
	OutcomePending Outcome = "pending"
	// OutcomeReplayed: the approval store returned the stored result of
	// the same call, which already ran.
	OutcomeReplayed Outcome = "replayed"
	// OutcomeTimeout: the tool failed after its timeout expired.
	OutcomeTimeout Outcome = "timeout"
	// OutcomeCancelled: the client cancelled the request.
	OutcomeCancelled Outcome = "cancelled"
	// OutcomePanic: the tool or a middleware panicked.
	OutcomePanic Outcome = "panic"
	// OutcomeError: dock could not complete the call, for example because
	// Options.Authorize or the approval store failed.
	OutcomeError Outcome = "error"
)

// Event describes one finished tool call, for audit logs and metrics.
type Event struct {
	// Tool is the requested tool name, which may not exist.
	Tool string
	// Principal is the caller.
	Principal Principal
	// Digest is the call's digest; empty when the tool is unknown or the
	// arguments are not an object.
	Digest string
	// Outcome is how the call ended.
	Outcome Outcome
	// Reason is the reason of a denial or approval request.
	Reason string
	// Ticket is the approval ticket ID, when there is one.
	Ticket string
	// Approved is true when the call ran after approval.
	Approved bool
	// Version is the protocol revision, or empty for [Server.Execute].
	Version string
	// Err is the underlying error, when there is one.
	Err error
	// Duration is how long dock took, including authorization and the
	// approval store.
	Duration time.Duration
}
