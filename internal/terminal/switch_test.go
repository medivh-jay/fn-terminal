package terminal

import (
	"context"
	"errors"
	"fn-terminal/internal/identity"
	"os"
	"path/filepath"
	"regexp"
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

// TestAgentHelper is the agent process of these tests, started through fakeSu.
func TestAgentHelper(t *testing.T) {
	if os.Getenv("FNTERMINAL_AGENT_HELPER") != "1" {
		t.Skip("runs only as the agent of other tests")
	}
	if err := RunAgent(); err != nil {
		t.Fatal(err)
	}
}

// AgentCommand runs this test binary as the login agent.
func AgentCommand() []string {
	return []string{"/usr/bin/env", "FNTERMINAL_AGENT_HELPER=1", os.Args[0], "-test.run=^TestAgentHelper$"}
}

func readUntil(t *testing.T, s *Session, want string) string {
	t.Helper()
	_ = s.PTY.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer s.PTY.SetReadDeadline(time.Time{})
	var out strings.Builder
	buf := make([]byte, 4096)
	for !strings.Contains(out.String(), want) {
		n, err := s.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			t.Fatalf("waiting for %q: %v, output %q", want, err, out.String())
		}
	}
	return out.String()
}

func TestAgentOpensShellsAfterOnePassword(t *testing.T) {
	fakeSu(t, "")
	a := currentAccount(t)
	g, err := StartAgent(context.Background(), a, "correct horse", AgentCommand()...)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Retire()
	// A terminal left open keeps the login while the others come and go.
	keep, err := g.Open(context.Background(), Size{Rows: 24, Cols: 80}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()
	// Every shell of the login comes from the agent; no password is needed again.
	for i, startup := range []string{"echo \"STARTED_$((6*7))\"", ""} {
		s, err := g.Open(context.Background(), Size{Rows: 31, Cols: 97}, startup)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.PTY.Write([]byte("printf '\\nSIZE:'; stty size; printf 'UID:%s\\n' \"$(id -u)\"; exit\n")); err != nil {
			t.Fatal(err)
		}
		out := readUntil(t, s, "UID:"+strconv.Itoa(int(a.UID)))
		if !strings.Contains(out, "SIZE:31 97\r\n") || (i == 0) != strings.Contains(out, "STARTED_42") {
			t.Fatalf("shell %d output: %q", i, out)
		}
		if strings.Contains(out, "Password") || strings.Contains(out, "correct horse") {
			t.Fatalf("su prompt or password reached the user: %q", out)
		}
		select {
		case <-s.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("shell exit not reported")
		}
		s.Close()
	}
}

func TestRetiredAgentKeepsOpenShellsThenEnds(t *testing.T) {
	fakeSu(t, "")
	g, err := StartAgent(context.Background(), currentAccount(t), "correct horse", AgentCommand()...)
	if err != nil {
		t.Fatal(err)
	}
	s, err := g.Open(context.Background(), Size{Rows: 24, Cols: 80}, "")
	if err != nil {
		t.Fatal(err)
	}
	g.Retire()
	if _, err = g.Open(context.Background(), Size{Rows: 24, Cols: 80}, ""); !errors.Is(err, ErrAgentGone) {
		t.Fatalf("retired agent opened a shell: %v", err)
	}
	// The shell in use keeps working after its login expired.
	if _, err = s.PTY.Write([]byte("echo STILL_$((1+1))\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, s, "STILL_2")
	s.Close()
	select {
	case <-g.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("retired agent outlived its last shell")
	}
}

func TestAgentClosesShellsWhenTheServiceGoes(t *testing.T) {
	fakeSu(t, "")
	g, err := StartAgent(context.Background(), currentAccount(t), "correct horse", AgentCommand()...)
	if err != nil {
		t.Fatal(err)
	}
	s, err := g.Open(context.Background(), Size{Rows: 24, Cols: 80}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PTY.Write([]byte("trap '' HUP; echo PID=$$:E''ND\n")); err != nil {
		t.Fatal(err)
	}
	pid := regexp.MustCompile(`PID=([0-9]+):END`).FindStringSubmatch(readUntil(t, s, ":END\r\n"))
	if pid == nil {
		t.Fatal("no shell PID")
	}
	g.shutdown()
	select {
	case <-s.Done():
	case <-time.After(time.Second):
		t.Fatal("shell not marked ended")
	}
	for end := time.Now().Add(4 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile("/proc/" + pid[1] + "/stat")
		if len(b) == 0 || strings.Contains(string(b), ") Z ") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("shell survived its agent: %s", b)
		}
	}
}

func TestAgentRejectsWrongPassword(t *testing.T) {
	fakeSu(t, "")
	_, err := StartAgent(context.Background(), currentAccount(t), "wrong", AgentCommand()...)
	if !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("wrong password: err = %v", err)
	}
	for _, bad := range []string{"", "a\nb", "a\x00b"} {
		if _, err := StartAgent(context.Background(), currentAccount(t), bad, AgentCommand()...); !errors.Is(err, ErrPasswordRejected) {
			t.Fatalf("password %q: err = %v", bad, err)
		}
	}
}

func TestAgentRefusesUnexpectedAccount(t *testing.T) {
	fakeSu(t, "4242")
	_, err := StartAgent(context.Background(), currentAccount(t), "correct horse", AgentCommand()...)
	if err == nil || errors.Is(err, ErrPasswordRejected) || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("agent under another uid was accepted: err = %v", err)
	}
}

func TestAgentGivesUpWhenSuHangs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "su")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(UseSuForTesting(path))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := StartAgent(ctx, currentAccount(t), "correct horse", AgentCommand()...)
	if err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("hung su: err = %v after %v", err, time.Since(start))
	}
}

func TestAgentModeNeedsTheService(t *testing.T) {
	if os.Getenv("FNTERMINAL_AGENT_HELPER") == "1" {
		t.Skip()
	}
	if err := RunAgent(); err == nil {
		t.Fatal("agent ran without the service's socket")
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

func TestAgentEndsItsLoginWhenTheLastTerminalCloses(t *testing.T) {
	fakeSu(t, "")
	t.Cleanup(SetAgentLingerForTesting(300 * time.Millisecond))
	g, err := StartAgent(context.Background(), currentAccount(t), "correct horse", AgentCommand()...)
	if err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{}, 2)
	g.OnIdle(func() { idle <- struct{}{} })
	// Past the wait for a first terminal, open ones keep the agent.
	size := Size{Rows: 24, Cols: 80}
	a, err := g.Open(context.Background(), size, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.Open(context.Background(), size, "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	a.Close()
	select {
	case <-g.Done():
		t.Fatal("agent ended with a terminal open")
	case <-time.After(100 * time.Millisecond):
	}
	b.Close()
	select {
	case <-g.Done():
	case <-time.After(time.Second):
		t.Fatal("agent kept running after its last terminal closed")
	}
	select {
	case <-idle:
	default:
		t.Fatal("login was not told to end")
	}
}

func TestAgentWithoutAFirstTerminalEndsAfterWaiting(t *testing.T) {
	fakeSu(t, "")
	t.Cleanup(SetAgentLingerForTesting(300 * time.Millisecond))
	start := time.Now()
	g, err := StartAgent(context.Background(), currentAccount(t), "correct horse", AgentCommand()...)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-g.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("agent without terminals kept running")
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("agent did not wait for a first terminal: ended after %v", waited)
	}
}
