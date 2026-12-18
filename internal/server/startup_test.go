package server

import (
	"context"
	"fn-terminal/internal/config"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/wire"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStartupEndpointReadsAndSavesOnlyForThisPage(t *testing.T) {
	saved := "before"
	c := config.Defaults()
	c.Enabled = true
	options := Options{Config: c, Development: true,
		CheckLogin: func(_ context.Context, _ identity.Claims, token string) error {
			if token != goodToken {
				return refusal{code: wire.CodeLoginRequired}
			}
			return nil
		},
		Startup: func(_ context.Context, _ identity.Claims, _ string, script *string) (any, error) {
			if script != nil {
				if *script == "bad" {
					return nil, refusal{code: wire.CodeInvalidScript}
				}
				saved = *script
			}
			return map[string]string{"script": saved}, nil
		}}
	call := func(h http.Handler, method, body string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://localhost"+Prefix+"/api/startup", strings.NewReader(body))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := map[string]string{"Content-Type": "application/json", "X-Fnterminal-Request": "1", "Origin": "http://localhost"}
	h := New(options)
	if w := call(h, "GET", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "before") {
		t.Fatalf("read: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", `{"script":"evil"}`, map[string]string{"Content-Type": "text/plain", "Origin": "http://evil.example"}); w.Code != 403 || saved != "before" {
		t.Fatalf("cross-site save: %d %q", w.Code, saved)
	}
	if w := call(h, "POST", `{}`, page); w.Code != 400 || saved != "before" {
		t.Fatalf("missing script: %d %q", w.Code, saved)
	}
	if w := call(h, "POST", `{"script":"bad"}`, page); w.Code != 400 {
		t.Fatalf("refused script: %d", w.Code)
	}
	if w := call(h, "POST", `{"script":""}`, page); w.Code != 200 || saved != "" {
		t.Fatalf("turning it off: %d %q", w.Code, saved)
	}
	if w := call(h, "DELETE", "", page); w.Code != 405 {
		t.Fatalf("other method: %d", w.Code)
	}

	options.RequireLogin = true
	h = New(options)
	for _, method := range []string{"GET", "POST"} {
		if w := call(h, method, `{"script":"planted"}`, page); w.Code != 401 || saved != "" {
			t.Fatalf("%s without login: %d %q", method, w.Code, saved)
		}
	}
	page[loginHeader] = goodToken
	if w := call(h, "POST", `{"script":"mine"}`, page); w.Code != 200 || saved != "mine" {
		t.Fatalf("logged-in save: %d %q", w.Code, saved)
	}
}
