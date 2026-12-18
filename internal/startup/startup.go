// Package startup stores the script each user runs when a terminal opens.
package startup

import (
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

//go:embed default.sh
var Default string

// MaxBytes keeps a script and its JSON escaping well inside one wire frame.
const MaxBytes = 8 * 1024

var (
	ErrTooLarge = errors.New("启动脚本不能超过 8 KB")
	ErrInvalid  = errors.New("启动脚本只能包含普通文本")
)

// Store keeps one file per user in a directory only the broker's account can
// access. Users who never changed the script have no file, so they follow
// the default of the installed version.
type Store struct{ dir string }

func NewStore(dir string) *Store { return &Store{dir: dir} }

// entry names its user, so a UID later reused by another account does not
// hand that account somebody else's script.
type entry struct {
	Username string `json:"username"`
	Script   string `json:"script"`
}

func (s *Store) path(uid uint32) string {
	return filepath.Join(s.dir, strconv.FormatUint(uint64(uid), 10)+".json")
}

// Load returns the user's script and whether they customized it. An empty
// customized script means the user turned the feature off.
func (s *Store) Load(uid uint32, username string) (string, bool, error) {
	b, err := os.ReadFile(s.path(uid))
	if errors.Is(err, os.ErrNotExist) {
		return Default, false, nil
	}
	if err != nil {
		return "", false, err
	}
	var e entry
	if err = json.Unmarshal(b, &e); err != nil {
		return "", false, err
	}
	if e.Username != username {
		return Default, false, nil
	}
	return e.Script, true, nil
}

// Save stores the user's script. Saving the default removes the customization.
func (s *Store) Save(uid uint32, username, script string) error {
	script = strings.ReplaceAll(script, "\r\n", "\n")
	if len(script) > MaxBytes {
		return ErrTooLarge
	}
	if !utf8.ValidString(script) || strings.ContainsFunc(script, func(r rune) bool {
		return r < 0x20 && r != '\n' && r != '\t' || r == 0x7f
	}) {
		return ErrInvalid
	}
	if strings.TrimSpace(script) == strings.TrimSpace(Default) {
		err := os.Remove(s.path(uid))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	b, err := json.Marshal(entry{Username: username, Script: script})
	if err != nil {
		return err
	}
	if err = os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".script-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path(uid))
}
