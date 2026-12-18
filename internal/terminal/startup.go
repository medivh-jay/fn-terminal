package terminal

import "strings"

// startupEnv carries the user's startup script to their own shell process.
// Unlike an argument, the environment is not visible to other users in ps.
const startupEnv = "FNTERMINAL_STARTUP"

// startupWrapper runs the startup script in a child shell and then becomes
// the login shell, so whatever the script does (a syntax error, exit, or
// Ctrl+C) the terminal still opens. Caught signals return to their defaults
// in the child, and exec restores them for the login shell.
const startupWrapper = `trap : INT QUIT
if [ -x /bin/bash ]; then startup_shell=/bin/bash; else startup_shell=/bin/sh; fi
"$startup_shell" -c 'startup=$FNTERMINAL_STARTUP; unset FNTERMINAL_STARTUP; eval "$startup"'
unset FNTERMINAL_STARTUP
exec "$SHELL" -l`

func hasStartup(script string) bool { return strings.TrimSpace(script) != "" }

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
