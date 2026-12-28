#!/bin/sh
# What a sandbox does with tupley, in two phases that run in two different
# machines (or containers). Only the storage outlives the first one.
#
#   sandbox.sh first  WORKSPACE STORE   make a project, let "an agent" change it
#                                       through the shell, undo, rewind
#   sandbox.sh second WORKSPACE STORE   the first machine is gone: restore
#
# STORE is a directory here (--dir). A bucket or Tupley Cloud works the same way.
# The agent is played by plain shell commands, each followed by the same hook
# call that Claude Code or Codex make. No model and no account is needed.
set -eu

phase=$1
ws=$2
store=$3
: "${TUPLEY_PASSPHRASE:?set TUPLEY_PASSPHRASE, the same in both phases}"

say() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAILED: %s\n' "$*" >&2; exit 1; }
# What a tool call of the agent ends with.
hook() { printf '{"toolName":"Bash"}' | tupley save --hook --workspace "$ws"; }
# One line per file with its hash, without .git and .tupley.
state() { (cd "$ws" && find . -type f ! -path './.git/*' ! -path './.tupley/*' | LC_ALL=C sort | while read -r f; do printf '%s  %s\n' "$(cksum <"$f")" "$f"; done); }

case "$phase" in
first)
  say "a new project in $ws"
  mkdir -p "$ws/src" && cd "$ws"
  git init -q . && git config user.email sandbox@example.com && git config user.name sandbox
  printf 'print("v1")\n' >src/app.py
  printf 'name = "demo"\n' >config.toml
  printf 'keep me\n' >notes.md
  git add -A && git commit -qm first

  say "tupley init"
  tupley init --dir "$store" --agent generic --json >"$store.init.json"
  sed -n 's/.*"session": "\(ses_[A-Z0-9]*\)".*/\1/p' "$store.init.json" >"$store.session"
  session=$(cat "$store.session")
  [ -n "$session" ] || fail "init printed no session ID"
  tupley save >/dev/null                      # step 1: the project as it is
  state >"$store.step1"

  say "tool call: the agent edits one file"
  printf 'print("v2")\n' >src/app.py
  hook                                        # step 2
  state >"$store.step2"

  say "tool call: a shell command that changes four files at once"
  sh -c 'rm notes.md; sed -i.bak "s/demo/broken/" config.toml; rm config.toml.bak; printf "print(\"v3\")\n" >src/app.py; mkdir -p build && printf "junk\n" >build/out.txt'
  hook                                        # step 3
  state >"$store.step3"
  [ ! -e notes.md ] || fail "the shell command did not run"

  tupley log

  say "tupley undo: take back the shell command"
  tupley undo --yes
  state >"$store.now"
  cmp -s "$store.now" "$store.step2" || { diff "$store.step2" "$store.now" || :; fail "after undo the files are not those of step 2"; }
  [ -f notes.md ] || fail "notes.md did not come back"

  say "tupley rewind 1: back to the start"
  tupley rewind 1 --yes
  state >"$store.now"
  cmp -s "$store.now" "$store.step1" || { diff "$store.step1" "$store.now" || :; fail "after rewind the files are not those of step 1"; }

  say "tupley rewind 3: nothing is ever lost, the broken state is still there"
  tupley rewind 3 --yes
  state >"$store.now"
  cmp -s "$store.now" "$store.step3" || { diff "$store.step3" "$store.now" || :; fail "after rewind 3 the files are not those of step 3"; }

  say "leave the sandbox at step 2"
  tupley rewind 2 --yes
  tupley log --limit 3
  say "first phase passed: session $session"
  ;;
second)
  session=$(cat "$store.session")
  say "a new machine: $(uname -sm), no workspace, only the store"
  [ ! -e "$ws" ] || [ -z "$(ls -A "$ws")" ] || fail "$ws is not empty: this is not a new machine"
  mkdir -p "$ws" && cd "$ws"

  say "tupley restore $session"
  tupley restore "$session" --dir "$store" --workspace "$ws"
  state >"$store.now"
  cmp -s "$store.now" "$store.step2" || { diff "$store.step2" "$store.now" || :; fail "the restored files are not those of step 2"; }
  [ "$(git -C "$ws" log --oneline | wc -l | tr -d ' ')" = 1 ] || fail "the git history did not come back"

  say "an earlier step, into another directory"
  mkdir -p "$ws-step1" && cd "$ws-step1"
  tupley restore "$session" --step 1 --dir "$store" --workspace "$ws-step1"
  grep -q 'v1' "$ws-step1/src/app.py" || fail "step 1 was not restored"

  say "the restored sandbox keeps saving to the same session"
  cd "$ws" && printf 'print("v4")\n' >src/app.py && hook
  tupley log --limit 3
  say "second phase passed"
  ;;
*) fail "usage: sandbox.sh first|second WORKSPACE STORE" ;;
esac
