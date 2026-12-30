#!/bin/sh
# A config that is not in Git is deleted early on, and somebody notices much later.
# Usage: found-later.sh /path/to/tupley
#
# The agent is this script: it runs shell commands and makes the hook calls of Claude
# Code before and after each of them. The tupley binary, its store and the files are
# real. It uses a new home directory and touches nothing else.
set -eu
tupley=$1
root=$(mktemp -d)
root=$(cd "$root" && pwd -P)
trap 'rm -rf "$root"' EXIT
export HOME="$root/home" GIT_CONFIG_GLOBAL=/dev/null
mkdir -p "$HOME/.claude" "$root/shop"
cd "$root/shop"

n=0
hook() {
  printf '{"session_id":"6f1c0f0a-0000-4000-8000-000000000001","cwd":"%s","hook_event_name":"%s","tool_name":"Bash","tool_use_id":"toolu_%s"}' "$PWD" "$1" "$n" |
    TUPLEY_HOOK_AGENT=claude-code "$tupley" save --hook
}
agent() { # one tool call
  n=$((n + 1))
  hook PreToolUse
  sh -c "$1"
  hook PostToolUse
}
show() {
  echo "\$ tupley $*"
  "$tupley" "$@" 2>&1 | sed "s|$root|/home/you|g"
  echo
}

mkdir -p config src tests
echo '{"db": "postgres://localhost/shop", "region": "eu"}' >config/local.json
echo 'export const total = (a, b) => a + b' >src/total.js
echo 'test' >tests/total.test.js
echo 'old notes' >notes-old.md
echo 'config/local.json' >.gitignore
git init -q -b main
git add .
git -c user.name=you -c user.email=you@example.com commit -qm start
"$tupley" init --agent claude-code >/dev/null

agent 'echo "export const tax = (a) => a * 0.2" >src/tax.js'
agent 'rm -rf config notes-old.md; printf "#!/bin/sh\nrm -rf dist\n" >fix-paths.sh'
i=0
while [ $i -lt 20 ]; do
  i=$((i + 1))
  agent "echo '// $i' >>src/tax.js"
done

show review
show history --path config/local.json
show recover config/local.json
show recover config/local.json --from 2 --apply
echo '$ cat config/local.json'
cat config/local.json
