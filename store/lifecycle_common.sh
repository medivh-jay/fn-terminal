# Shared by the store edition's lifecycle scripts; scripts/render_store_lifecycle.py
# embeds it into each one. The store edition runs as the package user
# (run-as=package): nothing here needs root, and the service never runs as root.
umask 077
lifecycle_fail() {
  echo "$1" >&2
  if [[ -n "${TRIM_TEMP_LOGFILE:-}" ]]; then echo "$1" >"$TRIM_TEMP_LOGFILE" || true; fi
  exit 1
}
trap 'lifecycle_fail "终端应用回调 ${BASH_SOURCE[0]##*/} 失败：第 $LINENO 行，退出码 $?。"' ERR
: "${TRIM_APPDEST:?}" "${TRIM_PKGETC:?}" "${TRIM_PKGVAR:?}" "${TRIM_USERNAME:?}"
app_binary="$TRIM_APPDEST/bin/fn-terminal"
app_config="$TRIM_PKGETC/config.json"
# Runs a command as the package user. fnOS already runs these scripts as that
# user; should one run as root anyway, drop to the package user first.
as_app() {
  if [[ "$(id -u)" == 0 ]]; then
    setpriv --reuid="$TRIM_USERNAME" --regid="$(id -g -- "$TRIM_USERNAME")" --init-groups --inh-caps=-all -- "$@"
  else
    "$@"
  fi
}
