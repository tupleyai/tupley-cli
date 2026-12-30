#!/bin/sh
# One short session with the real Codex model: undo takes files and conversation back
# to a step before a call, and the resumed model is asked what it did.
#
#   testdata/real-run/codex-v0.3-undo.sh NEW_DIRECTORY /path/to/tupley > codex-v0.3-undo.raw
#
# Needs a signed-in `codex` on the PATH. NEW_DIRECTORY is also the home for this run.
# In the Codex home, undo rewrites the session file of this run, and no other file.
# Hooks are trusted by flags, for one run at a time.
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
  run codex exec -C "$ws" --skip-git-repo-check --ignore-user-config -s workspace-write \
    -c 'approval_policy="never"' --web-search disabled --effort low \
    --dangerously-bypass-hook-trust -c "projects={\"$ws\"={trust_level=\"trusted\"}}" "$@" </dev/null
}

echo '# shop' > README.md
tupley init --agent codex > /dev/null

# By hand, while the agent runs: after the step of the call that made total.py.
python3 -I - "$HOME/.tupley/store/sessions" > "$base/edit.txt" <<'END' &
import glob, os, sys, time
end = time.time() + 180
while time.time() < end:
    heads = glob.glob(sys.argv[1] + "/*/meta/head.json")
    if os.path.exists("total.py") and heads and os.stat(heads[0]).st_mtime_ns > os.stat("total.py").st_mtime_ns:
        with open("README.md", "a") as f:
            f.write("Prices are in euros.\n")
        print("edited README.md by hand after the step of total.py was saved")
        break
    time.sleep(0.05)
else:
    print("no edit: total.py or its step did not appear")
END
agent 'Do exactly this, one tool call at a time, and wait for each result before the next call: 1. create prices.py with the line PRICES = {"apple": 3, "pear": 4}, using apply_patch; 2. create total.py that imports PRICES from prices and prints the sum of its values, using apply_patch; 3. run this one shell command: perl -pi -e "s/PRICES/COSTS/g" prices.py total.py && python3 total.py > report.txt && cat report.txt. Do nothing else, and then answer with one short sentence.'
wait
printf '\n# %s\n' "$(cat "$base/edit.txt")"
run tupley log
run ls
run cat prices.py total.py README.md
run tupley undo --yes
run ls
run cat prices.py total.py README.md
id=$(tupley log --json | sed -n 's/.*"agentSessionId": "\([0-9a-f-]*\)".*/\1/p' | head -1)
[ ${#id} = 36 ] || { echo "no session ID in the log"; exit 1; }
echo "$id" > "$base/session-id"
agent resume "$id" 'Answer from memory, without using tools: list every file you have created, changed or deleted so far, say what the dictionary in prices.py is called now, and say whether you have made a report.txt.'
run tupley log
