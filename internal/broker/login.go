package broker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/terminal"
	"strings"
	"sync"
	"time"
)

// The store edition must not open a shell from the gateway identity alone: the
// account password is verified here and every new session presents the
// resulting token. The store edition runs without root, so the password is
// verified by the system's su, which starts the login's agent; the password is
// not kept, and the token holds the agent instead.
const (
	loginIdleTTL    = 30 * time.Minute // since the token last opened a session
	loginMaxTTL     = 12 * time.Hour
	loginMaxPerUser = 16
	loginMaxTotal   = 1024
	// With an agent process per login, fewer logins are kept: a user who
	// reloads the page often retires their older agents.
	agentMaxPerUser  = 4
	agentMaxTotal    = 64
	loginMaxFailures = 5
	loginLockout     = 5 * time.Minute
	loginFailDelay   = time.Second
	loginCheckLimit  = 10 * time.Second
	maxPasswordBytes = 511 // PAM reads at most PAM_MAX_RESP_SIZE-1 bytes
)

var (
	ErrLoginInvalid = errors.New("invalid password")
	ErrLoginLocked  = errors.New("too many failed logins")
	ErrLoginBusy    = errors.New("too many concurrent logins")
)

// PasswordVerifier reports whether password is valid for the local account.
// It returns ErrLoginInvalid or terminal.ErrPasswordRejected for a wrong
// password; any other error means the password could not be checked.
// A Handle, when not nil, belongs to the login: it is retired when the token ends.
type PasswordVerifier func(ctx context.Context, a identity.Account, password string) (Handle, error)

// Handle is what a login holds, such as the store edition's agent.
type Handle interface{ Retire() }

type loginToken struct {
	uid             uint32
	created, usedAt time.Time
	handle          Handle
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
	// Per-user and total token limits; an agent per token is a process.
	perUser, total int
}

func newLogins(verify PasswordVerifier) *logins {
	return &logins{
		verify:   verify,
		now:      time.Now,
		delay:    loginFailDelay,
		tokens:   make(map[string]loginToken),
		failures: make(map[uint32]lockout),
		checks:   make(chan struct{}, 2),
		perUser:  loginMaxPerUser,
		total:    loginMaxTotal,
	}
}

func validPassword(p string) bool {
	return p != "" && len(p) <= maxPasswordBytes && !strings.ContainsRune(p, 0)
}

// login verifies the password for uid's account and returns a new token. It
// returns the lockout's remaining time with ErrLoginLocked.
func (l *logins) login(ctx context.Context, a identity.Account, password string) (string, time.Duration, error) {
	uid := a.UID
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
	err := ErrLoginInvalid
	var handle Handle
	if validPassword(password) {
		handle, err = l.verify(ctx, a, password)
	}
	cancel()
	<-l.checks
	if err != nil && !errors.Is(err, ErrLoginInvalid) && !errors.Is(err, terminal.ErrPasswordRejected) {
		return "", 0, err
	}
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
		retire(handle)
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
	if count >= l.perUser {
		l.remove(oldest)
	}
	if len(l.tokens) >= l.total {
		retire(handle)
		return "", 0, ErrLoginBusy
	}
	l.tokens[token] = loginToken{uid: uid, created: now, usedAt: now, handle: handle}
	return token, 0, nil
}

func retire(h Handle) {
	if h != nil {
		h.Retire()
	}
}

// remove ends a token and retires what it holds. l.mu is held.
func (l *logins) remove(token string) {
	retire(l.tokens[token].handle)
	delete(l.tokens, token)
}

// valid reports whether token belongs to uid and has not expired. use marks
// it as used by a new session, which extends its idle lifetime.
func (l *logins) valid(token string, uid uint32, use bool) bool {
	_, ok := l.lookup(token, uid, use)
	return ok
}

// lookup is valid, also returning what the token holds.
func (l *logins) lookup(token string, uid uint32, use bool) (Handle, bool) {
	if len(token) != 43 {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	for t, v := range l.tokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			if v.uid != uid {
				return nil, false
			}
			if use {
				v.usedAt = now
				l.tokens[t] = v
			}
			return v.handle, true
		}
	}
	return nil, false
}

// revoke ends a token whose agent is gone.
func (l *logins) revoke(token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.tokens[token]; ok {
		l.remove(token)
	}
}

// revokeHandle ends the token holding h, such as an agent left without terminals.
func (l *logins) revokeHandle(h Handle) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for t, v := range l.tokens {
		if v.handle == h {
			l.remove(t)
		}
	}
}

func (l *logins) prune(now time.Time) {
	for t, v := range l.tokens {
		if now.Sub(v.usedAt) >= loginIdleTTL || now.Sub(v.created) >= loginMaxTTL {
			l.remove(t)
		}
	}
	for uid, f := range l.failures {
		if !now.Before(f.until) && now.Sub(f.last) >= loginLockout {
			delete(l.failures, uid)
		}
	}
}
