#!/usr/bin/env bash
set -euo pipefail
task_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
task_arch="${1:-amd64}"
# "store" is the fnOS app store edition: it asks for the account password
# before opening any shell. The default edition connects directly.
task_edition="${2:-standard}"
case "$task_arch/$task_edition" in amd64/standard | arm64/standard | amd64/store | arm64/store) ;; *)
  echo 'Usage: scripts/build.sh [amd64|arm64] [standard|store]' >&2
  exit 2
  ;;
esac
task_suffix=''
task_ldflags=''
if [[ "$task_edition" == store ]]; then
  task_suffix='-store'
  task_ldflags=' -X main.edition=store'
fi
cd "$task_root"
task_version="$(python3 scripts/manifest.py "$task_root" "$task_arch" version)"
# Both editions embed the same page; FNTERMINAL_SKIP_WEB=1 reuses the last build.
if [[ "${FNTERMINAL_SKIP_WEB:-0}" != 1 ]]; then
  npm --prefix web ci --cache "${FNTERMINAL_NPM_CACHE:-/tmp/fn-terminal-npm}"
  npm --prefix web test
  npm --prefix web run build
fi
mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH="$task_arch" go build -buildvcs=false -trimpath -ldflags="-s -w -X main.version=$task_version$task_ldflags" -o "build/fn-terminal-linux-$task_arch$task_suffix" ./backend/cmd/fn-terminal
echo "Built build/fn-terminal-linux-$task_arch$task_suffix"
