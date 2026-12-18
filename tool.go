package dock

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Hint is a tool annotation that is either unset, so clients assume the
// protocol's default, or explicitly true or false.
type Hint int8

// Hint values.
const (
	Unset Hint = iota
	Yes
	No
)

func (h Hint) ptr() *bool {
	switch h {
	case Yes:
		v := true
		return &v
	case No:
		v := false
		return &v
	}
	return nil
}

// Annotations describe a tool's behavior to clients. They are hints: clients
// must not trust them for security decisions, and neither does dock. The
// protocol defaults of unset hints are ReadOnly false, Destructive true,
// Idempotent false and OpenWorld true; Destructive and Idempotent are
// meaningful only when ReadOnly is not Yes.
type Annotations struct {
	// Title is a human-readable name, preferred over the tool's Title by
	// some clients.
	Title string
	// ReadOnly says the tool does not modify its environment.
	ReadOnly Hint
	// Destructive says the tool may delete or overwrite, rather than only
	// add.
	Destructive Hint
	// Idempotent says repeating a call with the same arguments has no
	// further effect.
	Idempotent Hint
	// OpenWorld says the tool talks to an open set of external entities,
	// such as the web, rather than a closed domain.
	OpenWorld Hint
}

func (a Annotations) isZero() bool { return a == Annotations{} }

// Icon is an image clients may show for a tool or the server. Src must be an
// https or data URI. Clients older than 2025-11-25 do not receive icons.
type Icon struct {
	Src      string   `json:"src"`
	MIMEType string   `json:"mimeType,omitzero"`
	Sizes    []string `json:"sizes,omitzero"`
	Theme    string   `json:"theme,omitzero"`
}

// Spec declares a tool to clients and configures how dock runs it.
type Spec struct {
	// Title is a human-readable name. Clients older than 2025-06-18 do not
	// receive it.
	Title string
	// Description tells the model what the tool does and when to use it.
	Description string
	// Input is the JSON Schema of the arguments. It must have type
	// "object"; Object() is the schema of a tool without parameters.
	Input Schema
	// Output is the optional JSON Schema of the structured result. When set,
	// it must have type "object" and every successful result must be a JSON
	// object conforming to it. Clients older than 2025-06-18 do not receive
	// it.
	Output Schema
	// Annotations are hints about the tool's behavior.
	Annotations Annotations
	// Icons are optional images for the tool.
	Icons []Icon
	// Timeout bounds one execution. Zero uses Options.Timeout; a negative
	// value disables the bound.
	Timeout time.Duration
	// AllowUnknown accepts argument members that the input type does not
	// declare and ignores them. By default they make the call invalid, so
	// that what the caller sent, what an approver sees and what runs agree.
	AllowUnknown bool
}

// Tool is a tool that a [Server] can list and call, created by [NewTool].
type Tool interface {
	// Name is the tool's unique name.
	Name() string
	// Spec returns the tool's declaration.
	Spec() Spec
	// bind decodes and validates arguments and returns the call, ready to
	// run. A non-nil error is an *argumentError.
	bind(args jsontext.Value) (func(context.Context) (*Result, error), error)
}

// NewTool returns a tool that decodes its arguments into In, checks them
// with In's Validate method when it has one (the convention veto rules
// follow), and runs handler.
//
// Arguments are decoded with encoding/json/v2: member names match field
// names or json tags exactly, duplicate members are rejected, and so are
// members In does not declare unless Spec.AllowUnknown is set. A decoding or
// validation failure is reported to the model as a tool error, as the
// protocol requires, without running handler.
//
// The handler's Out becomes the result. A *Result or Result is used as is;
// a string becomes one text block; any other value is encoded as JSON, and
// when it is a JSON object it is returned both as structured content and,
// for clients that do not read structured content, as a text block holding
// the same JSON. A non-nil error becomes a tool error result: see
// [Server] for how errors are shown to the model.
//
// The name and spec are checked when the tool is added to a server.
func NewTool[In, Out any](name string, spec Spec, handler func(context.Context, In) (Out, error)) Tool {
	return &typedTool[In, Out]{name: name, spec: spec, handler: handler}
}

type typedTool[In, Out any] struct {
	name    string
	spec    Spec
	handler func(context.Context, In) (Out, error)
}

func (t *typedTool[In, Out]) Name() string { return t.name }
func (t *typedTool[In, Out]) Spec() Spec   { return t.spec }

type validator interface{ Validate() error }

func (t *typedTool[In, Out]) bind(args jsontext.Value) (func(context.Context) (*Result, error), error) {
	var in In
	if err := json.Unmarshal(args, &in, json.RejectUnknownMembers(!t.spec.AllowUnknown)); err != nil {
		return nil, &argumentError{err: err}
	}
	var err error
	if v, ok := any(in).(validator); ok {
		err = v.Validate()
	} else if v, ok := any(&in).(validator); ok {
		err = v.Validate()
	}
	if err != nil {
		return nil, &argumentError{err: err, validation: true}
	}
	return func(ctx context.Context) (*Result, error) {
		out, err := t.handler(ctx, in)
		if err != nil {
			return nil, err
		}
		return t.result(out)
	}, nil
}

func (t *typedTool[In, Out]) result(out Out) (*Result, error) {
	switch v := any(out).(type) {
	case *Result:
		if v == nil {
			return &Result{}, nil
		}
		return v, nil
	case Result:
		return &v, nil
	case string:
		if t.spec.Output == nil {
			return TextResult(v), nil
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("dock: encode result of %s: %w", t.name, err)
	}
	if jsontext.Value(data).Kind() == '{' {
		return &Result{Content: []Content{Text(string(data))}, Structured: data}, nil
	}
	if t.spec.Output != nil {
		return nil, fmt.Errorf("dock: result of %s is not a JSON object but the tool declares an output schema", t.name)
	}
	return &Result{Content: []Content{Text(string(data))}}, nil
}

// argumentError reports arguments that do not decode into the input type
// (validation false) or fail its Validate method (validation true).
type argumentError struct {
	err        error
	validation bool
}

func (e *argumentError) Error() string { return "invalid arguments: " + e.err.Error() }
func (e *argumentError) Unwrap() error { return e.err }

// Content is one block of a tool result.
type Content struct {
	// Type is "text", "image" or "audio".
	Type string `json:"type"`
	// Text is the text of a text block.
	Text string `json:"text,omitzero"`
	// Data is the binary content of an image or audio block, sent base64
	// encoded.
	Data []byte `json:"data,omitzero"`
	// MIMEType is the type of Data, such as "image/png".
	MIMEType string `json:"mimeType,omitzero"`
}

// Text returns a text block.
func Text(s string) Content { return Content{Type: "text", Text: s} }

// Image returns an image block.
func Image(data []byte, mimeType string) Content {
	return Content{Type: "image", Data: data, MIMEType: mimeType}
}

// Audio returns an audio block.
func Audio(data []byte, mimeType string) Content {
	return Content{Type: "audio", Data: data, MIMEType: mimeType}
}

// Result is the outcome of a tool call. It encodes to JSON and back without
// loss, so an approval store can keep the result of an executed call and
// hand it out again when the same call is asked for twice.
type Result struct {
	// Content is what the model reads.
	Content []Content `json:"content"`
	// Structured is the structured result, a JSON object, for clients and
	// tools with an output schema. Clients older than 2025-06-18 do not
	// receive it.
	Structured jsontext.Value `json:"structuredContent,omitzero"`
	// IsError marks a tool error: the call reached the tool and failed, so
	// the model can read why and try again. Protocol errors, such as an
	// unknown tool, are JSON-RPC errors instead.
	IsError bool `json:"isError,omitzero"`
}

// TextResult returns a result with one text block.
func TextResult(text string) *Result { return &Result{Content: []Content{Text(text)}} }

// ErrorResult returns a tool error result with one text block.
func ErrorResult(text string) *Result {
	return &Result{Content: []Content{Text(text)}, IsError: true}
}

// structuredResult returns a result whose structured content is v and whose
// text block holds the same JSON.
func structuredResult(v any, isError bool) *Result {
	data, err := json.Marshal(v)
	if err != nil { // v is always one of dock's own types
		panic(err)
	}
	return &Result{Content: []Content{Text(string(data))}, Structured: data, IsError: isError}
}

type wireCallResult struct {
	ResultType string         `json:"resultType,omitzero"`
	Content    []Content      `json:"content"`
	Structured jsontext.Value `json:"structuredContent,omitzero"`
	IsError    bool           `json:"isError"`
}

func (r *Result) wire(version string) wireCallResult {
	w := wireCallResult{Content: validText(r.Content), IsError: r.IsError}
	if w.Content == nil {
		w.Content = []Content{}
	}
	if hasStructured(version) {
		w.Structured = r.Structured
	}
	if isModern(version) {
		w.ResultType = resultTypeComplete
	}
	return w
}

// validText returns content with invalid UTF-8 in text blocks replaced by
// U+FFFD, which JSON cannot carry otherwise. It copies content rather than
// change the caller's result.
func validText(content []Content) []Content {
	copied := false
	for i := range content {
		if utf8.ValidString(content[i].Text) {
			continue
		}
		if !copied {
			content, copied = slices.Clone(content), true
		}
		content[i].Text = strings.ToValidUTF8(content[i].Text, "\uFFFD")
	}
	return content
}

// ToolError is an error a handler returns to tell the model what went wrong
// in its own words, with optional structured details. See [Fail].
type ToolError struct {
	// Message is shown to the model.
	Message string
	// Data, when not nil, is encoded as the result's structured content.
	Data any
}

func (e *ToolError) Error() string { return e.Message }

// Fail returns a *ToolError: the handler failed and the model may read
// message, such as "no order 42; list_orders shows the open ones".
func Fail(message string) error { return &ToolError{Message: message} }

// FailWith is like [Fail] and also returns data as structured content, such
// as {"error": "no_access", "can_request": true}.
func FailWith(message string, data any) error { return &ToolError{Message: message, Data: data} }

var errNilTool = errors.New("dock: nil tool")
