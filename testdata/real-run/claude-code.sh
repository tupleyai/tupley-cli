#!/bin/sh
# Runs a small real Claude Code session, loses it, and resumes it elsewhere.
#
#   testdata/real-run/claude-code.sh NEW_DIRECTORY > testdata/real-run/claude-code.txt
#
# Needs a signed-in `claude` and `tupley` on the PATH. Uses few tokens. It writes
# only to NEW_DIRECTORY and to the Claude Code project folders that belong to the
# workspaces in it.
set -eu
mkdir "$1"
base=$(cd "$1" && pwd -P)
export TUPLEY_PASSPHRASE='a dummy passphrase for this recording'
projects=${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects
model=${TUPLEY_DEMO_MODEL:-haiku}

show() { printf '\n$ %s\n' "$*"; }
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
folder() { printf '%s/%s' "$projects" "$(printf %s "$1" | tr -c 'A-Za-z0-9' '-')"; }

mkdir "$base/first"
cd "$base/first"
show "cd $PWD"
echo '# demo' > README.md
run tupley init --agent claude-code --dir "$base/store"
session=$(sed -n 's/.*"session": "\(ses_[A-Z0-9]*\)".*/\1/p' .tupley/config.json)
run claude -p 'Do exactly this, one tool call at a time: 1. create util.py with a function greet(name) that returns "hello " + name; 2. create hello.py that prints greet("world"); 3. run python3 hello.py; 4. append a line saying "Run hello.py" to README.md. Then answer with one short sentence.' \
  --model "$model" --allowedTools 'Write,Edit,Bash(python3 hello.py)' </dev/null
run tupley log

# Compare the conversation in the last step with the live file, then lose it all.
live=$(ls "$(folder "$PWD")"/*.jsonl)
agent=$(basename "$live" .jsonl)
cp "$live" "$base/live.jsonl"
cp -R . "$base/live-files"
cd "$base"
run rm -rf "${base:?}/first" "$(folder "$base/first")"

ask='What did you change, and in which files? Do not use tools.'
run tupley restore "$session" --dir "$base/store" --workspace "$base/second"
if cmp -s "$base/live.jsonl" "$(folder "$base/second")/$agent.jsonl"; then
  echo "(the restored conversation is identical to the lost one)"
else
  echo "(lines only in the lost conversation:)"
  diff "$base/live.jsonl" "$(folder "$base/second")/$agent.jsonl" | sed -n 's/^< .*"type":"\([a-z-]*\)".*/  a "\1" record/p'
fi
diff -r -x .tupley -x .claude "$base/live-files" "$base/second" && echo "(the restored files are identical)"
cd "$base/second"
show "cd $PWD"
run claude -p "$ask" --model "$model" --resume "$agent" </dev/null

run tupley restore "$session" --step 3 --dir "$base/store" --workspace "$base/earlier"
cd "$base/earlier"
show "cd $PWD"
run ls
run claude -p "$ask" --model "$model" --resume "$agent" </dev/null
