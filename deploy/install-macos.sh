#!/bin/sh
# Installs the DevOpsWatchtower agent on a Mac from an unpacked watchtower-agent_<v>_darwin_<arch> tarball, as
# root (sudo).
#
#   install-macos.sh            install or upgrade, and enroll if there is no token yet
#   install-macos.sh uninstall  stop it and remove it, its token and its buffer
#
# Settings come from the environment (sudo -E, or VAR=... after sudo):
#   WATCHTOWER_COLLECTOR    the collector's URL, such as https://watch.example.com
#   WATCHTOWER_SOURCE       this Mac's name at the collector (default: its local host name, lowercased)
#   WATCHTOWER_CODE         a one-time enrollment code from the dashboard
#   WATCHTOWER_GROUP_KEY    or a group enrollment key instead
#
# Safe to run again: it replaces the binary and jobs and keeps the token and buffer.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
label=dev.watchtower.agent
user=_watchtower
bin=/usr/local/bin/watchtower-agent
state=/usr/local/var/watchtower-agent
logs=/usr/local/var/log
daemons=/Library/LaunchDaemons

[ "$(uname -s)" = Darwin ] || { echo "install-macos.sh is for macOS; on Linux use install.sh agent" >&2; exit 2; }
[ "$(id -u)" = 0 ] || { echo "run it as root: sudo $0 $*" >&2; exit 2; }

stop_jobs() {
  for job in "$label" "$label-update"; do
    launchctl bootout "system/$job" 2>/dev/null || true
  done
}

if [ "${1:-}" = uninstall ]; then
  stop_jobs
  rm -f "$daemons/$label.plist" "$daemons/$label-update.plist" /etc/newsyslog.d/$label.conf "$bin"
  rm -rf "$state"
  rm -f "$logs"/watchtower-agent.log* "$logs"/watchtower-agent-update.log*
  if dscl . -read "/Users/$user" >/dev/null 2>&1; then dscl . -delete "/Users/$user"; fi
  if dscl . -read "/Groups/$user" >/dev/null 2>&1; then dscl . -delete "/Groups/$user"; fi
  echo "removed the DevOpsWatchtower agent; the collector keeps its history until you retire the source there"
  exit 0
fi
[ -z "${1:-}" ] || { echo "usage: install-macos.sh [uninstall]" >&2; exit 2; }
[ -n "${WATCHTOWER_COLLECTOR:-}" ] || { echo "WATCHTOWER_COLLECTOR is not set" >&2; exit 2; }
case "$WATCHTOWER_COLLECTOR" in https://* | http://localhost* | http://127.0.0.1*) ;;
  *) echo "WATCHTOWER_COLLECTOR must be https:// (http only to localhost)" >&2; exit 2 ;; esac
source="${WATCHTOWER_SOURCE:-$(scutil --get LocalHostName | tr '[:upper:]' '[:lower:]')}"

# A hidden system user and group, the first free id from 300 below 500 (macOS keeps those out of the
# login window and the Users & Groups list).
if ! dscl . -read "/Users/$user" >/dev/null 2>&1; then
  id=300
  while dscl . -list /Users UniqueID | awk '{print $2}' | grep -qx "$id" ||
    dscl . -list /Groups PrimaryGroupID | awk '{print $2}' | grep -qx "$id"; do
    id=$((id + 1))
    [ "$id" -lt 500 ] || { echo "no free id below 500 for $user" >&2; exit 1; }
  done
  dscl . -create "/Groups/$user" PrimaryGroupID "$id"
  dscl . -create "/Groups/$user" RealName "DevOpsWatchtower agent"
  dscl . -create "/Users/$user" UniqueID "$id"
  dscl . -create "/Users/$user" PrimaryGroupID "$id"
  dscl . -create "/Users/$user" UserShell /usr/bin/false
  dscl . -create "/Users/$user" NFSHomeDirectory /var/empty
  dscl . -create "/Users/$user" RealName "DevOpsWatchtower agent"
  dscl . -create "/Users/$user" IsHidden 1
  dscl . -create "/Users/$user" Password '*'
fi

stop_jobs
install -d -m 0755 /usr/local/bin "$logs"
install -m 0755 "$here/watchtower-agent" "$bin"
install -d -o "$user" -g "$user" -m 0700 "$state"
# The agent's log is opened as _watchtower, so it must own it; admins (group admin) can read it.
touch "$logs/watchtower-agent.log"
chown "$user:admin" "$logs/watchtower-agent.log"
chmod 0640 "$logs/watchtower-agent.log"
install -m 0644 "$here/launchd/$label.newsyslog.conf" /etc/newsyslog.d/$label.conf

# The jobs, with this collector and source filled in. Neither value may hold characters that would
# change the plist.
for v in "$WATCHTOWER_COLLECTOR" "$source"; do
  case "$v" in *[\<\>\&\"\'\|]*) echo "unexpected characters in $v" >&2; exit 2 ;; esac
done
for job in "$label" "$label-update"; do
  sed -e "s|__COLLECTOR__|$WATCHTOWER_COLLECTOR|g" -e "s|__SOURCE__|$source|g" "$here/launchd/$job.plist" > "$daemons/$job.plist.tmp"
  plutil -lint -s "$daemons/$job.plist.tmp"
  chown root:wheel "$daemons/$job.plist.tmp"
  chmod 0644 "$daemons/$job.plist.tmp"
  mv "$daemons/$job.plist.tmp" "$daemons/$job.plist"
done

token="$state/token"
if [ ! -s "$token" ]; then
  if [ -z "${WATCHTOWER_CODE:-}" ] && [ -z "${WATCHTOWER_GROUP_KEY:-}" ]; then
    echo "installed, not enrolled: no token yet and no WATCHTOWER_CODE or WATCHTOWER_GROUP_KEY" >&2
    exit 0
  fi
  cat <<EOF
This Mac will report to $WATCHTOWER_COLLECTOR as "$source", every 10 seconds (20 on battery):
  CPU, memory and memory pressure, swap, load, network bytes per interface, disk space per volume,
  uptime, battery, the Mac's model, macOS version and chip, and when it goes to sleep.
It sends no process names, file names, window titles or anything a person types.
EOF
  set -- --collector "$WATCHTOWER_COLLECTOR" --source "$source" --token-file "$token"
  [ -n "${WATCHTOWER_CODE:-}" ] && set -- "$@" --code "$WATCHTOWER_CODE"
  # The key reaches enroll through the environment only, never argv.
  sudo -u "$user" env WATCHTOWER_GROUP_KEY="${WATCHTOWER_GROUP_KEY:-}" "$bin" enroll "$@"
fi

for job in "$label" "$label-update"; do
  launchctl enable "system/$job"
  launchctl bootstrap system "$daemons/$job.plist"
done
echo "running: $bin $("$bin" --version) as $source; logs in $logs/watchtower-agent.log"
