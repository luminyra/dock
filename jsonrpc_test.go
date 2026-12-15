package dock

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"testing"
)

func TestDecodeBody(t *testing.T) {
	for _, tc := range []struct {
		body    string
		kind    messageKind
		invalid int
		batch   bool
		err     int
	}{
		{body: `{"jsonrpc":"2.0","id":1,"method":"ping"}`, kind: kindRequest},
		{body: ` {"jsonrpc":"2.0","id":"a","method":"ping","params":null} `, kind: kindRequest},
		{body: `{"jsonrpc":"2.0","method":"notifications/x"}`, kind: kindNotification},
		{body: `{"jsonrpc":"2.0","id":1,"result":{}}`, kind: kindResponse},
		{body: `{"jsonrpc":"2.0","id":1,"error":{"code":1,"message":"x"}}`, kind: kindResponse},
		{body: `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":1e3,"method":"ping"}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":{},"method":"ping"}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":1,"method":""}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":1,"method":"x","result":1}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":1,"method":5}`, invalid: CodeInvalidRequest},
		{body: `{"jsonrpc":"2.0","id":1,"method":"x","method":"y"}`, err: CodeParseError}, // duplicate names
		{body: `{"jsonrpc":"2.0","id":1,"method":"x","params":"s"}`, kind: kindRequest, invalid: CodeInvalidParams},
		{body: `{"jsonrpc":"2.0"}`, invalid: CodeInvalidRequest},
		{body: `"x"`, invalid: CodeInvalidRequest},
		{body: `[{"jsonrpc":"2.0","method":"a"},1]`, batch: true, kind: kindNotification},
		{body: `[]`, batch: true, err: CodeInvalidRequest},
		{body: ``, err: CodeParseError},
		{body: `{"jsonrpc":"2.0"`, err: CodeParseError},
		{body: `{} {}`, err: CodeParseError},
	} {
		msgs, batch, e := decodeBody([]byte(tc.body))
		if tc.err != 0 {
			if e == nil || e.Code != tc.err {
				t.Errorf("%s: error %+v, want %d", tc.body, e, tc.err)
			}
			continue
		}
		if e != nil || batch != tc.batch {
			t.Errorf("%s: error %+v, batch %v", tc.body, e, batch)
			continue
		}
		m := msgs[0]
		if m.kind != tc.kind {
			t.Errorf("%s: kind %d, want %d", tc.body, m.kind, tc.kind)
		}
		if got := 0; m.invalid != nil {
			got = m.invalid.Code
			if got != tc.invalid {
				t.Errorf("%s: invalid %d, want %d", tc.body, got, tc.invalid)
			}
		} else if tc.invalid != 0 {
			t.Errorf("%s: valid, want %d", tc.body, tc.invalid)
		}
	}
}

// FuzzDecodeBody checks that the decoder never panics, that every message
// it accepts is well formed, and that every response to it encodes.
func FuzzDecodeBody(f *testing.F) {
	for _, seed := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
		`[{"jsonrpc":"2.0","id":"a","method":"ping"},{"jsonrpc":"2.0","id":2,"result":{}}]`,
		`{"jsonrpc":"2.0","id":null,"method":"x"}`,
		`[]`, `[1,2]`, `{`, `"`, `null`, `{"jsonrpc":"2.0","id":-0,"method":"m","params":[]}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		msgs, batch, e := decodeBody(body)
		if e != nil {
			if msgs != nil || e.status == 0 {
				t.Fatalf("error %+v with messages %v", e, msgs)
			}
			return
		}
		if len(msgs) == 0 || (!batch && len(msgs) != 1) {
			t.Fatalf("decoded %d messages, batch %v", len(msgs), batch)
		}
		for _, m := range msgs {
			switch {
			case m.kind == 0 && m.invalid == nil:
				t.Fatal("message without kind or error")
			case m.kind == kindRequest && !validID(m.id):
				t.Fatalf("request with id %q", m.id)
			case m.kind == kindRequest && m.method == "":
				t.Fatal("request without method")
			case m.kind == kindNotification && m.id != nil:
				t.Fatal("notification with id")
			}
			if m.params != nil && !jsontext.Value(m.params).IsValid() {
				t.Fatalf("invalid params %q", m.params)
			}
			if _, err := json.Marshal(newResponse(m.id, nil, m.invalid)); err != nil {
				t.Fatalf("response does not encode: %v", err)
			}
		}
	})
}
