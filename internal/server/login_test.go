package server

import (
	"context"
	"encoding/json"
	"errors"
	"fn-terminal/internal/config"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/terminal"
	"fn-terminal/internal/wire"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type refusal struct {
	code  string
	retry int
}

func (r refusal) Error() string        { return "refused: " + r.code }
func (r refusal) LoginCode() string    { return r.code }
func (r refusal) LoginRetryAfter() int { return r.retry }

const goodToken = "GOODgoodGOODgoodGOODgoodGOODgoodGOODgoodGOO"

func storeServer(t *testing.T, connected chan<- string) http.Handler {
	t.Helper()
	c := config.Defaults()
	c.Enabled = true
	return New(Options{
		Config:       c,
		Development:  true,
		RequireLogin: true,
		Login: func(_ context.Context, _ identity.Claims, password string) (string, error) {
			switch password {
			case "secret":
				return goodToken, nil
			case "locked":
				return "", refusal{code: wire.CodeLoginLocked, retry: 42}
			case "broken":
				return "", errors.New("broker unavailable")
			}
			return "", refusal{code: wire.CodeLoginInvalid}
		},
		CheckLogin: func(_ context.Context, _ identity.Claims, token string) error {
			if token != goodToken {
				return refusal{code: wire.CodeLoginRequired}
			}
			return nil
		},
		Connect: func(_ context.Context, _ identity.Claims, _ terminal.Size, login string) (net.Conn, error) {
			local, peer := net.Pipe()
			connected <- login
			go func() { defer peer.Close(); time.Sleep(time.Second) }()
			return local, nil
		},
	})
}

func loginRequest(password string) *http.Request {
	b, _ := json.Marshal(map[string]string{"password": password})
	r := httptest.NewRequest("POST", "http://localhost"+Prefix+"/api/login", strings.NewReader(string(b)))
	r.Header.Set("Origin", "https://nas.fnos.net")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Fnterminal-Request", "1")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

func TestStoreEditionAnnouncesLoginRequirement(t *testing.T) {
	for _, store := range []bool{false, true} {
		c := config.Defaults()
		c.Enabled = true
		h := New(Options{Config: c, Development: true, RequireLogin: store})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost"+Prefix+"/api/me", nil))
		var me struct {
			LoginRequired bool `json:"login_required"`
		}
		if json.Unmarshal(w.Body.Bytes(), &me) != nil || me.LoginRequired != store {
			t.Fatalf("store=%v: %s", store, w.Body)
		}
	}
}

func TestLoginEndpointResponses(t *testing.T) {
	h := storeServer(t, make(chan string, 1))
	for _, tc := range []struct {
		password, want string
		status         int
	}{
		{"secret", `"token":"` + goodToken + `"`, 200},
		{"wrong", wire.CodeLoginInvalid, 401},
		{"locked", wire.CodeLoginLocked, 429},
		{"broken", "暂时无法验证密码", 503},
		{"", wire.CodeLoginInvalid, 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, loginRequest(tc.password))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("password %q: %d %s", tc.password, w.Code, w.Body)
		}
		if tc.password == "locked" && w.Header().Get("Retry-After") != "42" {
			t.Fatal("missing Retry-After for a locked account")
		}
		if w.Code != 200 && strings.Contains(w.Body.String(), goodToken) {
			t.Fatal("token leaked on failure")
		}
	}
}

func TestLoginEndpointRejectsCrossSiteRequests(t *testing.T) {
	h := storeServer(t, make(chan string, 1))
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-Fnterminal-Request") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		func(r *http.Request) { r.Method = "GET" },
	} {
		r := loginRequest("secret")
		mutate(r)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code < 400 || strings.Contains(w.Body.String(), goodToken) {
			t.Fatalf("cross-site login succeeded: %d %s", w.Code, w.Body)
		}
	}
}

func TestDefaultEditionHasNoLoginEndpoint(t *testing.T) {
	c := config.Defaults()
	c.Enabled = true
	h := New(Options{Config: c, Development: true})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, loginRequest("secret"))
	if w.Code != 404 {
		t.Fatalf("login endpoint served without the store edition: %d", w.Code)
	}
}

func TestStoreTicketRequiresLoginAndCarriesItToTheBroker(t *testing.T) {
	connected := make(chan string, 1)
	h := storeServer(t, connected)
	const origin = "https://nas.fnos.net"
	for _, token := range []string{"", "BADbadBADbadBADbadBADbadBADbadBADbadBADbadB"} {
		r := ticketRequest(origin)
		if token != "" {
			r.Header.Set(loginHeader, token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || !strings.Contains(w.Body.String(), wire.CodeLoginRequired) || strings.Contains(w.Body.String(), `"ticket"`) {
			t.Fatalf("ticket issued without a valid login (%q): %d %s", token, w.Code, w.Body)
		}
	}
	r := ticketRequest(origin)
	r.Header.Set(loginHeader, goodToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var response struct {
		Ticket string `json:"ticket"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil {
		t.Fatalf("logged-in ticket refused: %d %s", w.Code, w.Body)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+Prefix+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}, Subprotocols: []string{websocketProtocol, ticketProtocolPrefix + response.Ticket}})
	if e != nil {
		t.Fatal(e)
	}
	defer ws.CloseNow()
	select {
	case login := <-connected:
		if login != goodToken {
			t.Fatalf("broker received %q, want the login token", login)
		}
	case <-ctx.Done():
		t.Fatal("broker never dialled")
	}
}
