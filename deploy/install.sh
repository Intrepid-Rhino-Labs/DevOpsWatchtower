#!/bin/sh
# Installs DevOpsWatchtower from an unpacked release tarball onto a systemd Linux host, as root.
#
#   install.sh collector   the collector, plus the agent watching its own host
#   install.sh agent       the agent only
#
# Settings come from the environment:
#   WATCHTOWER_FLAGS        collector flags, such as "--origin https://watch.example.com
#                           --acme-domain watch.example.com --ses-region us-east-1 --smtp-from w@example.com
#                           --rules /etc/watchtower/rules.yaml"
#   WATCHTOWER_COLLECTOR    the collector's URL, for the agent
#   WATCHTOWER_SOURCE       the agent's source name (default: the hostname)
#   WATCHTOWER_GROUP_KEY    group enrollment key, used once when the agent has no token yet
#   WATCHTOWER_CODE         or a one-time enrollment code instead
#
# Safe to run again: it replaces the binaries and units and keeps data and tokens.
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
role="${1:-}"
case "$role" in collector | agent) ;; *) echo "usage: install.sh collector|agent" >&2; exit 2 ;; esac

user_for() { # user_for <name> <home>: a system user with no login
  id "$1" >/dev/null 2>&1 || useradd --system --home-dir "$2" --no-create-home --shell /usr/sbin/nologin "$1"
}

# collector_failed: says the collector isn't running, with its own last log lines, and stops. Without it, a
# collector that exits at start (a bad flag, an origin it refuses) only shows as enrolling refused 30 times.
collector_failed() {
  echo "the collector isn't running. Its last log lines (journalctl -u watchtower for more):" >&2
  journalctl -u watchtower.service -n 12 --no-pager -o cat >&2 || true
  exit 1
}

install -d -m 0755 /etc/watchtower

if [ "$role" = collector ]; then
  [ -n "${WATCHTOWER_FLAGS:-}" ] || { echo "WATCHTOWER_FLAGS is not set" >&2; exit 2; }
  user_for watchtower /var/lib/watchtower
  install -m 0755 "$here/watchtower" /usr/local/bin/watchtower
  install -d -o watchtower -g watchtower -m 0700 /var/lib/watchtower /var/lib/watchtower/collector
  umask 077
  printf 'WATCHTOWER_FLAGS=%s\n' "$WATCHTOWER_FLAGS" > /etc/watchtower/collector.env
  umask 022
  install -m 0644 "$here/systemd/watchtower.service" /etc/systemd/system/watchtower.service
  # The agent tarballs of this release, which the collector offers its agents to update to.
  if [ -d "$here/agents" ]; then
    rm -rf /usr/local/share/watchtower/agents
    install -d -m 0755 /usr/local/share/watchtower/agents
    install -m 0644 "$here"/agents/* /usr/local/share/watchtower/agents/
  fi
  systemctl daemon-reload
  systemctl enable watchtower.service
  systemctl restart watchtower.service
  # It fails at start, if at all: systemd then restarts it every 5 s, so for a while it is not active, or a
  # new process. Ten seconds of the same process, active, means it started.
  pid=""
  i=0
  while [ "$i" -lt 10 ]; do
    sleep 1
    systemctl is-active --quiet watchtower.service || collector_failed
    now="$(systemctl show -p MainPID --value watchtower.service)"
    [ -z "$pid" ] || [ "$now" = "$pid" ] || collector_failed
    pid="$now"
    i=$((i + 1))
  done
fi

# The agent, on every host (the collector's own included).
[ -n "${WATCHTOWER_COLLECTOR:-}" ] || { [ "$role" = collector ] && exit 0; echo "WATCHTOWER_COLLECTOR is not set" >&2; exit 2; }
user_for watchtower-agent /var/lib/watchtower-agent
install -m 0755 "$here/watchtower-agent" /usr/local/bin/watchtower-agent
install -d -o watchtower-agent -g watchtower-agent -m 0700 /var/lib/watchtower-agent
flags="--collector $WATCHTOWER_COLLECTOR"
[ -n "${WATCHTOWER_SOURCE:-}" ] && flags="$flags --source $WATCHTOWER_SOURCE"
printf 'WATCHTOWER_AGENT_FLAGS=%s\n' "$flags" > /etc/watchtower/agent.env
install -m 0644 "$here/systemd/watchtower-agent.service" /etc/systemd/system/watchtower-agent.service
install -m 0644 "$here/systemd/watchtower-agent-update.service" /etc/systemd/system/watchtower-agent-update.service
install -m 0644 "$here/systemd/watchtower-agent-update.path" /etc/systemd/system/watchtower-agent-update.path
if getent group docker >/dev/null 2>&1; then
  install -d -m 0755 /etc/systemd/system/watchtower-agent.service.d
  printf '[Service]\nSupplementaryGroups=docker\n' > /etc/systemd/system/watchtower-agent.service.d/docker.conf
fi

token=/var/lib/watchtower-agent/token
if [ ! -s "$token" ]; then
  set -- --collector "$WATCHTOWER_COLLECTOR" --token-file "$token"
  [ -n "${WATCHTOWER_SOURCE:-}" ] && set -- "$@" --source "$WATCHTOWER_SOURCE"
  if [ "$role" = collector ] && [ -z "${WATCHTOWER_CODE:-}" ] && [ -z "${WATCHTOWER_GROUP_KEY:-}" ]; then
    # The collector's own host enrolls with a one-time code it mints itself, in the hosts group.
    WATCHTOWER_CODE="$(runuser -u watchtower -- /usr/local/bin/watchtower admin --data /var/lib/watchtower/collector enrollment-code hosts)"
  fi
  if [ -n "${WATCHTOWER_CODE:-}" ]; then
    set -- "$@" --code "$WATCHTOWER_CODE"
  elif [ -z "${WATCHTOWER_GROUP_KEY:-}" ]; then
    echo "no token yet and no WATCHTOWER_GROUP_KEY or WATCHTOWER_CODE: installed, not enrolled" >&2
    exit 0
  fi
  # The key reaches enroll through the environment only, never argv. A collector that has just started
  # may still be getting its first certificate, so enrolling retries for up to 5 minutes.
  n=0
  until runuser -u watchtower-agent -- env WATCHTOWER_GROUP_KEY="${WATCHTOWER_GROUP_KEY:-}" /usr/local/bin/watchtower-agent enroll "$@"; do
    n=$((n + 1))
    [ "$role" != collector ] || systemctl is-active --quiet watchtower.service || collector_failed
    [ "$n" -lt 30 ] || { echo "could not enroll with $WATCHTOWER_COLLECTOR" >&2; exit 1; }
    sleep 10
  done
fi
systemctl daemon-reload
systemctl enable watchtower-agent.service
systemctl enable --now watchtower-agent-update.path
systemctl restart watchtower-agent.service
