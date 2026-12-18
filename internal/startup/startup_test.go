package startup

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreKeepsScriptsPerUser(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "startup")
	s := NewStore(dir)
	load := func(uid uint32, name, want string, custom bool) {
		t.Helper()
		got, customized, err := s.Load(uid, name)
		if err != nil || got != want || customized != custom {
			t.Fatalf("Load(%d, %s) = %q %v %v", uid, name, got, customized, err)
		}
	}
	load(1000, "alice", Default, false)
	if err := s.Save(1000, "alice", "echo hi\r\n"); err != nil {
		t.Fatal(err)
	}
	load(1000, "alice", "echo hi\n", true)
	load(1001, "bob", Default, false)
	load(1000, "someone-new", Default, false) // reused UID
	for path, mode := range map[string]os.FileMode{dir: 0o700, s.path(1000): 0o600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v", path, info, err)
		}
	}
	if err := s.Save(1000, "alice", ""); err != nil {
		t.Fatal(err)
	}
	load(1000, "alice", "", true)
	if err := s.Save(1000, "alice", Default); err != nil {
		t.Fatal(err)
	}
	load(1000, "alice", Default, false)
}

func TestSaveRejectsUnsuitableScripts(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Save(1, "a", strings.Repeat("x", MaxBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	for _, bad := range []string{"a\x00b", "\x1b[0m", "\xff"} {
		if err := s.Save(1, "a", bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestDefaultScriptPrintsLogoAndSystemInformation(t *testing.T) {
	if len(Default) > MaxBytes {
		t.Fatal("default script exceeds the limit")
	}
	cmd := exec.Command("bash", "-c", Default)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	for _, want := range []string{"|_____|", "IP 地址", "CPU 占用", "内存占用", "启动时间"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
}
