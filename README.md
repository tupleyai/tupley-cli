# tupley

**Undo for coding agents. Even what it did in bash.**

[![An agent deletes six files with one shell command and commits. tupley undo brings the files and the conversation back.](https://tupley.ai/demo/tupley-undo.gif)](https://tupley.ai/demo/tupley-undo.mp4)

*The 30-second demo. Click it for the video with sound. The terminal lines are from two
real runs of v0.2.1, with a script in place of the agent.*

After every tool call, `tupley` saves the agent's workspace and its conversation
together, as one step. `tupley undo` takes back the last call: the files, whatever
changed them, and the agent's memory of it. `tupley rewind <n>` goes back to any
step. The same steps can be restored on another machine when a sandbox is gone.

```sh
cd your-project
tupley init        # no account, no settings
claude             # or codex; use it as usual
tupley log         # one line per tool call
tupley undo
```

It is a single static binary. It needs no root, no FUSE and no daemon. Snapshots
are made with [Kopia](https://github.com/kopia/kopia), linked in as a Go library.

[![CI](https://github.com/tupleyai/tupley-cli/actions/workflows/ci.yml/badge.svg)](https://github.com/tupleyai/tupley-cli/actions/workflows/ci.yml)

Site and documentation: [tupley.ai](https://tupley.ai). Status: alpha.

## Install

```sh
curl -fsSL https://tupley.ai/install.sh | sh
```

macOS and Linux, x86-64 and arm64. The script puts one file in `~/.local/bin`,
checks its SHA-256, never uses sudo and never edits your shell profile.

On Windows (x86-64 and arm64, new in v0.4.0), in PowerShell:

```powershell
irm https://tupley.ai/install.ps1 | iex
```

It puts `tupley.exe` in `AppData\Local\Programs\tupley` in your user folder, checks
its SHA-256, needs no administrator rights and does not change your `PATH`. Tupley on
Windows is a native program: it needs no WSL and no Git Bash. See
[Windows](#windows) for what differs there.

Or with [Homebrew](https://brew.sh):

```sh
brew install tupleyai/tap/tupley
```

The formula is in [tupleyai/homebrew-tap](https://github.com/tupleyai/homebrew-tap). It
downloads the same binary and compares it with the SHA-256 written in the formula. It
is updated by hand after a release, so for a short time it can be one version behind
the script.

The binaries and their checksums are also on the
[release page](https://github.com/tupleyai/tupley-cli/releases). Or build it yourself,
see [Build](#build).

Everything in this repository works without an account, on your own disk or your
own bucket. [Tupley Cloud](https://tupley.ai/pricing/) is a hosted place for the
same steps, with a timeline in the browser. It is optional, and the service is
not in this repository.

## Your agent said “cleanup complete.” Tupley shows you what actually disappeared.

Sometimes you find out much later that something is missing, and do not know what else is,
or since when. Then undo is the wrong tool: it would take back the good work too.

```console
$ tupley review
from step 1 (saved 6s ago) to now (the latest step is 23, saved 0s ago)

GONE: 2 files that step 1 has and that are not there now
  between step 2 and step 3 (tool: Bash, 6s ago)
    D config/local.json
    D notes-old.md
    also between these steps:
    A fix-paths.sh
    look at it: tupley recover config/local.json --from 2

NEW: 2 files
  A fix-paths.sh  since step 3
  A src/tax.js  since step 2
```

`review` compares the last 50 steps with each other and with the disk. Then look at one
file, and bring back only that one:

```console
$ tupley history --path config/local.json      # between which steps it changed or disappeared
$ tupley recover config/local.json --from 2 --apply
brought back config/local.json from step 2 (saved 6s ago): 52 B, mode 0644
Nothing else was changed.
```

This is from a real run of the program; the agent in it is a script:
[`found-later.sh`](testdata/real-run/found-later.sh),
[the whole output](testdata/real-run/found-later.txt).

What it can tell you is what the files looked like at each step. So it says "between step 2
and step 3", and which tool step 3 was saved for. It cannot say which command did it: your
own edit in between, or another program's, looks the same. And it does not know what your
agent meant by "complete"; it shows what changed, and you judge.

## In a sandbox

A sandbox is where undo is needed most and where the built-in one helps least:
the agent runs unattended, most of what it does goes through the shell, and when
the sandbox is deleted its checkpoints go with it.

`tupley` is made to be dropped into one. Put the binary in the image, point it at
storage that outlives the sandbox, and every tool call becomes a step that you can
go back to, in this sandbox or in the next:

```dockerfile
RUN curl -fsSL https://tupley.ai/install.sh | TUPLEY_INSTALL_DIR=/usr/local/bin sh
```

```sh
# when the sandbox starts
export TUPLEY_PASSPHRASE=...                      # from your secret store
tupley init --bucket s3://my-bucket/tupley        # or --cloud, or --dir /mounted/volume
claude -p "..."                                   # or codex exec; the hook saves after every tool call

# later, in any other sandbox, even after the first one is gone
tupley restore ses_01... --bucket s3://my-bucket/tupley --workspace /workspace
tupley rewind 12                                  # the files and the conversation as they were after step 12
```

With `TUPLEY_ROOT` and `TUPLEY_SESSION` in the environment, no `init` is needed.
A provider needs nothing special: no privileged container, no kernel module, no
snapshot API. What has and has not been run is in [What is tested](#what-is-tested).

## Limits

- Undo covers the workspace and the conversation, nothing else. Pushed commits, API
  calls, database writes, files elsewhere on the disk and running processes are not
  undone.
- Steps are saved after a tool call, when the agent stops and, with Claude Code and
  Codex, before a call or a prompt if a file changed since the last step. So an edit of
  yours between two calls gets a step of its own, `undo` of the next call keeps it, and
  `tupley log` shows it as "before". What this does not cover:
  - An edit while a call is running becomes part of the step of that call.
  - OpenCode, and hooks from before v0.3, save only after a call. There your edit
    becomes part of the next step, and undoing that step takes it back too. To get the
    new hooks in an existing workspace, run `tupley hooks install` (with
    `--agent codex` or `--agent claude-code` for a second agent). Codex then asks you
    to trust them.
  - If the save before a call fails or takes longer than 25 seconds, the call goes on
    without it. The reason is in `~/.tupley/logs/hook.log`.
  - Undo of a call also takes back what you edited after it. The list you confirm shows
    it, and the state before the undo stays available as a step.
- Ignored files such as `node_modules` are not saved, so undo does not bring them
  back. Secret files such as `.env` are saved when the steps stay on this machine
  (the default, `~/.tupley/store`), and undo brings them back. With `--dir`,
  `--bucket` or `--cloud` they are not saved unless you pass `--include-secrets` to
  `init`. `init` and `undo` say which files that leaves out.
- In a linked git worktree, `.git` is only a pointer. Commits made there are not taken
  back, only the files. Undo names the commit that stayed. With `--move-head` it also
  puts HEAD and the index at the commit of the step (`git reset`, the files are not
  touched); the commit that was left stays in the reflog.
- Dependencies such as `node_modules/` are not stored. They are reinstalled from
  the lockfiles.
- One writer per session. If another machine continues a session, saves from the
  old one are refused.
- File contents are encrypted. The step records under `meta/` are not: anyone who
  can read the bucket sees file names of changed files, paths, the git branch and
  commit, the host name and the names of skipped secret files.
- File owners, extended attributes and hard links are not restored.
- A file whose size, modification time and mode did not change is treated as
  unchanged and is not read again.
- If a file cannot be read, the save fails and names it. Ignore the file or fix
  its permissions.
- Old steps are never deleted, and the repository is never compacted.
- The conversation and the files of a step match exactly, with these exceptions. In
  each of them the conversation ends one call before the files, and `rewind` and
  `restore` say so:
  - The agent was killed after a tool call, before its next hook, and no later step
    was saved. Agents write down the result of a call only after the hook. (An undo on
    the same machine saves a step first and so has it, if the agent wrote it.)
  - Codex ran several commands in one script and got one result for all of them. Only
    the last of them has an exact conversation.
  - The call was made inside a subagent. The main conversation has only the
    subagent's final answer.
- OpenCode conversations cannot be taken back in place: `undo` and `rewind` change only
  the files and say so.
- Codex keeps a session in one file per session ID, whatever the workspace. When you
  restore a step or a fork on a machine that has the same Codex session, its file is
  replaced, also for a workspace that still uses it. Use another machine or another
  `CODEX_HOME` to keep both.
- For Codex, each save opens every session file below `~/.codex/sessions` to find
  the ones of this workspace. Only those are saved.
- The login of an agent is never saved. Sign in on the new
  machine.
- A workspace path with decomposed Unicode characters is refused for Claude Code,
  and very long paths can make sessions of subdirectories impossible to restore
  elsewhere. The command then says so and changes nothing.

## Windows

New in v0.4.0. Tupley on Windows is one native `tupley.exe`, for x86-64 and arm64.

- **Hooks need no shell.** Claude Code starts `tupley.exe` itself (`command` with `args`),
  and Codex gets a PowerShell line (`commandWindows`). `tupley init` writes the right
  form, and `tupley hooks install` replaces a hook that was written for another system.
- **A running agent is seen**, as on macOS and Linux, since v0.4.1: `undo` and `rewind`
  refuse while Claude Code or Codex still runs in the workspace. Tupley reads the process
  list of Windows itself, and does not see the processes of another user.
- **No permission bits.** Windows has none but read-only. A file that is new on Windows is
  saved as 0644 and a directory as 0755. A mode that came with a step from macOS or Linux
  (a script that can be run, a file only you can read) stays in the steps that Windows
  saves after it, so it is there again when the step goes back to such a system, and no
  file counts as changed for its mode alone.
- **Links.** A symbolic link is saved with `/` in its target, so that a step works on
  another system. Creating one on Windows needs Developer Mode or an administrator, as
  for every program. Without that, the link is named with this reason and everything
  else is put back.
- **File names.** A step from macOS or Linux can hold names that Windows cannot: with
  `"`, `:` or a line break, with a dot or a space at the end, a reserved name such as
  `NUL`, or two names that differ only in case. Everything else is put back, and each
  file that was not written is listed with the reason (`notWritten` with `--json`). The
  step still has those files; steps that are saved on Windows after it do not.
  `recover` of such a file needs `--to` with another name.
- **Printed commands** are written for PowerShell.

What has been run, all on hosted machines (Windows Server 2025 on x86-64 and Windows 11
on arm64) and none on a desktop PC of ours: the tests on every change, on both (see
[What is tested](#what-is-tested)), and with them steps that go from Linux to Windows
and back. On 2027-01-01, `install.ps1` in Windows PowerShell 5.1 and PowerShell 7, with
a wrong checksum, a missing one and a server that is down. On the same day, on both
machines, the real programs of Claude Code 2.1.358, Codex CLI 0.180.0 and OpenCode
2.7.0, all against **a scripted server in place of the model**. Claude Code and Codex
got the same session as on macOS: five commands, then undo and rewind to each step, a
resume each time, the step before a prompt, the alert, and an undo while the program
waited for its model, which was refused with the name and number of the process.
OpenCode got the five commands, an undo, and a restore and resume in a second home.
The released v0.4.0 was installed with the command above on both machines. Not run on
Windows: a real model, a real bucket and the live Tupley Cloud (the tests use stand-ins
for both there, as elsewhere).

## Build

Needs Go 1.27 or later.

```sh
make build     # bin/tupley
make cross     # bin/tupley-{linux,darwin}-{amd64,arm64} and bin/tupley-windows-{amd64,arm64}.exe, without CGO
make test
make lint
```

`make build VERSION=v0.4.1` sets the version.

## Quick start

`tupley init` without flags keeps everything on this machine, in `~/.tupley/store`,
and installs the hook of every supported agent it finds (Claude Code and Codex). It
also saves the workspace as it is now, as step 1, so that the first tool call can be
undone. If you have stored a Tupley Cloud key with `tupley login`, `init` uses the
cloud instead; `--dir ~/.tupley/store` still picks the local store.

The local store is encrypted, but its key is next to it, in `~/.tupley/store.key`
(mode 0600). That protects nothing against someone who can use your account.
`TUPLEY_PASSPHRASE` is not used for this store. If you delete the key, the steps
cannot be read any more.

The store is in your home directory. If that is deleted, by an agent or by you, or its
disk fails, the steps are gone too. To store them on another disk or in your own bucket,
begin a new history there, in the workspace:

```sh
rm -r .tupley && tupley init --dir /Volumes/DISK/tupley      # Linux: a mount such as /mnt/DISK
rm -r .tupley && tupley init --bucket s3://BUCKET/tupley     # or your own bucket
```

`init` then prints a passphrase to keep, and secret files such as `.env` are saved only
with `--include-secrets`. The steps made so far stay in `~/.tupley/store`, and
`tupley log ses_01... --dir ~/.tupley/store` still lists them. `init` and `doctor` say
this too, as long as the default store is in use.

To continue on another machine, use a bucket or Tupley Cloud (`tupley init --cloud`):

```sh
export TUPLEY_PASSPHRASE='a long random passphrase'

cd /workspace
tupley init --bucket s3://my-bucket/tupley     # prints the session ID
tupley save

# on another machine, with the same passphrase
tupley restore ses_01... --bucket s3://my-bucket/tupley --workspace /workspace
```

`--dir /path` stores in a local directory. For another S3-compatible service, add
`--endpoint https://host` and, if needed, `--region`.

### The passphrase

This is about `--bucket` and `--dir`. Set `TUPLEY_PASSPHRASE` in the environment of every sandbox. Without it, `init`
generates a passphrase, prints it once and stores it in
`<workspace>/.tupley/config.json` (mode 0600). **Keep a copy outside the
sandbox.** If the sandbox is lost and you have no copy, the checkpoints cannot be
read by anyone. When both exist, the variable wins.

`.tupley/` is never part of a checkpoint, and `init` writes `.tupley/.gitignore`
so that git ignores it too.

## Commands

All commands accept `--json` and `--workspace DIR`. The default workspace is the
nearest directory with a `.tupley/config.json`, else the git root, else the
current directory. For `restore` it is always the current directory.

| Command | What it does |
| --- | --- |
| `tupley init` | Connects the workspace to a new session, or to an existing one with `--session ID`. |
| `tupley undo` | Takes back the last tool call, in place: files and conversation. |
| `tupley rewind <step>` | Goes back to a step, in place. |
| `tupley review` | Shows which files disappeared, appeared and changed over the last steps. |
| `tupley history --path <path>` | Shows between which steps one file changed or disappeared. |
| `tupley recover <path> [--from N]` | Brings back one file from a step, and nothing else. |
| `tupley size` | Shows how much the steps add to the store, and for which paths. |
| `tupley save` | Saves a step. |
| `tupley restore <id> [--step N]` | Restores the latest step, or step N. |
| `tupley log [id]` | Lists steps, newest first (`--limit N`, default 50). |
| `tupley diff <id> <a> <b>` | Lists workspace files that differ between two steps. |
| `tupley fork <id> [--step N]` | Copies one step into a new, independent session. |
| `tupley sessions` | Lists the sessions in the configured storage. |
| `tupley status` | Shows the configuration, the session, and whether this workspace still owns it. |
| `tupley doctor` | Checks configuration, credentials and write access. |
| `tupley hooks install\|uninstall` | Adds or removes the agent hook. |
| `tupley login --token tup_...` | Stores a Tupley Cloud API key. |
| `tupley version` | Prints the version. |

### init

`init` detects the agent, or takes `--agent NAME` (`claude-code`, `codex`,
`opencode` or `generic`), and installs a hook that saves after every tool call and
when the agent stops. For Claude Code and Codex it also runs before a call that may
change files and before a prompt, and saves a step then only if something changed since
the last one; otherwise nothing is stored. It prints which files it changed. Without `--agent`, the hooks
of Claude Code and Codex are both installed if both agents are on this machine, and
each step belongs to the agent whose hook made it. With `--agent`, only that one is.
`--no-hooks` leaves the agent's
configuration alone; `tupley hooks install` adds the hook later. The `generic`
agent has no hooks.

| Agent | Hook | Session files |
| --- | --- | --- |
| `claude-code` | `.claude/settings.local.json` | this workspace's directories below `~/.claude/projects`, and the file history and tasks of those sessions |
| `codex` | `.codex/hooks.json`; Codex runs it only once you trust it, see below | this workspace's rollout files below `~/.codex/sessions` |
| `opencode` | the plugin `.opencode/plugins/tupley.js` | an export of the session, made by the plugin |

Logins, API keys and sessions of other workspaces are never saved. A conversation
can contain secrets that a tool printed; those are saved with it, encrypted.

Codex ignores new hooks until you trust the project and, with `/hooks`, the hook
itself. For unattended runs, pass this to every `codex` command. It changes nothing
in `~/.codex`:

```sh
codex exec --dangerously-bypass-hook-trust \
  -c 'projects={"/absolute/workspace"={trust_level="trusted"}}' ...
```

Use it only if you control the hook files of that project. Both flags are needed.
Codex 0.180 silently ignores the form `-c 'projects."/path".trust_level="trusted"'`.
`init` and `restore` print the flags with the right path. After a restore to
another path, the new path has to be trusted.

To add or remove the hook later, use `tupley hooks install` and
`tupley hooks uninstall`. `install --agent NAME` adds the hook of another agent;
`uninstall` without `--agent` removes all of them.

### A line when something disappeared

```sh
tupley hooks install --no-alert   # off, for this workspace
tupley hooks install --alert      # on again
```

On by default since v0.3.2; before that you had to ask for it. When a turn of Claude Code
or Codex ends and files are gone that were there when it began and are not in Git, the
agent shows one line:

```
Tupley: 1 file that is not in Git disappeared during this turn: .env. All changes: tupley review --from 4. Bring one back: tupley recover .env --from 4
```

It is made on your machine from the steps, and nothing is sent anywhere. "During this
turn" is all it knows: a file that you or another program deleted meanwhile counts too.
"Not in Git" means not in the commit that was checked out when the turn began.

It says nothing about:

- files that are there again when the turn ends, that were moved with the same content, or
  that were made and deleted within the turn;
- a file it has named before, unless it came back and is gone again;
- build output, by name: anything below `dist`, `build`, `out`, `target`, `coverage`,
  `htmlcov`, `tmp`, `.next`, `.nuxt`, `.output`, `.svelte-kit`, `.turbo`, `.parcel-cache`,
  `.pytest_cache`, `.mypy_cache` or `.ruff_cache`, and `*.log`, `*.tmp`, `*.pyc`, `*.o`,
  `*.obj`, `*.class`, `*.tsbuildinfo`, `*.swp`, `*~`. If you keep something of your own there,
  `tupley review` still lists it;
- files that no step has: ignored ones, and secret files where they are not saved;
- files in Git, also if they had changes that were not committed;
- the turn that was running when you turned it on again.

A workspace set up with v0.3.0 or v0.3.1 gets the line after the update, with nothing to
run, because its hook at the end of a turn is already the right one. One set up before
v0.3.0 needs `tupley hooks install` once. `tupley status` shows whether it is on. OpenCode
has no way to show it. If making the line fails, the hook still ends with 0 and the agent
goes on.

The interactive programs show the line. `claude -p` has it only with
`--output-format stream-json --verbose --include-hook-events`, and `codex exec` does not
print it. It is always in `~/.tupley/logs/hook.log`.

`--state-path name=/absolute/path` also saves a file or directory outside the
workspace, on every save. It can be repeated.

### undo and rewind

```sh
tupley undo                 # the state before the last tool call
tupley rewind 12            # as it was right after step 12
tupley rewind 12 --dry-run  # only list what would change
```

- Quit the agent first. It holds the conversation in memory and would write over what
  was put back. If Claude Code or Codex runs in this workspace, the command refuses.
  It cannot see a desktop app that works on several projects from one process.
- It lists the files and asks. `--yes` does not ask. `--files-only` changes the files,
  leaves the conversation as it is, and also works while the agent runs.
- The current state is saved first, as a step marked "before rewind". If that fails,
  nothing is changed. The result is saved as another step, so nothing is ever removed
  from the history, and `tupley rewind <that step>` brings everything back. The
  command prints the number.
- Another `tupley undo` goes one step further back.
- Ignored files and skipped secrets are not touched. A file that the older step has,
  but that is ignored now, is left alone and named. If the step did not save secret
  files, undo names them, and says which of them are gone and will not come back.
- Only the conversation that made the step goes back. Others in the same workspace
  stay as they are, and you are told about them.
- Paths saved with `--state-path` go back too, except with `--files-only`.
- In a linked git worktree the history is kept outside the directory, so commits made
  after the step stay. The command says which commit HEAD is at. `--move-head` moves
  HEAD and the index to the commit of the step with `git reset`, if the branch is the
  one the step was saved on. It never changes files, and it does nothing where `.git`
  is a directory, because there the history goes back with the files. If commits that
  would be left behind are already on a remote-tracking branch, it says so, suggests
  `git revert`, and asks about HEAD separately. With `--yes` HEAD then stays, and only
  the files go back. It goes by what your repository knows and does not ask the remote.
- Files that are written get the current time, so that build tools notice them.

### review, history and recover

```sh
tupley review                          # the last 50 steps and what changed since
tupley review --since 2d               # or 90m, 36h, 2026-12-27, "2026-12-27 14:00"
tupley review --from 12 --to 30        # what changed after step 12, up to step 30; --last 0 for all
tupley review --from 12 --expect /logs/ --expect '*.tmp'   # what changed outside of these comes first
tupley history --path config/local.json
tupley recover config/local.json                       # only says what it would do
tupley recover config/local.json --from 2 --apply      # writes the file
tupley recover config/local.json --to old.json --apply # writes it next to the present one
```

- They go by the steps. A file that was made and deleted again between two steps is in none.
- `review` lists first what is gone. It keeps apart files that were made and deleted within
  the range, that were possibly moved (another file with the same content appeared in the
  same step), and that were deleted but are there again. Files that only stopped being
  saved, because of an ignore rule or the setting for secret files, are listed as that and
  not as deleted.
- A tool named with a change is the one that the later step was saved for. That is no proof
  that it made the change.
- `review --expect PATTERN` names what may have changed, in gitignore syntax (`/logs/` at
  the top, `logs/` anywhere, `'*.tmp'`), and can be repeated. Files that changed and that no
  pattern names are listed first, in JSON as `"outsideExpected": true` with their number at
  the top level, and the exit status is 1 if there is one. Files that only stopped being
  saved do not count, and git's own files are not listed one by one. It sees what the steps
  have, so it is a check of the workspace and not of what a command did elsewhere.
- If a step cannot be read, they say which, and that the result is incomplete.
- `recover` never replaces anything. If there is something at the path, it stops. It
  restores content and permissions, not the time. Everything else stays as it is: other
  files, the git HEAD and index, and the conversation. The agent still remembers the file as
  it was, so the command prints a text to give it.
- An `undo` right after `recover` goes back to before the last tool call. If the file was
  missing then, undo lists it as one to delete, and deletes it. The state before the undo is
  a step, so it can be recovered again. Once Claude Code or Codex has made another call,
  undoing that call keeps the file.
- Content is never printed. Secret files can be recovered from steps that have them, which
  is the default only in `~/.tupley/store`. Ignored files such as `node_modules` are in no
  step.
- `review` and `history` write nothing. `recover --apply` writes the one file.

They read the steps each time; there is no index. Time and memory for a workspace of 400
files, with one file changed per step, on an Apple M3 Max with 64 GB and macOS 27.0.1:

| Steps | `review` | `review --last 0` (all) | `history` | `recover` that has to find the step |
| --- | --- | --- | --- | --- |
| 50 | 0.12 s, 98 MB | 0.11 s, 98 MB | 0.10 s, 96 MB | 0.12 s, 96 MB |
| 500 | 0.12 s, 117 MB | 0.26 s, 119 MB | 0.13 s, 117 MB | 0.25 s, 119 MB |
| 5000 | 0.26 s, 127 MB | 1.6 s, 121 MB | 0.30 s, 120 MB | 1.5 s, 121 MB |

That is the local store. With a bucket, the step records that are not in `~/.tupley/cache`
have to be read one by one: `review` made 1 request at 5000 steps, `review --last 0` 5,900,
and without any cache up to 11,300. This was counted on a test server on the same machine; over a
network it takes longer, and we have not measured that.

### size

```sh
tupley size              # the last 50 steps
tupley size --last 0     # all steps
```

Says how much the steps added to the store, and for which paths. It reads the step
records and compares each step with the one before; it writes nothing.

- `uploaded` is the sum of what the saves wrote, for the files and for the agent's
  conversation. `on disk` is the size of the whole session folder, and is shown only for
  a store on this machine. `tupley status` shows it too.
- A path is listed with the number of versions that the steps saved of it, the largest
  one, and the sum of their sizes. The store holds less than that sum when parts of a file
  stay the same, so read it as "up to". Git's own files are one line, `.git/`.
- The largest steps are listed with the tool they were saved for and their largest files.
- A manual `tupley save` that adds 50 MB or more says so. Hook saves print nothing.
- To leave a path out of the next steps, add it to `.tupleyignore`. Saved steps keep what
  they have: nothing is deleted, and the store does not shrink.

How fast the store grows depends on what changes between two steps. A workspace of 21 MB
(300 source files of 3.5 KB and one file of 20 MB), 50 steps each, v0.3.0, local store,
Apple M3 Max, macOS 27.0.1, synthetic files, each case run once:

| What changes in every step | Store after 50 steps | Per step | Save, median |
| --- | --- | --- | --- |
| One line in a source file | +1.6 MB | 0.03 MB | 0.14 s |
| The 20 MB file is written again, same content | +1.6 MB | 0.03 MB | 0.18 s |
| 50 KB inside the 20 MB file | +93.5 MB | 1.87 MB | 0.18 s |
| The whole 20 MB file is new and does not compress | +1001.6 MB | 20 MB | 0.19 s |

### save

```sh
tupley save                         # wait until the step is stored
tupley save --async                 # return at once, save in the background
echo '{"toolName":"Bash"}' | tupley save --hook
```

`--hook` is for agents. It reads the hook payload on stdin, prints nothing and
always exits with 0. Failures are written to `~/.tupley/logs/hook.log`.

The hook before a call never stops the call, whatever happens: it exits with 0, or with
1 if `tupley` is gone, which both agents take as "go on". It gives up after 25 seconds,
and the agents end it after 30.

A hook waits up to 0.3 seconds after a tool call, and up to 2 seconds after the
agent stopped, for Claude Code or Codex to finish writing the conversation.

Hook calls that arrive while a save is running do not queue up one by one. They
are merged into exactly one follow-up save. That step has `"coalesced": N`, the
number of calls it stands for; a step made by a single call has `"coalesced": 1`.

### restore

```sh
tupley restore ses_01... --step 12 --install
```

- A directory that is not empty is refused. `--force` restores over it and
  deletes files that the checkpoint does not have. Ignored files and skipped
  secrets are left alone.
- `--install` runs the installer that matches the lockfiles (`npm ci`,
  `pnpm install --frozen-lockfile`, `uv sync` and so on). Without it, the command
  is only printed.
- `--print-resume` prints only the command that resumes the agent.
- `--state-path name=/absolute/path` puts a saved state path somewhere else.
- The agent hook is installed again if the session had it; `--no-hooks` prevents
  that.

After a restore, this machine owns the session and can keep saving to it.
Restoring step 12 of 40 and saving makes step 41.

## What is saved

Everything in the workspace, `.git/` included, except:

- `node_modules/`, `.venv/`, `venv/`, `__pycache__/`, `.cache/`, `.next/cache/`,
  `target/`, `.gradle/`, `.terraform/`, `*.pyc`, `.DS_Store`;
- `.tupley/`, always;
- secret files, unless the steps stay on this machine. See below.

Add rules in a `.tupleyignore` file, which uses gitignore syntax. `!node_modules/`
turns a default off.

### Secret files

These are `.env`, `.env.*`, `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`, `id_ecdsa*`,
`.npmrc`, `.netrc` and `.pypirc`, but not `.env.example`, `.env.sample`,
`.env.template` and `*.pub`. Tupley goes by the file name only.

| Storage | Secret files |
|---|---|
| `~/.tupley/store` (plain `tupley init`) | saved in every step, so undo brings them back |
| `--dir`, `--bucket`, `--cloud` | not saved; undo leaves them as they are |

A directory you name with `--dir` may be a mounted volume or a shared disk, so it
is treated like a bucket.

To change that for a workspace, run `tupley init --include-secrets` or
`tupley init --no-secrets`, also later: it applies from the next step. To decide
for a whole machine, such as a sandbox image, set `TUPLEY_SECRETS` to `save` or
`skip`. `tupley save --include-secrets` saves them in one step only. `tupley status`
shows what is in force.

Where they are not saved, the names of the skipped files are listed in the step
record, `init` prints them, and `undo` says which of them it could not bring back.
A step saved without secret files never deletes one: going back to it leaves your
`.env` as it is now.

Before v0.2.2 secret files were never saved unless asked for. A workspace set up
with an older version and the local store saves them from its next step on.

## Configuration

`<workspace>/.tupley/config.json` holds the settings `init` wrote.
`~/.tupley/config.json` holds the API key and may hold a default `root`. Both have
mode 0600.

The storage root is the first of: a flag, `TUPLEY_ROOT`, the workspace
configuration, the global configuration, Tupley Cloud if there is an API key, the
local store `~/.tupley/store`.

For Tupley Cloud, the credentials for saving are kept in `~/.tupley/credentials` (mode
0600) until five minutes before they expire, so that not every hook has to ask for
them. If a save fails, `tupley status` and `tupley doctor` show why until a save works
again. When the limit of a plan is reached, the agent and `restore` keep working and
only saving stops.

| Variable | Meaning |
| --- | --- |
| `TUPLEY_ROOT` | `s3://bucket/prefix`, `file:///path` or `cloud` |
| `TUPLEY_SESSION` | Session ID. With `TUPLEY_ROOT`, no `init` is needed. |
| `TUPLEY_PASSPHRASE` | Repository passphrase, for your own bucket |
| `TUPLEY_SECRETS` | `save` or `skip`: whether steps include secret files such as `.env`. Without it, only the local store does. |
| `TUPLEY_TOKEN` | Tupley Cloud API key |
| `TUPLEY_API` | Tupley Cloud base URL, default `https://api.tupley.ai` |

For your own bucket, credentials come from the standard AWS chain
(`AWS_ACCESS_KEY_ID`, `AWS_PROFILE`, instance roles and so on), and
`AWS_ENDPOINT_URL_S3` and `AWS_ENDPOINT_URL` are respected. Tupley needs
`s3:GetObject`, `s3:PutObject` and `s3:ListBucket` on the prefix. It never deletes
objects. The service must support conditional writes (`If-Match` and
`If-None-Match` on PUT), which keep two writers from overwriting each other.

### Requests

On S3, a save sends five objects: data, metadata, index, step record and head. It
reads nothing, because `~/.tupley/cache` remembers what this machine wrote last. If
another machine has written since, the conditional write of the step record or the
head fails, and the save starts again from what is in the bucket. The head is always
written last, so an interrupted save leaves the previous step intact.

The cache holds encrypted blobs and step records, and up to 256 MB of metadata per
session. You can delete it at any time; the next save is then slower.

Measured from a laptop with a round trip of about 200 ms to the bucket, with 300
small files. "Before" is the same program with Kopia's own S3 backend.

| | Requests before | after | Time before | after |
| --- | --- | --- | --- | --- |
| `init` | 20 | 3 | 7.4-8.2 s | 0.6-1.4 s |
| save, one file changed | 24 | 5 | 5.8-8.2 s | 1.1-2.4 s |
| save, nothing changed | 23 | 4 | 5.9-6.6 s | 1.0-1.4 s |
| `log`, same machine | 6 | 1 | 1.5-1.7 s | 0.5-1.2 s |
| `restore`, new machine | 324 | 17 | 15-16 s | 3.7-5.3 s |

An incremental save took the same time at step 400 as at step 1 on a local test
server. In Tupley Cloud, each save also makes one API request, and one more when the
credentials have to be renewed. The numbers for `init` are without the first step
that `init` saves since v0.2; that is one more save.

A hook call on a workspace of 300 small files with the local store takes about 140 ms
on an M-series Mac, the same as in v0.1: finishing a step's conversation costs nothing
when saving, because it is worked out when you go back. `TUPLEY_TRACE=1`
prints every S3 request.

Since v0.3 a call has a second hook, before it. With nothing to save it takes about 115
ms with 400 files and 145 ms with 20,000, and about 0.3 and 0.6 seconds if you had
edited a file (median of 10 to 15 calls, local store, Apple M3 Max).

## Adding an agent

The adapters are in [`internal/agent`](internal/agent), with the source of every
fact in [`SOURCES.md`](internal/agent/SOURCES.md). Add a new one to `All` there, in
detection order; [`internal/bridge`](internal/bridge) connects them to the commands.
An adapter says where the agent keeps its session files, where they belong
on another machine, how to install the hook, how to read its payload, and how to
resume. The `generic` adapter is built in and handles only the workspace and
`--state-path`.

## What is tested

Automated, with `make test`, always with the real `tupley` binary for the commands:

- `review`, `history` and `recover`: a `.env` deleted in the second step and looked for 47
  calls later; random projects in which a script deletes a file and makes another one at a
  random step, which `review` then has to find and `recover` to bring back, with every other
  file, the git state and the conversation compared before and after; files that were moved, made
  again, changed several times or ignored; refusals, missing permissions, links, and steps or data that are
  missing or damaged;
- the step before a call: an edit by hand that `git checkout -- .` throws away comes back
  with undo; no step when nothing changed; calls at the same time; and a missing store, key
  or setting, which the agent does not notice;
- `--move-head` with pushed commits, on a local remote; the alert, its exceptions, and the
  commands that it and `init` print;
- `init` without flags, undo, undo again, undo of an undo, rewind, `--dry-run`,
  `--files-only`, answers other than yes, and a running agent, with made-up Claude Code
  and Codex transcripts written in the real order: files that were added, changed,
  deleted, replaced by another type or made executable come back exactly; ignored files
  stay; in the local store a deleted or changed `.env` comes back, and with `--dir` it
  is left alone and named; a git commit and branch made by the agent are taken back;
- the conversation of every step ends exactly after its call, after undo, rewind,
  restore and fork, and the message when it cannot;
- save, wipe, restore, fork and diff, byte for byte, on a local directory and on an
  in-memory S3 server that refuses deletes, both with 403 and with 404 for missing
  keys; also by hand on Amazon S3;
- for each of the three agents: hook payload, loss of the machine, and restore into
  another path and home, with made-up session files in the agent's format;
- failed uploads, crashes, competing writers, and a lost or damaged cache;
- Tupley Cloud against a fake API, including renewal and caching of credentials and
  the answer 402 `plan_limit`.

On Windows (x86-64 and arm64, hosted machines) and on Linux on arm64, on every change, in
[CI](.github/workflows/ci.yml): the same tests. Two are left out on Windows, because they
need a file that nobody may read, and Windows has no permission bits. Also on every
change: a workspace with an executable file, a file only its owner may read, links, and
names that Windows forbids is saved on Linux, restored and saved again on Windows, and
restored on Linux, and the same the other way around. See [Windows](#windows).

On Linux (x86-64) and macOS, on every change, in [CI](.github/workflows/ci.yml): `make test`
as above, and [`testdata/sandbox`](testdata/sandbox): in a Debian container, as an
ordinary user, a project gets three steps, the last a shell command that changes four
files; then `undo`, `rewind 1` and `rewind 3`, each compared file by file. The container
is thrown away, and an Alpine container restores the last step and step 1 from the store
alone and saves again to the same session. The agent there is a script that makes the
hook call of Claude Code and Codex. It runs with the binary built from the source and
with the released one that `install.sh` delivers.

Automated, but only with the programs at hand; run on 2026-12-29 with Claude Code 2.1.217
and Codex CLI 0.180.0-alpha.5.1, both against **a scripted server in place of the
model**: a session of five commands, two of them in parallel, then undo and rewind to
each step and a resume. Each time the agent sent the server exactly the results that
match the files. With both, the hooks before a call and before a prompt ran, and the alert
got to the program. That the interactive programs show it was seen once, with a hook that
prints a fixed line. Undo on sessions written by v0.1.1 was last run on 2026-12-27, with v0.2.

```sh
TUPLEY_TEST_CLAUDE=$(which claude) TUPLEY_TEST_CODEX=$(which codex) \
TUPLEY_TEST_OLD_BINARY=/path/to/tupley-v0.1.1 go test ./internal/cli
```

By hand on 2026-12-29 with v0.3.0 built from this source, with the real Codex CLI
0.180.0-alpha.5.1 and its default model, on one Mac:
[`codex-v0.3.sh`](testdata/real-run/codex-v0.3.sh) made one session with two prompts and
five tool calls. A script edited a file by hand while the agent ran, and the hook saved
that edit as a step before the agent's `git checkout -- .` threw it away;
`tupley undo --files-only` brought it back. Another edit between the prompts was saved as a
step before the second one. A file that is not in Git, deleted in the first call, was found
with `review` and `history` and brought back with `recover --apply`, with all other files,
HEAD and the index of Git the same as before. The output is in
[`codex-v0.3.txt`](testdata/real-run/codex-v0.3.txt). Two things were set up for this run:
the hooks were trusted with `--dangerously-bypass-hook-trust`, and Codex was allowed to
write to `.git`, because its sandbox does not let `git checkout` do that by default.

On the same day and with the same programs,
[`codex-v0.3-undo.sh`](testdata/real-run/codex-v0.3-undo.sh) made another session with three
tool calls. The third renamed a dictionary and wrote `report.txt`; before it, a script had
edited another file by hand. `tupley undo` took files and conversation back to the step
before that call and kept the edit. The resumed model, asked from memory, said that it had
made two files, that the dictionary still had its old name and that it had not made
`report.txt`, which is what was on disk. The output is in
[`codex-v0.3-undo.txt`](testdata/real-run/codex-v0.3-undo.txt). The hooks were trusted by
the same flag.

By hand on 2026-12-27 with v0.2, with the real Codex CLI 0.180.0-alpha.5.1 and its default
model, on one Mac: [`codex-undo.sh`](testdata/real-run/codex-undo.sh) made three tool calls, the
last a shell command that changed four files, then `tupley undo`, a resume,
`tupley rewind 2` and another resume. Both times the model described exactly the files
that were there. The output is in [`codex-undo.txt`](testdata/real-run/codex-undo.txt).
A wrapper kept `tupley` from reading other sessions on the machine.

By hand with v0.1.1, with the real Codex CLI 0.180.0-alpha.5.1 and its default model, on one Mac:
[`codex.sh`](testdata/real-run/codex.sh) made a session with four tool calls, deleted
the workspace and the session file, restored both under another path and resumed with
`codex exec resume`; then the same from an earlier step. The output is in
[`codex.txt`](testdata/real-run/codex.txt). Hooks fired after each call and at the
end. In that run a wrapper around `tupley` kept it from reading the other sessions on
the machine. Resuming in a Codex home that had never seen the session was tested only
with a scripted server in place of the model.

By hand, with the real Claude Code 2.1.217 program but **a scripted server in place
of the model**: hooks after each tool call and at the end, restore into another
path, and `claude -p --resume` from the last and from earlier steps, which sent the
earlier conversation to the server.

Automated in the same way, run on 2027-01-01 on hosted machines with Ubuntu (x86-64),
Windows Server 2025 (x86-64) and Windows 11 (arm64): Claude Code 2.1.358 and Codex CLI
0.180.0, with the session above and one more check: while the real program waited for
its model, `undo` refused and named the process. On this Mac that check ran with the
programs installed here. OpenCode 2.7.0 (`@opencode/cli`) ran on those three machines
and on hosted macOS, again against the scripted server: five commands, one step for
each round of tool calls and one at the end, `undo`, back to the end with `rewind`, then
a restore from the store in a second home, the import of the session there, and a
resume that sent the server all earlier results.

```sh
TUPLEY_TEST_OPENCODE=$(which opencode) go test -run RealAgent/opencode ./internal/cli
```

Never run:

- a session with the real Claude model;
- v0.3 with the real Codex model, beyond the two short sessions above: `rewind` (that was
  run with v0.2), calls in parallel, and the alert;
- a history of more than 5000 steps, and large workspaces with a long history;
- interactive Codex, its `/hooks` trust dialog, and Codex sessions with subagents;
- undo in a workspace of the Claude or Codex desktop app;
- v0.3 against the live Tupley Cloud, `review`, `history` and `recover` included, and those
  three on a real bucket;
- OpenCode with a real model, and its desktop app;
- a hosted sandbox provider.

By hand against the live Tupley Cloud (api.tupley.ai) on 2026-12-27, with v0.2.0: init,
saves from hook calls, undo, restore of an earlier step on a clean machine, and the
timeline routes for files, changes and conversation. The hook calls came from a script, not
from a running agent.

By hand against the live Tupley Cloud on 2026-12-27, with the released v0.1.1 binary
installed by `install.sh`: init, three saves, restore of the last and of an earlier step,
and a check that one session's credentials cannot list, read or write another session's
prefix or delete anything.

`make test` runs everything offline, including an end-to-end test against an
in-memory S3 server. To run that test against a real bucket as well:

```sh
TUPLEY_TEST_S3_ROOT=s3://bucket/prefix go test ./internal/cli -run TestEndToEnd
```

It writes below a new `e2e-<time>` prefix and does not clean up.
`TUPLEY_TEST_S3_REGION` and `TUPLEY_TEST_S3_ENDPOINT` are optional.

## Licence

Apache-2.0, see [`LICENSE`](LICENSE).

Security reports: [`SECURITY.md`](SECURITY.md). Changes: [`CONTRIBUTING.md`](CONTRIBUTING.md).
