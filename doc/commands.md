# Command Reference

<!-- description: Every command of norca-deployer with its parameters, the flags that all commands share, and the exit codes. -->

<!-- Do not edit this page. It comes from the help texts in cmd/norca-deployer. Write it again with:
     make commands -->

This page has every command of `norca-deployer` and every flag. The program prints the same texts with `--help`, for example `norca-deployer apply --help`.

## Global flags

Every command takes these flags:

| Flag | Description |
| --- | --- |
| `-c, --config <string>` | File of the plan (`.yaml`, `.yml` or `.hcl`). Default: `cluster-deploy.yaml` |
| `--secret-key <string>` | Master encryption key string |
| `--secret-key-file <string>` | Path to master encryption key file |

You can also give the master key in the environment variable `NORCA_DEPLOYER_SECRET_KEY`. Most commands of `workbook` have a `--config` of their own, which names the startup configuration of the workbook. They do not take `-c`.

A flag without a type is a switch. Write `--flag=false` to turn it off. If the text says that a flag can be repeated, or its type is `strings`, it takes more than one value. A flag of the type `strings` also takes a list with commas.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | A failure while the command ran |
| `2` | A wrong command line (an unknown command or flag, a missing argument), changes that a command with `--detailed-exitcode` found, files that `workbook fmt --check` wants to format, or a warning or an error that `status` found |
| `3` | Nothing was applied, or an `apply` will stop: `plan --detailed-exitcode` found that an `apply` will stop, a check blocked a run of a workbook, or `gitops run` did not run a binding, for example because it is paused ([gitops run](gitops.md#gitops-run)) |
| `4` | A run of a workbook failed, and the rollback after it failed too. Look at the cluster before you go on |
| `130` | The command was interrupted (Ctrl-C) and stopped between two steps |

Errors go to stderr as `[ERROR] ...`. A command with `-o json` prints a JSON document on stdout for scripts, which has the error too.

## All commands

| Command | Description |
| --- | --- |
| [`apply`](#apply) | Apply configuration and provision cluster nodes idempotently |
| [`completion`](#completion) | Generate the autocompletion script for the specified shell |
| [`gitops`](#gitops) | Rigger stacks applied from Git repositories: one run, the webhook daemon and its logs |
| [`gitops cancel`](#gitops-cancel) | Cancel the running operation of a binding |
| [`gitops daemon`](#gitops-daemon) | Run the continuous webhook listener daemon |
| [`gitops destroy`](#gitops-destroy) | Uninstall every release of a binding's stacks and pause the binding |
| [`gitops images`](#gitops-images) | Show the pending image updates of a binding, or delete one |
| [`gitops logs`](#gitops-logs) | Display in-memory ring-buffer execution and audit logs |
| [`gitops pause`](#gitops-pause) | Stop the runs of a binding; it is still watched |
| [`gitops resume`](#gitops-resume) | Let a paused or Degraded binding run again |
| [`gitops rollback`](#gitops-rollback) | Apply the last good commit of a binding, and pause it until a new commit |
| [`gitops run`](#gitops-run) | Fetch a stack directory into memory and have the servers plan and apply it |
| [`gitops status`](#gitops-status) | Display status of configured GitOps bindings |
| [`gitops sync`](#gitops-sync) | Have the running daemon run a binding now |
| [`import`](#import) | Write the plan and the state of a cluster that runs already |
| [`init`](#init) | Generate a sample deployment configuration file |
| [`node-scaling`](#node-scaling) | Prepare the machines of the node scaling operator |
| [`node-scaling install-script`](#node-scaling-install-script) | Print the install script of a scaled machine (POSIX sh) |
| [`pki`](#pki) | Manage certificates of the cluster CA |
| [`pki issue-intermediate`](#pki-issue-intermediate) | Issue an intermediate CA signed by the cluster CA (for a system with a PKI of its own) |
| [`pki issue-node-ca`](#pki-issue-node-ca) | Issue the name-constrained intermediate CA of a region for nodes that join by themselves |
| [`pki rotate-ca`](#pki-rotate-ca) | Prepare, show or cancel a rotation of the cluster CA |
| [`pki rotate-link-root`](#pki-rotate-link-root) | Start a rotation of the link root of region links (`security.region_links.ca` `AUTO_GENERATE`) |
| [`pki send-ca`](#pki-send-ca) | Give the cluster CA to the machines outside the plan that need it |
| [`plan`](#plan) | Show what apply would change on each node and in the cluster, and change nothing |
| [`restore`](#restore) | Build the cluster again from a backup, after the loss of all servers |
| [`secret`](#secret) | Manage encrypted credentials and Master Key |
| [`secret create-key`](#secret-create-key) | Generate a new 256-bit AES Master Key file (`.norca-deployer.key`) |
| [`secret encrypt`](#secret-encrypt) | Encrypt a text for the plan, or a whole file (`!enc:v1:aes-gcm:...`) |
| [`secret show-token`](#secret-show-token) | Print the ACL management token of the cluster |
| [`status`](#status) | Show how the nodes, the cluster and the certificates are, and change nothing |
| [`validate`](#validate) | Validate configuration syntax and logical constraints |
| [`version`](#version) | Print Norca Deployer version |
| [`workbook`](#workbook) | Manage the objects of a running platform from a workbook |
| [`workbook apply`](#workbook-apply) | Plan the stacks of the workbook and apply them in order |
| [`workbook build`](#workbook-build) | Write the stacks a workbook is applied as to a directory |
| [`workbook cancel`](#workbook-cancel) | Cancel the running operation of the workbook's stacks |
| [`workbook connect`](#workbook-connect) | How this process reaches the regions: placement, proxies, probes |
| [`workbook connect test`](#workbook-connect-test) | Probe how each region is reached, and remember it |
| [`workbook convert`](#workbook-convert) | Rewrite the manifest of the workbook in HCL or YAML |
| [`workbook destroy`](#workbook-destroy) | Uninstall every release of one stack |
| [`workbook diff`](#workbook-diff) | Show the drift of the releases of the workbook's stacks |
| [`workbook fmt`](#workbook-fmt) | Format the HCL files of the workbook |
| [`workbook graph`](#workbook-graph) | Show the order of the stacks and the dependencies of their releases |
| [`workbook import`](#workbook-import) | Write the live objects of the region as the files of the workbook |
| [`workbook init`](#workbook-init) | Write the skeleton of a new workbook and a startup configuration template |
| [`workbook pause`](#workbook-pause) | Stop the applies of `workbook watch`; it keeps watching |
| [`workbook plan`](#workbook-plan) | Show what an apply of the workbook would change |
| [`workbook rekey`](#workbook-rekey) | Encrypt the `!enc:` values of the workbook again with a new key |
| [`workbook resume`](#workbook-resume) | Let a paused or Degraded `workbook watch` apply again |
| [`workbook rollback`](#workbook-rollback) | Re-apply an earlier revision of the releases of one stack |
| [`workbook runs`](#workbook-runs) | List the operations of the workbook's stacks, the newest first |
| [`workbook status`](#workbook-status) | Show the releases of the workbook's stacks, their drift and last operation |
| [`workbook sync`](#workbook-sync) | Have the running `workbook watch` run now |
| [`workbook test`](#workbook-test) | Run the release tests of the workbook's stacks |
| [`workbook validate`](#workbook-validate) | Check a workbook offline |
| [`workbook watch`](#workbook-watch) | Keep the platform on a workbook in Git: watch, plan and apply it continuously |

## apply

apply brings the nodes and the cluster to the state of the plan. It changes only what differs. An agent restarts when one of these changes: its program, its certificate, its configuration, its service, the files of the admission webhooks, the key that signs the backups or the login of a backup store. It restarts too for a restart that an earlier apply left open and with `--force-restart`, and an agent that does not run starts.

The command plan shows before what an apply would change. What each apply does without a comparison, such as a script with always, runs again. A workbook binding of the plan is left to `gitops daemon` and `gitops run`, and apply says so. It also leaves out a GitOps binding that is paused or outside its change window, or whose version an operator rejected, and says what ends that. It leaves out the workbook of the plan while that is paused (`gitops pause` `--workbook`).

After a restore, every apply for the region leaves out the Rigger stack of its plan until one runs with `--after-restore`, in any directory. The releases of the backup are older than the stack of the plan, so look at the output of plan first. With no stack in the plan, the flag does nothing.

With `--limit`, apply prepares and restarts only the selected nodes, for example to repair one machine. Nothing is changed on another node or in the cluster: no ACLs, namespaces, secrets, stacks or bindings, and no node is decommissioned. The servers are read all the same, as at least one must run, and as the others must be healthy before a server restarts. A run about clients goes on without a server that does not answer, if most servers of the plan answer and one of them knows a leader. It needs `--yes` then, as nobody knows the release of that server. At its end the run says what is left, which an apply without `--limit` does.

A value of `--limit` is the hostname or the host of a node, or a list such as `role=client,datacenter=dc2` that must fit as a whole. Its keys are role (master or client), datacenter and `node_pool`. The flag can be repeated, and the nodes of all values count. A value that fits no node is an error.

Servers are upgraded before clients. So a run with `--limit` is refused when it would give a client a newer release than one of the servers runs. When the versions cannot be compared, as with `release.source` local-path or host-package, it needs `--yes`.

An apply stops when an earlier one installed servers of the plan and no voter of the plan runs. With `--start-stopped-cluster` it starts them. No apply starts a voter that has lost its state while no voter runs and a standby or an observer still belongs to the cluster.

In a rotation of the cluster CA (`pki rotate-ca`), each apply does one step when every machine followed the last one. The deployer cannot tell this of a client that somebody joined by hand. Its apply names such machines and what they need, and the next step waits. When they have it, run apply with `--ca-rotation-confirm` and the name of the step. It counts for this step and for the machines that the cluster has now.

A machine of node scaling keeps the CAs that it was made with, so the next step waits until its node group replaced it, which can take as long as its certificate is valid. With `--replace-machines` the groups that have such machines replace all of theirs now, once in each step, and the tasks on them move. A machine that boots when a step begins has the CAs from before too. So the next step also waits for the `join.deadline` of the node groups and five minutes more.

If the rotation was begun with `--immediately`, one apply does all its steps, and none waits for the machines outside the plan. The apply names those that lose the cluster. If other regions have the same CA, it goes as far as it can and says which plans to apply next. It refuses `--limit`.

```sh
norca-deployer apply [flags]
```

| Flag | Description |
| --- | --- |
| `--adopt` | Take over, in the rigger and workbook stages, the objects that exist and no release owns, and the releases another stack or manager owns (this run only) |
| `--after-restore` | After a restore: apply the Rigger stack of the plan again, which every apply leaves out until then |
| `--ca-rotation-confirm <string>` | In a rotation of the cluster CA: say that the machines which the deployer cannot place followed this step (trust or issue) |
| `--force-restart` | Restart every agent (rolling), even when nothing changed |
| `--limit <string>` | Change only the selected nodes, and nothing in the cluster: a hostname or host, or `role=`, `datacenter=` and `node_pool=` (repeatable) |
| `--replace-machines` | In a rotation of the cluster CA: node scaling replaces its machines from before the step now, and their tasks move |
| `--start-stopped-cluster` | Start the servers of an installed cluster in which no voter runs, and keep the records of what was written to it |
| `--yes` | With `--limit`: go on when nobody can tell whether a client gets a newer release than the servers run |

## completion

Prints a script that lets a shell complete the commands and flags. The argument is the shell: `bash`, `zsh`, `fish` or `powershell`. `norca-deployer completion <shell> --help` says how to load the script.

```sh
norca-deployer completion {bash | zsh | fish | powershell} [--no-descriptions]
```

## gitops

Rigger stacks applied from Git repositories: one run, the webhook daemon and its logs.

Its commands are:

- [`gitops cancel`](#gitops-cancel)
- [`gitops daemon`](#gitops-daemon)
- [`gitops destroy`](#gitops-destroy)
- [`gitops images`](#gitops-images)
- [`gitops logs`](#gitops-logs)
- [`gitops pause`](#gitops-pause)
- [`gitops resume`](#gitops-resume)
- [`gitops rollback`](#gitops-rollback)
- [`gitops run`](#gitops-run)
- [`gitops status`](#gitops-status)
- [`gitops sync`](#gitops-sync)

### Flags of the GitOps commands

Most commands of `gitops` ask the servers of the cluster. They take these flags, or some of them:

| Flag | Description |
| --- | --- |
| `--object <string>` | A Binding object of the operator norca-gitops as `<namespace>/<name>`, instead of a binding of the plan or a watcher |
| `--workbook-config <string>` | Startup configuration of the workbook commands for workbook bindings: its values block (the workbook's key, directory, variables) and limits |
| `--server <string>` | Norca HTTP API URL (default: `NORCA_ADDR`, then `http://127.0.0.1:4646`) |
| `--norca-token-env <string>` | Environment variable with the Norca ACL token. Default: `NORCA_TOKEN` |
| `--norca-ca-cert <string>` | CA certificate file of the Norca API (default: `NORCA_CACERT`) |
| `--norca-client-cert <string>` | Client certificate file for a Norca API that verifies its clients (default: `NORCA_CLIENT_CERT`) |
| `--norca-client-key <string>` | Key file of the client certificate (default: `NORCA_CLIENT_KEY`) |
| `--norca-insecure-skip-tls-verify` | Do not verify the certificate of the Norca API |

### gitops cancel

Cancel the running operation of the stack of a binding (of each stack of a workbook binding), as the binding status names the stacks. The servers stop it before its next release; what it applied stays, and the binding runs again on its next commit or after `gitops resume`.

```sh
norca-deployer gitops cancel <binding> [flags]
```

The command takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops daemon

daemon runs the GitOps bindings of the plan until it is stopped: when a webhook of a Git host comes, and when it finds a new commit there by itself. Its metrics are at `/metrics`.

With `node_drift_interval` in the gitops block of the plan it also compares the installed nodes with the plan, as the command plan does: when it starts, and again this long after the end of each check. It changes nothing on a node. What a check found is in the log and in the metrics, and the event node-drifted is sent when other nodes than before differ from the plan. The check needs the SSH keys of the nodes, the master key, and the directories `.norca-deployer` and certs beside the plan. The daemon does not start when a key is missing.

The daemon reads the plan when it starts. Restart the daemon when you changed the plan: each check of the nodes fails until then.

```sh
norca-deployer gitops daemon [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | HTTP listen address for incoming webhooks. Default: `:9095` |
| `--allow-local-sources` | Take sources of the stacks that are a `file://` URL, a local path or `dir://`: repositories and directories on the daemon's machine, which everyone who can push to a binding may then read (off: such a source is refused) |
| `--api-token-env <string>` | Environment variable with the token of the logs and status API; without one they answer on loopback only. Default: `NORCA_GITOPS_API_TOKEN` |
| `--no-poll` | Do not poll the Git hosts: run on webhooks only |
| `--tls-cert <string>` | TLS certificate file of the daemon |
| `--tls-key <string>` | TLS key file of the daemon |
| `--use-login-credentials` | Fetch the sources of the stacks also with the credentials of rigger login and the ssh agent of the person who runs the daemon (risk: a run started by a webhook reads every repository that person may read) |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--server`, `--workbook-config` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops destroy

Uninstall every release the stack of a binding owns (each stack of a workbook binding, in reverse order) through the servers' stack destroy, then pause the binding, so that the next push or poll does not install it again; `gitops resume` lets it run. Never started by a push, a poll or a drift. Without `--yes` it lists the releases and asks.

With `--object` the stacks of a Binding object of the operator norca-gitops are destroyed: the binding and its status are those of the object, and the servers are asked with the token of this command (`--norca-token-env`), not with one of the Binding. The token needs the right to write the status of the object too (write-status), which is checked before anything changes. The object is paused in its spec before anything is uninstalled (`gitops resume` `--object` lets the operator install it again); the command waits until the operator took the pause and runs nothing, and destroys only when the stacks and releases are still the ones it listed. When the status is not written after the destroy, run the command again: it writes it.

```text
norca-deployer gitops destroy --object team-a/web
```

```sh
norca-deployer gitops destroy <binding> [flags]
```

| Flag | Description |
| --- | --- |
| `--yes` | Destroy without asking |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops images

Show the markers of pending image updates of a binding: written by an image updater when it opens a pull request (proposed) and when it is merged (applying); cleared by the daemon once the image runs at its new tag in a healthy deployment; marked failed when the operation or the test of it failed, so the updater does not propose it again. `--delete` IMAGE removes the marker of an image by hand, after a failure was dealt with.

```sh
norca-deployer gitops images <binding> [flags]
```

| Flag | Description |
| --- | --- |
| `--delete <string>` | Delete the marker of this image by hand |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops logs

Display in-memory ring-buffer execution and audit logs.

```sh
norca-deployer gitops logs [binding-name] [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running GitOps daemon. Default: `:9095` |
| `--api-token-env <string>` | Environment variable with the token of the logs API. Default: `NORCA_GITOPS_API_TOKEN` |
| `-f, --follow` | Follow the logs |
| `--tail <int>` | Number of log lines to show. Default: `50` |

### gitops pause

Stop the runs of a binding; it is still watched. An apply leaves a paused binding out too.

With `--workbook`, the command is for the workbook of the plan (its workbook block) and takes no name. The workbook is no binding, but an apply leaves it out while it is paused.

```sh
norca-deployer gitops pause [<binding>] [flags]
```

| Flag | Description |
| --- | --- |
| `--reason <string>` | Why the binding is paused, for the status |
| `--workbook` | The workbook of the plan, instead of a binding |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops resume

Let a paused or Degraded binding run again.

With `--workbook`, the command is for the workbook of the plan (its workbook block) and takes no name. The workbook is no binding, but an apply leaves it out while it is paused.

```sh
norca-deployer gitops resume [<binding>] [flags]
```

| Flag | Description |
| --- | --- |
| `--workbook` | The workbook of the plan, instead of a binding |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops rollback

Apply the last good commit of the binding (or `--commit`): the last applied one when a later commit failed, else the one applied before the last. It is verified as a run is, and the binding is paused until a new commit arrives, so that the next poll does not apply the head again; `gitops resume` ends the pause at once. A binding that was paused before, by `gitops pause` or `gitops destroy`, stays paused until `gitops resume`. A binding whose run only plans (mode plan-only, a freeze) is not rolled back: the command fails. A rollback of one release is rigger release rollback, or `workbook rollback` for a workbook. A Binding object of the operator is rolled back by a revert commit: `--object` is refused.

```sh
norca-deployer gitops rollback <binding> [flags]
```

| Flag | Description |
| --- | --- |
| `--commit <string>` | The commit to apply (default: the last good one) |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server`, `--workbook-config` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops run

Fetch a stack directory into memory and have the servers plan and apply it: that of a binding of the plan (`--binding`, by default the first), or that of the repository `--url`.

A binding of the plan runs at the tag or branch that it follows: the one of the last push that its webhook filters let in, else the one that the plan names. `--branch`, `--tag`, `--ref` and `--commit` name another one.

A binding that is paused or outside its change window does not run, and neither does a version whose deployment was rejected: the servers would ask for the approval again. A tag that the filters no longer let in does not run either. The command names each reason and ends with exit code 3. `--force` runs the binding anyway. It ends no pause, and a freeze file, the mode plan-only and the limits of the policy still count. A run that only plans changes nothing, so it is not stopped. The token needs the right to read the Variable `gitops/<binding>/status`. Without this right the command prints a warning and runs the binding.

```sh
norca-deployer gitops run [flags]
```

| Flag | Description |
| --- | --- |
| `--adopt` | Take over the objects that exist and no release owns, and the releases another stack or manager owns, for a stack or workbook binding (this run only; a binding never does) |
| `--api-url <string>` | API URL of a GitHub Enterprise Server or a GitLab instance |
| `--binding <string>` | Binding of the configuration to run (default: the first) |
| `--branch <string>` | Branch to fetch (default: main) |
| `--ca-cert <string>` | CA bundle file of the Git host |
| `--commit <string>` | Commit to fetch |
| `--force` | Run the binding also if it is paused or outside its change window, or if a deployment of the version was rejected |
| `--full` | Send every stack, without asking the servers which of them changed since their last apply |
| `--insecure-skip-tls-verify` | Do not verify the certificate of the Git host |
| `--known-hosts-file <string>` | `known_hosts` file of the Git host |
| `--mode <string>` | apply: the servers apply the stack; plan-only: they plan it (default: the binding's, else apply) |
| `--namespace <string>` | Namespace of the stack: the one its rigger block names |
| `--no-verify` | Do not verify signatures, even if the binding requires it (an apply then needs servers that evaluate stacks in a process of their own) |
| `--password <string>` | Git password, or `!enc:v1:...` |
| `--provider <string>` | Git provider (forgejo, gitea, github, gitlab; default: from the host of `--url`) |
| `--prune` | Uninstall the releases the stack owns and no longer has |
| `--ref <string>` | Any revision to fetch |
| `--region <string>` | Region of the stack: the one its rigger block names |
| `--ssh-key-file <string>` | SSH private key file of a deploy key |
| `--subpath <string>` | Directory of the stack within the repository (it has the `stack.hcl`) |
| `--tag <string>` | Tag to fetch |
| `--token <string>` | Git token, or `!enc:v1:...` (prefer `--token-env`: arguments are visible to other processes) |
| `--token-env <string>` | Environment variable containing the Git token |
| `--url <string>` | Git repository URL |
| `--username <string>` | Git username |
| `--var <string>` | Variable of the stack as `name=value` (can be repeated) |
| `--verify-key-file <string>` | Armored PGP public key file: require a commit or tag signed with it (can be repeated) |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--server`, `--workbook-config` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops status

Display status of configured GitOps bindings.

```sh
norca-deployer gitops status [flags]
```

| Flag | Description |
| --- | --- |
| `--releases` | Also list the releases the stacks of each binding own, with their revisions |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

### gitops sync

Have the running GitOps daemon run a binding now, as a push would. It runs a Degraded binding and a failed commit before its retry; a paused binding does not run (`gitops resume` first). It runs the branch or ref that the binding names. When the binding follows a tag or another branch that was pushed, use `gitops resume` to run a failed version of it again.

With `--object` the Binding object gets a new `sync_request`, which the operator norca-gitops serves.

```sh
norca-deployer gitops sync <binding> [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running GitOps daemon. Default: `:9095` |
| `--api-token-env <string>` | Environment variable with the token of the daemon API. Default: `NORCA_GITOPS_API_TOKEN` |

The command also takes `--norca-ca-cert`, `--norca-client-cert`, `--norca-client-key`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--object`, `--server` ([Flags of the GitOps commands](#flags-of-the-gitops-commands)).

## import

import takes over a cluster that has no plan, or whose plan or state is lost. It asks a server for the nodes of its region, logs in to each of them, and reads the configuration of its agent. Then it writes a new directory:

```text
cluster.hcl                the plan
inventory/<region>/*.hcl   the servers and the clients
IMPORT.md                  what cannot be done, what differs and what is missing
certs/                     the CA of the cluster
.norca-deployer/           the installed nodes, the gossip key, the token and the host keys
```

import changes nothing on a node or in the cluster. Private files with the token are on a server while import asks it. At the end import compares the nodes with the new plan, as plan does, and writes the result into IMPORT.md. For that it downloads the release of the cluster. Read IMPORT.md before the first apply.

The secrets are written encrypted, so import needs a master key (see `secret create-key`).

All machines have the same login: the user of `--ssh-user` with the key of `--ssh-key`, or with the SSH agent. A user other than root needs sudo or doas without a password. SSH has to be on the port of `--ssh-port` on all of them, and the new plan has this port. Only the bastion can have another one. A client that cannot be read is a comment in the inventory. If a server cannot be read, import writes nothing.

`--server` and `--node` can be given several times. `--node` gives the SSH address of a node that is not reached at the address that it has in the cluster. All servers of `--server` have to be of one region: import each region alone.

The token is that of `--token-file`, else `NORCA_TOKEN`. It has to be a management token, because each apply uses it. Without `--ca-key` nobody can add a node before the CA is replaced with `pki rotate-ca` `--lost-key`. The key has to be one of ECDSA. Without `--ca-cert` the certificate is that of the servers.

The directory of `--out` has to be new or empty. It is there as a whole or, after an error or an interrupt, not at all. Differences between the nodes and the plan are no error.

```sh
norca-deployer import --server <address> --out <directory> [flags]
```

| Flag | Description |
| --- | --- |
| `--bastion <string>` | Machine through which all others are reached, as `[<user>@]<host>[:<port>]` |
| `--ca-cert <string>` | File with the certificate of the cluster CA (default: that of the servers) |
| `--ca-key <string>` | File with the private key of the cluster CA |
| `--node <string>` | SSH address of a node, as `<name>=<address>` (repeatable) |
| `--out <string>` | Directory to write, new or empty |
| `--server <string>` | SSH address of a server of the cluster (repeatable) |
| `--ssh-key <string>` | File with the private key of the login (default: the SSH agent) |
| `--ssh-port <int>` | Port of SSH on all machines but the bastion. Default: `22` |
| `--ssh-user <string>` | User of the login to all machines. Default: `root` |
| `--token-file <string>` | File with the management token of the cluster (default: `NORCA_TOKEN`) |

## init

Writes a sample plan to the file that `--config` names. An existing file stays as it is, and the command fails, unless you give `--force`.

```sh
norca-deployer init [flags]
```

| Flag | Description |
| --- | --- |
| `--force` | Overwrite an existing configuration file |

## node-scaling

Prepare the machines of the node scaling operator.

Its commands are:

- [`node-scaling install-script`](#node-scaling-install-script)

### node-scaling install-script

Prints a POSIX sh script that installs what a machine of the node scaling operator needs before its bootstrap runs: the norca binary of the release, the CNI plugins, norca-join (`node_scaling.machine.join_download`), the directories, the service of the agent (systemd, OpenRC on Alpine; enabled, not started), and the host packages, the sysctl tuning and the DNS forwarding of a client: the steps apply runs over SSH. It finds out the family of the machine (`/etc/os-release`) and stops on a family it has no steps of (Debian and Ubuntu, RHEL, Alpine, by the blocks of `host_packages`). Run it when the image of the provider is built (`node_scaling.machine.install`: image); with install: boot, apply writes it into the bootstrap Variable and the bootstrap runs it at the first boot. The machine downloads the files itself; the deployer only resolves the URLs and the SHA-256 digests (it downloads the checksum file of a release without a checksum in the plan). A second run of the script changes nothing.

```sh
norca-deployer node-scaling install-script [flags]
```

| Flag | Description |
| --- | --- |
| `--arch <string>` | Architecture of the machines: amd64, arm64, arm or 386 (default: `node_scaling.machine.arch`, amd64) |

## pki

Manage certificates of the cluster CA.

Its commands are:

- [`pki issue-intermediate`](#pki-issue-intermediate)
- [`pki issue-node-ca`](#pki-issue-node-ca)
- [`pki rotate-ca`](#pki-rotate-ca)
- [`pki rotate-link-root`](#pki-rotate-link-root)
- [`pki send-ca`](#pki-send-ca)

### pki issue-intermediate

Issues an intermediate CA signed by the cluster CA, with the SPIFFE trust domain of the plan as URI SAN, into `certs/<name>-ca.pem`, `<name>-ca-key.pem` and `<name>-ca-chain.pem`. A PKI that must chain up to the cluster CA signs with it.

```sh
norca-deployer pki issue-intermediate [flags]
```

| Flag | Description |
| --- | --- |
| `--force` | Replace an existing intermediate of the same name |
| `--max-path-len <int>` | CA levels allowed below the intermediate. Default: `1` |
| `--name <string>` | Name of the intermediate, e.g. mesh (required) |
| `--years <int>` | Validity in years. Default: `5` |

### pki issue-node-ca

Issues an intermediate CA signed by the cluster CA that may only sign client certificates of one region (`client.<region>.norca`, localhost, 127.0.0.1 and URIs of the SPIFFE trust domain), into `certs/node-ca-<region>.pem`, `node-ca-<region>-key.pem` and `node-ca-<region>-chain.pem`. An operator that creates nodes (autoscaling) signs their certificates with it, so the key of the cluster CA stays with the deployer. It cannot sign a server certificate. There is no revocation: the validity of the node CA (180 days by default, `--days`) is the bound on what a stolen key is worth, and it cannot reach beyond the cluster CA.

```sh
norca-deployer pki issue-node-ca [flags]
```

| Flag | Description |
| --- | --- |
| `--days <int>` | Validity in days (default 180 if neither `--days` nor `--years` is given) |
| `--force` | Replace an existing node CA of the region |
| `--region <string>` | Region of the nodes (default: `metadata.region` of the plan) |
| `--years <int>` | Validity in years (instead of `--days`) |

### pki rotate-ca

Prepares the rotation of the cluster CA. It makes the next CA in `certs/` next to the plan and changes no node. The CA of today stays in use. The files of the next CA and the state of the rotation (`ca-rotation.json`) are only in this directory, so keep a backup of it, and make a new one after each step.

Each apply then does one step on all nodes, with a rolling restart of the agents:

```text
trust  the nodes trust both CAs, and the old one signs
issue  the next CA signs
drop   the nodes trust only the next CA, and the rotation ends
```

The next step begins when every node has the last one, in all regions with a list of installed nodes in this directory. `--show` says which nodes are missing. An apply that comes too early does its normal work. Before the step issue, `--cancel` gives the rotation up, and the next apply takes the next CA from the nodes. The next CA and its key go to `certs/retired/`, and are never deleted. `--cancel` looks at the nodes first: it refuses if an agent uses the next CA already, and asks if no node answers, if a server does not, or if it does not know the nodes of another region.

`--step-from-nodes` is for an older copy of this directory that is all you have left. It reads the CA files of the nodes of the region, asks, and writes their step into `ca-rotation.json`. Every server and more than half of all nodes have to answer, and the key of the next CA has to be here. If the nodes are in the middle of a step, it takes that step, and the next apply gives it to the others. The step has to be later than the one in the file. Then apply the plan again, and the plan of each other region too.

The machines outside the plan have to follow each step too: those of node scaling, and clients that somebody joined by hand. An apply names those that are behind. See apply `--help` for `--replace-machines` and `--ca-rotation-confirm`.

If the plan names the CA with `security.pki.ca_cert_path`, the next CA is yours too: name its files with `--ca-cert` and `--ca-key`. They are copied, and the files that the plan names are never changed. The plan names the old CA up to the step trust, either of the two at issue, and the next one at drop. This also counts for the step that `--step-from-nodes` finds.

`--lost-key` is for a CA whose key nobody has any more. Nothing can be issued before the step issue then: no new node, and no certificate for a server with another address. An apply that needs one stops before the first change. A certificate that is still valid stays in use, so the step issue has to be done before the first one ends. The command reads that time from the nodes. plan, apply, status and `--show` name it too. A node whose certificate ended can leave the cluster and come back at the step issue: apply says how. The cluster stops when the certificates of most servers end. Only the key of the old CA or a new cluster is left then.

`--immediately` is for a stolen key: one apply does all steps that are left, and it waits for no machine that is not in the plan. If an apply stops, the next one goes on in the same way. The command looks at the cluster, says which machines lose it, and asks. It works during a rotation too, from the present step on. There is no way back to one step in each apply.

```sh
norca-deployer pki rotate-ca [flags]
```

| Flag | Description |
| --- | --- |
| `--ca-cert <string>` | Certificate file of the next CA, for a CA that the plan names |
| `--ca-key <string>` | Key file of the next CA, for a CA that the plan names |
| `--cancel` | Give up the rotation |
| `--immediately` | All steps in one apply, for a stolen key: machines that are not in the plan lose the cluster |
| `--lost-key` | Nobody has the key of the CA of today |
| `--show` | Show the rotation and change nothing |
| `--step-from-nodes` | Take the step of the rotation from the nodes, for an older copy of this directory |
| `--yes` | Do not ask before `--immediately`, `--cancel` and `--step-from-nodes` |

### pki rotate-link-root

Starts a rotation of the link root in `ca_dir`, on the deployer machine only.

By default it prepares the next root now (`link-root-next.pem` and `link-root-next.key`), which becomes the root after `security.region_links.activation_delay` (default 720h): what apply and `gitops daemon` do on their own when a third of the lifetime of the root is left. Commit `ca_dir`, then apply every region (or let its daemon run) before the activation, so that each trusts the next root; the first run after the activation switches the region, and its previous root stays trusted for a day and `previous_root_grace` more. If the key of the root is encrypted, the next root needs the same master key.

With `--immediately` (a compromised root) it replaces the root at once and gives up a next root. Each region moves to the new root at its next apply or daemon pass, and drops the old roots from its link bundle at once: the links between a region that moved and one that has not fail until every region has moved. Apply every region right after it.

```sh
norca-deployer pki rotate-link-root [flags]
```

| Flag | Description |
| --- | --- |
| `--immediately` | Replace the root at once (a compromised root): links fail until every region is applied |

### pki send-ca

Gives the CAs that the nodes trust now to the machines in `security.pki.ca_copies`, over SSH. These are machines that are no nodes of the plan: monitoring, a computer of an operator, a client that somebody joined by hand. Run it at each step of a rotation of the CA (`pki rotate-ca`). Who has the CAs already is left out, so you can run it again at any time. The key of the CA is never sent.

The file on a machine can have CAs of others too. They stay, and the output names them. Only the CAs of this cluster are added and taken out, and text between the certificates stays too. A file with a private key or a certificate that is not one of a CA is left alone. One copy of the old file stays beside it, with `.before-send-ca` at the end of its name. If the entry has restart, that service restarts after a change, if it runs.

A machine with client: true also gets a new certificate with its key when it needs one, as a client of the inventory does. Then its agent restarts, and the command waits until it is healthy and reaches the servers again. A client that does not reach them before is changed only when its CA file explains that: it has an old CA of this cluster and none that the nodes trust. Its configuration has to name a server of the plan then, as another cluster can have the same CA. One whose agent uses other files or another region than the plan says is not changed. The clients come one after the other. If one does not come back, no other client is changed, and the output has the commands that bring the old files back. A rotation does not wait for a client that came back, so it needs no apply `--ca-rotation-confirm`. The output says so when one still does.

With cli: true, a machine also gets `certs/cli.pem` and its key, beside its CA file. It is the certificate of the operator for `security.verify_https_client`. The key goes only to machines with this field, and never with `--to`. A file with one of these names that is not of this cluster is left alone, and the output names it.

A machine that cannot be reached does not stop the others. The end names all that are missing, and the exit code is 1 then.

`--to` sends the CA to other places than those of the plan, as `[user@]host[:port]:/path`. It can be given more than once. Without a user, the login is that of the nodes. An IPv6 address needs brackets: `[2001:db8::7]:/etc/norca-ca.pem`. C:\certs\norca-ca.pem is a path of a Windows machine.

`--show` changes nothing and needs no key. Its exit codes:

```text
0  every machine has the CA, and its copy of certs/cli.pem is the current one
1  the command failed
2  a machine is behind, or nobody could look at it; also a command line that send-ca cannot
   use, which prints an error
```

```sh
norca-deployer pki send-ca [flags]
```

| Flag | Description |
| --- | --- |
| `--show` | Say who has which CA, and change nothing |
| `--to <string>` | Send the CA to `[user@]host[:port]:/path`, and not to the machines of the plan (repeatable) |

## plan

plan connects to the nodes of the plan as apply does, compares them with the plan and shows what an apply would change: the files, packages and commands of each node, which agents restart, what goes from the machine of a node that leaves, and the objects of the cluster. It changes nothing on a node, in the cluster or beside the plan, with two exceptions. The cache of the downloads can get new files, and loses parts of downloads that are older than a day. Private files, with the token of the requests to the servers, are on the first server for the moment of a request. One can stay there if the connection breaks, and a later request removes those that are older than an hour.

The sign before a change:

```text
+  something new
~  something that changes
-  something that goes (in the lines of a file: the line of the node)
*  a command that runs, or what each apply does anew without a comparison
?  something that plan could not compare
!  a place where an apply stops
```

The content of a secret is never shown, only that it differs.

The requests to the servers use the token of `--token-file`, else `NORCA_TOKEN`, else the management token that apply stored. A smaller token needs operator:read, node:read if an entry of `inventory.decommission` has unreachable: true, and the right to read the namespaces of the plan, to list the secrets and Variables of `secrets.bootstrap`, and to read the releases of the Rigger stack and the jobs, Variables and secrets in it. For the GitOps bindings it needs to read the Variables `gitops/<binding>/status`: they say which bindings an apply leaves out, as they are paused or their version was rejected. With `--limit` it needs only agent:read. The plan names what a token may not read.

Exit codes with `--detailed-exitcode`:

```text
0  nothing to change
1  the command failed
2  there are changes, or something was not reached or not compared; also a command
   line that plan cannot use, which prints an error
3  an apply would stop at one of its checks, for example because a server was not
   reached, at a node that leaves and was not reached, or at an object of the cluster
```

An error at a server that was reached counts as not compared. An apply can stop there too.

Without the flag, a plan that ran to its end has the exit code 0. An interrupt prints the nodes that were compared until then and ends with 130. The nodes are compared after all of them answered or failed to, so an early interrupt shows no change.

With `-o` json an error has a document too, which has the key error. With `--offline` it has none.

With `--limit`, plan shows what an apply with the same `--limit` would change, and stops where that apply stops. It compares the selected nodes, and reads the servers to know whether they run. The cluster is left out, as such an apply changes nothing in it. The certificates and keys beside the plan are there, as every apply looks after them.

A value of `--limit` is the hostname or the host of a node, or a list such as `role=client,datacenter=dc2` that must fit as a whole. Its keys are role (master or client), datacenter and `node_pool`. The flag can be repeated, and the nodes of all values count. A value that fits no node is an error.

With `--offline`, plan connects to nothing. It shows the content of the plan and the nodes that earlier applies installed.

```sh
norca-deployer plan [flags]
```

| Flag | Description |
| --- | --- |
| `--detailed-exitcode` | Exit with 2 if there are changes or something was not compared, and with 3 if an apply would stop |
| `--full` | Show every line of a difference; without it a file has at most 40 |
| `--limit <string>` | Show only what an apply with the same `--limit` would change: a hostname or host, or `role=`, `datacenter=` and `node_pool=` (repeatable) |
| `--offline` | Connect to nothing: show the content of the plan and the nodes that earlier applies installed |
| `-o, --output <string>` | Output format: text or json. Default: `text` |
| `--token-file <string>` | File with the ACL token for the requests to the servers (default: `NORCA_TOKEN`, then the stored management token) |

## restore

restore leads from empty servers to the state of a backup. It is for a region that lost all its servers. The machines of the plan must be there, and the servers among them must be empty. It refuses a server that runs an agent or has the state of a cluster. To go back in time in a cluster that lives, use norca operator backup restore `-full`.

The first step copies the backup to this machine and checks all of it: its checksums, its signature, its region, its Norca version and the identity. Then the command shows the backup and what follows, and asks. No machine is changed before the answer.

The first server starts alone, and the command closes its RPC port for every other machine. A client that survived would drop its tasks if it reached a server without a state. The backup goes into this server from this machine, through SSH. The identity never leaves this machine, and of the logins to a store only that of the plan goes to the servers, as in an apply. When the state is there and proved, the port opens, the other servers join, and the clients get their files.

Every task on a client that survived stops and starts again. The data in `ephemeral_disk` is lost. Data in a host volume or a CSI volume stays.

If a run fails or is interrupted, run the same command again. It goes on with the same backup. No apply runs in this directory until the restore is over.

The login to an S3 store is that of the backup destination in the plan (auth). If the plan has none, or if `--credentials-file` or `--profile` is given, it comes from these, or from the environment (`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, or `MINIO_ACCESS_KEY` and `MINIO_SECRET_KEY`). The management token of the old cluster comes from the state directory, or from `--token-file`.

```sh
norca-deployer restore [flags]
```

| Flag | Description |
| --- | --- |
| `--accept-new-host-key <string>` | A node that was built again and has a new SSH host key (repeatable) |
| `--age-identity <string>` | The file with the age identity that opens the backup |
| `--allow-unsigned` | Go on when the plan has no `backup.signing.trusted_keys`, so that nobody checks who wrote the backup |
| `--backup <string>` | The ID of the backup, or latest. A restore that is not over goes on with its backup |
| `--ca-file <string>` | A file with the CAs to trust for the S3 endpoint (default: the `ca_file` in the plan) |
| `--credentials-file <string>` | An AWS shared credentials file, in place of the login of the plan |
| `--from <string>` | The backups of the region, or the folder of one: `s3://BUCKET/PREFIX` or `file:///DIRECTORY` (default: the first destination in the plan) |
| `--norca-binary <string>` | The norca program of this machine, of the version of the plan (default: the one on the PATH, or the release of the plan) |
| `--profile <string>` | The profile in the credentials file |
| `--rpc-port-closed` | You closed the RPC port of the first server for every other machine, as nothing on the server can do it |
| `--s3-region <string>` | The region of the bucket (default: the one in the plan) |
| `--token-file <string>` | A file with the management token of the cluster from the time of the backup (default: the one in the state directory) |
| `--yes` | Do not ask. The backup and what follows are shown all the same |

## secret

Manage encrypted credentials and Master Key.

Its commands are:

- [`secret create-key`](#secret-create-key)
- [`secret encrypt`](#secret-encrypt)
- [`secret show-token`](#secret-show-token)

### secret create-key

Writes a new 256-bit master key to `.norca-deployer.key` in the current directory. The other commands use this file if no flag or environment variable names another key. The command never overwrites an existing key, because that key decrypts the secrets that you have.

Keep a copy of the key in a safe place, and never commit it.

```sh
norca-deployer secret create-key [flags]
```

### secret encrypt

Encrypt a text or a file with the master key.

A text is printed in double quotes, to be pasted into the plan. With `--file` the output is the encrypted content of the whole file and nothing else; write it to the file that the plan names:

```text
norca-deployer secret encrypt --file signing.pem > keys/signing.pem.enc
```

```sh
norca-deployer secret encrypt {<plaintext> | --file <path>} [flags]
```

| Flag | Description |
| --- | --- |
| `--file <string>` | Encrypt the whole content of this file |

### secret show-token

Prints the ACL management token that apply stored for the plan. If the file of the token is encrypted, the command needs the master key. It connects to nothing and changes nothing.

```text
export NORCA_TOKEN=$(norca-deployer secret show-token -c cluster-deploy.yaml)
```

The token may do everything in the cluster, so do not run this in a CI job that keeps its log.

```sh
norca-deployer secret show-token [flags]
```

## status

status connects to the nodes of the plan and asks the servers of the cluster. It shows what runs, in which version, who the leader is, whether a server is sealed, how the clients are, when the certificates end, and how the last backup went. It changes nothing. The plan does not have to fit the nodes: "plan" compares them.

Each line has a level:

```text
ok       all is well
warn     something needs attention soon, or is not as in the plan
error    something does not work, or does not answer
unknown  nobody gave the means to look, as without a token, or it cannot be known.
         The line says why
```

A certificate is marked 30 days before its end, and a CA 180 days before. A CA that lives less than a year is marked at half of its life. A machine of node scaling is replaced by the operator, so its certificate is marked only when that did not happen.

A node that does not answer is a line too, and the others are still read. status waits at most 10 seconds for the login to a node and for each answer, and asks 20 nodes at a time. When an answer does not come, the node is not asked again, and another server is.

The requests to the servers use the token of `--token-file`, else `NORCA_TOKEN`, else the management token that apply stored. A smaller token needs node:read, operator:read, and backup:read with a backup in the plan. For the machines of norca-join it also needs the right to list the Variables of the namespace of node scaling. What the token may not read is unknown. For the moment of a request the token is in a private file on a server.

With `--limit`, the lines of the nodes and of their certificates are those of the selected nodes, and only these and the servers are read. All other lines are about the whole cluster, so they are there too and count for the exit code.

A value of `--limit` is the hostname or the host of a node, or a list such as `role=client,datacenter=dc2` that must fit as a whole. Its keys are role (master or client), datacenter and `node_pool`. The flag can be repeated, and the nodes of all values count. A value that fits no node is an error.

Exit codes:

```text
0  all is well, or only unknown
1  the command failed
2  a line has the level warn or error; also a command line that status cannot use,
   which prints an error
```

An interrupt prints what was read until then and ends with 130.

With `-o` json an error has a document too, which has the key error.

```sh
norca-deployer status [flags]
```

| Flag | Description |
| --- | --- |
| `--limit <string>` | Read only the selected nodes and the servers: a hostname or host, or `role=`, `datacenter=` and `node_pool=` (repeatable) |
| `-o, --output <string>` | Output format: text or json. Default: `text` |
| `--token-file <string>` | File with the ACL token for the requests to the servers (default: `NORCA_TOKEN`, then the stored management token) |

## validate

Checks the syntax and the logical constraints of the plan, and prints warnings. It also shows which nodes the blocks libvirt, vm and storage select. It connects to nothing. What only a node can tell, such as its operating system, is checked by plan and apply.

```sh
norca-deployer validate [flags]
```

| Flag | Description |
| --- | --- |
| `-o, --output <string>` | Output format: text or json. Default: `text` |

## version

Print Norca Deployer version.

```sh
norca-deployer version [flags]
```

## workbook

Manage the objects of a running Norca platform (namespaces, ACL policies, jobs, Variables, secrets, objects, ...) from a workbook: a directory of files, usually a Git repository. The workbook is applied as Rigger stacks.

Its commands are:

- [`workbook apply`](#workbook-apply)
- [`workbook build`](#workbook-build)
- [`workbook cancel`](#workbook-cancel)
- [`workbook connect`](#workbook-connect)
- [`workbook convert`](#workbook-convert)
- [`workbook destroy`](#workbook-destroy)
- [`workbook diff`](#workbook-diff)
- [`workbook fmt`](#workbook-fmt)
- [`workbook graph`](#workbook-graph)
- [`workbook import`](#workbook-import)
- [`workbook init`](#workbook-init)
- [`workbook pause`](#workbook-pause)
- [`workbook plan`](#workbook-plan)
- [`workbook rekey`](#workbook-rekey)
- [`workbook resume`](#workbook-resume)
- [`workbook rollback`](#workbook-rollback)
- [`workbook runs`](#workbook-runs)
- [`workbook status`](#workbook-status)
- [`workbook sync`](#workbook-sync)
- [`workbook test`](#workbook-test)
- [`workbook validate`](#workbook-validate)
- [`workbook watch`](#workbook-watch)

### Flags of the workbook commands

The commands of `workbook` take these flags, or some of them:

| Flag | Description |
| --- | --- |
| `-d, --dir <string>` | The root of the workbook. Default: `cluster-config` |
| `--config <string>` | The startup configuration (default: `NORCA_DEPLOYER_WORKBOOK_CONFIG`, then `./norca-workbook.hcl` if there) |
| `--region <string>` | The region the stacks go to (default: the only region of the startup configuration) |
| `--namespace <strings>` | Only the stacks of these namespace directories (`workbook-ns-<ns>`) |
| `--stack <strings>` | Only these stacks (whole stacks, in the order of the workbook) |
| `--key-file <string>` | The key of the workbook's encrypted values; never the master key of the node plan |
| `--values-dir <string>` | The directory `@path` values are read from |
| `--values-env <strings>` | The environment variables `!env:` values may read (names or patterns) |
| `--deploy-plan <string>` | A node plan of norca-deployer apply: an ACL policy, secret, Variable or stack it has is an error in the workbook |
| `--placement <string>` | Where this process runs: auto, local, proxy or node (default: the placement of the startup configuration) |
| `--proxy <string>` | A proxy block of the startup configuration the API is reached through, or none (default: the placement's) |
| `--server <string>` | Norca HTTP API URL (default: the region's address, `NORCA_ADDR`, then `http://127.0.0.1:4646`) |
| `--norca-token-env <string>` | Environment variable with the Norca ACL token (default: the region's token, then `NORCA_TOKEN`) |
| `--norca-ca-cert <string>` | CA certificate file of the Norca API (default: the region's, then `NORCA_CACERT`) |
| `--norca-insecure-skip-tls-verify` | Do not verify the certificate of the Norca API |

### workbook apply

Plan every stack of the workbook, show the plans, and apply the stacks in order. Nothing is applied when the run is blocked (a delete without its `--prune` flag, a kind outside `limits.kinds` or `--kind`, more changes than `limits.max_changes` without `--yes-really`): exit code 3. The first stack that fails stops the run.

With `PLAN_FILE` (from `workbook plan` `--out`) the plan is made again and must be the saved one: the same workbook, versions and changes, not older than `--max-plan-age`. Then it is applied without asking; else the run is a stale plan (exit code 3). Each stack's apply checks its plan against the saved one again. Give the same `--prune`, `--prune-jobs` and `--prune-data` as `workbook plan` had: others are a usage error (exit code 2).

```sh
norca-deployer workbook apply [PLAN_FILE] [flags]
```

| Flag | Description |
| --- | --- |
| `--adopt` | Take over the objects that exist and no release owns, and the releases another stack or manager owns (this run only) |
| `--allow-mixed-versions` | Apply although the servers of the region run different `major.minor` versions |
| `--format <string>` | The output: text or json. Default: `text` |
| `--full` | Plan every stack, without asking the servers which of them changed since their last apply |
| `--kind <strings>` | Only stacks whose plans change these kinds (kind identifiers and groups); others are blocked |
| `--max-plan-age <duration>` | How old a saved plan may be. Default: `24h0m0s` |
| `--on-failure <string>` | rollback (default: generated stacks applied atomic) or stop (`limits.on_failure`) |
| `--prune` | Allow deletes: a resource a release no longer has, a release the stack no longer has |
| `--prune-data` | Allow the delete of a Variable, a CSI volume, a Consul KV key or the secrets of a deleted namespace, with `--prune` |
| `--prune-jobs` | Allow the delete of a job (it is purged), with `--prune` |
| `--replan` | With `PLAN_FILE`: show the plan made now against the saved one, apply nothing |
| `--rollback-scope <string>` | release (default) or run: also roll back what the run applied before a failure (`limits.rollback_scope`) |
| `--test` | Run the release tests after each stack's operation (as `limits.test` = "after-apply") |
| `--yes` | Apply without asking |
| `--yes-really` | Apply a run of more changes than `limits.max_changes` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook build

Write the stacks a workbook is applied as to a directory, one subdirectory per stack. The resolved values of secret items are not written: they go only with the request to the servers.

```sh
norca-deployer workbook build [flags]
```

| Flag | Description |
| --- | --- |
| `--out <string>` | The directory the stacks are written to (required) |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--region`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook cancel

Cancel the running operation of each stack of the workbook (narrow with `--stack` or `--namespace`). The servers stop an operation before its next release; what it applied stays, a release in progress finishes or is restored as it would be.

```sh
norca-deployer workbook cancel [flags]
```

The command takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook connect

How this process reaches the regions: placement, proxies, probes.

Its commands are:

- [`workbook connect test`](#workbook-connect-test)

### workbook connect test

Probe each region of the startup configuration (or `--region`) through its placement: the name of the endpoint's certificate (with the fix when it does not fit), the identity of the endpoint (its region; for placement node, that the local agent is a client), a blocking query held past the `idle_timeout` of the proxy (20s when it is not known; `--wait`), and the heartbeat of the event stream, which a buffering proxy swallows. Nothing is written to the cluster. The results go into `placement.json` in the cache directory of the user, and `workbook status` shows them. A probe that failed makes the command exit with 1.

```sh
norca-deployer workbook connect test [flags]
```

| Flag | Description |
| --- | --- |
| `--format <string>` | The output: text or json. Default: `text` |
| `--no-cache` | Do not write `placement.json` |
| `--region <string>` | Only this region (default: every region of the startup configuration) |
| `--wait <duration>` | How long the blocking query is held (default: the proxy's `idle_timeout` plus 5s, else 20s) |

The command also takes `--config`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook convert

Rewrite the manifest of the workbook (`workbook.hcl` or `workbook.yaml`) in the other format (design §4). Only the manifest is rewritten, never a native Norca file. The keys and values are kept; comments are not, and a warning says so.

`--to-version` names the format version to convert to; this program knows one (`norca.io/workbook/v1alpha1`), so there is nothing to convert yet.

```sh
norca-deployer workbook convert [flags]
```

| Flag | Description |
| --- | --- |
| `--to <string>` | hcl or yaml |
| `--to-version <string>` | The format version to convert the manifest to |

The command also takes `--dir` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook destroy

Uninstall every release one stack owns, through the servers' stack destroy. It is never part of a plan, an apply or a watcher: name the stack with `--stack`. A stack whose directory is gone can be destroyed too: a generated stack `workbook-ns-<ns>` by its name, a written one with `--stack-namespace`. Without `--yes` it shows the releases and asks.

```sh
norca-deployer workbook destroy --stack S [flags]
```

| Flag | Description |
| --- | --- |
| `--stack-namespace <string>` | The namespace of a written stack whose directory is gone |
| `--yes` | Destroy without asking |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook diff

Show what changed in the cluster since the releases of the workbook's stacks were applied (drift only; `workbook plan` shows what an apply would change). With `--detailed-exitcode`: 0 no drift, 2 drift.

```sh
norca-deployer workbook diff [flags]
```

| Flag | Description |
| --- | --- |
| `--detailed-exitcode` | Exit with 2 when a release drifted |
| `--format <string>` | The output: text or json. Default: `text` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook fmt

Format every HCL file of the workbook (the manifest, the native Norca files, the secret manifests, the written stacks and modules) in the canonical layout of HCL: indentation, aligned equals signs, spacing. Only whitespace changes; a file with a syntax error is named and left alone (exit code 1). Hidden files and directories are skipped.

`--check` writes nothing and exits with 2 when a file would change (for CI).

```sh
norca-deployer workbook fmt [flags]
```

| Flag | Description |
| --- | --- |
| `--check` | Write nothing; exit with 2 when a file would change |

The command also takes `--dir` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook graph

Show the order in which the stacks of the workbook are applied and, per written stack, which releases wait for which (`depends_on` and `module.<name>` references). Read from the files, without a cluster. `--format` text, dot (Graphviz) or mermaid (for a pull request).

```sh
norca-deployer workbook graph [flags]
```

| Flag | Description |
| --- | --- |
| `--format <string>` | The output: text, dot or mermaid. Default: `text` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--region`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook import

Read the live objects of the region and write them as the plain files of the workbook (`-d`): namespaces, quotas, node pools, ACL policies, roles, auth methods and binding rules, admin network policies, network policies, service intentions, admission policies, object kinds, CSI volumes, external services and objects from the API, jobs from the HCL source the servers keep of them. The client secret of an auth method is never written: its file reads it from the environment variable `NORCA_AUTH_<METHOD>_CLIENT_SECRET`; nor are the secrets of a volume, read from `NORCA_VOLUME_<NAMESPACE>_<ID>_<KEY>`. Variables only with `--kind` variable: their items are written in plain text. The scheduler and autopilot configuration only with `--kind` scheduler-config or autopilot-config: every field is written, so the workbook then owns them all. The keys of the built-in Consul KV only with `--kind` kv-entry, from the key space `--kv-namespace`, `--kv-path` and `--kv-backend` (defaults default, `consul/kv`, auto): a file below `kv/` per key and `kv/_kv.hcl` with a sync prefix per first segment. An object a release owns is of its stack and is left out, so are the default namespace, the object kinds of Norca and its operators (`norca.io`, `*.norca.io`) and their objects, objects a controller manages (managed by, owners) and names a resource file can't have; a file that exists is not overwritten. The first `workbook apply` then takes the objects over: a release takes an object no release owns as it is. `workbook plan` right after an import should show no change to them.

```sh
norca-deployer workbook import [flags]
```

| Flag | Description |
| --- | --- |
| `-d, --dir <string>` | The root of the workbook the files are written to. Default: `cluster-config` |
| `--kind <strings>` | Only these kinds (kind identifiers and groups); variable, scheduler-config, autopilot-config and kv-entry only when named |
| `--kv-backend <string>` | The backend of the Consul KV key space `--kind` kv-entry imports: auto, bus or variables. Default: `auto` |
| `--kv-namespace <string>` | The namespace of the Consul KV key space `--kind` kv-entry imports. Default: `default` |
| `--kv-path <string>` | The Variables path of the Consul KV key space `--kind` kv-entry imports. Default: `consul/kv` |
| `--region <string>` | The region whose objects are imported (default: the only region of the startup configuration) |

The command also takes `--config`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook init

Write the skeleton of a new workbook: `workbook.hcl`, README.md, a `.gitattributes` that keeps Git from converting the line endings of values, and a `.gitignore` for credentials. A commented startup configuration is written to `--config` (default `./norca-workbook.hcl`) with mode 0600 unless it exists; it holds credentials and stays out of Git. A directory that has a workbook is refused.

```sh
norca-deployer workbook init [flags]
```

| Flag | Description |
| --- | --- |
| `--config <string>` | Where the startup configuration template is written. Default: `norca-workbook.hcl` |
| `-d, --dir <string>` | The root of the new workbook. Default: `cluster-config` |
| `--name <string>` | The name of the workbook (default: the name of its directory) |

### workbook pause

Stop the applies of `workbook watch`; it keeps watching.

```sh
norca-deployer workbook pause [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running `workbook watch` (host:port, :port or a URL); without it the status is read from the cluster |
| `--api-token-env <string>` | Environment variable with the token of the watcher's API. Default: `NORCA_WORKBOOK_API_TOKEN` |
| `--config <string>` | The startup configuration: its watch block names the binding whose status in the cluster is changed; its region block reaches the API (with `--object` too) |
| `--object <string>` | A Binding object of the operator norca-gitops as `<namespace>/<name>`, instead of a binding of the plan or a watcher |
| `--reason <string>` | Why the watcher is paused, for the status |
| `--region <string>` | The region whose block of the startup configuration reaches the API, with `--object` (default: its only region) |

The command also takes `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook plan

Show what an apply of the workbook would change: the servers' plan of every stack, and what a guard would block. Exit codes: 0 the plan was made; with `--detailed-exitcode` 0 nothing to change, 2 changes pending, 3 the run is blocked; 1 an error.

```sh
norca-deployer workbook plan [flags]
```

| Flag | Description |
| --- | --- |
| `--detailed-exitcode` | Exit with 2 when there are changes and 3 when the run is blocked |
| `--format <string>` | The output: text or json. Default: `text` |
| `--full` | Plan every stack, without asking the servers which of them changed since their last apply |
| `--kind <strings>` | Only stacks whose plans change these kinds (kind identifiers and groups); others are blocked |
| `--on-failure <string>` | rollback (default: generated stacks applied atomic) or stop (`limits.on_failure`) |
| `--out <string>` | Save the plan to this file, for `workbook apply` FILE |
| `--prune` | Allow deletes: a resource a release no longer has, a release the stack no longer has |
| `--prune-data` | Allow the delete of a Variable, a CSI volume, a Consul KV key or the secrets of a deleted namespace, with `--prune` |
| `--prune-jobs` | Allow the delete of a job (it is purged), with `--prune` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook rekey

Encrypt every `!enc:` value of the workbook's files (HCL, YAML, JSON) again with a new key (design §9): each is decrypted with the old key and encrypted with the new one in place; the rest of each file stays as it is, so the result is an ordinary commit. All or nothing: a value the old key does not open stops the command before any file is written. Then point `values.key_file` of the startup configuration at the new key.

The keys are the workbook's own (`values.key_file`), never the master key of the node plan.

```sh
norca-deployer workbook rekey [flags]
```

| Flag | Description |
| --- | --- |
| `--dry-run` | Write nothing; count the values |
| `--new-key-env <string>` | The environment variable with the new key |
| `--new-key-file <string>` | The file of the new key |
| `--old-key-env <string>` | The environment variable with the old key |
| `--old-key-file <string>` | The file of the old key |

The command also takes `--dir` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook resume

Let a paused or Degraded `workbook watch` apply again.

```sh
norca-deployer workbook resume [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running `workbook watch` (host:port, :port or a URL); without it the status is read from the cluster |
| `--api-token-env <string>` | Environment variable with the token of the watcher's API. Default: `NORCA_WORKBOOK_API_TOKEN` |
| `--config <string>` | The startup configuration: its watch block names the binding whose status in the cluster is changed; its region block reaches the API (with `--object` too) |
| `--object <string>` | A Binding object of the operator norca-gitops as `<namespace>/<name>`, instead of a binding of the plan or a watcher |
| `--region <string>` | The region whose block of the startup configuration reaches the API, with `--object` (default: its only region) |

The command also takes `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook rollback

Re-apply an earlier revision of each release of one stack, or of one release with `--release`: the revision before the deployed one, or `--revision` N. The release then differs from the workbook until the workbook is changed too (git revert and `workbook apply`), and the next plan shows it. Without `--yes` it asks.

```sh
norca-deployer workbook rollback --stack S [--release R] [--revision N] [flags]
```

| Flag | Description |
| --- | --- |
| `--release <string>` | Only this release of the stack |
| `--revision <uint>` | The revision to re-apply (default: the one before the deployed one) |
| `--yes` | Roll back without asking |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook runs

List the operations of the workbook's stacks, the newest first.

```sh
norca-deployer workbook runs [flags]
```

| Flag | Description |
| --- | --- |
| `--format <string>` | The output: text or json. Default: `text` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook status

Show what the servers hold for each stack of the workbook: the releases it owns, their revision, status and drift, the stack's last operation, and the releases of generated stacks the workbook no longer has (an apply with `--prune` uninstalls them). Nothing is changed. With `--addr`, the state of a running `workbook watch`.

```sh
norca-deployer workbook status [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running `workbook watch` (host:port, :port or a URL); without it the status is read from the cluster |
| `--api-token-env <string>` | Environment variable with the token of the watcher's API. Default: `NORCA_WORKBOOK_API_TOKEN` |
| `--format <string>` | The output: text or json. Default: `text` |
| `--object <string>` | A Binding object of the operator norca-gitops as `<namespace>/<name>`, instead of a binding of the plan or a watcher |
| `--versions` | Also show the versions of the servers against the requires block of the workbook |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook sync

Have the running `workbook watch` run now, as a push would. It runs a Degraded binding and a failed commit before its retry; a paused watcher does not run (`workbook resume` first). It runs the branch or ref that the watch block names. When the watch follows a tag or another branch that was pushed, use `workbook resume` to run a failed version of it again.

With `--object` the Binding object of a workbook (in norca-system) gets a new `sync_request`, which the operator norca-gitops serves; the API is reached as the other workbook commands reach it, through the region block of the startup configuration (`--config`, `--region`) and its placement.

```sh
norca-deployer workbook sync [flags]
```

| Flag | Description |
| --- | --- |
| `--addr <string>` | Address of the running `workbook watch` (host:port, :port or a URL). Default: `:9096` |
| `--api-token-env <string>` | Environment variable with the token of the watcher's API. Default: `NORCA_WORKBOOK_API_TOKEN` |
| `--config <string>` | The startup configuration whose region block reaches the API, with `--object` (default: `NORCA_DEPLOYER_WORKBOOK_CONFIG`, then `./norca-workbook.hcl` if there) |
| `--object <string>` | A Binding object of the operator norca-gitops as `<namespace>/<name>`, instead of a binding of the plan or a watcher |
| `--region <string>` | The region whose block of the startup configuration reaches the API, with `--object` (default: its only region) |

The command also takes `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook test

Run the test hooks of every release the stacks of the workbook own, and show the result of each. A release without test hooks passes. Exit code 1 when a test failed.

```sh
norca-deployer workbook test [flags]
```

| Flag | Description |
| --- | --- |
| `--format <string>` | The output: text or json. Default: `text` |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--namespace`, `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--proxy`, `--region`, `--server`, `--stack`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook validate

Check a workbook without a cluster: the paths and names, the manifest, the kinds, the reserved names, the written stacks and their modules, the value forms (with the key, directory and variables of the startup configuration), and the syntax of every HCL file of the stacks it builds. With `--rigger` each built stack is also evaluated as rigger stack validate evaluates it, with the Rigger library of this program; its sources are fetched, and its jobs are not decoded (their decoder is Norca's). The servers' plan (`workbook plan`) checks the rest. With `--changed-since` REF it also lists the files changed since a Git ref and the stacks and kinds they change, for the review of a pull request.

```sh
norca-deployer workbook validate [flags]
```

| Flag | Description |
| --- | --- |
| `--changed-since <string>` | List the files changed since this Git ref and the stacks and kinds they change |
| `--format <string>` | The output: text or json. Default: `text` |
| `--rigger` | Also evaluate each built stack as rigger stack validate does |

The command also takes `--config`, `--deploy-plan`, `--dir`, `--key-file`, `--region`, `--values-dir`, `--values-env` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).

### workbook watch

Run the watcher of a workbook: the workbook binding of the watch block of the startup configuration is polled and triggered by webhooks, and each new commit is planned and applied in the order of the workbook, as the policy of the binding allows. Drift is checked, and healed for the kinds the policy names.

The watcher never applies, heals or prunes its own job (`watch.self`, or the job of the task environment when it runs as a Norca job).

API (token from `api_token_env`, default `NORCA_WORKBOOK_API_TOKEN`; without one, loopback only):

```text
POST /v1/workbook/webhook   GET /healthz   GET /v1/workbook/status|runs|logs|drift
POST /v1/workbook/sync|pause|resume   GET /metrics
```

```sh
norca-deployer workbook watch [flags]
```

| Flag | Description |
| --- | --- |
| `--allow-local-sources` | Take sources of the stacks that are a `file://` URL, a local path or `dir://`: repositories and directories on the daemon's machine, which everyone who can push to a binding may then read (off: such a source is refused) |
| `--config <string>` | The startup configuration with the watch block (default: `NORCA_DEPLOYER_WORKBOOK_CONFIG`, then `./norca-workbook.hcl`) |
| `--listen <string>` | Listen address of the API (default: `watch.listen`, then :9096) |
| `--mode <string>` | apply or plan-only: wins over the policy's mode (plan-only for a first run) |
| `--no-poll` | Do not poll the Git host: run on webhooks only |
| `--proxy <string>` | A proxy block of the startup configuration the API is reached through, or none |
| `--region <string>` | The region of the endpoint (default: the binding's region, else the only region of the startup configuration) |
| `--use-login-credentials` | Fetch the sources of the stacks also with the credentials of rigger login and the ssh agent of the person who runs the daemon (risk: a run started by a webhook reads every repository that person may read) |

The command also takes `--norca-ca-cert`, `--norca-insecure-skip-tls-verify`, `--norca-token-env`, `--placement`, `--server` ([Flags of the workbook commands](#flags-of-the-workbook-commands)).
