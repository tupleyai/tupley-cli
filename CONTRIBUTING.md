# Contributing

Bug reports and pull requests are welcome.

- **A bug:** open an issue with the output of `tupley version` and
  `tupley doctor`, the agent and its version, and the smallest set of commands
  that shows the problem. Leave out file contents and keys.
- **A change:** for anything larger than a fix, open an issue first, so that we
  agree on the behaviour before you write it.
- **Another agent:** see "Adding an agent" in the README. Every fact about an
  agent's files needs a source in `internal/agent/SOURCES.md`.

Before you send a pull request:

```sh
make lint
make test
```

`make test` runs offline and needs no account. A command that changes files
needs a test that runs the real binary; `internal/cli` has many to copy from.
The README says what is tested and what is not. Keep that section true: if your
change was not run against a real agent, say so there.

By contributing you agree that your work is licensed under Apache-2.0, like the
rest of the repository.
