#!/bin/sh
# One short session with the real Codex model: the steps before a call and before a
# prompt, an edit by hand that `git checkout -- .` throws away, and a file that is
# not in Git and goes missing.
#
#   testdata/real-run/codex-v0.3.sh NEW_DIRECTORY /path/to/tupley > codex-v0.3.raw
#
# Needs a signed-in `codex` on the PATH. NEW_DIRECTORY is also the home for this run.
# The script changes nothing in the Codex home: hooks are trusted by flags, for one
# run at a time, and undo runs with --files-only, because taking the conversation back
# writes to the session file there. Codex keeps its session file, as it always does.
#
# Codex's sandbox does not let commands write to .git, so `git checkout` would fail.
# Here .git of the new repository is made writable.
set -eu
mkdir "$1"
base=$(cd "$1" && pwd -P)
bin=$2
export CODEX_HOME="${CODEX_HOME:-$HOME/.codex}" HOME="$base/home"
mkdir "$HOME" "$base/shop"
ws=$base/shop
cd "$ws"

run() {
  printf '\n$'
  for a in "$@"; do
    case $a in
      *[!A-Za-z0-9_./:=,-]*) printf " '%s'" "$a" ;;
      *) printf ' %s' "$a" ;;
    esac
  done
  printf '\n'
  code=0
  "$@" 2>&1 || code=$?
  [ $code = 0 ] || echo "(exit code $code)"
}
tupley() { "$bin" "$@"; }
agent() {
  run codex exec -C "$ws" --ignore-user-config -s workspace-write \
    -c "sandbox_workspace_write.writable_roots=[\"$ws/.git\"]" \
    -c 'approval_policy="never"' --web-search disabled --effort low \
    --dangerously-bypass-hook-trust -c "projects={\"$ws\"={trust_level=\"trusted\"}}" "$@" </dev/null
}
say() { printf '\n# %s\n' "$1"; }
# Every file but .git, Tupley's own and $1, and the HEAD and index of Git.
state() {
  find . -type f ! -path './.git/*' ! -path './.tupley/*' ! -path "./$1" -exec shasum {} + | sort -k2
  git rev-parse HEAD
  shasum .git/index
}

git init -q -b main
printf 'def total(prices):\n    return sum(prices)\n' > app.py
echo '# shop' > README.md
git add . && git -c user.name=demo -c user.email=demo@example.com commit -qm start
mkdir config
echo '{"db": "postgres://localhost/shop", "region": "eu"}' > config/local.json
run git status --short
run tupley init --agent codex

# By hand, while the agent runs: after the step of the call that made hello.py.
python3 -I - "$HOME/.tupley/store/sessions" > "$base/edit.txt" <<'END' &
import glob, os, sys, time
end = time.time() + 180
while time.time() < end:
    heads = glob.glob(sys.argv[1] + "/*/meta/head.json")
    if os.path.exists("hello.py") and heads and os.stat(heads[0]).st_mtime_ns > os.stat("hello.py").st_mtime_ns:
        with open("app.py", "a") as f:
            f.write("\n# my own edit, never committed\n")
        print("edited app.py by hand after the step of hello.py was saved")
        break
    time.sleep(0.05)
else:
    print("no edit: hello.py or its step did not appear")
END
agent 'Do exactly this, one tool call at a time, and wait for each result before the next call: 1. run this shell command: rm config/local.json 2. create hello.py with the line print("hello"), using apply_patch; 3. run this shell command: git checkout -- . Do nothing else, do not look at any file, and then answer with one short sentence.'
wait
say "$(cat "$base/edit.txt")"
run tupley log
run cat app.py
run tupley undo --files-only --yes
run cat app.py

say 'A second edit by hand, between two prompts:'
echo 'Prices are in euros.' >> README.md
run cat README.md
id=$(tupley log --json | sed -n 's/.*"agentSessionId": "\([0-9a-f-]*\)".*/\1/p' | head -1)
[ ${#id} = 36 ] || { echo "no session ID in the log"; exit 1; }
echo "$id" > "$base/session-id"
agent resume "$id" 'Do exactly this, one tool call at a time: 1. create bye.py with the line print("bye"), using apply_patch; 2. run this shell command: python3 bye.py Do nothing else, and then answer with one short sentence.'
run tupley log

say 'What is missing?'
run tupley review
run tupley history --path config/local.json
run tupley recover config/local.json
state config/local.json > "$base/before"
run tupley recover config/local.json --apply
state config/local.json > "$base/after"
run cat config/local.json
if cmp "$base/before" "$base/after"; then say 'All other files, HEAD and the index of Git are the same as before recover.'; fi
