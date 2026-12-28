#!/bin/sh
# Runs sandbox.sh in two throwaway Linux containers that share nothing but a
# volume for the store: the first one is Debian (glibc), the second one Alpine
# (musl). Both run as an ordinary user, without root, FUSE or a daemon.
#
#   make linux-amd64 && testdata/sandbox/run-docker.sh bin/tupley-linux-amd64
set -eu

bin=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
here=$(cd "$(dirname "$0")" && pwd)
vol=tupley-sandbox-test-$$
docker volume create "$vol" >/dev/null
trap 'docker volume rm -f "$vol" >/dev/null' EXIT
# The volume belongs to root; the sandboxes do not run as root.
docker run --rm -v "$vol":/store alpine:3 chown 1000:1000 /store

run() { # image phase workspace
  docker run --rm --user 1000:1000 --entrypoint sh \
    -e HOME=/tmp/home -e TUPLEY_PASSPHRASE=not-a-secret-only-a-test \
    -v "$bin":/usr/local/bin/tupley:ro -v "$here/sandbox.sh":/sandbox.sh:ro -v "$vol":/store \
    "$1" -c "mkdir -p /tmp/home && tupley version && sh /sandbox.sh $2 $3 /store/repo"
}

run buildpack-deps:bookworm-scm first /tmp/work
echo
echo "-- the first container is gone; a different image takes over --"
run alpine/git:latest second /tmp/other
