<!--
SPDX-FileCopyrightText: 2026 Norca contributors
SPDX-License-Identifier: Apache-2.0
-->

# Norca Deployer: facts for agents

`norca-deployer` installs and maintains Norca clusters from a declarative plan, over SSH and without an agent on the nodes. This repository also has `norca-gitops`, the GitOps controller that runs as a job of a cluster. [README.md](README.md) and [doc/](doc/README.md) say what the programs do. This file says what an agent needs beside them.

## Before you begin

- Go is at the version of `go.mod`, or newer.
- A checkout of [Norca](https://github.com/bacanoo-io/norca) is beside this one, as `../norca`. `go.mod` takes the API client and Rigger from it with `replace`, so nothing builds without it.
- The linter is golangci-lint v2.15.0.

## Where to look

| Question | Place |
| --- | --- |
| The commands and their help texts | `cmd/norca-deployer`, and [doc/commands.md](doc/commands.md), which comes from them |
| The keys of the plan, how it is loaded and checked | `pkg/plan`, and [doc/configuration.md](doc/configuration.md) |
| What `apply`, `plan` and `status` do on the nodes and in the cluster | `internal/engine`, and [doc/how-apply-works.md](doc/how-apply-works.md) |
| SSH, bastions, uploads | `internal/connector` |
| Packages, init systems, firewalls, sysctl of each family of systems | `internal/platform`, `internal/host` |
| The records beside the plan (`.norca-deployer/`) | `internal/state` |
| Encrypted values, the master key | `internal/crypto`, `internal/values` |
| Bindings, webhooks, the daemon | `internal/gitops`, and [doc/gitops.md](doc/gitops.md) |
| The operator `norca-gitops` | `internal/operator`, `cmd/norca-gitops`, and [doc/gitops-operator.md](doc/gitops-operator.md) |
| The workbook | `internal/tree`, and [doc/workbook.md](doc/workbook.md) |

## Checks

```shell
gofmt -l .                                   # prints nothing
go vet ./...
GOOS=linux CGO_ENABLED=0 go vet ./...        # on Windows and macOS: also the files that only Linux builds
golangci-lint run ./...
go test ./...                                # internal/engine takes some minutes
go test -race -shuffle=on -count=1 ./...     # what the CI runs, on Linux
```

Some tests compare with a file. Look at the difference before you write the file again, because it is what users or nodes will get:

| File | Command |
| --- | --- |
| `doc/commands.md` | `make commands` |
| `internal/engine/testdata/*.golden` | `go test ./internal/engine -run <test> -update` |
| `THIRD_PARTY_NOTICES*.md`, after a change of a dependency | `make notices` |

The tests of the engine use fake nodes. They do not show that a real system behaves in the same way, so say in your report whether a change ran on a real node or cluster. The tests with the build tag `e2e` need one ([Testing](README.md#testing)).

## Rules that are easy to break

- A second `apply` with the same plan changes nothing and restarts nothing. A new step needs a test for this.
- `plan` and `status` change nothing on a node or in the cluster. What a new step of `apply` changes, `plan` shows.
- No secret in an output, an error, a log or a command line on a node. This counts for a part of a secret too, and for the text that a library puts into its error. Private files are written with the mode `0600`.
- `apply` can stop at any point: a lost connection, Ctrl-C, a machine that restarts. The next `apply` goes on from there. Write a record after the change that it is about, or so that a record too early does no harm.
- Servers restart one at a time, and the next one waits until the cluster is healthy.
- `cmd/norca-deployer` imports no package of Norca, except `api/mtls/linkca`. The CI looks for it. Only `norca-gitops` uses the API client.
- The programs never install themselves as a service.
- A test has no narrow time limit and does not depend on the order of the tests.
- A change that users see needs the page in `doc/`, a line in `CHANGELOG.md`, and the help text of the command. The rules for the text are in [Writing these documents](doc/README.md#writing-these-documents).
- No code and no text from releases under the Business Source License (Nomad from 1.6.6, Consul from 1.16.5, every such release of Vault), not in other words either.
- Every new Go file and script has the SPDX header. The license of this repository is Apache-2.0.
- Commit with `git commit -s`, and stage files by name. The message of a fix says what failed, the cause, the fix, and how it was checked.
- `/design` is for local drafts and is ignored by Git. Put designs and plans there, not into `docs/`. Never commit a master key, `certs/` or `.norca-deployer/`.

## Skills

The skills for the work here come from the plugins below. They are not copied into this repository. `.claude/settings.json` names them and their marketplaces, but Claude Code does not install them by itself. Run this once in a new clone, then `/reload-plugins` in the session:

```shell
claude plugin install superpowers@superpowers-marketplace --scope project
claude plugin install cc-skills-golang@samber --scope project
claude plugin install simple-english@simple-english --scope project
claude plugin install gopls-lsp@claude-plugins-official --scope project
```

If you do not want one of them, set it to `false` in `.claude/settings.local.json`. If you are another agent, read the skill files in the repositories of the plugins.

| Plugin | Use it for |
| --- | --- |
| [superpowers](https://github.com/obra/superpowers) | The way of work. `brainstorming` for the design of a new function before any code, `writing-plans` for its plan, `test-driven-development` for each change, `systematic-debugging` for each failure, `verification-before-completion` before you say that something is done |
| [cc-skills-golang](https://github.com/samber/cc-skills-golang) | Go code. Begin with `golang-how-to`, which names the skills for the task: design patterns, errors, concurrency, security, tests, lint and others |
| [simple-english](https://github.com/AminBlg/SimpleEnglish) | The text in `doc/`, the README, the help texts and the messages of the programs |
| [gopls-lsp](https://github.com/anthropics/claude-plugins-official) | Definitions, references and diagnostics of Go code. It needs `gopls` |
