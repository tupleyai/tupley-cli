# Sources for the agent adapters

All facts were checked on 2026-12-27. Tags: **[docs]** confirmed from docs,
**[source]** confirmed from source, **[local]** observed locally,
**[unverified]** not confirmed.

## Claude Code

Docs describe version 2.1.349; the binary inspected locally is 2.1.217.

| Fact | Tag | Source |
|---|---|---|
| Transcripts are JSONL at `~/.claude/projects/<project>/<session-id>.jsonl`; the line format is internal and changes between versions | [docs] | https://code.claude.com/docs/en/sessions.md#where-transcripts-are-stored |
| `<project>` is the absolute working directory with every non-alphanumeric character replaced by `-`; names over 200 characters are cut to 200 and get a hash suffix | [docs] | same page |
| Exact function: NFC-normalise the real path, replace `/[^a-zA-Z0-9]/g` per UTF-16 unit, and above 200 append `-` + base36 of the absolute value of the 32-bit `h*31+c` hash of the unmodified path | [source] | strings of the shipped binary `~/.local/share/claude/versions/2.1.217` |
| The rule matched the recorded `cwd` for 896 of 896 local transcripts | [local] | `~/.claude/projects` (names and `cwd` only) |
| `<project>/<session-id>/` holds `subagents/`, `tool-results/`, `mcp-tasks/` | [docs] [local] | https://code.claude.com/docs/en/claude-directory.md |
| `file-history/<session>/` holds pre-edit snapshots for rewind; `tasks/<list>/` holds task lists; `plans/` holds plan files; `todos/` is legacy | [docs] [local] | same page |
| Auto memory is `projects/<project>/memory/`, keyed by the git repository, not by the cwd | [docs] | https://code.claude.com/docs/en/memory.md |
| Credentials: `.credentials.json` in the config dir (Linux, and macOS when Keychain rejects the write). `~/.claude.json` holds account details | [docs] | https://code.claude.com/docs/en/authentication.md |
| Transcripts can contain secrets that a tool printed; they are plaintext | [docs] | https://code.claude.com/docs/en/claude-directory.md |
| `CLAUDE_CONFIG_DIR` moves everything, including `.claude.json`; `CLAUDE_CODE_PROJECT_DIR_NAME` (only with it, 1-64 letters, digits, `-`, `_`) replaces `<project>` | [docs] | https://code.claude.com/docs/en/sessions.md |
| Hooks live in `.claude/settings.json`, `.claude/settings.local.json` or `~/.claude/settings.json` under `hooks.<Event>[].hooks[]`; entries from all levels merge | [docs] | https://code.claude.com/docs/en/hooks.md |
| `PostToolUse` fires after success, `PostToolUseFailure` after failure, `Stop` at the end of a turn (not on user interrupt or API error) | [docs] | same page |
| stdin JSON has `session_id`, `transcript_path`, `cwd`, `hook_event_name`, `tool_name`; `agent_id` is present inside subagents | [docs] | same page |
| Exec form (`command` + `args`) runs without a shell | [docs] | same page |
| `timeout` is in seconds, default 600. A synchronous hook holds the agent until it ends; exit 2 on `Stop` makes Claude continue; other non-zero codes do not block | [docs] | same page |
| The transcript is written asynchronously and may lag when a hook fires | [docs] | same page |
| The payload also has `tool_use_id` on `PostToolUse` and `last_assistant_message` on `Stop`. When `PostToolUse` fires, the transcript ends with the `tool_use` record; its `tool_result` is written after the hook. When `Stop` fires, only a `last-prompt` record is still missing | [local] | Claude Code 2.1.217 with a scripted model server |
| `PostToolUse` also has `tool_input`, `tool_response`, `duration_ms`, `prompt_id`. `Stop` has no `tool_use_id`. By the next hook event, the `tool_result` of the previous call is in the transcript | [local] | same |
| Each content block of an answer is its own line; the lines share `message.id`. The results of parallel calls are written in the order in which the calls finish, each with its own line and its own hook | [local] | same |
| A transcript cut right after a `tool_result`, or before the first `tool_use` of a message, resumes: the model gets everything up to the cut and nothing after it. Parallel calls without a result are left out | [local] | same, `TestRealAgent` |
| `claude -p --resume <id>` finds a transcript placed under the new path's project directory, although its records name the old path. An unanswered `tool_use` at the end is left out | [local] | same |
| Hooks get `CLAUDE_PROJECT_DIR`, the directory Claude Code was started for | [docs] | https://code.claude.com/docs/en/hooks.md |
| `claude --resume <id>`, headless `claude -p --resume <id> "prompt"` | [docs] | https://code.claude.com/docs/en/sessions.md |
| Resume by ID searches the current project first, then every project, and needs exactly one match. Before 2.1.223 it searched only the current project and its worktrees | [docs] | https://code.claude.com/docs/en/agent-sdk/sessions.md |

| `PreToolUse` runs before every call, with `tool_name` and `tool_use_id`; `UserPromptSubmit` before a prompt is processed, also for scheduled tasks and messages of background subagents | [docs] | https://code.claude.com/docs/en/hooks.md, read on 2026-12-29 |
| Exit 2 blocks the call or the prompt. Any other exit code and a timeout do not, unless the hook sets `onFailure: "block"`. Plain text on stdout of `UserPromptSubmit` is added to the context, so it must stay empty | [docs] | same page |
| A matcher with other characters than letters, digits, `_`, `-`, spaces, `,` and `\|` is a JavaScript regular expression, so "all tools but these" can be said with `(?!...)` | [docs] [local] | same page; Claude Code 2.1.217 |
| `tool_use_id` is the same in `PreToolUse` and `PostToolUse` of a call, and `UserPromptSubmit` also fires with `claude -p` | [local] | Claude Code 2.1.217 with a scripted model server, `TestRealAgent` |
| `{"systemMessage": "..."}` on the stdout of a `Stop` hook is shown as "Stop says: ..." in the interactive program, and is in the events of `claude -p` only with `--include-hook-events` | [docs] [local] | same page; Claude Code 2.1.217 with a scripted model server, in a pseudo-terminal |

## Codex CLI

Source read at tag `rust-v0.180.0` (2026-12-23).

| Fact | Tag | Source |
|---|---|---|
| State lives under `CODEX_HOME`, default `~/.codex`; if set it must exist | [docs] [source] | https://learn.chatgpt.com/docs/config-file/config-advanced.md, `codex-rs/utils/home-dir/src/lib.rs` |
| Sessions in `sessions/`, archived ones in `archived_sessions/` | [source] | `codex-rs/rollout/src/lib.rs` |
| `auth.json` holds access tokens | [docs] | https://learn.chatgpt.com/docs/non-interactive-mode.md |
| Hooks: `.codex/hooks.json` (trusted projects only) or `$CODEX_HOME/hooks.json`, same shape as Claude Code | [docs] | https://learn.chatgpt.com/docs/hooks.md |
| Non-managed hooks are skipped until the user trusts them (`/hooks`), or the run uses `--dangerously-bypass-hook-trust` | [docs] | same page |
| `PostToolUse` also runs after failed shell commands; hosted tools such as WebSearch do not fire it | [docs] | same page |
| `PreToolUse` and `UserPromptSubmit` exist, with the same fields and blocking rules as in Claude Code: exit 2 or a decision on stdout blocks, "a `PreToolUse` error, timeout, or malformed response can let the tool run". `PreToolUse` covers shell commands, `apply_patch`, MCP and other local tools, not hosted ones. `UserPromptSubmit` adds plain text on stdout to the context | [docs] | same page, read on 2026-12-29 |
| Both fire in `codex exec`, and `tool_use_id` is the same before and after a call, also for commands inside a code-mode script | [local] | codex-cli 0.180.0-alpha.5.1 with a scripted model server, `TestRealAgent` |
| `{"systemMessage": "..."}` on the stdout of a `Stop` hook is shown as "Hook · ..." in the interactive program; `codex exec`, with or without `--json`, does not show it | [docs] [local] | same page; codex-cli 0.180.0-alpha.5.1 with a scripted model server, in a pseudo-terminal |
| `Stop` treats plain text on stdout as invalid; exit 2 makes Codex continue | [docs] | same page |
| Default timeout 600 s; a synchronous hook holds the agent | [docs] | same page |
| Files are `sessions/YYYY/MM/DD/rollout-<timestamp>-<thread-id>.jsonl` (reverted threads add `_<rollout-id>`). They are not keyed by workspace; sessions of all projects sit together | [source] | `codex-rs/rollout/src/rollout_file_name.rs`, `list.rs` |
| The first line is `{"type":"session_meta","payload":{"id","session_id","cwd",...}}`. `session_id` is the root thread, shared with subagents. Later `turn_context` records hold the latest cwd | [source] | `codex-rs/protocol/src/protocol.rs`, `codex-rs/exec/src/lib.rs` |
| `history_base` points at another rollout file that is needed to load the session | [source] | `codex-rs/protocol/src/protocol.rs` |
| Rollouts older than seven days can be compressed to `.jsonl.zst` | [source] | `codex-rs/rollout/src/compression.rs` |
| Lookup by ID asks SQLite first and falls back to file names when the row is missing or stale | [source] | `codex-rs/rollout/src/list.rs`, `find_thread_path_by_id_str_in_subdir` |
| SQLite files: `state_5`, `logs_2`, `goals_1`, `memories_1`, `queue_1`, `thread_history_1`; their location can move with `sqlite_home` / `CODEX_SQLITE_HOME` | [source] | `codex-rs/state/src/sqlite.rs`, `lib.rs` |
| Image bytes can live in `rollout-images/images_1.sqlite` instead of the rollout; there is code for images that are unavailable | [source] | `codex-rs/state/src/sqlite/rollout_images.rs`, `codex-rs/rollout/src/images.rs` |
| Hook trust is stored per `<hook file path>:<event>:<group index>:<handler index>` with a hash, so it is lost when the path or position changes | [source] | `codex-rs/hooks/src/lib.rs` `hook_key`, `engine/discovery.rs` |
| Project trust is `projects.<path>.trust_level` in the user config | [docs] | https://learn.chatgpt.com/docs/config-file/config-reference.md |
| For one run, `-c 'projects={"/path"={trust_level="trusted"}}'` with `--dangerously-bypass-hook-trust` enables project hooks and writes nothing. It also works with `--ignore-user-config`. The bypass flag alone does not enable them, and `-c 'projects."/path".trust_level="trusted"'` is accepted without effect. `codex exec --trust` writes the trust to the user config | [local] | codex-cli 0.180.0-alpha.5.1 |
| `PostToolUse` fires for `apply_patch` and shell commands (`tool_name` is `Bash`) that run inside the code-mode `exec` tool. Then the rollout has the `exec` call and an `item_completed` record with the payload's `tool_use_id`, but not the call's output | [local] | codex-cli 0.180.0-alpha.5.1 |
| Code mode writes, in this order: `custom_tool_call` (`call_id` A), one `item_completed` per command or patch (`item.id` is the hook's `tool_use_id`), `custom_tool_call_output` (`call_id` A), `token_count`. The model sees only that output, so several commands in one script share one result | [local] | codex-cli 0.180.0-alpha.5.1 |
| A rollout cut right after a `custom_tool_call_output`, or before a call and its `reasoning`, resumes with `codex exec resume`, although SQLite knows the longer version | [local] | same, `TestRealAgent` and `testdata/real-run/codex-undo.txt` |
| When `Stop` fires, only `task_complete` is still missing from the rollout | [local] | codex-cli 0.180.0-alpha.5.1 |
| `codex exec -C <new path> resume <id>` works from the rollout file alone, also in a `CODEX_HOME` without the session in its databases, and although the file names the old path | [local] | codex-cli 0.180.0-alpha.5.1, scripted model server |
| Payload fields `session_id`, `cwd`, `hook_event_name`, `tool_name` are required in the schema | [source] | `codex-rs/hooks/schema/generated/post-tool-use.command.input.schema.json`, `stop.command.input.schema.json` |
| `codex resume <id>` asks which directory to use when it differs from the recorded one; `-C` overrides that without a prompt | [docs] [source] | https://learn.chatgpt.com/docs/developer-commands.md?surface=cli, `codex-rs/cli/src/main.rs` |
| Headless: `codex exec -C . resume <id> "prompt"`. Without `-C` it reuses the recorded directory | [docs] | https://learn.chatgpt.com/docs/non-interactive-mode.md |

## OpenCode

Source read at tag `v2.6.7` (2026-12-22), repo `anomalyco/opencode`. Only 2.x
is supported. The 1.x hook and storage formats differ and were not checked.

| Fact | Tag | Source |
|---|---|---|
| All sessions of all projects are in one SQLite file, `~/.local/share/opencode/opencode.db` (`XDG_DATA_HOME`, `OPENCODE_DB`, and the release channel change it) | [docs] [source] | https://opencode.ai/docs/troubleshooting/, `packages/cli/src/database-path.ts`, `packages/util/src/global-roots.ts` |
| The same database has `credential.value` and `account.access_token` / `refresh_token` columns, so it must never be captured | [source] | `packages/core/src/credential/sql.ts`, `packages/core/src/account/sql.ts` |
| `opencode session export <id>` prints JSON; `opencode session import <file> --directory <dir>` keeps the ID and binds the session to the new directory | [docs] [source] | https://opencode.ai/docs/cli/commands/, `packages/core/src/session/transfer.ts` |
| Export leaves out assistant messages that are not completed. It holds one session, not its subagent sessions | [source] | `transfer.ts`, `isSettled` |
| Importing an ID that exists prints "Session already exists", changes nothing and exits 0 | [source] | `packages/cli/src/commands/handlers/session/import.ts` |
| `opencode --session <id>` and `opencode run --session <id> "prompt"` resume. An unknown ID creates an empty session with that ID | [docs] [source] | https://opencode.ai/docs/cli/commands/, `packages/cli/src/commands/commands.ts`, `session-target.ts` |
| There are no command hooks. Plugins in `.opencode/plugins/*.js` load automatically | [docs] | https://opencode.ai/docs/plugins/ |
| A plugin is a default export with `id` and `setup(ctx)`; `ctx.tool.hook("execute.after")` runs after each tool call, successful or failed | [docs] [source] | https://opencode.ai/docs/build/plugins/server/, `packages/core/src/tool.ts` |
| `ctx.session.hook("experimental.step")` runs before each model step and `"experimental.idle"` when a turn ends normally (not after an interrupt or failure). The agent waits for both. They are marked experimental | [source] | `packages/plugin/src/promise/session.ts`, `packages/core/src/session/runner/llm.ts` |

## Limits that follow from this

- **Claude Code**
  - Restore to another path or home works by renaming the project directory. Two
    cases return `ErrNotRestorable` from `CheckRestore`: a session started in a
    subdirectory when the new project name exceeds 200 characters, and a
    workspace path with decomposed Unicode (we cannot NFC-normalise with the
    standard library; `InstallHooks` refuses such a path too).
  - Transcripts keep the old absolute paths in their text.
  - Auto memory is captured only when the workspace is the git root.
  - `plans/` is not keyed by session or project and is not captured.
  - A hook can fire before the last transcript lines are on disk.
- **Codex**
  - Not captured: images kept in SQLite, goals, memories, queued input, thread
    names, archived sessions and compressed rollouts.
  - After a restore to a new path or machine, the project and the hooks must be
    trusted again. Until then no checkpoints are made.
- **OpenCode**
  - Saves happen before the next model step, so parallel tool calls make one
    checkpoint, and a crash between a tool call and that step misses it.
  - Subagent sessions are not captured.
  - Restoring an earlier step on a machine that still has the session does not
    rewind the conversation, because import skips an existing ID.

## Not verified by running the agents

Codex was run with its real model (`testdata/real-run/codex.txt`, `codex-undo.txt`), including going
back to an older rollout next to a newer SQLite history. Claude Code was run only
with a scripted model server. OpenCode was not run.

- **[unverified]** Claude Code: a session with the real model.
- **[unverified]** Codex: the interactive program, its trust dialog, subagent
  threads, and resuming in an empty `CODEX_HOME` with the real model.
- **[unverified]** The name `agent_id` in the hook payload of a Codex subagent. If it
  is missing, the adapter compares `session_id` with the name of the rollout file.
- **[unverified]** OpenCode: the plugin inside a real server, including calling
  `opencode session export` from a hook, and doing so under `--standalone`,
  where the command may start the shared background service. The plugin was run
  only under Node with a stand-in API.
