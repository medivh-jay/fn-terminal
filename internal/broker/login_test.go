package broker

import (
	"context"
	"errors"
	"fn-terminal/internal/config"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/terminal"
	"fn-terminal/internal/wire"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fixedPassword(want string) PasswordVerifier {
	return func(_ context.Context, _ string, password string) error {
		if password != want {
			return ErrLoginInvalid
		}
		return nil
	}
}

func testLogins(verify PasswordVerifier) (*logins, *time.Time) {
	l := newLogins(verify)
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	l.delay = 0
	return l, &now
}

func TestLoginTokenIsBoundToTheAccountAndExpires(t *testing.T) {
	l, now := testLogins(fixedPassword("secret"))
	ctx := context.Background()
	if _, _, e := l.login(ctx, 1000, "alice", "wrong"); !errors.Is(e, ErrLoginInvalid) {
		t.Fatalf("wrong password accepted: %v", e)
	}
	if _, _, e := l.login(ctx, 1000, "alice", ""); !errors.Is(e, ErrLoginInvalid) {
		t.Fatalf("empty password accepted: %v", e)
	}
	token, _, e := l.login(ctx, 1000, "alice", "secret")
	if e != nil || len(token) != 43 {
		t.Fatalf("login failed: %q %v", token, e)
	}
	if !l.valid(token, 1000, false) || l.valid(token, 1001, false) || l.valid("x"+token[1:], 1000, false) {
		t.Fatal("token not bound to its account")
	}
	*now = now.Add(loginIdleTTL - time.Second)
	if !l.valid(token, 1000, true) {
		t.Fatal("token expired before its idle lifetime")
	}
	*now = now.Add(loginIdleTTL - time.Second)
	if !l.valid(token, 1000, false) {
		t.Fatal("using a token did not extend its idle lifetime")
	}
	*now = now.Add(time.Second)
	if l.valid(token, 1000, false) {
		t.Fatal("token outlived its idle lifetime")
	}
	token, _, _ = l.login(ctx, 1000, "alice", "secret")
	created := *now
	// Kept in use, a token still ends at its maximum lifetime.
	for now.Sub(created)+loginIdleTTL/2 < loginMaxTTL {
		*now = now.Add(loginIdleTTL / 2)
		if !l.valid(token, 1000, true) {
			t.Fatalf("token in use expired after %v", now.Sub(created))
		}
	}
	*now = created.Add(loginMaxTTL)
	if l.valid(token, 1000, true) {
		t.Fatal("token outlived its maximum lifetime")
	}
}

func TestRepeatedFailuresLockOnlyThatAccount(t *testing.T) {
	l, now := testLogins(fixedPassword("secret"))
	ctx := context.Background()
	for i := 0; i < loginMaxFailures; i++ {
		if _, _, e := l.login(ctx, 1000, "alice", "guess"); !errors.Is(e, ErrLoginInvalid) {
			t.Fatalf("attempt %d: %v", i, e)
		}
	}
	if _, wait, e := l.login(ctx, 1000, "alice", "secret"); !errors.Is(e, ErrLoginLocked) || wait <= 0 {
		t.Fatalf("locked account accepted the right password: %v %v", wait, e)
	}
	if _, _, e := l.login(ctx, 1001, "bob", "secret"); e != nil {
		t.Fatalf("another account was locked too: %v", e)
	}
	*now = now.Add(loginLockout)
	if _, _, e := l.login(ctx, 1000, "alice", "secret"); e != nil {
		t.Fatalf("lockout did not end: %v", e)
	}
	// Old failures are forgotten, so occasional typos never add up to a lockout.
	for i := 0; i < loginMaxFailures*2; i++ {
		if _, _, e := l.login(ctx, 1000, "alice", "typo"); !errors.Is(e, ErrLoginInvalid) {
			t.Fatalf("spread-out failure %d: %v", i, e)
		}
		*now = now.Add(loginLockout)
	}
}

func TestLoginTokensPerAccountAreBounded(t *testing.T) {
	l, now := testLogins(fixedPassword("secret"))
	first, _, _ := l.login(context.Background(), 1000, "alice", "secret")
	for i := 0; i < loginMaxPerUser; i++ {
		*now = now.Add(time.Second)
		if _, _, e := l.login(context.Background(), 1000, "alice", "secret"); e != nil {
			t.Fatal(e)
		}
	}
	if l.valid(first, 1000, false) {
		t.Fatal("oldest token was not evicted")
	}
}

func TestStoreBrokerRequiresPasswordLoginBeforeAnyShell(t *testing.T) {
	p := filepath.Join(t.TempDir(), "b.sock")
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, e := identity.Lookup(uint32(os.Getuid()))
	if e != nil {
		t.Fatal(e)
	}
	c := config.Defaults()
	c.Enabled = true
	s := New(c, uint32(os.Getuid()))
	s.Development = true
	s.RequirePassword(fixedPassword("secret"))
	s.logins.delay = 0
	go s.Serve(ctx, l)
	claims := identity.Claims{UID: a.UID, Username: a.Username}
	size := terminal.Size{Rows: 24, Cols: 80}

	var refusal *LoginError
	if _, e = Dial(ctx, p, claims, size, ""); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginRequired {
		t.Fatalf("shell opened without a login: %v", e)
	}
	if _, e = Login(ctx, p, claims, "wrong"); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginInvalid {
		t.Fatalf("wrong password: %v", e)
	}
	token, e := Login(ctx, p, claims, "secret")
	if e != nil {
		t.Fatal(e)
	}
	if e = CheckLogin(ctx, p, claims, token); e != nil {
		t.Fatalf("valid token rejected: %v", e)
	}
	if e = CheckLogin(ctx, p, claims, "A"+token[1:]); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginRequired {
		t.Fatalf("forged token accepted: %v", e)
	}
	other := identity.Claims{UID: a.UID + 1, Username: "someone-else"}
	if e = CheckLogin(ctx, p, other, token); e == nil {
		t.Fatal("token accepted for another account")
	}
	conn, e := Dial(ctx, p, claims, size, token)
	if e != nil {
		t.Fatalf("logged-in shell refused: %v", e)
	}
	conn.Close()
}

func TestDefaultBrokerRefusesLoginRequests(t *testing.T) {
	p := filepath.Join(t.TempDir(), "b.sock")
	l, e := net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, _ := identity.Lookup(uint32(os.Getuid()))
	c := config.Defaults()
	c.Enabled = true
	s := New(c, uint32(os.Getuid()))
	s.Development = true
	go s.Serve(ctx, l)
	if _, e = Login(ctx, p, identity.Claims{UID: a.UID, Username: a.Username}, "anything"); e == nil {
		t.Fatal("non-store broker issued a login token")
	}
}

func TestSystemVerifierNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	if e := SystemPasswordVerifier(context.Background(), "root", "x"); e == nil {
		t.Fatal("unprivileged process verified a password")
	}
}
