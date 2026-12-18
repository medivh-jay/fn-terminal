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
)

// StartupFunc returns the caller's startup script settings as JSON-ready data,
// saving script first unless it is nil.
type StartupFunc func(ctx context.Context, c identity.Claims, login string, script *string) (any, error)

// serveStartup reads (GET) or saves (POST) the caller's own startup script.
func serveStartup(w http.ResponseWriter, r *http.Request, c identity.Claims, o Options, logger *slog.Logger) {
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if o.Startup == nil {
		http.NotFound(w, r)
		return
	}
	var script *string
	if r.Method == http.MethodPost {
		if reason := rejectCrossSite(r, o.Config.AllowedOrigins); reason != "" {
			logger.Warn("startup script rejected", "reason", reason)
			http.Error(w, "设置请求被拒绝: "+reason, http.StatusForbidden)
			return
		}
		var input struct {
			Script *string `json:"script"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, wire.MaxPayload))
		d.DisallowUnknownFields()
		var extra any
		if d.Decode(&input) != nil || d.Decode(&extra) != io.EOF || input.Script == nil {
			writeJSON(w, http.StatusBadRequest, loginFailure{Code: wire.CodeInvalidScript, Message: "启动脚本无效或过长"})
			return
		}
		script = input.Script
	}
	login, ok := checkTicketLogin(w, r, c, o)
	if !ok {
		return
	}
	result, e := o.Startup(r.Context(), c, login, script)
	var refusal LoginRefusal
	switch {
	case e == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.As(e, &refusal) && refusal.LoginCode() == wire.CodeInvalidScript:
		writeJSON(w, http.StatusBadRequest, loginFailure{Code: wire.CodeInvalidScript, Message: refusal.Error()})
	case errors.As(e, &refusal) && refusal.LoginCode() == wire.CodeLoginRequired:
		writeJSON(w, http.StatusUnauthorized, loginFailure{Code: wire.CodeLoginRequired, Message: "请先登录"})
	default:
		logger.Warn("startup script unavailable", "uid", c.UID, "error", e)
		writeJSON(w, http.StatusServiceUnavailable, loginFailure{Message: "暂时无法读取或保存启动脚本，请稍后再试"})
	}
}
