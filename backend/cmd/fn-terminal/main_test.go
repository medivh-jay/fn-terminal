package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCLIRefusesUnsafeDevelopmentAddress(t *testing.T) {
	if e := development(context.Background(), []string{"--listen", "0.0.0.0:8088"}); e == nil {
		t.Fatal("opened a publicly reachable shell")
	}
}
func TestWebCannotStartWithoutSupervisedListener(t *testing.T) {
	t.Setenv("FNTERMINAL_LISTENER_FD", "")
	if e := web(context.Background(), nil); e == nil {
		t.Fatal("started unauthenticated standalone web service")
	}
}

// The web service must take its configuration from the supervisor's pipe, not
// the config file: fnOS can reset that file to root-only permissions.
func TestWebReadsConfigurationFromSupervisorPipe(t *testing.T) {
	if os.Getenv("FNTERMINAL_TEST_WEB_CHILD") == "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if e := web(ctx, []string{"--broker-socket", "/nonexistent/broker.sock"}); e != nil {
			os.Stdout.WriteString("WEB_ERROR " + e.Error() + "\n")
			os.Exit(2)
		}
		os.Stdout.WriteString("WEB_SERVED\n")
		os.Exit(0)
	}
	for _, tc := range []struct {
		name, config, want string
	}{
		{"valid", `{"enabled":true,"max_per_user":8}`, "WEB_SERVED"},
		{"invalid", `{"enabled":true,"max_per_user":0}`, "WEB_ERROR invalid configuration limits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, e := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "gateway.sock"), Net: "unix"})
			if e != nil {
				t.Fatal(e)
			}
			defer l.Close()
			listener, e := l.File()
			if e != nil {
				t.Fatal(e)
			}
			defer listener.Close()
			r, w, e := os.Pipe()
			if e != nil {
				t.Fatal(e)
			}
			defer r.Close()
			go func() { _, _ = w.WriteString(tc.config); w.Close() }()
			cmd := exec.Command(os.Args[0], "-test.run=^TestWebReadsConfigurationFromSupervisorPipe$")
			cmd.Env = append(os.Environ(), "FNTERMINAL_TEST_WEB_CHILD=1", "FNTERMINAL_LISTENER_FD=3", "FNTERMINAL_CONFIG_FD=4")
			cmd.ExtraFiles = []*os.File{listener, r}
			out, _ := cmd.CombinedOutput()
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("want %q, got:\n%s", tc.want, out)
			}
		})
	}
}

func TestWebRefusesToStartWithoutSupervisorConfiguration(t *testing.T) {
	t.Setenv("FNTERMINAL_LISTENER_FD", "3")
	t.Setenv("FNTERMINAL_CONFIG_FD", "")
	if e := web(context.Background(), nil); e == nil {
		t.Fatal("web service started without the supervisor's configuration")
	}
}
