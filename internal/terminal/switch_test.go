package terminal

import (
	"bytes"
	"context"
	"errors"
	"fn-terminal/internal/identity"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeSu stands in for util-linux su: it prompts like su, refuses a wrong
// password like su, and otherwise runs the -c script as the current user.
// reportUID replaces the UID the script sees, to simulate a wrong account.
func fakeSu(t *testing.T, reportUID string) {
	t.Helper()
	dir := t.TempDir()
	idPath := "/usr/bin/id"
	if reportUID != "" {
		bin := filepath.Join(dir, "bin")
		if err := os.Mkdir(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "id"), []byte("#!/bin/sh\necho "+reportUID+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		idPath = filepath.Join(bin, "id")
	}
	script := `#!/bin/sh
[ "$1" = --session-command ] && [ "$3" = -- ] && [ -n "$4" ] || { echo "bad arguments: $*"; exit 2; }
printf 'Password: '
stty -echo
IFS= read -r answer
stty echo
printf '\n'
if [ "$answer" != 'correct horse' ]; then
	sleep 0.2
	echo 'su: Authentication failure'
	exit 1
fi
printf 'motd line\n'
export HOME=/ SHELL=/bin/sh
id() { ` + idPath + ` "$@"; }
eval "$2"
`
	path := filepath.Join(dir, "su")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := suPaths
	suPaths = []string{filepath.Join(dir, "missing"), path}
	t.Cleanup(func() { suPaths = old })
}

func currentAccount(t *testing.T) identity.Account {
	t.Helper()
	a, err := identity.Lookup(uint32(os.Getuid()))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestStartAsOpensShellOnlyAfterPassword(t *testing.T) {
	fakeSu(t, "")
	a := currentAccount(t)
	s, err := StartAs(context.Background(), a, Size{Rows: 31, Cols: 97}, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.PTY.Write([]byte("printf '\\nSIZE:'; stty size; printf 'UID:%s\\n' \"$(id -u)\"; exit\n")); err != nil {
		t.Fatal(err)
	}
	out := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(s); out <- b }()
	var b []byte
	select {
	case b = <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not exit")
	}
	if bytes.Contains(b, []byte("Password")) || bytes.Contains(b, []byte("correct horse")) {
		t.Fatalf("su prompt or password reached the user: %q", b)
	}
	if !bytes.Contains(b, []byte("SIZE:31 97\r\n")) || !bytes.Contains(b, []byte("UID:"+strconv.Itoa(int(a.UID)))) {
		t.Fatalf("unexpected shell output: %q", b)
	}
	if !bytes.HasPrefix(b, []byte("\r\n")) && !bytes.Contains(b, []byte("$")) {
		t.Fatalf("shell output did not start after the ready tag: %q", b)
	}
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("su not reaped")
	}
}

func TestStartAsRejectsWrongPassword(t *testing.T) {
	fakeSu(t, "")
	_, err := StartAs(context.Background(), currentAccount(t), Size{Rows: 24, Cols: 80}, "wrong", "")
	if !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("wrong password: err = %v", err)
	}
}

func TestVerifyPassword(t *testing.T) {
	fakeSu(t, "")
	a := currentAccount(t)
	if err := VerifyPassword(context.Background(), a, "correct horse"); err != nil {
		t.Fatalf("correct password: %v", err)
	}
	if err := VerifyPassword(context.Background(), a, "nope"); !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("wrong password: err = %v", err)
	}
	for _, bad := range []string{"", "a\nb", "a\x00b"} {
		if err := VerifyPassword(context.Background(), a, bad); !errors.Is(err, ErrPasswordRejected) {
			t.Fatalf("password %q: err = %v", bad, err)
		}
	}
}

func TestStartAsRefusesUnexpectedAccount(t *testing.T) {
	fakeSu(t, "4242")
	_, err := StartAs(context.Background(), currentAccount(t), Size{Rows: 24, Cols: 80}, "correct horse", "")
	if err == nil || errors.Is(err, ErrPasswordRejected) || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("shell under another uid was accepted: err = %v", err)
	}
}

func TestStartAsGivesUpWhenSuHangs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "su")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := suPaths
	suPaths = []string{path}
	t.Cleanup(func() { suPaths = old })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := StartAs(ctx, currentAccount(t), Size{Rows: 24, Cols: 80}, "correct horse", "")
	if err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("hung su: err = %v after %v", err, time.Since(start))
	}
}

func TestPromptDetection(t *testing.T) {
	for in, want := range map[string]bool{
		"Password: ":            true,
		"密码：":                   true,
		"\r\nPassword:":         true,
		"Password: x\r\n":       false,
		"Last login: today\r\n": false,
		"":                      false,
	} {
		if got := prompting([]byte(in)); got != want {
			t.Errorf("prompting(%q) = %v", in, got)
		}
	}
}
