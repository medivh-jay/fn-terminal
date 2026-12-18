package terminal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"fn-terminal/internal/identity"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// The store edition runs entirely as the unprivileged package user, so it
// cannot change identity itself. Instead each shell is opened through the
// system's setuid su, which checks the account password with the system's own
// PAM configuration. The password goes to su's terminal prompt, never to an
// argument or the environment.

// ErrPasswordRejected reports that su refused the account password.
var ErrPasswordRejected = errors.New("account password rejected")

// suPaths lists where Debian-based fnOS installs util-linux su. Tests replace it.
var suPaths = []string{"/bin/su", "/usr/bin/su"}

// switchTimeout bounds one su authentication, including PAM's failure delay.
const switchTimeout = 15 * time.Second

func findSu() (string, error) {
	for _, p := range suPaths {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", errors.New("su not found")
}

// StartAs opens the account's login shell through su, authenticated with
// password, after running the startup script when it is not empty. The returned
// session starts after su's prompt, so the user only sees their own shell.
func StartAs(ctx context.Context, a identity.Account, size Size, password, startup string) (*Session, error) {
	if !size.Valid() {
		return nil, errors.New("invalid terminal size")
	}
	// Start in the home directory when the account can enter it; fnOS accounts
	// can keep a passwd home that was never created.
	script := `cd -- "$HOME" 2>/dev/null || cd /; `
	if !hasStartup(startup) {
		return switchUser(ctx, a, size, password, script+`exec "$SHELL" -l`)
	}
	return switchUser(ctx, a, size, password, script+"exec /bin/sh -c "+shellQuote(startupWrapper), startupEnv+"="+startup)
}

// VerifyPassword checks the account password the same way StartAs does,
// without leaving a shell behind.
func VerifyPassword(ctx context.Context, a identity.Account, password string) error {
	s, err := switchUser(ctx, a, Size{Rows: 24, Cols: 80}, password, "exit 0")
	if err != nil {
		return err
	}
	s.Close()
	return nil
}

func switchUser(ctx context.Context, a identity.Account, size Size, password, script string, env ...string) (*Session, error) {
	if a.UID == 0 || a.Username == "" || password == "" || strings.ContainsAny(password, "\x00\r\n") {
		return nil, ErrPasswordRejected
	}
	su, err := findSu()
	if err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	// Printed by the target account once authentication succeeded, with the
	// UID it really runs as. Nothing before it reaches the user.
	tag := hex.EncodeToString(nonce[:])
	ready := `printf '%s:%s:%s' ` + tag + ` "$(id -u)" ` + tag + `; ` + script
	ctx, cancel := context.WithTimeout(ctx, switchTimeout)
	defer cancel()
	// --session-command is -c without su's setsid: the shell keeps this PTY as
	// its controlling terminal, which job control needs (with -c, bash reports
	// "no job control in this shell"). "--" ends su's options, so the username
	// can never be read as one.
	cmd := exec.Command(su, "--session-command", ready, "--", a.Username)
	cmd.Dir = "/"
	cmd.Env = []string{"TERM=xterm-256color", "COLORTERM=truecolor", "PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin", "LANG=C.UTF-8"}
	cmd.Env = append(cmd.Env, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	s, err := spawn(cmd, size, nil)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	rest, err := s.authenticate(ctx, []byte(password), tag, a.UID)
	if err != nil {
		return nil, err
	}
	s.pending = rest
	ok = true
	return s, nil
}

// authenticate answers su's password prompt and waits for the ready tag. It
// returns the shell output that followed the tag.
func (s *Session) authenticate(ctx context.Context, password []byte, tag string, uid uint32) ([]byte, error) {
	deadline, _ := ctx.Deadline()
	_ = s.PTY.SetReadDeadline(deadline)
	// Cancellation interrupts a pending read, but must not leave a deadline on
	// the PTY after authentication finished.
	var mu sync.Mutex
	finished := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !finished {
			_ = s.PTY.SetReadDeadline(time.Now())
		}
	})
	defer func() {
		mu.Lock()
		finished = true
		mu.Unlock()
		stop()
		_ = s.PTY.SetReadDeadline(time.Time{})
	}()
	var seen []byte
	answered := false
	buf := make([]byte, 4096)
	for {
		n, err := s.PTY.Read(buf)
		seen = append(seen, buf[:n]...)
		if len(seen) > 64*1024 {
			return nil, errors.New("su produced unexpected output")
		}
		if start := bytes.Index(seen, []byte(tag+":")); start >= 0 {
			body := seen[start+len(tag)+1:]
			if end := bytes.Index(body, []byte(":"+tag)); end >= 0 {
				if body := string(body[:end]); body != strconv.FormatUint(uint64(uid), 10) {
					return nil, fmt.Errorf("su opened uid %q instead of %d", body, uid)
				}
				return append([]byte(nil), body[end+len(tag)+1:]...), nil
			}
		}
		if !answered && prompting(seen) {
			answered = true
			line := append(append([]byte(nil), password...), '\n')
			_, werr := s.PTY.Write(line)
			clear(line)
			if werr != nil {
				return nil, werr
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return nil, errors.New("su did not answer in time")
			}
			// The PTY closes when su exits before reaching the shell.
			exitCode := -1
			select {
			case <-s.done:
				exitCode = s.cmd.ProcessState.ExitCode()
			case <-time.After(2 * time.Second):
			}
			// util-linux su exits 1 when PAM refuses the password.
			if bytes.Contains(seen, []byte("Authentication failure")) || (answered && exitCode == 1) {
				return nil, ErrPasswordRejected
			}
			return nil, fmt.Errorf("su failed: %q", summarize(seen))
		}
	}
}

// prompting reports whether su is waiting at a password prompt, such as
// "Password: " or a localized "密码：".
func prompting(out []byte) bool {
	line := out[bytes.LastIndexByte(out, '\n')+1:]
	line = bytes.TrimRight(line, " \t")
	return bytes.HasSuffix(line, []byte(":")) || bytes.HasSuffix(line, []byte("："))
}

func summarize(out []byte) string {
	text := strings.TrimSpace(strings.ReplaceAll(string(out), "\r", ""))
	if len(text) > 200 {
		text = text[len(text)-200:]
	}
	return text
}

// spawn starts cmd on a new PTY. With owner set, the PTY is handed to that
// account first (only root can do this).
func spawn(cmd *exec.Cmd, size Size, owner *identity.Account) (*Session, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer slave.Close()
	if owner != nil {
		if err = slave.Chown(int(owner.UID), int(owner.GID)); err != nil {
			master.Close()
			return nil, err
		}
	}
	if err = pty.Setsize(master, &pty.Winsize{Rows: size.Rows, Cols: size.Cols}); err != nil {
		master.Close()
		return nil, err
	}
	// pty.Open leaves the master in blocking mode, where reads ignore
	// deadlines and Close cannot interrupt them.
	if master, err = pollable(master); err != nil {
		return nil, err
	}
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	if err = cmd.Start(); err != nil {
		master.Close()
		return nil, fmt.Errorf("start %q in directory %q: %w", cmd.Path, cmd.Dir, err)
	}
	s := &Session{PTY: master, cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(s.done) }()
	return s, nil
}

// pollable replaces f with a non-blocking descriptor for the same file, which
// the Go runtime polls. f is closed.
func pollable(f *os.File) (*os.File, error) {
	defer f.Close()
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err = unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), f.Name()), nil
}

// setSize changes the PTY size without f.Fd, which would make it blocking again.
func setSize(f *os.File, size Size) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var inner error
	err = raw.Control(func(fd uintptr) {
		inner = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: size.Rows, Col: size.Cols})
	})
	if err != nil {
		return err
	}
	return inner
}

// UseSuForTesting makes StartAs and VerifyPassword run path instead of the
// system su, until the returned function restores it. Only tests call it.
func UseSuForTesting(path string) (restore func()) {
	old := suPaths
	suPaths = []string{path}
	return func() { suPaths = old }
}
