package dock

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"sync"
)

// JSON-RPC and MCP error codes.
const (
	CodeParseError           = -32700
	CodeInvalidRequest       = -32600
	CodeMethodNotFound       = -32601
	CodeInvalidParams        = -32602
	CodeInternalError        = -32603
	CodeHeaderMismatch       = -32020
	CodeUnsupportedVersion   = -32022
	CodeRequestCancelled     = -32800
	jsonrpcVersion           = "2.0"
	methodInitialize         = "initialize"
	methodDiscover           = "server/discover"
	methodPing               = "ping"
	methodToolsList          = "tools/list"
	methodToolsCall          = "tools/call"
	notificationCancelled    = "notifications/cancelled"
	notificationProgress     = "notifications/progress"
	metaProtocolVersion      = "io.modelcontextprotocol/protocolVersion"
	metaClientCapabilities   = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo           = "io.modelcontextprotocol/serverInfo"
	resultTypeComplete       = "complete"
	defaultMaxBodyBytes      = 4 << 20
	defaultPageSize          = 50
	maxCursorBytes           = 256
	headerSessionID          = "Mcp-Session-Id"
	headerProtocolVersion    = "Mcp-Protocol-Version"
	headerMethod             = "Mcp-Method"
	headerName               = "Mcp-Name"
	contentTypeJSON          = "application/json"
	contentTypeEventStream   = "text/event-stream"
	assumedVersionWithoutHdr = Version20250326
)

// wireError is a JSON-RPC error object. status is the HTTP status of a
// response that carries only this error; zero means 200.
type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitzero"`
	status  int
}

func rpcErr(code int, message string) *wireError {
	return &wireError{Code: code, Message: message}
}

func (e *wireError) withStatus(status int) *wireError {
	e.status = status
	return e
}

func (e *wireError) withData(data any) *wireError {
	e.Data = data
	return e
}

// wireMessage is any JSON-RPC message as it arrives. Raw values keep the
// difference between an absent member (nil) and null.
type wireMessage struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  *string        `json:"method,omitzero"`
	Params  jsontext.Value `json:"params,omitzero"`
	Result  jsontext.Value `json:"result,omitzero"`
	Error   jsontext.Value `json:"error,omitzero"`
}

type messageKind uint8

const (
	kindRequest messageKind = iota + 1
	kindNotification
	kindResponse
)

// message is a decoded inbound JSON-RPC message. invalid is set when the
// message is not a valid JSON-RPC message; id is then null unless the id
// itself was valid.
type message struct {
	kind    messageKind
	id      jsontext.Value
	method  string
	params  jsontext.Value
	invalid *wireError
}

// maxBatch is the most messages a batch may hold, and batchWorkers the
// most of its requests that run at once, so that one body cannot start
// thousands of tool calls.
const (
	maxBatch     = 100
	batchWorkers = 8
)

// decodeBody decodes one message or, when the body is a JSON array, a batch.
// It returns a parse error for malformed JSON and an invalid-request error
// for an empty batch; each batch member that is not a valid message comes
// back with invalid set, as JSON-RPC answers it individually.
func decodeBody(body []byte) ([]message, bool, *wireError) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || !jsontext.Value(body).IsValid() {
		return nil, false, rpcErr(CodeParseError, "parse error").withStatus(http.StatusBadRequest)
	}
	if body[0] != '[' {
		return []message{decodeMessage(body)}, false, nil
	}
	var raws []jsontext.Value
	if err := json.Unmarshal(body, &raws); err != nil {
		return nil, false, rpcErr(CodeParseError, "parse error").withStatus(http.StatusBadRequest)
	}
	if len(raws) == 0 {
		return nil, true, rpcErr(CodeInvalidRequest, "empty batch").withStatus(http.StatusBadRequest)
	}
	if len(raws) > maxBatch {
		return nil, true, rpcErr(CodeInvalidRequest, fmt.Sprintf("batch of %d messages exceeds the limit of %d", len(raws), maxBatch)).withStatus(http.StatusBadRequest)
	}
	msgs := make([]message, len(raws))
	for i, raw := range raws {
		msgs[i] = decodeMessage(raw)
	}
	return msgs, true, nil
}

// checkBatch reports why version does not allow batches, or nil.
func checkBatch(version string) *wireError {
	if allowsBatch(version) {
		return nil
	}
	return rpcErr(CodeInvalidRequest, "protocol version "+version+" does not allow batches").withStatus(http.StatusBadRequest)
}

// startBatch handles the notifications of a batch and starts its requests, at
// most batchWorkers at once. wait returns the responses in the order of msgs
// once every request has finished. A request cancelled by
// notifications/cancelled gets error -32800 if answerCancelled is set, as
// JSON over HTTP does, and no response otherwise, as over stdio.
func (s *Server) startBatch(ctx context.Context, x *exchange, msgs []message, answerCancelled bool) (wait func() []wireResponse) {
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
				if answerCancelled || e == nil || e.Code != CodeRequestCancelled {
					responses[i] = new(newResponse(m.id, res, e))
				}
			})
		case m.kind == kindNotification:
			s.notify(x, m)
		}
	}
	return func() []wireResponse {
		wg.Wait()
		out := make([]wireResponse, 0, len(responses))
		for _, r := range responses {
			if r != nil {
				out = append(out, *r)
			}
		}
		return out
	}
}

func decodeMessage(raw []byte) message {
	invalid := func(why string) message {
		return message{invalid: rpcErr(CodeInvalidRequest, "invalid request: "+why).withStatus(http.StatusBadRequest)}
	}
	if len(raw) == 0 || raw[0] != '{' {
		return invalid("not an object")
	}
	var w wireMessage
	if err := json.Unmarshal(raw, &w); err != nil {
		return invalid("malformed message")
	}
	if w.JSONRPC != jsonrpcVersion {
		return invalid(`jsonrpc must be "2.0"`)
	}
	if w.Method == nil {
		if w.Result == nil && w.Error == nil {
			return invalid("no method, result or error")
		}
		return message{kind: kindResponse, id: w.ID}
	}
	if *w.Method == "" {
		return invalid("empty method")
	}
	if w.Result != nil || w.Error != nil {
		return invalid("method together with result or error")
	}
	params := w.Params
	if params.Kind() == 'n' {
		params = nil
	}
	if w.ID == nil {
		return message{kind: kindNotification, method: *w.Method, params: params}
	}
	if !validID(w.ID) {
		return invalid("id must be a string or an integer")
	}
	m := message{kind: kindRequest, id: w.ID, method: *w.Method, params: params}
	if params != nil && params.Kind() != '{' {
		m.invalid = rpcErr(CodeInvalidParams, "params must be an object")
	}
	return m
}

// validID accepts a JSON string or an integer without fraction or exponent.
func validID(id jsontext.Value) bool {
	switch id.Kind() {
	case '"':
		return true
	case '0':
		return !bytes.ContainsAny(id, ".eE")
	}
	return false
}

// wireResponse is an outbound response. A nil ID is written as null.
type wireResponse struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result,omitzero"`
	Error   *wireError     `json:"error,omitzero"`
}

func newResponse(id jsontext.Value, result any, e *wireError) wireResponse {
	if id == nil {
		id = jsontext.Value("null")
	}
	if e == nil && result == nil {
		result = struct{}{}
	}
	return wireResponse{JSONRPC: jsonrpcVersion, ID: id, Result: result, Error: e}
}

// encodeMessage encodes an outbound message. Tool output is user data that
// may not encode, such as structured content with invalid UTF-8: a response
// that does not encode is answered with an internal error instead, and any
// other message that does not encode reports false. Batches need no such
// care, as the revision that allows them carries no structured content.
func encodeMessage(v any) ([]byte, bool) {
	data, err := json.Marshal(v)
	if err == nil {
		return data, true
	}
	r, ok := v.(wireResponse)
	if !ok {
		return nil, false
	}
	data, err = json.Marshal(newResponse(r.ID, nil, rpcErr(CodeInternalError, "internal error")))
	return data, err == nil
}

type wireNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitzero"`
}

// requestMeta is the _meta of a request's params, with the members dock
// reads.
type requestMeta struct {
	ProgressToken      jsontext.Value `json:"progressToken,omitzero"`
	ProtocolVersion    *string        `json:"io.modelcontextprotocol/protocolVersion,omitzero"`
	ClientCapabilities jsontext.Value `json:"io.modelcontextprotocol/clientCapabilities,omitzero"`
}

// readMeta extracts _meta from params. A malformed _meta reads as absent;
// the method's own decoding then reports the params as invalid.
func readMeta(params jsontext.Value) requestMeta {
	var p struct {
		Meta requestMeta `json:"_meta"`
	}
	if params != nil {
		_ = json.Unmarshal(params, &p)
	}
	return p.Meta
}
