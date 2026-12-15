package dock

import (
	"errors"

	"github.com/luminyra/errs"
)

// Errors returned by dock. Each carries an errs code.
var (
	// ErrInvalidTool reports a tool that [Server.Add] cannot register: a
	// bad or duplicate name, or a schema that is not an object schema.
	ErrInvalidTool = errs.Sentinel("dock: invalid tool", errs.Code.Attr("DOCK_INVALID_TOOL"))
	// ErrInvalidOptions reports an Options value [NewServer] rejects.
	ErrInvalidOptions = errs.Sentinel("dock: invalid options", errs.Code.Attr("DOCK_INVALID_OPTIONS"))
	// ErrUnknownTool reports that [Server.Execute] found no tool of that
	// name visible to the call's principal.
	ErrUnknownTool = errs.Sentinel("dock: unknown tool", errs.Code.Attr("DOCK_UNKNOWN_TOOL"))
	// ErrInvalidCall reports a [Call] whose arguments are not a JSON object
	// or whose digest does not match its tool and arguments.
	ErrInvalidCall = errs.Sentinel("dock: invalid call", errs.Code.Attr("DOCK_INVALID_CALL"))
	// ErrUnauthenticated is returned by an [Identity] for a request without
	// a verified caller. The HTTP handler answers it with 401.
	ErrUnauthenticated = errs.Sentinel("dock: unauthenticated", errs.Code.Attr("DOCK_UNAUTHENTICATED"))
	// ErrPanic reports a tool handler or middleware that panicked. The
	// error also carries the panic's stack.
	ErrPanic = errs.Sentinel("dock: tool panicked", errs.Code.Attr("DOCK_PANIC"))
)

var (
	errTimeout   = errors.New("dock: tool timed out")
	errCancelled = errors.New("dock: request cancelled by the client")
)
