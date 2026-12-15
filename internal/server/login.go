package server

import (
	"context"
	"encoding/json"
	"errors"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/wire"
	"io"
	"log/slog"
	"net/http"
	"strconv"
)

// LoginFunc verifies the account password (in the root broker) and returns a
// login token. CheckLoginFunc reports nil while token is still valid.
type LoginFunc func(ctx context.Context, c identity.Claims, password string) (string, error)
type CheckLoginFunc func(ctx context.Context, c identity.Claims, token string) error

// LoginRefusal is implemented by broker errors that explain a refused login.
type LoginRefusal interface {
	error
	LoginCode() string
	LoginRetryAfter() int
}

// The page keeps the token in memory only and sends it with each ticket request.
const loginHeader = "X-Fnterminal-Login"

func requestLogin(r *http.Request) string {
	if len(r.Header.Values(loginHeader)) != 1 {
		return ""
	}
	return r.Header.Get(loginHeader)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type loginFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func serveLogin(w http.ResponseWriter, r *http.Request, c identity.Claims, o Options, logger *slog.Logger) {
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if !o.RequireLogin || o.Login == nil {
		http.NotFound(w, r)
		return
	}
	if reason := rejectCrossSite(r, o.Config.AllowedOrigins); reason != "" {
		logger.Warn("terminal login rejected", "reason", reason)
		http.Error(w, "登录请求被拒绝: "+reason, http.StatusForbidden)
		return
	}
	var input struct {
		Password string `json:"password"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&input) != nil || d.Decode(&extra) != io.EOF || input.Password == "" {
		writeJSON(w, http.StatusBadRequest, loginFailure{Code: wire.CodeLoginInvalid, Message: "请输入密码"})
		return
	}
	token, e := o.Login(r.Context(), c, input.Password)
	var refusal LoginRefusal
	switch {
	case e == nil:
		writeJSON(w, http.StatusOK, struct {
			Token string `json:"token"`
		}{token})
	case errors.As(e, &refusal) && refusal.LoginCode() == wire.CodeLoginLocked:
		w.Header().Set("Retry-After", strconv.Itoa(refusal.LoginRetryAfter()))
		writeJSON(w, http.StatusTooManyRequests, loginFailure{Code: wire.CodeLoginLocked, Message: refusal.Error()})
	case errors.As(e, &refusal) && refusal.LoginCode() == wire.CodeLoginInvalid:
		writeJSON(w, http.StatusUnauthorized, loginFailure{Code: wire.CodeLoginInvalid, Message: "密码错误"})
	case errors.As(e, &refusal):
		writeJSON(w, http.StatusForbidden, loginFailure{Code: refusal.LoginCode(), Message: refusal.Error()})
	default:
		logger.Warn("terminal login unavailable", "uid", c.UID, "error", e)
		writeJSON(w, http.StatusServiceUnavailable, loginFailure{Message: "暂时无法验证密码，请稍后再试"})
	}
}

// checkTicketLogin returns the caller's valid login token, or writes 401 and
// returns ok=false. Without the store edition it returns "", true.
func checkTicketLogin(w http.ResponseWriter, r *http.Request, c identity.Claims, o Options) (string, bool) {
	if !o.RequireLogin {
		return "", true
	}
	token := requestLogin(r)
	if len(token) != 43 || o.CheckLogin == nil || o.CheckLogin(r.Context(), c, token) != nil {
		writeJSON(w, http.StatusUnauthorized, loginFailure{Code: wire.CodeLoginRequired, Message: "请先登录"})
		return "", false
	}
	return token, true
}
