package terminal

import (
	"fn-terminal/internal/identity"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStartupScriptNeverKeepsTheShellFromOpening(t *testing.T) {
	a, e := identity.Lookup(uint32(os.Getuid()))
	if e != nil {
		t.Fatal(e)
	}
	a.Shell = "/bin/sh"
	for name, test := range map[string]struct{ script, want, input string }{
		"output":       {script: "printf 'RAN_%s\\n' \"it's\"", want: "RAN_it's"},
		"exit":         {script: "echo BYE; exit 3", want: "BYE"},
		"syntax error": {script: "if then (", want: "syntax error"},
		"interrupted":  {script: "echo WAIT; sleep 60", want: "WAIT", input: "\x03"},
	} {
		t.Run(name, func(t *testing.T) {
			s, e := Start(a, Size{Rows: 24, Cols: 80}, test.script)
			if e != nil {
				t.Fatal(e)
			}
			defer s.Close()
			_ = s.PTY.SetReadDeadline(time.Now().Add(5 * time.Second))
			var out strings.Builder
			wait := func(text string) {
				t.Helper()
				buf := make([]byte, 1024)
				for !strings.Contains(out.String(), text) {
					n, e := s.Read(buf)
					out.Write(buf[:n])
					if e != nil {
						t.Fatalf("waiting for %q: %v, output %q", text, e, out.String())
					}
				}
			}
			wait(test.want)
			if test.input != "" {
				if _, e = s.PTY.Write([]byte(test.input)); e != nil {
					t.Fatal(e)
				}
				time.Sleep(200 * time.Millisecond)
			}
			// The script must not leak into the shell, which handles Ctrl+C again.
			if _, e = s.PTY.Write([]byte("echo \"SHELL[${FNTERMINAL_STARTUP-unset}]\"; trap\n")); e != nil {
				t.Fatal(e)
			}
			wait("SHELL[unset]")
		})
	}
}
