#!/bin/sh
# Runs a small real Codex session and takes it back in place, step by step.
#
#   testdata/real-run/codex-undo.sh NEW_DIRECTORY > testdata/real-run/codex-undo.txt
#
# Needs a signed-in `codex` and `tupley` on the PATH. It writes to NEW_DIRECTORY,
# which is also Tupley's home for this run, and to the Codex home, where it deletes
# only the session it started. Nothing global is changed: hooks are trusted by
# flags, for one run at a time.
#
# TUPLEY_DEMO_WRAPPER may name a program that runs in place of `tupley`.
# TUPLEY_DEMO_CODEX_FLAGS adds flags to `codex exec`.
set -eu
mkdir "$1"
base=$(cd "$1" && pwd -P)
export CODEX_HOME="${CODEX_HOME:-$HOME/.codex}"
ask='Answer from memory, without using tools: list every file you have created, changed or deleted so far, and say whether you have renamed the dictionary.'

mkdir "$base/bin" "$base/home"
cat > "$base/bin/tupley" <<END
#!/bin/sh
HOME='$base/home' exec '${TUPLEY_DEMO_WRAPPER:-$(command -v tupley)}' "\$@"
END
chmod +x "$base/bin/tupley"
PATH=$base/bin:$PATH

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
# The hook must use this run's home as well.
agent() {
  sed "s#'[^']*' save --hook#'$base/bin/tupley' save --hook#" .codex/hooks.json > "$base/hooks.tmp"
  cp "$base/hooks.tmp" .codex/hooks.json
  # shellcheck disable=SC2086
  run codex exec -C "$ws" --skip-git-repo-check --ignore-user-config -s workspace-write \
    -c 'approval_policy="never"' --web-search disabled ${TUPLEY_DEMO_CODEX_FLAGS:-} \
    --dangerously-bypass-hook-trust -c "projects={\"$ws\"={trust_level=\"trusted\"}}" "$@" </dev/null
}
same() {
  if diff -r -x .tupley -x .codex -x __pycache__ "$1" "$ws"; then echo "(the files are identical to those after $2)"; fi
}

ws=$base/shop
mkdir "$ws"
cd "$ws"
printf '\n$ cd %s\n' "$PWD"
echo '# shop' > README.md
run tupley init --agent codex
agent 'Do exactly this, one tool call at a time, and wait for each result before the next call: 1. create prices.py with the line PRICES = {"apple": 3, "pear": 4}; 2. create total.py that imports PRICES from prices and prints the sum of its values; 3. run this one shell command: rm README.md && perl -pi -e "s/PRICES/COSTS/g" prices.py total.py && python3 total.py > report.txt && cat report.txt. Then answer with one short sentence.'
run tupley log
id=$(tupley log --json | sed -n 's/.*"agentSessionId": "\([0-9a-f-]*\)".*/\1/p' | head -1)
[ ${#id} = 36 ] || { echo "no session ID in the log"; exit 1; }
echo "$id" > "$base/session-id"
# What the files were like after the first call, for comparison.
session=$(sed -n 's/.*"session": "\(ses_[A-Z0-9]*\)".*/\1/p' .tupley/config.json)
mkdir "$base/after2"
printf 'PRICES = {"apple": 3, "pear": 4}\n' > "$base/after2/prices.py"
echo '# shop' > "$base/after2/README.md"

run ls
run cat prices.py
run tupley undo --yes
run ls
run cat prices.py total.py
agent resume "$id" "$ask"

run tupley rewind 2 --yes
run ls
same "$base/after2" "step 2"
agent resume "$id" "$ask"
run tupley log

# Delete the session of this run, and no other.
live=$(find "$CODEX_HOME/sessions" -type f -name "rollout-*-$id.jsonl")
[ -f "$live" ] || { echo "expected one rollout file, found: $live" >&2; exit 1; }
head -1 "$live" | grep -qF "\"cwd\":\"$ws\"" || { echo "$live is not from this run" >&2; exit 1; }
rm "$live"
