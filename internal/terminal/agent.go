package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"fn-terminal/internal/identity"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// A store edition login starts one agent through su: a small process running
// as the user, connected to the service by a socket that su passes on as
// descriptor 3. Each new terminal of that login is opened by the agent, which
// hands the PTY back over the socket. The password is needed only once, to
// start the agent, and is not kept.

// ErrAgentGone reports that a login's agent has ended; the user must log in again.
var ErrAgentGone = errors.New("terminal agent has ended")

const agentFD = 3

// agentLinger is how long an agent without terminals waits for a new one
// before its login ends: long enough to open a new tab or reconnect right
// after closing the last terminal, short enough that a closed page leaves
// nothing running for long.
var agentLinger = time.Minute

type agentMessage struct {
	Op      string `json:"op"`
	ID      uint64 `json:"id,omitempty"`
	Rows    uint16 `json:"rows,omitempty"`
	Cols    uint16 `json:"cols,omitempty"`
	Startup string `json:"startup,omitempty"`
	Error   string `json:"error,omitempty"`
}

type agentReply struct {
	pty *os.File
	err error
}

// Agent is the service's side of one login's agent.
type Agent struct {
	conn     *net.UnixConn
	su       *Session
	mu       sync.Mutex
	next     uint64
	waiting  map[uint64]chan agentReply
	sessions map[uint64]*Session
	retired  bool
	gone     chan struct{}
	stop     sync.Once
	idle     *time.Timer
	onIdle   func()
}

// StartAgent authenticates as the account with password through su and runs
// command (the agent mode of this program) as that account.
func StartAgent(ctx context.Context, a identity.Account, password string, command ...string) (*Agent, error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	local, remote := os.NewFile(uintptr(pair[0]), "agent"), os.NewFile(uintptr(pair[1]), "agent")
	defer remote.Close()
	conn, err := unixConn(local)
	if err != nil {
		remote.Close()
		return nil, err
	}
	quoted := make([]string, len(command))
	for i, part := range command {
		quoted[i] = shellQuote(part)
	}
	su, err := switchUser(ctx, a, Size{Rows: 24, Cols: 80}, password, "exec "+strings.Join(quoted, " "), remote)
	if err != nil {
		conn.Close()
		return nil, err
	}
	remote.Close()
	// The agent never writes to su's terminal unless it fails; keep reading so
	// that it cannot block on a full terminal buffer.
	go io.Copy(io.Discard, su)
	g := &Agent{conn: conn, su: su, waiting: make(map[uint64]chan agentReply), sessions: make(map[uint64]*Session), gone: make(chan struct{})}
	ready := make(chan error, 1)
	go g.receive(ready)
	select {
	case err = <-ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(10 * time.Second):
		err = errors.New("agent did not start")
	}
	if err != nil {
		g.shutdown()
		return nil, err
	}
	g.mu.Lock()
	g.idle = time.AfterFunc(agentLinger, g.lingered)
	g.mu.Unlock()
	return g, nil
}

// OnIdle sets what ends the login once the agent has lingered without
// terminals; without it the agent simply retires.
func (g *Agent) OnIdle(f func()) {
	g.mu.Lock()
	g.onIdle = f
	g.mu.Unlock()
}

func (g *Agent) lingered() {
	g.mu.Lock()
	if len(g.sessions) > 0 || len(g.waiting) > 0 || g.retired {
		g.mu.Unlock()
		return
	}
	f := g.onIdle
	g.mu.Unlock()
	if f != nil {
		f()
	}
	g.Retire()
}

func unixConn(f *os.File) (*net.UnixConn, error) {
	defer f.Close()
	c, err := net.FileConn(f)
	if err != nil {
		return nil, err
	}
	u, ok := c.(*net.UnixConn)
	if !ok {
		c.Close()
		return nil, errors.New("agent channel is not a Unix socket")
	}
	return u, nil
}

func (g *Agent) receive(ready chan<- error) {
	defer g.shutdown()
	started := false
	buf, oob := make([]byte, 64*1024), make([]byte, unix.CmsgSpace(4))
	for {
		n, oobn, _, _, err := g.conn.ReadMsgUnix(buf, oob)
		if err != nil || n == 0 {
			if !started {
				ready <- ErrAgentGone
			}
			return
		}
		pty := receivedFile(oob[:oobn])
		var m agentMessage
		if json.Unmarshal(buf[:n], &m) != nil {
			if pty != nil {
				pty.Close()
			}
			continue
		}
		switch m.Op {
		case "ready":
			if !started {
				started = true
				ready <- nil
			}
		case "opened", "failed":
			reply := agentReply{pty: pty}
			if m.Op == "failed" || pty == nil {
				reply.err = fmt.Errorf("agent could not open a shell: %s", m.Error)
			}
			g.mu.Lock()
			wait := g.waiting[m.ID]
			delete(g.waiting, m.ID)
			g.mu.Unlock()
			if wait != nil {
				wait <- reply
			} else if pty != nil {
				pty.Close()
			}
		case "exited":
			g.mu.Lock()
			s := g.sessions[m.ID]
			g.mu.Unlock()
			if s != nil {
				s.exit()
			}
		}
	}
}

// receivedFile takes the PTY passed with a message, if any.
func receivedFile(oob []byte) *os.File {
	messages, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil
	}
	var file *os.File
	for _, m := range messages {
		fds, err := unix.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if file != nil || unix.SetNonblock(fd, true) != nil {
				unix.Close(fd)
				continue
			}
			unix.CloseOnExec(fd)
			file = os.NewFile(uintptr(fd), "/dev/ptmx")
		}
	}
	return file
}

func (g *Agent) send(m agentMessage) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, _, err = g.conn.WriteMsgUnix(b, nil, nil)
	return err
}

// Open starts the user's login shell, after the startup script, on a new PTY.
func (g *Agent) Open(ctx context.Context, size Size, startup string) (*Session, error) {
	if !size.Valid() {
		return nil, errors.New("invalid terminal size")
	}
	wait := make(chan agentReply, 1)
	g.mu.Lock()
	if g.retired {
		g.mu.Unlock()
		return nil, ErrAgentGone
	}
	g.next++
	id := g.next
	g.waiting[id] = wait
	if g.idle != nil {
		g.idle.Stop()
	}
	g.mu.Unlock()
	forget := func() {
		g.mu.Lock()
		delete(g.waiting, id)
		g.lingerIfIdle()
		g.mu.Unlock()
	}
	if err := g.send(agentMessage{Op: "open", ID: id, Rows: size.Rows, Cols: size.Cols, Startup: startup}); err != nil {
		forget()
		return nil, ErrAgentGone
	}
	var reply agentReply
	select {
	case reply = <-wait:
	case <-g.gone:
		forget()
		return nil, ErrAgentGone
	case <-ctx.Done():
		forget()
		// A PTY that arrives later is closed by receive; ask the agent to end it.
		_ = g.send(agentMessage{Op: "close", ID: id})
		return nil, ctx.Err()
	}
	if reply.err != nil {
		g.mu.Lock()
		g.lingerIfIdle()
		g.mu.Unlock()
		return nil, reply.err
	}
	s := &Session{PTY: reply.pty, done: make(chan struct{}), agent: g, agentID: id}
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.gone:
		reply.pty.Close()
		return nil, ErrAgentGone
	default:
	}
	g.sessions[id] = s
	return s, nil
}

// closeSession ends one shell (the agent can signal the user's processes,
// this service cannot) and stops a retired agent after its last shell.
func (g *Agent) closeSession(s *Session) {
	_ = s.PTY.Close()
	_ = g.send(agentMessage{Op: "close", ID: s.agentID})
	select {
	case <-s.done:
	case <-g.gone:
	case <-time.After(2 * time.Second):
	}
	g.mu.Lock()
	delete(g.sessions, s.agentID)
	empty := len(g.sessions) == 0 && len(g.waiting) == 0
	last := g.retired && len(g.sessions) == 0
	if empty && g.idle != nil {
		g.idle.Stop()
	}
	g.mu.Unlock()
	switch {
	case last:
		g.shutdown()
	case empty:
		// The last terminal is gone: end the login now rather than keep a
		// process running as the user with nothing to serve.
		g.lingered()
	}
}

// lingerIfIdle restarts the linger timer while no terminal has opened yet or
// one failed to open; closing the last terminal ends the login at once (see
// closeSession). g.mu is held.
func (g *Agent) lingerIfIdle() {
	if g.idle != nil && !g.retired && len(g.sessions) == 0 && len(g.waiting) == 0 {
		g.idle.Reset(agentLinger)
	}
}

// Retire refuses new shells. The agent ends once its open shells have ended,
// so an expired login never cuts off a terminal still in use.
func (g *Agent) Retire() {
	g.mu.Lock()
	g.retired = true
	idle := len(g.sessions) == 0
	g.mu.Unlock()
	if idle {
		g.shutdown()
	}
}

// Done is closed when the agent has ended.
func (g *Agent) Done() <-chan struct{} { return g.gone }

func (g *Agent) shutdown() {
	g.stop.Do(func() {
		g.conn.Close()
		g.mu.Lock()
		g.retired = true
		if g.idle != nil {
			g.idle.Stop()
		}
		sessions := make([]*Session, 0, len(g.sessions))
		for _, s := range g.sessions {
			sessions = append(sessions, s)
		}
		g.mu.Unlock()
		close(g.gone)
		for _, s := range sessions {
			s.exit()
		}
		// Hanging up su's terminal ends su once the agent is gone.
		go g.su.Close()
	})
}

// RunAgent is the agent itself, running as the logged-in user: it opens shells
// for the service on the socket at descriptor 3 until the service closes it.
func RunAgent() error {
	if os.Geteuid() == 0 {
		return errors.New("the terminal agent must not run as root")
	}
	var stat unix.Stat_t
	if unix.Fstat(agentFD, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return errors.New("the terminal agent is started only by the terminal service")
	}
	unix.CloseOnExec(agentFD)
	conn, err := unixConn(os.NewFile(agentFD, "service"))
	if err != nil {
		return err
	}
	defer conn.Close()
	account, err := identity.Lookup(uint32(os.Geteuid()))
	if err != nil {
		return err
	}
	var mu sync.Mutex
	sessions := make(map[uint64]*Session)
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range sessions {
			s.Close()
		}
	}()
	send := func(m agentMessage, pty *os.File) error {
		b, _ := json.Marshal(m)
		if pty == nil {
			_, _, err := conn.WriteMsgUnix(b, nil, nil)
			return err
		}
		// SyscallConn, unlike Fd, keeps the PTY non-blocking.
		raw, err := pty.SyscallConn()
		if err != nil {
			return err
		}
		var inner error
		err = raw.Control(func(fd uintptr) {
			_, _, inner = conn.WriteMsgUnix(b, unix.UnixRights(int(fd)), nil)
		})
		if err != nil {
			return err
		}
		return inner
	}
	if err = send(agentMessage{Op: "ready"}, nil); err != nil {
		return err
	}
	buf := make([]byte, 64*1024)
	for {
		n, _, _, _, err := conn.ReadMsgUnix(buf, nil)
		if err != nil || n == 0 {
			return nil // the service ended this login
		}
		var m agentMessage
		if json.Unmarshal(buf[:n], &m) != nil {
			continue
		}
		switch m.Op {
		case "open":
			s, err := Start(account, Size{Rows: m.Rows, Cols: m.Cols}, m.Startup)
			if err != nil {
				_ = send(agentMessage{Op: "failed", ID: m.ID, Error: err.Error()}, nil)
				continue
			}
			mu.Lock()
			sessions[m.ID] = s
			mu.Unlock()
			if err = send(agentMessage{Op: "opened", ID: m.ID}, s.PTY); err != nil {
				s.Close()
				continue
			}
			go func(id uint64) {
				<-s.Done()
				_ = send(agentMessage{Op: "exited", ID: id}, nil)
			}(m.ID)
		case "close":
			mu.Lock()
			s := sessions[m.ID]
			delete(sessions, m.ID)
			mu.Unlock()
			if s != nil {
				go s.Close()
			}
		}
	}
}
