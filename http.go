package dock

import (
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// ServeHTTP serves the Streamable HTTP transport at whatever path the
// server is mounted on.
//
// POST carries one JSON-RPC message, or a batch for 2025-03-26 clients.
// Requests are answered with application/json, or with a text/event-stream
// when the client accepts one and a tools/call reports progress; the stream
// carries the progress notifications and then the response. Notifications
// and responses get 202. DELETE ends a session when Options.Sessions is set.
// GET, which would open a stream of server-initiated messages, gets 405:
// dock sends no server-initiated messages.
//
// Every request first passes the Origin and Host checks described at
// Options.AllowedOrigins and Options.AllowedHosts, and then Identity. Mount
// the authentication middleware, such as a seal verifier's HTTP method, in
// front of the server.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e := s.checkOrigin(r); e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodDelete:
		s.deleteSession(w, r)
	default:
		s.methodNotAllowed(w)
	}
}

func (s *Server) methodNotAllowed(w http.ResponseWriter) {
	allow := "POST"
	if s.opts.Sessions != nil {
		allow = "POST, DELETE"
	}
	w.Header().Set("Allow", allow)
	e := rpcErr(CodeInvalidRequest, "method not allowed")
	writeResponse(w, newResponse(nil, nil, e), http.StatusMethodNotAllowed)
}

// checkOrigin rejects requests from unexpected hosts and browser origins
// with 403, against DNS rebinding and cross-site requests.
func (s *Server) checkOrigin(r *http.Request) *wireError {
	forbidden := func(why string) *wireError {
		return rpcErr(CodeInvalidRequest, "forbidden: "+why).withStatus(http.StatusForbidden)
	}
	host := strings.ToLower(r.Host)
	if len(s.hosts) > 0 {
		if !slices.Contains(s.hosts, host) {
			return forbidden("host not allowed")
		}
	} else if loopbackConn(r) && !loopbackHost(host) {
		return forbidden("host not allowed")
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return nil
	}
	o, ok := normalizeOrigin(origin)
	switch {
	case !ok:
		return forbidden("origin not allowed")
	case len(s.origins) > 0:
		if !slices.Contains(s.origins, o) {
			return forbidden("origin not allowed")
		}
	case o[strings.Index(o, "://")+3:] != host:
		return forbidden("origin not allowed")
	}
	return nil
}

// normalizeOrigin returns scheme://host[:port] in lower case for an http or
// https origin.
func normalizeOrigin(o string) (string, bool) {
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), true
}

func loopbackConn(r *http.Request) bool {
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// accepts reports whether the Accept header admits JSON and event streams.
// A missing header admits JSON only.
func accepts(r *http.Request) (jsonOK, sseOK bool) {
	values := r.Header.Values("Accept")
	if len(values) == 0 {
		return true, false
	}
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			mt, _, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err != nil {
				continue
			}
			switch mt {
			case "*/*":
				jsonOK, sseOK = true, true
			case contentTypeJSON, "application/*":
				jsonOK = true
			case contentTypeEventStream, "text/*":
				sseOK = true
			}
		}
	}
	return jsonOK, sseOK
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != contentTypeJSON {
		e := rpcErr(CodeInvalidRequest, "Content-Type must be application/json")
		writeResponse(w, newResponse(nil, nil, e), http.StatusUnsupportedMediaType)
		return
	}
	jsonOK, sseOK := accepts(r)
	if !jsonOK && !sseOK {
		e := rpcErr(CodeInvalidRequest, "Accept must allow application/json or text/event-stream")
		writeResponse(w, newResponse(nil, nil, e), http.StatusNotAcceptable)
		return
	}
	p, e := s.principal(r)
	if e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBody))
	if err != nil {
		status := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			status = http.StatusRequestEntityTooLarge
		}
		e := rpcErr(CodeInvalidRequest, "cannot read request body")
		writeResponse(w, newResponse(nil, nil, e), status)
		return
	}
	msgs, batch, e := decodeBody(body)
	if e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	if batch {
		s.postBatch(w, r, p, msgs)
		return
	}
	m := msgs[0]
	switch {
	case m.kind == 0:
		writeResponse(w, newResponse(nil, nil, m.invalid), m.invalid.status)
	case m.kind == kindRequest && m.method == methodInitialize:
		s.postInitialize(w, r, p, m)
	case readMeta(m.params).ProtocolVersion != nil:
		s.postModern(w, r, p, m, jsonOK, sseOK)
	default:
		s.postLegacy(w, r, p, m, jsonOK, sseOK)
	}
}

func (s *Server) principal(r *http.Request) (Principal, *wireError) {
	p, err := s.identity.Principal(r.Context())
	switch {
	case err == nil:
		return p, nil
	case errors.Is(err, ErrUnauthenticated):
		return Principal{}, rpcErr(CodeInvalidRequest, "unauthenticated").withStatus(http.StatusUnauthorized)
	}
	s.log.ErrorContext(r.Context(), "dock: identity", slog.Any("error", err))
	return Principal{}, rpcErr(CodeInternalError, "internal error").withStatus(http.StatusInternalServerError)
}

func (s *Server) postInitialize(w http.ResponseWriter, r *http.Request, p Principal, m message) {
	if m.invalid != nil {
		writeResponse(w, newResponse(m.id, nil, m.invalid), http.StatusOK)
		return
	}
	res, v, e := s.initialize(m.params)
	if e != nil {
		writeResponse(w, newResponse(m.id, nil, e), http.StatusOK)
		return
	}
	if s.opts.Sessions != nil {
		sess := Session{ID: newSessionID(), Version: v, Subject: p.Subject, Tenant: p.Tenant, Created: time.Now()}
		if err := s.opts.Sessions.Create(r.Context(), sess); err != nil {
			s.log.ErrorContext(r.Context(), "dock: create session", slog.Any("error", err))
			e := rpcErr(CodeInternalError, "internal error")
			writeResponse(w, newResponse(m.id, nil, e), http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerSessionID, sess.ID)
	}
	writeResponse(w, newResponse(m.id, res, nil), http.StatusOK)
}

// postModern serves a 2026-07-28 message: stateless, versioned by _meta,
// with routing headers that must match the body. A client disconnect
// cancels the request.
func (s *Server) postModern(w http.ResponseWriter, r *http.Request, p Principal, m message, jsonOK, sseOK bool) {
	meta := readMeta(m.params)
	v := *meta.ProtocolVersion
	if e := checkModern(m, meta); e != nil {
		writeResponse(w, newResponse(m.id, nil, e), e.status)
		return
	}
	mismatch := func(header string) {
		e := rpcErr(CodeHeaderMismatch, "Header mismatch: "+header+" does not match the request body").withStatus(http.StatusBadRequest)
		writeResponse(w, newResponse(m.id, nil, e), e.status)
	}
	if r.Header.Get(headerProtocolVersion) != v {
		mismatch("MCP-Protocol-Version")
		return
	}
	x := &exchange{version: v, principal: p}
	if m.kind != kindRequest {
		s.notify(x, m)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if headerValue(r.Header.Get(headerMethod)) != m.method {
		mismatch("Mcp-Method")
		return
	}
	if m.method == methodToolsCall {
		var params struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(m.params, &params)
		if headerValue(r.Header.Get(headerName)) != params.Name {
			mismatch("Mcp-Name")
			return
		}
	}
	s.respond(r.Context(), w, x, m, jsonOK, sseOK)
}

// checkModern validates the _meta of a 2026-07-28 request.
func checkModern(m message, meta requestMeta) *wireError {
	v := *meta.ProtocolVersion
	if !isModern(v) || !supported(v) {
		return rpcErr(CodeUnsupportedVersion, "Unsupported protocol version").withStatus(http.StatusBadRequest).
			withData(map[string]any{"supported": Versions(), "requested": v})
	}
	if m.kind == kindRequest && meta.ClientCapabilities.Kind() != '{' {
		return rpcErr(CodeInvalidParams, "_meta requires "+metaClientCapabilities).withStatus(http.StatusBadRequest)
	}
	return nil
}

// headerValue decodes the =?base64?…?= form of an Mcp-* header value.
func headerValue(v string) string {
	if inner, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if inner, ok = strings.CutSuffix(inner, "?="); ok {
			if b, err := base64.StdEncoding.DecodeString(inner); err == nil {
				return string(b)
			}
		}
	}
	return v
}

// legacyContext finds the protocol version and cancellation scope of a
// message from a client that used, or skipped, initialize.
func (s *Server) legacyContext(r *http.Request, p Principal) (*exchange, *wireError) {
	header := r.Header.Get(headerProtocolVersion)
	x := &exchange{principal: p, scope: "p:" + p.Subject + "\x00" + p.Tenant + "\x00" + p.Kind}
	if s.opts.Sessions != nil {
		id := r.Header.Get(headerSessionID)
		if id == "" {
			return nil, rpcErr(CodeInvalidRequest, "Bad Request: missing Mcp-Session-Id").withStatus(http.StatusBadRequest)
		}
		sess, e := s.session(r, p, id)
		if e != nil {
			return nil, e
		}
		if header != "" && header != sess.Version {
			return nil, rpcErr(CodeInvalidRequest, "Bad Request: MCP-Protocol-Version differs from the session's").withStatus(http.StatusBadRequest)
		}
		x.version, x.scope = sess.Version, "s:"+id
		return x, nil
	}
	switch {
	case header == "":
		x.version = assumedVersionWithoutHdr
	case isModern(header) && supported(header):
		return nil, rpcErr(CodeInvalidParams, "_meta requires "+metaProtocolVersion).withStatus(http.StatusBadRequest)
	case !supported(header):
		return nil, rpcErr(CodeUnsupportedVersion, "Unsupported protocol version").withStatus(http.StatusBadRequest).
			withData(map[string]any{"supported": Versions(), "requested": header})
	default:
		x.version = header
	}
	return x, nil
}

// session loads a session that p opened.
func (s *Server) session(r *http.Request, p Principal, id string) (Session, *wireError) {
	sess, ok, err := s.opts.Sessions.Get(r.Context(), id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "dock: load session", slog.Any("error", err))
		return Session{}, rpcErr(CodeInternalError, "internal error").withStatus(http.StatusInternalServerError)
	}
	if !ok || sess.Subject != p.Subject || sess.Tenant != p.Tenant {
		return Session{}, rpcErr(CodeInvalidRequest, "session not found").withStatus(http.StatusNotFound)
	}
	return sess, nil
}

// postLegacy serves a message of a 2025-11-25 or older client. A client
// disconnect does not cancel the request; notifications/cancelled does.
func (s *Server) postLegacy(w http.ResponseWriter, r *http.Request, p Principal, m message, jsonOK, sseOK bool) {
	x, e := s.legacyContext(r, p)
	if e != nil {
		writeResponse(w, newResponse(m.id, nil, e), e.status)
		return
	}
	if m.kind != kindRequest {
		s.notify(x, m)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.respond(context.WithoutCancel(r.Context()), w, x, m, jsonOK, sseOK)
}

// postBatch serves a JSON-RPC batch, which only 2025-03-26 allows.
func (s *Server) postBatch(w http.ResponseWriter, r *http.Request, p Principal, msgs []message) {
	x, e := s.legacyContext(r, p)
	if e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	if !allowsBatch(x.version) {
		e := rpcErr(CodeInvalidRequest, "protocol version "+x.version+" does not allow batches")
		writeResponse(w, newResponse(nil, nil, e), http.StatusBadRequest)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	responses := make([]*wireResponse, len(msgs))
	var wg sync.WaitGroup
	slots := make(chan struct{}, batchWorkers)
	for i, m := range msgs {
		switch {
		case m.kind == 0:
			responses[i] = new(newResponse(nil, nil, m.invalid))
		case m.kind == kindRequest && m.method == methodInitialize:
			responses[i] = new(newResponse(m.id, nil, rpcErr(CodeInvalidRequest, "initialize must not be part of a batch")))
		case m.kind == kindRequest:
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				res, e := s.dispatch(ctx, x, m)
				responses[i] = new(newResponse(m.id, res, e))
			})
		case m.kind == kindNotification:
			s.notify(x, m)
		}
	}
	wg.Wait()
	out := make([]wireResponse, 0, len(responses))
	for _, r := range responses {
		if r != nil {
			out = append(out, *r)
		}
	}
	if len(out) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeResponse(w, out, http.StatusOK)
}

// respond answers one request with JSON, or with an event stream once the
// call sends a notification. A request cancelled by notifications/cancelled
// gets no response on a stream and error -32800 as JSON.
func (s *Server) respond(ctx context.Context, w http.ResponseWriter, x *exchange, m message, jsonOK, sseOK bool) {
	var stream *sseStream
	if sseOK {
		stream = &sseStream{w: w, rc: http.NewResponseController(w)}
		x.send = func(n wireNotification) bool { return stream.send(n) }
	}
	res, e := s.dispatch(ctx, x, m)
	if stream != nil && (stream.started() || !jsonOK) {
		if e == nil || e.Code != CodeRequestCancelled {
			stream.send(newResponse(m.id, res, e))
		}
		return
	}
	status := http.StatusOK
	if e != nil && e.status != 0 {
		status = e.status
	}
	writeResponse(w, newResponse(m.id, res, e), status)
}

func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	if s.opts.Sessions == nil {
		s.methodNotAllowed(w)
		return
	}
	p, e := s.principal(r)
	if e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	id := r.Header.Get(headerSessionID)
	if id == "" {
		e := rpcErr(CodeInvalidRequest, "Bad Request: missing Mcp-Session-Id")
		writeResponse(w, newResponse(nil, nil, e), http.StatusBadRequest)
		return
	}
	if _, e := s.session(r, p, id); e != nil {
		writeResponse(w, newResponse(nil, nil, e), e.status)
		return
	}
	if err := s.opts.Sessions.Delete(r.Context(), id); err != nil {
		s.log.ErrorContext(r.Context(), "dock: delete session", slog.Any("error", err))
		e := rpcErr(CodeInternalError, "internal error")
		writeResponse(w, newResponse(nil, nil, e), http.StatusInternalServerError)
		return
	}
	s.inflight.cancelScope("s:" + id)
	w.WriteHeader(http.StatusNoContent)
}

func writeResponse(w http.ResponseWriter, v any, status int) {
	if status == 0 {
		status = http.StatusBadRequest
	}
	data, ok := encodeMessage(v)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// sseStream writes server-sent events, starting the response with the
// first event.
type sseStream struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	rc      *http.ResponseController
	begun   bool
	failure bool
}

func (s *sseStream) started() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.begun
}

func (s *sseStream) send(v any) bool {
	data, ok := encodeMessage(v)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure {
		return false
	}
	if !s.begun {
		h := s.w.Header()
		h.Set("Content-Type", contentTypeEventStream)
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		s.w.WriteHeader(http.StatusOK)
		s.begun = true
	}
	if _, err := fmt.Fprintf(s.w, "event: message\ndata: %s\n\n", data); err != nil {
		s.failure = true
		return false
	}
	if err := s.rc.Flush(); err != nil {
		s.failure = true
		return false
	}
	return true
}
