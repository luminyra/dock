package dock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"

	"github.com/luminyra/errs"
)

// Effect is the outcome of an authorization decision.
type Effect uint8

// Effects.
const (
	// Allow runs the call.
	Allow Effect = iota
	// Deny refuses the call with a tool error that gives the reason.
	Deny
	// NeedsApproval hands the call to Options.Approvals and tells the
	// model it is pending.
	NeedsApproval
)

func (e Effect) String() string {
	switch e {
	case Allow:
		return "allow"
	case Deny:
		return "deny"
	case NeedsApproval:
		return "needs_approval"
	}
	return fmt.Sprintf("Effect(%d)", e)
}

// Decision is what Options.Authorize returns for one call.
type Decision struct {
	Effect Effect
	// Reason is shown to the model for Deny and NeedsApproval, and passed
	// to the approval store as Call.Reason. Write it for the model and the
	// approver: it must not leak what the caller may not know.
	Reason string
}

// Call is one tool call as dock authorizes, approves and executes it: plain
// data an approval store can keep and hand back to [Server.Execute].
type Call struct {
	// Tool is the tool's name.
	Tool string `json:"tool"`
	// Arguments is the canonical JSON of the arguments: see [Canonicalize].
	Arguments jsontext.Value `json:"arguments"`
	// Digest is [Digest] of Tool and Arguments. Two calls with the same
	// digest do the same thing; the principal is not part of it, so an
	// application keys repeated requests by principal and digest.
	Digest string `json:"digest"`
	// Principal is who made the call.
	Principal Principal `json:"principal"`
	// Reason is why the call needs approval, set by dock before
	// Approvals.Request.
	Reason string `json:"reason,omitzero"`
}

// NewCall returns the call of tool with args as principal, with canonical
// arguments and their digest. Absent or null args mean {}. It reports
// [ErrInvalidCall] when args are not a JSON object.
func NewCall(tool string, args []byte, principal Principal) (Call, error) {
	canonical, err := Canonicalize(args)
	if err != nil {
		return Call{}, err
	}
	return Call{Tool: tool, Arguments: canonical, Digest: Digest(tool, canonical), Principal: principal}, nil
}

// Canonicalize returns the canonical form of a JSON object of arguments: the
// JSON Canonicalization Scheme of RFC 8785, with one exception, integers are
// kept digit for digit so that IDs beyond 2⁵³ survive. Members are sorted,
// insignificant whitespace is removed and strings use their shortest
// escaping, so equal arguments give equal bytes. Absent or null args give
// {}. Duplicate member names and anything but an object report
// [ErrInvalidCall].
func Canonicalize(args []byte) (jsontext.Value, error) {
	v := jsontext.Value(args).Clone()
	if len(v) == 0 || v.Kind() == 'n' {
		return jsontext.Value("{}"), nil
	}
	if err := v.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return nil, errs.Wrap(ErrInvalidCall, "dock: arguments: "+err.Error())
	}
	if v.Kind() != '{' {
		return nil, errs.Wrap(ErrInvalidCall, "dock: arguments are not a JSON object")
	}
	return v, nil
}

// Digest returns the lowercase hexadecimal SHA-256 of the tool name, a zero
// byte and the canonical arguments.
func Digest(tool string, canonicalArgs []byte) string {
	h := sha256.New()
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write(canonicalArgs)
	return hex.EncodeToString(h.Sum(nil))
}

// TicketState is where an approval request stands.
type TicketState string

// Ticket states.
const (
	// TicketPending: an approver has not decided yet. dock tells the model
	// the call is pending. The zero value means pending too.
	TicketPending TicketState = "pending"
	// TicketApproved: the call may run now, for example because the
	// approver opened a time window for such calls. dock runs it at once.
	TicketApproved TicketState = "approved"
	// TicketDenied: the approver refused. dock returns a tool error with
	// the ticket's reason.
	TicketDenied TicketState = "denied"
	// TicketDone: the call already ran after approval. dock returns the
	// ticket's result instead of running it again.
	TicketDone TicketState = "done"
)

// Ticket is an approval store's answer to [Approvals.Request].
type Ticket struct {
	// ID identifies the approval request; dock shows it to the model.
	ID string `json:"id"`
	// State is where the request stands.
	State TicketState `json:"state,omitzero"`
	// Reason explains a denial.
	Reason string `json:"reason,omitzero"`
	// Result is the result of the executed call, for TicketDone.
	Result *Result `json:"result,omitzero"`
}

// Approvals is the store of calls waiting for a person's approval. dock
// keeps no state of its own: the application implements Approvals, decides
// who approves, and when someone approves it runs the stored call with
// [Server.Execute] and keeps the result.
//
// Request is called for each call that needs approval, including the same
// call asked for again while it waits or after it ran. An implementation
// should find an existing request of the same principal and digest and
// return its ticket, pending, denied or done with the stored result, rather
// than open a second one, so that an agent that repeats itself neither
// floods the approver nor gets a call run twice.
type Approvals interface {
	Request(ctx context.Context, call Call) (Ticket, error)
}

// ApprovalRequired is an error a handler returns when it finds, after
// looking at the arguments, that the call needs someone's approval. dock
// then treats the call as if Options.Authorize had returned NeedsApproval
// with Reason, before anything else happens: the handler must return it
// before changing anything. Return it with [RequireApproval].
type ApprovalRequired struct {
	Reason string
	// Arguments, when not nil, replace the call's arguments in the stored
	// call, such as names resolved to IDs so that a rename before approval
	// cannot redirect it. They must be valid arguments of the same tool.
	Arguments any
}

func (e *ApprovalRequired) Error() string { return "dock: approval required: " + e.Reason }

// RequireApproval returns an *ApprovalRequired with reason.
func RequireApproval(reason string) error { return &ApprovalRequired{Reason: reason} }

// RequireApprovalWith returns an *ApprovalRequired that stores args instead
// of the arguments the caller sent.
func RequireApprovalWith(reason string, args any) error {
	return &ApprovalRequired{Reason: reason, Arguments: args}
}

type callKey struct{}

type callInfo struct {
	call     Call
	approved bool
}

// CallFrom returns the call running with ctx and whether it runs after
// approval, through [Server.Execute] or an approved ticket. A handler that
// returns [RequireApproval] checks approved to avoid asking again.
func CallFrom(ctx context.Context) (call Call, approved bool, ok bool) {
	info, ok := ctx.Value(callKey{}).(*callInfo)
	if !ok {
		return Call{}, false, false
	}
	return info.call, info.approved, true
}

// pendingResult is the structured content of a pending call.
type pendingResult struct {
	Status  string `json:"status"`
	Ticket  string `json:"ticket"`
	Tool    string `json:"tool"`
	Reason  string `json:"reason,omitzero"`
	Message string `json:"message"`
}

func defaultPendingText(t Ticket, c Call) string {
	return fmt.Sprintf("The call to %s needs approval and is waiting as ticket %s. It will run once, as sent, when approved; do not repeat it now.", c.Tool, t.ID)
}

// replaceArguments re-encodes the arguments of an ApprovalRequired.
func replaceArguments(call Call, args any) (Call, error) {
	data, err := json.Marshal(args)
	if err != nil {
		return Call{}, errs.Wrap(ErrInvalidCall, "dock: encode approval arguments: "+err.Error())
	}
	return NewCall(call.Tool, data, call.Principal)
}
