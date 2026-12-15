package broker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// The store edition must not open a shell from the gateway identity alone: the
// account password is verified here, in the root broker, and every new session
// presents the resulting token. A compromised web service therefore still
// cannot open a shell without the password.
const (
	loginIdleTTL     = 30 * time.Minute // since the token last opened a session
	loginMaxTTL      = 12 * time.Hour
	loginMaxPerUser  = 16
	loginMaxTotal    = 1024
	loginMaxFailures = 5
	loginLockout     = 5 * time.Minute
	loginFailDelay   = time.Second
	loginCheckLimit  = 10 * time.Second
	maxPasswordBytes = 511 // unix_chkpwd reads at most PAM_MAX_RESP_SIZE-1 bytes
)

var (
	ErrLoginInvalid = errors.New("invalid password")
	ErrLoginLocked  = errors.New("too many failed logins")
	ErrLoginBusy    = errors.New("too many concurrent logins")
)

// PasswordVerifier reports whether password is valid for the local account.
type PasswordVerifier func(ctx context.Context, username, password string) error

type loginToken struct {
	uid             uint32
	created, usedAt time.Time
}

// lockout counts recent failures; they are forgotten loginLockout after the
// last one, and reaching loginMaxFailures blocks the account until "until".
type lockout struct {
	failures    int
	last, until time.Time
}

type logins struct {
	mu       sync.Mutex
	verify   PasswordVerifier
	now      func() time.Time
	delay    time.Duration
	tokens   map[string]loginToken
	failures map[uint32]lockout
	checks   chan struct{}
}

func newLogins(verify PasswordVerifier) *logins {
	return &logins{
		verify:   verify,
		now:      time.Now,
		delay:    loginFailDelay,
		tokens:   make(map[string]loginToken),
		failures: make(map[uint32]lockout),
		checks:   make(chan struct{}, 2),
	}
}

func validPassword(p string) bool {
	return p != "" && len(p) <= maxPasswordBytes && !strings.ContainsRune(p, 0)
}

// login verifies the password for uid's account and returns a new token. It
// returns the lockout's remaining time with ErrLoginLocked.
func (l *logins) login(ctx context.Context, uid uint32, username, password string) (string, time.Duration, error) {
	l.mu.Lock()
	if f := l.failures[uid]; l.now().Before(f.until) {
		l.mu.Unlock()
		return "", f.until.Sub(l.now()), ErrLoginLocked
	}
	l.mu.Unlock()
	select {
	case l.checks <- struct{}{}:
	default:
		return "", 0, ErrLoginBusy
	}
	ctx, cancel := context.WithTimeout(ctx, loginCheckLimit)
	err := errors.New("empty password")
	if validPassword(password) {
		err = l.verify(ctx, username, password)
	}
	cancel()
	<-l.checks
	if err != nil {
		// Slow down guessing; the lockout below bounds it.
		time.Sleep(l.delay)
		l.mu.Lock()
		now := l.now()
		f := l.failures[uid]
		if now.Sub(f.last) >= loginLockout {
			f = lockout{}
		}
		f.failures++
		f.last = now
		if f.failures >= loginMaxFailures {
			f = lockout{last: now, until: now.Add(loginLockout)}
		}
		l.failures[uid] = f
		l.mu.Unlock()
		return "", 0, ErrLoginInvalid
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", 0, err
	}
	token := base64.RawURLEncoding.EncodeToString(secret[:])
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, uid)
	now := l.now()
	l.prune(now)
	var oldest string
	count := 0
	for t, v := range l.tokens {
		if v.uid == uid {
			count++
			if oldest == "" || v.created.Before(l.tokens[oldest].created) {
				oldest = t
			}
		}
	}
	if count >= loginMaxPerUser {
		delete(l.tokens, oldest)
	}
	if len(l.tokens) >= loginMaxTotal {
		return "", 0, ErrLoginBusy
	}
	l.tokens[token] = loginToken{uid: uid, created: now, usedAt: now}
	return token, 0, nil
}

// valid reports whether token belongs to uid and has not expired. use marks
// it as used by a new session, which extends its idle lifetime.
func (l *logins) valid(token string, uid uint32, use bool) bool {
	if len(token) != 43 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	for t, v := range l.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			if v.uid != uid {
				return false
			}
			if use {
				v.usedAt = now
				l.tokens[t] = v
			}
			return true
		}
	}
	return false
}

func (l *logins) prune(now time.Time) {
	for t, v := range l.tokens {
		if now.Sub(v.usedAt) >= loginIdleTTL || now.Sub(v.created) >= loginMaxTTL {
			delete(l.tokens, t)
		}
	}
	for uid, f := range l.failures {
		if !now.Before(f.until) && now.Sub(f.last) >= loginLockout {
			delete(l.failures, uid)
		}
	}
}

// Linux-PAM's helper verifies a password with the system's own crypt and
// shadow configuration. When run by root it may check any account.
var chkpwdPaths = []string{"/usr/sbin/unix_chkpwd", "/sbin/unix_chkpwd"}

// SystemPasswordVerifier checks the password with unix_chkpwd. The password is
// written to its stdin NUL-terminated, never placed in arguments or the environment.
func SystemPasswordVerifier(ctx context.Context, username, password string) error {
	if os.Geteuid() != 0 {
		return errors.New("password verification requires the root broker")
	}
	path := ""
	for _, p := range chkpwdPaths {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			path = p
			break
		}
	}
	if path == "" {
		return errors.New("unix_chkpwd not found")
	}
	cmd := exec.CommandContext(ctx, path, username, "nonull")
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Dir = "/"
	cmd.Stdin = bytes.NewReader(append([]byte(password), 0))
	if err := cmd.Run(); err != nil {
		return ErrLoginInvalid
	}
	return nil
}
