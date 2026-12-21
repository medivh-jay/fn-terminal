// Package terminal owns real Linux PTYs and their child process groups.
package terminal

import (
	"errors"
	"fn-terminal/internal/identity"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Size struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

func (s Size) Valid() bool { return s.Rows >= 2 && s.Rows <= 500 && s.Cols >= 2 && s.Cols <= 1000 }

type Session struct {
	PTY     *os.File
	cmd     *exec.Cmd
	done    chan struct{}
	once    sync.Once
	pending []byte
	// A shell opened by a login's agent (store edition) has no local process.
	agent    *Agent
	agentID  uint64
	exitOnce sync.Once
}

// exit marks an agent's shell as ended.
func (s *Session) exit() { s.exitOnce.Do(func() { close(s.done) }) }

// Start opens the account's login shell, after running the startup script when
// it is not empty.
func Start(a identity.Account, size Size, startup string) (*Session, error) {
	if !size.Valid() || a.UID == 0 {
		return nil, errors.New("invalid terminal account or size")
	}
	cmd := exec.Command(a.Shell, "-l")
	if hasStartup(startup) {
		cmd = exec.Command("/bin/sh", "-c", startupWrapper)
	}
	cmd.Dir = a.Home
	// fnOS accounts can retain a passwd home that has never been created.
	// Keep HOME and the account identity intact while starting in a usable cwd.
	if _, err := os.Stat(a.Home); errors.Is(err, os.ErrNotExist) {
		cmd.Dir = "/"
	}
	cmd.Env = []string{"HOME=" + a.Home, "USER=" + a.Username, "LOGNAME=" + a.Username, "SHELL=" + a.Shell, "TERM=xterm-256color", "COLORTERM=truecolor", "PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin", "LANG=C.UTF-8"}
	if hasStartup(startup) {
		cmd.Env = append(cmd.Env, startupEnv+"="+startup)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Pdeathsig: syscall.SIGKILL}
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: a.UID, Gid: a.GID, Groups: a.Groups}
	} else if a.UID != uint32(os.Geteuid()) {
		return nil, errors.New("cannot change identity without broker privileges")
	}
	var owner *identity.Account
	if os.Geteuid() == 0 {
		owner = &a
	}
	return spawn(cmd, size, owner)
}

// Read returns shell output, starting with any output read while su
// authenticated the session.
func (s *Session) Read(p []byte) (int, error) {
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	return s.PTY.Read(p)
}
func (s *Session) Done() <-chan struct{} { return s.done }
func (s *Session) PID() int              { return s.cmd.Process.Pid }
func (s *Session) Resize(size Size) error {
	if !size.Valid() {
		return errors.New("invalid terminal dimensions")
	}
	return setSize(s.PTY, size)
}
func (s *Session) Close() {
	s.once.Do(func() {
		if s.agent != nil {
			s.agent.closeSession(s)
			return
		}
		pid := s.PID()
		groups := sessionGroups(pid)
		for group := range groups {
			_ = syscall.Kill(-group, syscall.SIGHUP)
		}
		_ = s.PTY.Close()
		// Interactive job control creates additional PGIDs in the same POSIX session.
		// Snapshot before HUP, then scan again for jobs created during the grace period.
		time.Sleep(150 * time.Millisecond)
		for group := range sessionGroups(pid) {
			groups[group] = true
		}
		for group := range groups {
			_ = syscall.Kill(-group, syscall.SIGKILL)
		}
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})
}
func sessionGroups(sessionID int) map[int]bool {
	groups := map[int]bool{sessionID: true}
	entries, e := os.ReadDir("/proc")
	if e != nil {
		return groups
	}
	for _, entry := range entries {
		if _, e = strconv.Atoi(entry.Name()); e != nil {
			continue
		}
		data, e := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if e != nil {
			continue
		}
		// comm is parenthesized and may contain spaces or ')'; numeric fields follow its last ')'.
		end := strings.LastIndexByte(string(data), ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(string(data[end+1:]))
		if len(fields) < 4 {
			continue
		}
		sid, e := strconv.Atoi(fields[3])
		if e != nil || sid != sessionID {
			continue
		}
		group, e := strconv.Atoi(fields[2])
		if e == nil && group > 0 {
			groups[group] = true
		}
	}
	return groups
}
func (a Size) String() string { return strconv.Itoa(int(a.Cols)) + "x" + strconv.Itoa(int(a.Rows)) }
