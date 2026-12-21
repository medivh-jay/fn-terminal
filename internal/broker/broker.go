// Package broker exposes a narrow, kernel-peer-authenticated local PTY service.
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fn-terminal/internal/config"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/startup"
	"fn-terminal/internal/terminal"
	"fn-terminal/internal/wire"
	"golang.org/x/sys/unix"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

// switchLimit bounds opening a shell through su, which includes PAM's checks.
const switchLimit = 20 * time.Second

type Hello struct {
	Claims identity.Claims `json:"claims"`
	Size   terminal.Size   `json:"size"`
	// Login is the store edition's token from a successful password login.
	Login string `json:"login,omitempty"`
}
type LoginRequest struct {
	Claims   identity.Claims `json:"claims"`
	Password string          `json:"password"`
}
type CheckRequest struct {
	Claims identity.Claims `json:"claims"`
	Login  string          `json:"login"`
}
type LoginResult struct {
	Token string `json:"token"`
}
type Failure struct {
	Message    string `json:"message"`
	Code       string `json:"code,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
}
type Server struct {
	Config      config.Config
	PeerUID     uint32
	Development bool
	quota       *terminal.Quota
	logins      *logins
	// switchUser opens shells through each login's agent, for a broker that
	// runs without root.
	switchUser bool
	// Startup holds each user's startup script; nil runs none.
	Startup *startup.Store
}

func New(c config.Config, peerUID uint32) *Server {
	return &Server{Config: c, PeerUID: peerUID, quota: terminal.NewQuota(c.MaxPerUser, c.MaxTotal)}
}

// RequirePassword makes every new session present a token obtained by
// verifying the account password (the store edition).
func (s *Server) RequirePassword(verify PasswordVerifier) *Server {
	s.logins = newLogins(verify)
	return s
}

// SwitchUser is the store edition without root: a login starts an agent as
// the user through su (agent is the command running this program's agent
// mode), and the login's shells are opened by that agent.
func (s *Server) SwitchUser(agent ...string) *Server {
	s.RequirePassword(func(ctx context.Context, a identity.Account, password string) (Handle, error) {
		g, err := terminal.StartAgent(ctx, a, password, agent...)
		if err != nil {
			return nil, err
		}
		// Once the login's terminals are all closed, end the login itself.
		g.OnIdle(func() { s.logins.revokeHandle(g) })
		return g, nil
	})
	s.logins.perUser, s.logins.total = agentMaxPerUser, agentMaxTotal
	s.switchUser = true
	return s
}

// resolve maps gateway claims to the local account the policy allows.
func (s *Server) resolve(c identity.Claims) (identity.Account, error) {
	policy := identity.Policy{MinUID: s.Config.MinUID, DeniedUID: s.PeerUID, AllowedUsers: s.Config.AllowedUsers}
	if s.Development {
		if c.UID != uint32(os.Geteuid()) {
			return identity.Account{}, errors.New("development broker serves only its own user")
		}
		policy.DeniedUID = 0
	}
	return identity.Resolve(c, policy)
}

func writeFailure(c net.Conn, f Failure) {
	b, _ := json.Marshal(f)
	_ = wire.Write(c, wire.Failure, b)
}

func (s *Server) handleLogin(ctx context.Context, c net.Conn, b []byte) {
	var r LoginRequest
	if s.logins == nil || decode(b, &r) != nil || !s.Config.Enabled {
		writeFailure(c, Failure{Message: "无法登录：终端未启用或请求无效"})
		return
	}
	a, e := s.resolve(r.Claims)
	if e != nil {
		writeFailure(c, Failure{Message: "此系统账号未获准使用交互式终端"})
		return
	}
	// Verification may take a second; keep the request alive for it.
	_ = c.SetDeadline(time.Now().Add(loginCheckLimit + loginFailDelay + 5*time.Second))
	token, wait, e := s.logins.login(ctx, a, r.Password)
	switch {
	case errors.Is(e, ErrLoginLocked):
		slog.Warn("terminal login locked", "uid", a.UID)
		writeFailure(c, Failure{Message: "密码错误次数过多，请稍后再试", Code: wire.CodeLoginLocked, RetryAfter: int(wait.Seconds()) + 1})
	case errors.Is(e, ErrLoginInvalid):
		slog.Warn("terminal login failed", "uid", a.UID)
		writeFailure(c, Failure{Message: "密码错误", Code: wire.CodeLoginInvalid})
	case e != nil:
		slog.Warn("terminal login unavailable", "uid", a.UID, "error", e)
		writeFailure(c, Failure{Message: "暂时无法验证密码，请稍后再试"})
	default:
		slog.Info("terminal login", "uid", a.UID)
		out, _ := json.Marshal(LoginResult{Token: token})
		_ = wire.Write(c, wire.Ready, out)
	}
}

func (s *Server) handleCheck(c net.Conn, b []byte) {
	var r CheckRequest
	if s.logins == nil || decode(b, &r) != nil {
		writeFailure(c, Failure{Message: "请求无效"})
		return
	}
	a, e := s.resolve(r.Claims)
	if e != nil || !s.logins.valid(r.Login, a.UID, false) {
		writeFailure(c, Failure{Message: "请先登录", Code: wire.CodeLoginRequired})
		return
	}
	_ = wire.Write(c, wire.Ready, []byte("{}"))
}
func decode(b []byte, v any) error { return decodeLimit(b, v, 2048) }
func decodeLimit(b []byte, v any, limit int) error {
	if len(b) > limit {
		return errors.New("control message too large")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("extra control data")
	}
	return nil
}
func PeerUID(c *net.UnixConn) (uint32, error) {
	raw, e := c.SyscallConn()
	if e != nil {
		return 0, e
	}
	var uid uint32
	var inner error
	e = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		inner = err
		if err == nil {
			uid = cred.Uid
		}
	})
	if e != nil {
		return 0, e
	}
	return uid, inner
}
func (s *Server) Serve(ctx context.Context, l *net.UnixListener) error {
	var wg sync.WaitGroup
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			l.Close()
		case <-stop:
		}
	}()
	defer wg.Wait()
	slots := make(chan struct{}, s.Config.MaxTotal+8)
	for {
		c, e := l.AcceptUnix()
		if e != nil {
			if ctx.Err() != nil || errors.Is(e, net.ErrClosed) {
				return nil
			}
			return e
		}
		select {
		case slots <- struct{}{}:
			wg.Add(1)
			go func() { defer wg.Done(); defer func() { <-slots }(); s.handle(ctx, c) }()
		default:
			c.Close()
		}
	}
}
func (s *Server) handle(parent context.Context, c *net.UnixConn) {
	defer c.Close()
	uid, e := PeerUID(c)
	if e != nil || uid != s.PeerUID {
		return
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	kind, b, e := wire.Read(c)
	if e != nil {
		return
	}
	switch kind {
	case wire.Login:
		s.handleLogin(parent, c, b)
		return
	case wire.Check:
		s.handleCheck(c, b)
		return
	case wire.Startup:
		s.handleStartup(c, b)
		return
	case wire.Hello:
	default:
		return
	}
	fail := func() {
		writeFailure(c, Failure{Message: "无法创建终端：请检查账号、启用状态或会话上限"})
	}
	var h Hello
	if decode(b, &h) != nil || !s.Config.Enabled || !h.Size.Valid() {
		fail()
		return
	}
	a, e := s.resolve(h.Claims)
	if e != nil {
		fail()
		return
	}
	var handle Handle
	if s.logins != nil {
		var ok bool
		if handle, ok = s.logins.lookup(h.Login, a.UID, true); !ok {
			writeFailure(c, Failure{Message: "请先登录", Code: wire.CodeLoginRequired})
			return
		}
	}
	release, e := s.quota.Acquire(a.UID)
	if e != nil {
		fail()
		return
	}
	defer release()
	script := s.startupScript(a)
	var sess *terminal.Session
	if s.switchUser {
		_ = c.SetDeadline(time.Now().Add(switchLimit))
		agent, _ := handle.(*terminal.Agent)
		e = terminal.ErrAgentGone
		if agent != nil {
			sess, e = agent.Open(parent, h.Size, script)
		}
	} else {
		sess, e = terminal.Start(a, h.Size, script)
	}
	if errors.Is(e, terminal.ErrAgentGone) {
		// The login's agent ended (for example it was killed); log in again.
		s.logins.revoke(h.Login)
		slog.Warn("terminal login no longer valid", "uid", a.UID)
		writeFailure(c, Failure{Message: "登录已失效，请重新登录", Code: wire.CodeLoginRequired})
		return
	}
	if e != nil {
		slog.Warn("terminal start failed", "uid", a.UID, "error", e)
		fail()
		return
	}
	defer sess.Close()
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	_ = c.SetDeadline(time.Time{})
	var writeMu sync.Mutex
	send := func(k byte, p []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return wire.Write(c, k, p)
	}
	active := terminal.NewActivity()
	go active.Monitor(ctx, cancel, time.Duration(s.Config.IdleSeconds)*time.Second, time.Duration(s.Config.MaxSeconds)*time.Second)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			// Closing the stream first would leave the web side with a bare EOF and
			// no way to explain the disconnect; the frame stays readable after Close.
			if reason := expiryReason(context.Cause(ctx)); reason != "" {
				slog.Info("terminal expired", "uid", a.UID, "reason", reason)
				ended, _ := json.Marshal(map[string]string{"message": "会话已结束", "reason": reason})
				_ = send(wire.Exit, ended)
			}
			c.Close()
			sess.Close()
		case <-sess.Done():
			// A descendant may retain the slave after its shell exits. Allow bounded
			// final output draining, then terminate all remaining session job groups.
			select {
			case <-time.After(200 * time.Millisecond):
				sess.Close()
			case <-stop:
			}
		case <-stop:
		}
	}()
	ready, _ := json.Marshal(h.Claims)
	if send(wire.Ready, ready) != nil {
		return
	}
	slog.Info("terminal opened", "uid", a.UID)
	defer slog.Info("terminal closed", "uid", a.UID)
	go func() {
		defer cancel(nil)
		for {
			k, p, e := wire.Read(c)
			if e != nil {
				return
			}
			switch k {
			case wire.Data:
				if len(p) > 0 {
					active.Touch()
					if _, e = sess.PTY.Write(p); e != nil {
						return
					}
				}
			case wire.Resize:
				var size terminal.Size
				if decode(p, &size) != nil || sess.Resize(size) != nil {
					return
				}
			default:
				return
			}
		}
	}()
	buf := make([]byte, 16*1024)
	for {
		n, e := sess.Read(buf)
		if n > 0 {
			active.Touch()
			if send(wire.Data, buf[:n]) != nil {
				return
			}
		}
		if e != nil {
			ended, _ := json.Marshal(map[string]string{"message": "会话已结束", "reason": shellExitReason(ctx, sess.Done())})
			_ = send(wire.Exit, ended)
			return
		}
	}
}

func expiryReason(cause error) string {
	switch {
	case errors.Is(cause, terminal.ErrIdleExpired):
		return wire.ReasonIdleTimeout
	case errors.Is(cause, terminal.ErrMaxExpired):
		return wire.ReasonMaxDuration
	}
	return ""
}

func shellExitReason(ctx context.Context, done <-chan struct{}) string {
	if ctx.Err() != nil {
		return "session_end"
	}
	// PTY EOF can arrive just before cmd.Wait reaps the shell. A closed PTY
	// alone does not establish that the shell exited, and cancellation wins
	// even when cleanup has already reaped the child.
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
		if ctx.Err() == nil {
			return "shell_exit"
		}
	case <-ctx.Done():
	case <-timer.C:
	}
	return "session_end"
}

// LoginError carries the broker's explanation of a refused login or session.
type LoginError struct{ Failure }

func (e *LoginError) Error() string        { return e.Message }
func (e *LoginError) LoginCode() string    { return e.Code }
func (e *LoginError) LoginRetryAfter() int { return e.RetryAfter }

// request sends one control frame and reads the single reply.
func request(ctx context.Context, path string, kind byte, payload any, timeout time.Duration) ([]byte, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, e := d.DialContext(ctx, "unix", path)
	if e != nil {
		return nil, e
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	b, e := encode(payload)
	if e != nil {
		return nil, e
	}
	if e = wire.Write(conn, kind, b); e != nil {
		return nil, e
	}
	k, reply, e := wire.Read(conn)
	if e != nil {
		return nil, e
	}
	if k != wire.Ready {
		var f Failure
		_ = json.Unmarshal(reply, &f)
		return nil, &LoginError{f}
	}
	return reply, nil
}

// Login verifies the account password in the broker and returns a session token.
func Login(ctx context.Context, path string, c identity.Claims, password string) (string, error) {
	reply, e := request(ctx, path, wire.Login, LoginRequest{Claims: c, Password: password}, loginCheckLimit+loginFailDelay+10*time.Second)
	if e != nil {
		return "", e
	}
	var r LoginResult
	if e = json.Unmarshal(reply, &r); e != nil || r.Token == "" {
		return "", errors.New("invalid login reply")
	}
	return r.Token, nil
}

// CheckLogin reports nil when token is a live login for the claims' account.
func CheckLogin(ctx context.Context, path string, c identity.Claims, token string) error {
	_, e := request(ctx, path, wire.Check, CheckRequest{Claims: c, Login: token}, 5*time.Second)
	return e
}

// Dial completes the bounded handshake before returning a stream owned by one user.
func Dial(ctx context.Context, path string, c identity.Claims, size terminal.Size, login string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, e := d.DialContext(ctx, "unix", path)
	if e != nil {
		return nil, e
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	b, _ := json.Marshal(Hello{Claims: c, Size: size, Login: login})
	if e = wire.Write(conn, wire.Hello, b); e != nil {
		return nil, e
	}
	// A store edition broker without root opens the shell through su first.
	_ = conn.SetDeadline(time.Now().Add(switchLimit + 5*time.Second))
	k, reply, e := wire.Read(conn)
	if e != nil {
		return nil, e
	}
	if k != wire.Ready {
		var f Failure
		if json.Unmarshal(reply, &f) == nil && f.Code == wire.CodeLoginRequired {
			return nil, &LoginError{f}
		}
		return nil, errors.New("terminal access denied or session limit reached")
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return conn, nil
}
