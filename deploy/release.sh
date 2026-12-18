#!/bin/sh
# Builds the release tarballs into dist/<version>/:
#   watchtower_<v>_linux_<arch>.tar.gz         collector, agent, install.sh, the systemd units, and agents/:
#                                              every agent tarball, which the collector offers its agents
#   watchtower-agent_<v>_linux_<arch>.tar.gz   agent, install.sh and its units, for Linux hosts
#   watchtower-agent_<v>_darwin_<arch>.tar.gz  agent, install-macos.sh and its launchd jobs, for Macs
# for arm64 and amd64, and SHA256SUMS over them. The Mac agent needs cgo, so it is built only on a Mac
# (with Xcode's command line tools); elsewhere the release has no darwin tarballs and says so. Publishing (a GitHub release, an S3 copy) is a separate step; see README.
# Usage: deploy/release.sh v0.1.0
set -eu
v="${1:?usage: deploy/release.sh <version, such as v0.1.0>}"
case "$v" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "version must look like v1.2.3" >&2; exit 2 ;; esac
cd "$(dirname "$0")/.."
[ -z "$(git status --porcelain)" ] || { echo "the tree has uncommitted changes; a release is built from a commit" >&2; exit 1; }
GO="${GO:-go}"
out="dist/$v"
rm -rf "$out"; mkdir -p "$out"
notices="$(mktemp -d)/third_party"
deploy/notices.sh "$notices" >/dev/null
units="deploy/systemd/watchtower-agent.service deploy/systemd/watchtower-agent-update.service deploy/systemd/watchtower-agent-update.path"
pack() { # pack <stage> <dir>: a tarball of <stage>/<dir> into $out, root-owned, without Mac metadata
  if tar --version 2>/dev/null | grep -q bsdtar; then
    COPYFILE_DISABLE=1 tar -C "$1" --no-xattrs --no-mac-metadata --uid 0 --gid 0 -czf "$out/$2.tar.gz" "$2"
  else
    tar -C "$1" --owner=0 --group=0 --numeric-owner --no-xattrs -czf "$out/$2.tar.gz" "$2"
  fi
}
# The agent tarballs first: every collector tarball carries both, to offer its agents.
for arch in arm64 amd64; do
  stage="$(mktemp -d)"
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$GO" build -trimpath -ldflags "-s -w -X main.version=$v" -o "$stage/watchtower-agent" ./cmd/watchtower-agent
  agent="watchtower-agent_${v}_linux_${arch}"
  mkdir -p "$stage/$agent/systemd"
  cp "$stage/watchtower-agent" deploy/install.sh LICENSE NOTICE "$stage/$agent/"
  cp -R "$notices" "$stage/$agent/"
  cp $units "$stage/$agent/systemd/"
  pack "$stage" "$agent"
  rm -rf "$stage"
done
if [ "$(uname -s)" = Darwin ]; then
  for arch in arm64 amd64; do
    stage="$(mktemp -d)"
    # clang targets the build machine's macOS unless told otherwise: build for macOS 13 (Ventura) and later.
    # The flag goes in CC and CGO_LDFLAGS, which Go's build cache keys on; MACOSX_DEPLOYMENT_TARGET alone
    # let cached cgo objects built for the newer macOS into the link.
    min="-mmacosx-version-min=13.0"
    cc="clang -arch arm64 $min"
    [ "$arch" = amd64 ] && cc="clang -arch x86_64 $min"
    MACOSX_DEPLOYMENT_TARGET=13.0 CGO_LDFLAGS="$min" CGO_ENABLED=1 GOOS=darwin GOARCH="$arch" CC="$cc" "$GO" build -trimpath -ldflags "-s -w -X main.version=$v" -o "$stage/watchtower-agent" ./cmd/watchtower-agent
    agent="watchtower-agent_${v}_darwin_${arch}"
    mkdir -p "$stage/$agent/launchd"
    cp "$stage/watchtower-agent" deploy/install-macos.sh LICENSE NOTICE "$stage/$agent/"
    cp -R "$notices" "$stage/$agent/"
    cp deploy/launchd/* "$stage/$agent/launchd/"
    pack "$stage" "$agent"
    rm -rf "$stage"
  done
else
  echo "not on a Mac: this release has no darwin agent tarballs" >&2
fi
(cd "$out" && shasum -a 256 watchtower-agent_*.tar.gz > agents.SHA256SUMS)
for arch in arm64 amd64; do
  stage="$(mktemp -d)"
  for cmd in watchtower watchtower-agent; do
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$GO" build -trimpath \
      -ldflags "-s -w -X main.version=$v" -o "$stage/bin/$cmd" "./cmd/$cmd"
  done
  full="watchtower_${v}_linux_${arch}"
  mkdir -p "$stage/$full/systemd" "$stage/$full/agents"
  cp "$stage/bin/watchtower" "$stage/bin/watchtower-agent" deploy/install.sh LICENSE NOTICE "$stage/$full/"
  cp -R "$notices" "$stage/$full/"
  cp deploy/systemd/watchtower.service $units "$stage/$full/systemd/"
  cp "$out"/watchtower-agent_*.tar.gz "$stage/$full/agents/"
  cp "$out/agents.SHA256SUMS" "$stage/$full/agents/SHA256SUMS"
  pack "$stage" "$full"
  rm -rf "$stage"
done
rm "$out/agents.SHA256SUMS"
(cd "$out" && shasum -a 256 ./*.tar.gz | sed 's| \./| |' > SHA256SUMS)
cat "$out/SHA256SUMS"
