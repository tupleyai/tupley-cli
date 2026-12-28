#!/bin/sh
# Runs a small real Codex session, loses it, and resumes it elsewhere.
#
#   testdata/real-run/codex.sh NEW_DIRECTORY > testdata/real-run/codex.txt
#
# Needs a signed-in `codex` and `tupley` on the PATH. It writes to NEW_DIRECTORY
# and to the Codex home, where it deletes only the session it started.
# Nothing global is changed: hooks are trusted by flags, for one run at a time.
#
# TUPLEY_DEMO_WRAPPER may name a program that runs in place of `tupley` in the
# hooks. TUPLEY_DEMO_CODEX_FLAGS adds flags to `codex exec`.
set -eu
mkdir "$1"
base=$(cd "$1" && pwd -P)
export TUPLEY_PASSPHRASE='a dummy passphrase for this recording'
sessions=${CODEX_HOME:-$HOME/.codex}/sessions
ask='What did you change, and in which files? Answer from memory, without using tools.'

# Prints the command so that it can be pasted, then runs it.
run() {
  printf '\n$'
  for a in "$@"; do
    case $a in
      *[!A-Za-z0-9_./:=,-]*) printf " '%s'" "$a" ;;
      *) printf ' %s' "$a" ;;
    esac
  done
  printf '\n'
  "$@" 2>&1
}
# $1 is the workspace, the rest goes to codex exec.
agent() {
  ws=$1; shift
  if [ -n "${TUPLEY_DEMO_WRAPPER:-}" ]; then
    sed "s#'[^']*' save --hook#'$TUPLEY_DEMO_WRAPPER' save --hook#" "$ws/.codex/hooks.json" > "$base/hooks.tmp"
    cp "$base/hooks.tmp" "$ws/.codex/hooks.json"
  fi
  # shellcheck disable=SC2086
  run codex exec -C "$ws" --skip-git-repo-check --ignore-user-config -s workspace-write \
    -c 'approval_policy="never"' --web-search disabled ${TUPLEY_DEMO_CODEX_FLAGS:-} \
    --dangerously-bypass-hook-trust -c "projects={\"$ws\"={trust_level=\"trusted\"}}" "$@" </dev/null
}
rollout() { find "$sessions" -type f -name "rollout-*-$id.jsonl"; }

mkdir "$base/first"
cd "$base/first"
printf '\n$ cd %s\n' "$PWD"
echo '# demo' > README.md
run tupley init --agent codex --dir "$base/store"
session=$(sed -n 's/.*"session": "\(ses_[A-Z0-9]*\)".*/\1/p' .tupley/config.json)
agent "$base/first" 'Do exactly this, one tool call at a time: 1. create util.py with a function greet(name) that returns "hello " + name; 2. create hello.py that prints greet("world"); 3. run python3 hello.py; 4. append a line saying "Run hello.py" to README.md. Then answer with one short sentence.'
run tupley log
id=$(tupley log --json | sed -n 's/.*"agentSessionId": "\([0-9a-f-]*\)".*/\1/p' | head -1)
[ ${#id} = 36 ] || { echo "no session ID in the log"; exit 1; }

# Keep a copy to compare with, then lose it all.
live=$(rollout)
[ -f "$live" ] || { echo "expected one rollout file, found: $live"; exit 1; }
head -1 "$live" | grep -qF "\"cwd\":\"$base/first\"" || { echo "$live is not from this run"; exit 1; }
cp "$live" "$base/live.jsonl"
cp -R . "$base/live-files"
cd "$base"
run rm "$live"
run rm -rf "${base:?}/first"

run tupley restore "$session" --dir "$base/store" --workspace "$base/second"
if cmp -s "$base/live.jsonl" "$live"; then
  echo "(the restored conversation is identical to the lost one)"
else
  echo "(records only in the lost conversation:)"
  diff "$base/live.jsonl" "$live" | sed -n 's/^< .*"payload":{"type":"\([a-z_]*\)".*/  \1/p'
fi
diff -r -x .tupley -x .codex -x __pycache__ "$base/live-files" "$base/second" && echo "(the restored files are identical)"
agent "$base/second" resume "$id" "$ask"

run tupley restore "$session" --step 3 --dir "$base/store" --workspace "$base/earlier"
run ls "$base/earlier"
agent "$base/earlier" resume "$id" "$ask"

run tupley fork "$session" --step 2 --dir "$base/store"
run tupley sessions --dir "$base/store"
