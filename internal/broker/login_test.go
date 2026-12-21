package broker

import (
	"context"
	"errors"
	"fn-terminal/internal/config"
	"fn-terminal/internal/identity"
	"fn-terminal/internal/startup"
	"fn-terminal/internal/terminal"
	"fn-terminal/internal/wire"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fixedPassword(want string) PasswordVerifier {
	return func(_ context.Context, _ identity.Account, password string) (Handle, error) {
		if password != want {
			return nil, ErrLoginInvalid
		}
		return nil, nil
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
	if _, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "wrong"); !errors.Is(e, ErrLoginInvalid) {
		t.Fatalf("wrong password accepted: %v", e)
	}
	if _, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, ""); !errors.Is(e, ErrLoginInvalid) {
		t.Fatalf("empty password accepted: %v", e)
	}
	token, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "secret")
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
	token, _, _ = l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "secret")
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
		if _, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "guess"); !errors.Is(e, ErrLoginInvalid) {
			t.Fatalf("attempt %d: %v", i, e)
		}
	}
	if _, wait, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "secret"); !errors.Is(e, ErrLoginLocked) || wait <= 0 {
		t.Fatalf("locked account accepted the right password: %v %v", wait, e)
	}
	if _, _, e := l.login(ctx, identity.Account{UID: 1001, Username: "bob"}, "secret"); e != nil {
		t.Fatalf("another account was locked too: %v", e)
	}
	*now = now.Add(loginLockout)
	if _, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "secret"); e != nil {
		t.Fatalf("lockout did not end: %v", e)
	}
	// Old failures are forgotten, so occasional typos never add up to a lockout.
	for i := 0; i < loginMaxFailures*2; i++ {
		if _, _, e := l.login(ctx, identity.Account{UID: 1000, Username: "alice"}, "typo"); !errors.Is(e, ErrLoginInvalid) {
			t.Fatalf("spread-out failure %d: %v", i, e)
		}
		*now = now.Add(loginLockout)
	}
}

func TestLoginTokensPerAccountAreBounded(t *testing.T) {
	l, now := testLogins(fixedPassword("secret"))
	first, _, _ := l.login(context.Background(), identity.Account{UID: 1000, Username: "alice"}, "secret")
	for i := 0; i < loginMaxPerUser; i++ {
		*now = now.Add(time.Second)
		if _, _, e := l.login(context.Background(), identity.Account{UID: 1000, Username: "alice"}, "secret"); e != nil {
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

type retirement struct{ retired *int }

func (r retirement) Retire() { *r.retired++ }

func TestTokensRetireWhatTheyHoldWhenTheyEnd(t *testing.T) {
	retired := 0
	l, now := testLogins(func(_ context.Context, _ identity.Account, password string) (Handle, error) {
		if password != "secret" {
			return nil, ErrLoginInvalid
		}
		return retirement{&retired}, nil
	})
	l.perUser = 2
	ctx := context.Background()
	alice := identity.Account{UID: 1000, Username: "alice"}
	first, _, _ := l.login(ctx, alice, "secret")
	if h, ok := l.lookup(first, 1000, true); !ok || h == nil {
		t.Fatal("token does not hold its agent")
	}
	if h, ok := l.lookup(first, 1001, true); ok || h != nil {
		t.Fatal("another account reached the agent")
	}
	*now = now.Add(time.Second)
	second, _, _ := l.login(ctx, alice, "secret")
	third, _, _ := l.login(ctx, alice, "secret")
	if retired != 1 || l.valid(first, 1000, false) {
		t.Fatalf("evicted login: retired %d", retired)
	}
	l.revoke(second)
	if retired != 2 || l.valid(second, 1000, false) {
		t.Fatalf("revoked login: retired %d", retired)
	}
	*now = now.Add(loginIdleTTL)
	if l.valid(third, 1000, false) {
		t.Fatal("token outlived its idle lifetime")
	}
	if retired != 3 || len(l.tokens) != 0 {
		t.Fatalf("expired login: retired %d, %d tokens left", retired, len(l.tokens))
	}
}

func TestVerifierFailureIsNotAWrongPassword(t *testing.T) {
	broken := errors.New("su not found")
	l, _ := testLogins(func(context.Context, identity.Account, string) (Handle, error) { return nil, broken })
	alice := identity.Account{UID: 1000, Username: "alice"}
	for i := 0; i < loginMaxFailures+1; i++ {
		if _, _, e := l.login(context.Background(), alice, "secret"); !errors.Is(e, broken) {
			t.Fatalf("attempt %d: %v", i, e)
		}
	}
	if len(l.failures) != 0 {
		t.Fatal("an unavailable verifier counted towards the lockout")
	}
	l.verify = func(context.Context, identity.Account, string) (Handle, error) {
		return nil, terminal.ErrPasswordRejected
	}
	if _, _, e := l.login(context.Background(), alice, "secret"); !errors.Is(e, ErrLoginInvalid) {
		t.Fatalf("su refusal: %v", e)
	}
}

// TestAgentHelper is the login agent of these tests, started through fakeSu.
func TestAgentHelper(t *testing.T) {
	if os.Getenv("FNTERMINAL_AGENT_HELPER") != "1" {
		t.Skip("runs only as the agent of other tests")
	}
	if e := terminal.RunAgent(); e != nil {
		t.Fatal(e)
	}
}

// fakeSu prompts and refuses like util-linux su, but runs the agent as the
// current user (keeping descriptor 3), so the store edition's broker can run
// in tests.
func fakeSu(t *testing.T, password string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "su")
	script := "#!/bin/sh\nprintf 'Password: '\nstty -echo\nIFS= read -r answer\nstty echo\nprintf '\\n'\n" +
		"[ \"$answer\" = '" + password + "' ] || { echo 'su: Authentication failure'; exit 1; }\n" +
		"export HOME=/ SHELL=/bin/sh\nexec /bin/sh -c \"$2\"\n"
	if e := os.WriteFile(path, []byte(script), 0o755); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(terminal.UseSuForTesting(path))
}

func TestSwitchUserBrokerOpensShellsThroughSu(t *testing.T) {
	fakeSu(t, "secret")
	t.Cleanup(terminal.SetAgentLingerForTesting(time.Second))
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
	s := New(c, a.UID)
	// Development lets the test account open its own shell.
	s.Development = true
	s.SwitchUser("/usr/bin/env", "FNTERMINAL_AGENT_HELPER=1", os.Args[0], "-test.run=^TestAgentHelper$")
	s.Startup = startup.NewStore(filepath.Join(t.TempDir(), "startup"))
	s.logins.delay = 0
	go s.Serve(ctx, l)
	claims := identity.Claims{UID: a.UID, Username: a.Username}
	size := terminal.Size{Rows: 24, Cols: 80}

	var refusal *LoginError
	if _, e = Login(ctx, p, claims, "wrong"); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginInvalid {
		t.Fatalf("su accepted a wrong password: %v", e)
	}
	token, e := Login(ctx, p, claims, "secret")
	if e != nil {
		t.Fatal(e)
	}
	// Without the password nobody may read or plant a startup script.
	script := "echo planted\n"
	if _, e = Startup(ctx, p, claims, "", &script); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginRequired {
		t.Fatalf("startup script saved without a login: %v", e)
	}
	if r, e := Startup(ctx, p, claims, token, nil); e != nil || r.Customized || r.Script != startup.Default {
		t.Fatalf("initial startup script: %+v %v", r, e)
	}
	script = "echo \"it's STARTED\"\n"
	if r, e := Startup(ctx, p, claims, token, &script); e != nil || !r.Customized || r.Script != script {
		t.Fatalf("saved startup script: %+v %v", r, e)
	}
	big := strings.Repeat("<", startup.MaxBytes)
	if r, e := Startup(ctx, p, claims, token, &big); e != nil || r.Script != big {
		t.Fatalf("largest startup script: %v", e)
	}
	big += "<"
	if _, e = Startup(ctx, p, claims, token, &big); !errors.As(e, &refusal) || refusal.Code != wire.CodeInvalidScript {
		t.Fatalf("oversized startup script: %v", e)
	}
	if _, e = Startup(ctx, p, claims, token, &script); e != nil {
		t.Fatal(e)
	}
	conn, e := Dial(ctx, p, claims, size, token)
	if e != nil {
		t.Fatalf("shell through su refused: %v", e)
	}
	defer conn.Close()
	// Another tab stays open while this shell exits, so the login goes on.
	keep, e := Dial(ctx, p, claims, size, token)
	if e != nil {
		t.Fatalf("second tab of the login: %v", e)
	}
	defer keep.Close()
	if e = wire.Write(conn, wire.Data, []byte("printf 'UID=%s\\n' \"$(id -u)\"; exit\n")); e != nil {
		t.Fatal(e)
	}
	var out []byte
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for {
		k, b, e := wire.Read(conn)
		if e != nil {
			t.Fatalf("no shell output: %v (%q)", e, out)
		}
		if k == wire.Data {
			out = append(out, b...)
		}
		if k == wire.Exit {
			break
		}
	}
	if contains(out, []byte("Password")) || contains(out, []byte("secret")) {
		t.Fatalf("su prompt reached the user: %q", out)
	}
	if !contains(out, []byte("it's STARTED\r\n")) {
		t.Fatalf("startup script did not run: %q", out)
	}
	if !contains(out, []byte("UID="+strconv.Itoa(int(a.UID))+"\r\n")) {
		t.Fatalf("unexpected shell output: %q", out)
	}

	// The password is not kept: the login's agent opens further shells, even
	// after the password changed.
	fakeSu(t, "changed")
	again, e := Dial(ctx, p, claims, size, token)
	if e != nil {
		t.Fatalf("second shell of the login: %v", e)
	}
	again.Close()
	// Once its last terminal has closed, the login and its agent end, and
	// the page asks to log in again.
	handle, _ := s.logins.lookup(token, a.UID, false)
	keep.Close()
	select {
	case <-handle.(*terminal.Agent).Done():
	case <-time.After(5 * time.Second):
		t.Fatal("agent without terminals kept running")
	}
	if _, e = Dial(ctx, p, claims, size, token); !errors.As(e, &refusal) || refusal.Code != wire.CodeLoginRequired {
		t.Fatalf("login without its agent: %v", e)
	}
	if e = CheckLogin(ctx, p, claims, token); e == nil {
		t.Fatal("token survived its agent")
	}
}
