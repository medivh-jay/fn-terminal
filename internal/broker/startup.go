package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/startup"
	"fn-terminal/internal/wire"
	"log/slog"
	"net"
	"time"
)

// StartupRequest reads the caller's startup script, or saves Script first.
type StartupRequest struct {
	Claims identity.Claims `json:"claims"`
	Login  string          `json:"login,omitempty"`
	Script *string         `json:"script,omitempty"`
}
type StartupResult struct {
	Script     string `json:"script"`
	Default    string `json:"default"`
	Customized bool   `json:"customized"`
}

// encode is json.Marshal without HTML escaping, which would inflate scripts
// beyond a frame.
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return b.Bytes(), err
}

func (s *Server) handleStartup(c net.Conn, b []byte) {
	var r StartupRequest
	if s.Startup == nil || decodeLimit(b, &r, wire.MaxPayload) != nil || !s.Config.Enabled {
		writeFailure(c, Failure{Message: "无法读取启动脚本设置"})
		return
	}
	a, e := s.resolve(r.Claims)
	if e != nil {
		writeFailure(c, Failure{Message: "此系统账号未获准使用交互式终端"})
		return
	}
	// In the store edition a desktop session without the password must not be
	// able to plant commands that run after the next login.
	if s.logins != nil && !s.logins.valid(r.Login, a.UID, false) {
		writeFailure(c, Failure{Message: "请先登录", Code: wire.CodeLoginRequired})
		return
	}
	if r.Script != nil {
		e = s.Startup.Save(a.UID, a.Username, *r.Script)
		if errors.Is(e, startup.ErrTooLarge) || errors.Is(e, startup.ErrInvalid) {
			writeFailure(c, Failure{Message: e.Error(), Code: wire.CodeInvalidScript})
			return
		}
	}
	result := StartupResult{Default: startup.Default}
	if e == nil {
		result.Script, result.Customized, e = s.Startup.Load(a.UID, a.Username)
	}
	if e != nil {
		slog.Warn("startup script unavailable", "uid", a.UID, "error", e)
		writeFailure(c, Failure{Message: "无法读取或保存启动脚本，请查看应用日志"})
		return
	}
	if b, e = encode(result); e == nil {
		_ = wire.Write(c, wire.Ready, b)
	}
}

// startupScript never keeps a terminal from opening: without a readable
// script the shell simply starts without one.
func (s *Server) startupScript(a identity.Account) string {
	if s.Startup == nil {
		return ""
	}
	script, _, e := s.Startup.Load(a.UID, a.Username)
	if e != nil {
		slog.Warn("startup script skipped", "uid", a.UID, "error", e)
	}
	return script
}

// Startup reads the caller's startup script, saving script first unless nil.
func Startup(ctx context.Context, path string, c identity.Claims, login string, script *string) (StartupResult, error) {
	var r StartupResult
	reply, e := request(ctx, path, wire.Startup, StartupRequest{Claims: c, Login: login, Script: script}, 5*time.Second)
	if e == nil {
		e = json.Unmarshal(reply, &r)
	}
	return r, e
}
