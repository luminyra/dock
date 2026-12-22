package dock

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/luminyra/errs"
	"github.com/luminyra/veto"
)

// Options configures a [Server]. The zero value serves tools to callers
// authenticated by seal, statelessly, with every tool visible and allowed.
type Options struct {
	// Name, Title, Version and Description describe the server to
	// clients. Name defaults to "dock" and Version to "dev".
	Name, Title, Version, Description string
	// Icons are optional images for the server.
	Icons []Icon
	// Instructions tell the model how to use the server's tools.
	Instructions string

	// Identity finds the caller of a request. It defaults to [Seal].
	Identity Identity
	// Visible decides which tools a caller sees in tools/list. A hidden
	// tool answers a call exactly like a tool that does not exist. nil
	// shows every tool. It runs for each listed tool, so keep it cheap.
	// Visibility is not permission: Authorize still decides every call.
	Visible func(ctx context.Context, p Principal, t Tool) bool
	// Authorize decides each call of a visible tool after its arguments
	// decoded and validated: Allow, Deny or NeedsApproval. nil allows every
	// call. An error fails the call with an internal JSON-RPC error.
	Authorize func(ctx context.Context, t Tool, call Call) (Decision, error)
	// Approvals stores calls that need approval. Without it a call that
	// needs approval is refused with the decision's reason.
	Approvals Approvals
	// PendingText writes the message a model reads about a pending call.
	// The default asks it not to repeat the call.
	PendingText func(Ticket, Call) string

	// Sessions, when set, gives legacy (initialize) clients on HTTP a
	// session: initialize mints an Mcp-Session-Id, later requests must
	// carry it, and DELETE ends it. nil serves them statelessly, taking the
	// protocol version from each request's MCP-Protocol-Version header.
	// Clients of 2026-07-28 never use sessions.
	Sessions SessionStore
	// AllowedOrigins lists the origins, such as "https://app.example",
	// whose browser requests are accepted. A request with an Origin header
	// outside the list gets 403. When empty, only same-origin requests,
	// whose Origin matches the Host header, are accepted. Requests without
	// Origin, from non-browser clients, are not affected.
	AllowedOrigins []string
	// AllowedHosts lists the accepted Host header values, such as
	// "mcp.example.com" or "localhost:8080"; others get 403. When empty and
	// the connection arrived on a loopback address, only loopback host
	// names (localhost, 127.0.0.1, [::1]) are accepted, which stops DNS
	// rebinding against a server on localhost.
	AllowedHosts []string

	// PageSize is the number of tools per tools/list page. It defaults to
	// 50.
	PageSize int
	// Timeout bounds each tool execution unless the tool's Spec sets its
	// own. It defaults to one minute; a negative value disables it.
	Timeout time.Duration
	// MaxBodyBytes limits an HTTP request body or stdio line. It defaults
	// to 4 MiB.
	MaxBodyBytes int64
	// ListTTL is the freshness hint (ttlMs) that 2026-07-28 clients receive
	// with tools/list and server/discover. It defaults to one minute; a
	// negative value sends 0.
	ListTTL time.Duration
	// ExposeErrors shows the text of handler errors to the model. By
	// default only [ToolError], veto violations and errs.Public messages
	// are shown, and other errors read "internal error" and are logged.
	ExposeErrors bool

	// Middleware wraps every tool execution, the first outermost.
	Middleware []Middleware
	// Observer is called once for every finished tool call, whatever its
	// outcome, after the response is decided and before it is sent. It
	// must not block for long; an audit log hooks in here. A panic in it
	// is logged and does not affect the response.
	Observer func(ctx context.Context, e Event)
	// Logger receives panics and internal errors. It defaults to
	// slog.Default().
	Logger *slog.Logger
}

// Server is an MCP server that serves tools. Serve it over Streamable HTTP
// as an http.Handler, or over stdio with [Server.ServeStdio]. It is safe for
// concurrent use; tools may be added while it serves.
type Server struct {
	opts     Options
	identity Identity
	log      *slog.Logger
	timeout  time.Duration
	pageSize int
	maxBody  int64
	ttlMs    int64
	origins  []string
	hosts    []string
	handler  Handler

	writeMu  sync.Mutex
	registry atomic.Pointer[registry]
	inflight inflight
}

type registry struct {
	names []string // sorted
	tools map[string]Tool
}

// NewServer returns a server with no tools; add them with [Server.Add].
func NewServer(opts Options) (*Server, error) {
	if opts.PageSize < 0 || opts.MaxBodyBytes < 0 {
		return nil, errs.Wrap(ErrInvalidOptions, "dock: negative PageSize or MaxBodyBytes")
	}
	s := &Server{opts: opts, identity: opts.Identity, log: opts.Logger, timeout: opts.Timeout,
		pageSize: opts.PageSize, maxBody: opts.MaxBodyBytes}
	if s.identity == nil {
		s.identity = Seal
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.timeout == 0 {
		s.timeout = time.Minute
	}
	if s.pageSize == 0 {
		s.pageSize = defaultPageSize
	}
	if s.maxBody == 0 {
		s.maxBody = defaultMaxBodyBytes
	}
	switch {
	case opts.ListTTL == 0:
		s.ttlMs = time.Minute.Milliseconds()
	case opts.ListTTL > 0:
		s.ttlMs = opts.ListTTL.Milliseconds()
	}
	if s.opts.Name == "" {
		s.opts.Name = "dock"
	}
	if s.opts.Version == "" {
		s.opts.Version = "dev"
	}
	for _, o := range opts.AllowedOrigins {
		origin, ok := normalizeOrigin(o)
		if !ok {
			return nil, errs.Wrap(ErrInvalidOptions, fmt.Sprintf("dock: AllowedOrigins: %q is not an origin", o))
		}
		s.origins = append(s.origins, origin)
	}
	for _, h := range opts.AllowedHosts {
		s.hosts = append(s.hosts, strings.ToLower(h))
	}
	s.handler = func(ctx context.Context, inv *Invocation) (*Result, error) { return inv.run(ctx) }
	for _, m := range slices.Backward(opts.Middleware) {
		s.handler = m(s.handler)
	}
	s.registry.Store(&registry{tools: map[string]Tool{}})
	return s, nil
}

// Add registers tools. It reports [ErrInvalidTool] and adds none of them
// when a tool is nil, a name is not 1 to 128 characters of A-Z, a-z, 0-9,
// "_", "-" and ".", a name is taken, or a schema is missing, not an object
// schema or not encodable as JSON.
func (s *Server) Add(tools ...Tool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	old := s.registry.Load()
	next := &registry{names: slices.Clone(old.names), tools: make(map[string]Tool, len(old.tools)+len(tools))}
	maps.Copy(next.tools, old.tools)
	for _, t := range tools {
		if err := checkTool(t); err != nil {
			return err
		}
		if _, dup := next.tools[t.Name()]; dup {
			return errs.Wrap(ErrInvalidTool, fmt.Sprintf("dock: tool %q added twice", t.Name()))
		}
		next.tools[t.Name()] = t
		next.names = append(next.names, t.Name())
	}
	slices.Sort(next.names)
	s.registry.Store(next)
	return nil
}

func checkTool(t Tool) error {
	if t == nil {
		return errs.Wrap(ErrInvalidTool, errNilTool.Error())
	}
	name, spec := t.Name(), t.Spec()
	if !validToolName(name) {
		return errs.Wrap(ErrInvalidTool, fmt.Sprintf("dock: tool name %q must be 1 to 128 characters of A-Z, a-z, 0-9, _, - and .", name))
	}
	if !isObjectSchema(spec.Input) {
		return errs.Wrap(ErrInvalidTool, fmt.Sprintf(`dock: tool %q: Input must be a schema of type "object"`, name))
	}
	if spec.Output != nil && !isObjectSchema(spec.Output) {
		return errs.Wrap(ErrInvalidTool, fmt.Sprintf(`dock: tool %q: Output must be a schema of type "object"`, name))
	}
	for _, schema := range []Schema{spec.Input, spec.Output} {
		if _, err := json.Marshal(schema); err != nil {
			return errs.Wrap(ErrInvalidTool, fmt.Sprintf("dock: tool %q: schema: %v", name, err))
		}
	}
	return nil
}

func validToolName(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for _, c := range []byte(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// lookup returns the named tool when it exists and p may see it.
func (s *Server) lookup(ctx context.Context, p Principal, name string) (Tool, bool) {
	t, ok := s.registry.Load().tools[name]
	if !ok || !s.visible(ctx, p, t) {
		return nil, false
	}
	return t, true
}

func (s *Server) visible(ctx context.Context, p Principal, t Tool) bool {
	return s.opts.Visible == nil || s.opts.Visible(ctx, p, t)
}

// exchange is the context of one inbound request.
type exchange struct {
	version   string
	principal Principal
	// scope groups requests whose IDs a notifications/cancelled can name;
	// empty disables explicit cancellation.
	scope string
	// send delivers a notification on the request's own stream; nil when
	// the client cannot receive one.
	send func(wireNotification) bool
}

// dispatch runs one request other than initialize.
func (s *Server) dispatch(ctx context.Context, x *exchange, m message) (any, *wireError) {
	if m.invalid != nil {
		return nil, m.invalid
	}
	modern := isModern(x.version)
	switch {
	case m.method == methodPing && !modern:
		return struct{}{}, nil
	case m.method == methodDiscover && modern:
		return s.discover(), nil
	case m.method == methodToolsList:
		return s.list(ctx, x, m.params)
	case m.method == methodToolsCall:
		return s.callRPC(ctx, x, m)
	}
	e := rpcErr(CodeMethodNotFound, "method not found: "+m.method)
	if modern {
		e.status = http.StatusNotFound
	}
	return nil, e
}

// notify handles a notification. Only notifications/cancelled matters.
func (s *Server) notify(x *exchange, m message) {
	if m.method != notificationCancelled || x.scope == "" || m.params == nil {
		return
	}
	var p struct {
		RequestID jsontext.Value `json:"requestId"`
	}
	if json.Unmarshal(m.params, &p) == nil && validID(p.RequestID) {
		s.inflight.cancel(x.scope, string(p.RequestID))
	}
}

type implementation struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitzero"`
	Version     string `json:"version"`
	Description string `json:"description,omitzero"`
	Icons       []Icon `json:"icons,omitzero"`
}

func (s *Server) implementation(version string) implementation {
	impl := implementation{Name: s.opts.Name, Version: s.opts.Version}
	if hasStructured(version) {
		impl.Title = s.opts.Title
	}
	if hasIcons(version) {
		impl.Description, impl.Icons = s.opts.Description, s.opts.Icons
	}
	return impl
}

type toolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type capabilities struct {
	Tools toolsCapability `json:"tools"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    capabilities   `json:"capabilities"`
	ServerInfo      implementation `json:"serverInfo"`
	Instructions    string         `json:"instructions,omitzero"`
}

// initialize answers a legacy handshake and returns the negotiated version.
func (s *Server) initialize(params jsontext.Value) (initializeResult, string, *wireError) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if params == nil || json.Unmarshal(params, &p) != nil || p.ProtocolVersion == "" {
		return initializeResult{}, "", rpcErr(CodeInvalidParams, "initialize requires a protocolVersion")
	}
	v := negotiate(p.ProtocolVersion)
	return initializeResult{ProtocolVersion: v, ServerInfo: s.implementation(v), Instructions: s.opts.Instructions}, v, nil
}

type discoverResult struct {
	ResultType        string         `json:"resultType"`
	SupportedVersions []string       `json:"supportedVersions"`
	Capabilities      capabilities   `json:"capabilities"`
	Instructions      string         `json:"instructions,omitzero"`
	TTLMs             int64          `json:"ttlMs"`
	CacheScope        string         `json:"cacheScope"`
	Meta              map[string]any `json:"_meta"`
}

func (s *Server) discover() discoverResult {
	return discoverResult{
		ResultType: resultTypeComplete, SupportedVersions: Versions(), Instructions: s.opts.Instructions,
		TTLMs: s.ttlMs, CacheScope: "public",
		Meta: map[string]any{metaServerInfo: s.implementation(Version20260728)},
	}
}

type wireAnnotations struct {
	Title           string `json:"title,omitzero"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitzero"`
	DestructiveHint *bool  `json:"destructiveHint,omitzero"`
	IdempotentHint  *bool  `json:"idempotentHint,omitzero"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitzero"`
}

type wireTool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitzero"`
	Description  string           `json:"description,omitzero"`
	InputSchema  Schema           `json:"inputSchema"`
	OutputSchema Schema           `json:"outputSchema,omitzero"`
	Annotations  *wireAnnotations `json:"annotations,omitzero"`
	Icons        []Icon           `json:"icons,omitzero"`
}

func describe(t Tool, version string) wireTool {
	spec := t.Spec()
	w := wireTool{Name: t.Name(), Description: spec.Description, InputSchema: spec.Input}
	if hasStructured(version) {
		w.Title, w.OutputSchema = spec.Title, spec.Output
	}
	if hasIcons(version) {
		w.Icons = spec.Icons
	}
	if a := spec.Annotations; !a.isZero() {
		w.Annotations = &wireAnnotations{Title: a.Title, ReadOnlyHint: a.ReadOnly.ptr(),
			DestructiveHint: a.Destructive.ptr(), IdempotentHint: a.Idempotent.ptr(), OpenWorldHint: a.OpenWorld.ptr()}
	}
	return w
}

type listResult struct {
	ResultType string     `json:"resultType,omitzero"`
	Tools      []wireTool `json:"tools"`
	NextCursor string     `json:"nextCursor,omitzero"`
	TTLMs      *int64     `json:"ttlMs,omitzero"`
	CacheScope string     `json:"cacheScope,omitzero"`
}

// list answers tools/list. The cursor is the name of the last tool of the
// previous page, so pages stay consistent while tools are added.
func (s *Server) list(ctx context.Context, x *exchange, params jsontext.Value) (any, *wireError) {
	var p struct {
		Cursor *string `json:"cursor"`
	}
	if params != nil && json.Unmarshal(params, &p) != nil {
		return nil, rpcErr(CodeInvalidParams, "invalid tools/list params")
	}
	after := ""
	if p.Cursor != nil && *p.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(*p.Cursor)
		if err != nil || len(b) == 0 || len(b) > maxCursorBytes || !utf8.Valid(b) {
			return nil, rpcErr(CodeInvalidParams, "invalid cursor")
		}
		after = string(b)
	}
	reg := s.registry.Load()
	i, _ := slices.BinarySearch(reg.names, after)
	if i < len(reg.names) && after != "" && reg.names[i] == after {
		i++
	}
	r := listResult{Tools: []wireTool{}}
	for ; i < len(reg.names); i++ {
		t := reg.tools[reg.names[i]]
		if !s.visible(ctx, x.principal, t) {
			continue
		}
		if len(r.Tools) == s.pageSize {
			r.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(r.Tools[len(r.Tools)-1].Name))
			break
		}
		r.Tools = append(r.Tools, describe(t, x.version))
	}
	if isModern(x.version) {
		ttl := s.ttlMs
		r.ResultType, r.TTLMs, r.CacheScope = resultTypeComplete, &ttl, "public"
		if s.opts.Visible != nil {
			r.CacheScope = "private"
		}
	}
	return r, nil
}

// callRPC answers tools/call.
func (s *Server) callRPC(ctx context.Context, x *exchange, m message) (any, *wireError) {
	var p struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments,omitzero"`
	}
	if m.params == nil || json.Unmarshal(m.params, &p) != nil {
		return nil, rpcErr(CodeInvalidParams, "tools/call requires params with a name")
	}
	if p.Name == "" {
		return nil, rpcErr(CodeInvalidParams, "tools/call requires a tool name")
	}
	if k := p.Arguments.Kind(); p.Arguments != nil && k != '{' && k != 'n' {
		return nil, rpcErr(CodeInvalidParams, "tools/call arguments must be an object")
	}
	start := time.Now()
	run := callRun{s: s, version: x.version, ev: Event{Tool: p.Name, Principal: x.principal, Version: x.version}}
	// The observer gets the request's ctx, not the call's ctx below, which
	// is cancelled before this deferred call runs.
	defer func(ctx context.Context) {
		run.ev.Duration = time.Since(start)
		s.observe(ctx, run.ev)
	}(ctx)
	var ok bool
	if run.tool, ok = s.lookup(ctx, x.principal, p.Name); !ok {
		run.ev.Outcome = OutcomeUnknownTool
		return nil, rpcErr(CodeInvalidParams, "Unknown tool: "+p.Name)
	}
	var err error
	if run.call, err = NewCall(p.Name, p.Arguments, x.principal); err != nil { // unreachable: arguments are an object and decoded once
		run.ev.Outcome, run.ev.Err = OutcomeInvalid, err
		return nil, rpcErr(CodeInvalidParams, "tools/call arguments must be an object")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if x.scope != "" {
		defer s.inflight.add(x.scope, string(m.id), cancel)()
	}
	if token := readMeta(m.params).ProgressToken; x.send != nil && validToken(token) {
		reporter := &progressReporter{token: token, send: x.send}
		defer reporter.finish()
		ctx = context.WithValue(ctx, progressKey{}, reporter)
	}
	res, err := run.invoke(ctx)
	switch {
	case err == nil:
		return res.wire(x.version), nil
	case errors.Is(err, errCancelled):
		return nil, rpcErr(CodeRequestCancelled, "request cancelled")
	default:
		return nil, rpcErr(CodeInternalError, "internal error")
	}
}

// Execute runs call after approval, as call.Principal, and returns its
// result. It is how an application resumes a call that Approvals.Request
// stored: after the approver agrees, pass the stored call, optionally with
// the principal replaced by the one the call must run as.
//
// Execute checks that the digest matches the tool and arguments
// ([ErrInvalidCall] otherwise) and that the tool exists and is visible to
// the principal ([ErrUnknownTool] otherwise). It skips Options.Authorize:
// the approval is the authorization. ctx is passed to Identity.Context so
// that handlers see the principal the usual way, and [CallFrom] reports
// approved. Arguments that no longer validate, handler failures and a
// timeout come back as a tool error result, as they would to the model.
// A panic reports [ErrPanic]; cancellation of ctx reports its cause.
// Middleware and Options.Observer see the call as approved.
//
// dock does not remember executions: running the same call exactly once is
// the application's part, typically by marking the ticket done with the
// result in the same transaction that claims it.
func (s *Server) Execute(ctx context.Context, call Call) (*Result, error) {
	canonical, err := Canonicalize(call.Arguments)
	if err != nil {
		return nil, err
	}
	if call.Digest != Digest(call.Tool, canonical) {
		return nil, errs.Wrap(ErrInvalidCall, "dock: call digest does not match its tool and arguments")
	}
	call.Arguments = canonical
	start := time.Now()
	run := callRun{s: s, call: call, approved: true,
		ev: Event{Tool: call.Tool, Principal: call.Principal, Digest: call.Digest, Approved: true}}
	defer func() {
		run.ev.Duration = time.Since(start)
		s.observe(ctx, run.ev)
	}()
	var ok bool
	if run.tool, ok = s.lookup(ctx, call.Principal, call.Tool); !ok {
		run.ev.Outcome = OutcomeUnknownTool
		return nil, errs.Wrap(ErrUnknownTool, fmt.Sprintf("dock: unknown tool %q", call.Tool))
	}
	ctx = s.identity.Context(ctx, call.Principal)
	res, err := run.invoke(ctx)
	if errors.Is(err, errCancelled) {
		err = context.Cause(ctx)
	}
	return res, err
}

// callRun is one call on its way through authorization, approval and
// execution. approved is true only for a call that Execute was given or whose
// ticket the approval store returned as approved; nothing the caller, the
// handler or a middleware does may set it.
type callRun struct {
	s        *Server
	tool     Tool
	call     Call
	approved bool
	version  string // of the protocol; empty for Execute
	ev       Event
	// handle runs the tool with the arguments of call.
	handle func(context.Context) (*Result, error)
}

// invoke binds, authorizes unless approved, and runs a call. A non-nil error
// is a panic, a cancellation or an internal failure; everything the model
// should read comes back as a result.
func (r *callRun) invoke(ctx context.Context) (*Result, error) {
	r.ev.Digest = r.call.Digest
	ctx = withPrincipal(ctx, r.call.Principal)
	if err := r.bind(); err != nil {
		return invalidResult(err), nil
	}
	if !r.approved && r.s.opts.Authorize != nil {
		d, err := r.s.opts.Authorize(ctx, r.tool, r.call)
		if err != nil {
			return r.fail(ctx, "dock: authorize", err)
		}
		switch d.Effect {
		case Allow:
		case NeedsApproval:
			return r.requestApproval(ctx, d.Reason)
		default:
			r.ev.Outcome, r.ev.Reason = OutcomeDenied, d.Reason
			return deniedResult(r.call.Tool, d.Reason), nil
		}
	}
	return r.execute(ctx)
}

// bind decodes and validates the arguments of the call.
func (r *callRun) bind() (err error) {
	if r.handle, err = r.tool.bind(r.call.Arguments); err != nil {
		r.ev.Outcome, r.ev.Err = OutcomeInvalid, err
	}
	return err
}

// fail logs and reports an internal failure around the call.
func (r *callRun) fail(ctx context.Context, msg string, err error) (*Result, error) {
	r.ev.Outcome, r.ev.Err = OutcomeError, err
	r.s.log.ErrorContext(ctx, msg, slog.String("tool", r.call.Tool), slog.Any("error", err))
	return nil, err
}

func (r *callRun) execute(ctx context.Context) (*Result, error) {
	s, tool, call, ev := r.s, r.tool, r.call, &r.ev
	ev.Approved = r.approved
	ctx = context.WithValue(ctx, callKey{}, &callInfo{call: call, approved: r.approved})
	timeout := tool.Spec().Timeout
	if timeout == 0 {
		timeout = s.timeout
	}
	runCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeoutCause(ctx, timeout, errTimeout)
		defer cancel()
	}
	inv := &Invocation{Tool: tool, Call: call, Approved: r.approved, Version: r.version, run: r.handle}
	var res *Result
	var herr error
	if perr := errs.Recover(func() { res, herr = s.handler(runCtx, inv) }, slog.String("tool", call.Tool)); perr != nil {
		ev.Outcome, ev.Err = OutcomePanic, perr
		s.log.ErrorContext(ctx, "dock: tool panicked", slog.String("tool", call.Tool), slog.Any("error", perr))
		return nil, fmt.Errorf("%w: %w", ErrPanic, perr)
	}
	if herr == nil {
		if res == nil {
			res = &Result{}
		}
		ev.Outcome = OutcomeOK
		if res.IsError {
			ev.Outcome = OutcomeToolError
		}
		return res, nil
	}
	if ar, ok := errors.AsType[*ApprovalRequired](herr); ok {
		return r.handlerApproval(ctx, ar)
	}
	if runCtx.Err() != nil {
		if errors.Is(context.Cause(runCtx), errTimeout) {
			ev.Outcome, ev.Err = OutcomeTimeout, herr
			return ErrorResult(fmt.Sprintf("%s timed out after %s.", call.Tool, timeout)), nil
		}
		ev.Outcome, ev.Err = OutcomeCancelled, herr
		return nil, errCancelled
	}
	res, ev.Outcome = s.errorResult(ctx, tool, herr)
	ev.Err = herr
	return res, nil
}

// handlerApproval answers a handler that asks for approval itself.
func (r *callRun) handlerApproval(ctx context.Context, ar *ApprovalRequired) (*Result, error) {
	if r.approved {
		r.ev.Outcome, r.ev.Reason = OutcomeDenied, ar.Reason
		return ErrorResult(fmt.Sprintf("%s asked for approval again after it was approved: %s", r.call.Tool, ar.Reason)), nil
	}
	if ar.Arguments != nil {
		replaced, err := replaceArguments(r.call, ar.Arguments)
		if err == nil {
			_, err = r.tool.bind(replaced.Arguments)
		}
		if err != nil {
			return r.fail(ctx, "dock: approval arguments", err)
		}
		r.call = replaced
		r.ev.Digest = replaced.Digest
	}
	return r.requestApproval(ctx, ar.Reason)
}

// requestApproval asks the approval store about the call, and runs it only if
// its ticket is approved.
func (r *callRun) requestApproval(ctx context.Context, reason string) (*Result, error) {
	r.ev.Reason = reason
	if r.s.opts.Approvals == nil {
		r.ev.Outcome = OutcomeDenied
		return deniedResult(r.call.Tool, reason), nil
	}
	r.call.Reason = reason
	t, err := r.s.opts.Approvals.Request(ctx, r.call)
	if err != nil {
		return r.fail(ctx, "dock: approval request", err)
	}
	r.ev.Ticket = t.ID
	switch t.State {
	case "", TicketPending:
		r.ev.Outcome = OutcomePending
		text := defaultPendingText
		if r.s.opts.PendingText != nil {
			text = r.s.opts.PendingText
		}
		return structuredResult(pendingResult{Status: "pending_approval", Ticket: t.ID, Tool: r.call.Tool,
			Reason: reason, Message: text(t, r.call)}, false), nil
	case TicketApproved:
		// Bind again: the handler may have replaced the arguments, and has
		// already seen the ones bound before.
		if err := r.bind(); err != nil {
			return invalidResult(err), nil
		}
		r.approved = true
		return r.execute(ctx)
	case TicketDenied:
		r.ev.Outcome, r.ev.Reason = OutcomeDenied, t.Reason
		return deniedResult(r.call.Tool, t.Reason), nil
	case TicketDone:
		r.ev.Outcome = OutcomeReplayed
		if t.Result == nil {
			return TextResult(fmt.Sprintf("The call to %s already ran after approval (ticket %s).", r.call.Tool, t.ID)), nil
		}
		return t.Result, nil
	}
	return r.fail(ctx, "dock: approval request", fmt.Errorf("dock: approval store returned ticket state %q", t.State))
}

func deniedResult(tool, reason string) *Result {
	if reason == "" {
		return ErrorResult(fmt.Sprintf("The call to %s was denied.", tool))
	}
	return ErrorResult(fmt.Sprintf("The call to %s was denied: %s", tool, reason))
}

type violationOut struct {
	Field   string `json:"field,omitzero"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type errorOut struct {
	Error      string         `json:"error"`
	Message    string         `json:"message"`
	Violations []violationOut `json:"violations,omitzero"`
}

func violations(err error) ([]violationOut, bool) {
	ve, ok := errors.AsType[*veto.Error](err)
	if !ok {
		return nil, false
	}
	out := make([]violationOut, len(ve.Violations))
	for i, v := range ve.Violations {
		out[i] = violationOut{Field: v.Field, Reason: v.Reason, Message: v.Message}
	}
	return out, true
}

func invalidResult(err error) *Result {
	out := errorOut{Error: "invalid_arguments", Message: "Invalid arguments: " + errors.Unwrap(err).Error()}
	out.Violations, _ = violations(err)
	return structuredResult(out, true)
}

// errorResult turns a handler error into the tool error the model reads.
func (s *Server) errorResult(ctx context.Context, tool Tool, err error) (*Result, Outcome) {
	if te, ok := errors.AsType[*ToolError](err); ok {
		r := ErrorResult(te.Message)
		if te.Data != nil {
			if data, err := json.Marshal(te.Data); err == nil {
				r.Structured = data
			}
		}
		return r, OutcomeToolError
	}
	if vs, ok := violations(err); ok {
		return structuredResult(errorOut{Error: "invalid", Message: err.Error(), Violations: vs}, true), OutcomeToolError
	}
	if msg, ok := errs.Public.From(err); ok {
		return ErrorResult(msg), OutcomeToolError
	}
	if s.opts.ExposeErrors {
		return ErrorResult(err.Error()), OutcomeToolError
	}
	s.log.ErrorContext(ctx, "dock: tool failed", slog.String("tool", tool.Name()), slog.Any("error", err))
	return ErrorResult(fmt.Sprintf("%s failed with an internal error.", tool.Name())), OutcomeToolError
}

// observe calls the Observer, logging instead of crashing when it panics,
// since it runs in request goroutines.
func (s *Server) observe(ctx context.Context, ev Event) {
	if s.opts.Observer == nil {
		return
	}
	if err := errs.Recover(func() { s.opts.Observer(ctx, ev) }, slog.String("tool", ev.Tool)); err != nil {
		s.log.ErrorContext(ctx, "dock: observer panicked", slog.String("tool", ev.Tool), slog.Any("error", err))
	}
}

// inflight tracks running requests that notifications/cancelled can name.
type inflight struct {
	mu sync.Mutex
	m  map[string]map[string]context.CancelCauseFunc
}

func (f *inflight) add(scope, id string, cancel context.CancelCauseFunc) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]map[string]context.CancelCauseFunc{}
	}
	ids := f.m[scope]
	if ids == nil {
		ids = map[string]context.CancelCauseFunc{}
		f.m[scope] = ids
	}
	if _, taken := ids[id]; taken { // a reused ID: only the first is cancellable
		return func() {}
	}
	ids[id] = cancel
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(ids, id)
		if len(f.m[scope]) == 0 {
			delete(f.m, scope)
		}
	}
}

func (f *inflight) cancel(scope, id string) {
	f.mu.Lock()
	cancel := f.m[scope][id]
	f.mu.Unlock()
	if cancel != nil {
		cancel(errCancelled)
	}
}

func (f *inflight) cancelScope(scope string) {
	f.mu.Lock()
	ids := f.m[scope]
	cancels := make([]context.CancelCauseFunc, 0, len(ids))
	for _, c := range ids {
		cancels = append(cancels, c)
	}
	f.mu.Unlock()
	for _, c := range cancels {
		c(errCancelled)
	}
}
