package dock_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luminyra/dock"
)

func BenchmarkExecute(b *testing.B) {
	s := newServer(b, dock.Options{}, echoTool())
	c, err := dock.NewCall("echo", []byte(`{"text":"x"}`), alice)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Execute(b.Context(), c); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHTTP(b *testing.B) {
	one := request(1, "tools/call", call("echo", map[string]any{"text": "x"}))
	for _, bc := range []struct{ name, body string }{
		{"call", one},
		{"batch", "[" + strings.Repeat(one+",", 9) + one + "]"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			s := newServer(b, dock.Options{}, echoTool())
			b.ReportAllocs()
			for b.Loop() {
				r := httptest.NewRequest("POST", "/", strings.NewReader(bc.body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Accept", "application/json")
				w := httptest.NewRecorder()
				s.ServeHTTP(w, r)
				if w.Code != 200 {
					b.Fatal(w.Code, w.Body)
				}
			}
		})
	}
}
