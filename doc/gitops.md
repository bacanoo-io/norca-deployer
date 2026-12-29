# GitOps

`norca-deployer` applies [Rigger](rigger.md) stacks straight from Git repositories: once with `gitops run`, on
every `apply`, and on every push with the `gitops daemon` webhook listener. Repositories are read into memory
and never stored on disk.

## How a stack reaches the cluster

A binding ties one stack directory of a repository to a namespace and a region. A run of a binding:

1. fetches the directory into memory, through the archive API of the provider or, failing that, with an
   in-memory clone,
2. checks the [signature](#signed-commits-and-tags) of the commit or tag, when the binding has a `verify` block;
   without one, a run that applies or that nobody started by hand first asks the servers whether they evaluate
   stacks in a process of their own ([below](#unsigned-stacks)),
3. packs the stack as `norca rigger stack apply` packs it (see [Rigger stacks](rigger.md#how-the-stack-is-applied))
   and [asks the servers](#only-the-stacks-that-changed) whether it changed since their last apply: a stack
   that did not is not sent, and is **in sync**,
4. sends the package to the servers with `PUT /v1/rigger/stack/plan`. The servers evaluate the stack and
   answer what an apply would do to each release,
5. stops when the plan has nothing to do (the stack is **in sync**), or when the binding
   [only plans](#policy),
6. otherwise starts the apply with `PUT /v1/rigger/stack/apply`. The servers run it as an operation (an object
   of the kind `rigger.norca.io/Operation`); the run passes on the log of the operation and waits for its end.

- `stack.hcl` must be at the root of the `subpath`. The package holds that directory, the stack's own modules and
  parts, and every module and part of a source its lock file pins (a registry, Git, OCI), fetched by the deployer.
  The stack's own modules may be outside the `subpath` (`source = "../../modules/db"`), anywhere in the
  repository: the run fetches the directories they are in at the commit of the stack, within the limits below,
  and packs the stack from the root of the repository, the package `norca rigger stack apply` sends from a
  checkout. The servers fetch nothing for it, but they check each source against the registries they have synced
  (see [Rigger stacks](rigger.md#modules-of-a-registry)).
- **The credentials of the binding go to its own origin only.** Its token or password, `ca_cert_pem` and
  `insecure_skip_verify` are used for the sources with the scheme, host and port of the binding's repository:
  over https, and over http only when the binding's repository is http. Its SSH key goes to the ssh sources on
  the same host and port; its passphrase only opens the key. Any other source is read without them:
  anonymously, and verified against the CAs of the system. A run of the CLI (`gitops run`) also takes the
  credentials the rigger program has, for a source the binding gives none for (`RIGGER_GIT_*`, `RIGGER_OCI_*`,
  then those of `rigger login`, and the ssh agent; see [Rigger stacks](rigger.md#how-the-stack-is-applied)).
  `gitops daemon` and `workbook watch` run unattended and take only `RIGGER_GIT_*` and `RIGGER_OCI_*`, unless
  `--use-login-credentials` adds those of `rigger login` and the ssh agent: a run a webhook starts may then read
  every repository the person who runs the daemon may read. The operator in the cluster takes none of them, and
  reads a source on its node (`file://`, a local path) only with `-allow-file-urls`.
- The sources stay in a cache between runs, so a run asks each repository only whether it changed: the CLI's
  in the cache directory of the user (`norca-deployer/rigger`), the operator's in its data directory
  (`-data-dir`). A run packs each stack once, for its plan, its apply and its status.
- Files and directories whose name starts with a dot (`.env`, `.rigger/`) are not sent.

### Only the stacks that changed

Before a run sends its stacks, it asks the servers in one request (`POST /v1/rigger/stack/check`) which of them
changed since the servers last applied them in full. For each stack the request holds its namespace, its name,
the digest of its package and the hash of its values; nothing is rendered. A stack the servers answer
`unchanged` is not sent: the run shows it as `unchanged (not sent)` and it is in sync, as a stack whose plan has
nothing to do. The servers have a stack sent, with a reason the run shows, when they have no record of an apply
of it, when its package or its values changed, when they evaluate stacks otherwise since (a new version, other
settings), when its last apply did not do all it planned (it failed, still runs, or kept a release to remove
without `prune`), or when something that apply put in place is gone or changed (a release uninstalled, rolled
back or taken over, a secret written).

- A workbook run asks once for all its stacks, a stack binding once for its stack; a check holds at most 1000
  stacks, so a larger run sends several.
- A stack whose last apply kept a release because `prune` was off is sent on every run until an apply with
  `prune` removes the release; without `prune` it stays in sync, and its outcome gives the reason it was sent.
- A stack the token may not plan is answered as one to send, with no reason: its plan then fails as before, with
  the error of the servers.
- A release whose resources drifted is no change to the check: [drift](#status-retries-and-pause) and its heal
  see it, and a heal asks nothing.
- A published stack is always sent: the servers fetch it themselves.
- Servers without the check (HTTP 404) have every stack sent, with one warning per run: `the servers cannot
  check stacks; every stack is sent`. A check that fails otherwise has the stacks sent too, with a warning that
  names the failure.
- `--full` (`gitops run`, `workbook plan`, `workbook apply`) and the policy option `full = true` send every stack
  without asking.
- A stack directory can have 4096 files and 64 MiB at most, and 16 MiB compressed.
- The `rigger` block of the stack names its namespace and its region. The `namespace` and the `region` of the
  binding are where the request is sent, and must be the same: the servers refuse a stack of another namespace
  or region. A stack without a region is of the region of the servers it is sent to, so one stack serves every
  region (see [One repository for several regions](#one-repository-for-several-regions)).
- The servers compare the stack with the releases of the cluster, so "in sync" does not depend on the machine
  that runs the deployer, and the deployer keeps no state of a binding.
- The ACL token needs object `write` on `rigger.norca.io/Release` in the namespace, and object `read` on
  `rigger.norca.io/Operation` to follow the operation. A stack with modules of a registry also needs object
  `read` on `rigger.norca.io/Registry`.
- A binding that only plans (`mode = "plan-only"`) needs object `read` on `rigger.norca.io/Release`
  instead of `write`, and the right to read what the plan compares: `read-job` for jobs, `read` on the paths
  of Variables, `read-secret` for the stack's secrets and generated values (the
  [permissions of Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/permissions/#what-each-operation-needs)).
  Such a token can't apply.
- A binding without a `verify` block that applies, or that a webhook or the poll runs, also asks
  `GET /v1/rigger/info`, which needs object `read` on `rigger.norca.io/Release` in the namespace.

**Where a stack came from** is recorded by the servers: the operation has the repository (without credentials),
the branch or tag, the commit and, when the signature was checked, who signed; the releases of the stack's own
modules have the commit.

**How a run ends:**

| The operation ends | The run |
| --- | --- |
| `Succeeded` | succeeds |
| `Failed`, `Cancelled` | fails, with the error of the operation |
| `Interrupted` (the leader of the servers changed) | applies again at once, three operations at most; the releases already done come back unchanged, and count as changed by the run (their tests, approval gates and the applied commit), also when nothing is left to do |

- **One operation of a stack runs at a time.** While another one runs (the servers answer 409 and name it) the
  run waits, plans again every 5 seconds, and fails after 10 minutes; the commit is good, so the next poll tries it
  again (it does not wait for a new commit).
- A stack with a module of a registry that the servers have never synced is refused, and the run fails at once:
  sync the registry first (`norca rigger registry sync <name>`), or name it in `sync_registries` of the binding.
- A read of the log that fails is tried again after 2 seconds: a change of leader fails some. The tenth read
  in a row that fails ends the run.
- The records of the log below `INFO` are not passed on. The servers keep the full log:
  `norca rigger operation follow <name>`.
- The wait for the end of an operation has no time limit of its own. Stopping the deployer leaves a running
  operation running; `norca rigger operation cancel <name>` stops it.
- A release that another stack owns or another tool applied, or an object that exists and no release owns, is not
  taken over: the run fails and names it, with the servers' reason (`gitops run --adopt` takes it over for one run).

## A published stack

A binding with `source` instead of a repository applies a stack published in a registry: the servers fetch it
and check its signatures against the trusted keys of the registry, so the binding needs no `verify` block, even in
mode `apply`.

```hcl
binding "data" {
  namespace       = "data"
  source          = "acme/data-platform"   # <namespace>/<name> in the global registry
  version         = "~> 1.2"               # a constraint; default: the newest
  # registry      = "acme"                 # another registry the servers synced: source is then <name>
  sync_registries = ["global"]             # the poll syncs the registry to see new versions
  values          = { tier = "prod" }
  policy {
    mode          = "apply"
    poll_interval = "5m"
  }
}
```

- **What a run applies.** The deployer asks the servers which version the constraint names (the newest that
  meets it in the registry as last synced, `GET /v1/rigger/registry/<registry>/stack`) and sends the source with
  that exact version; plan and apply agree on it. The version takes the place of the commit in the status, the
  log and the notifications.
- **New versions.** The poll resolves the constraint and runs a version the binding has not applied. The servers
  sync no registry by themselves: with the registry in `sync_registries` the poll syncs it first (the token then
  needs to sync registries); without, a new version is seen after someone syncs it (`norca rigger registry sync`).
- A published stack has no webhook, no `verify` block, no `values_files` and no `workbook`; `values` give its
  variables. `gitops rollback` takes a version for `--commit`, and by default the version applied before.

## Configuration

Bindings are under `rigger.gitops` or a top-level `gitops`, in YAML or HCL. Nothing runs without
`enabled = true`. A `rigger` section may hold bindings only, without a stack of the plan.

```hcl
rigger {
  gitops {
    enabled           = true
    log_buffer_size   = 500
    debounce_duration = "5s"

    binding "platform" {
      namespace = "platform"
      region    = "eu-1"

      forgejo {
        url         = "https://forgejo.internal/acme/platform-env.git"
        branch      = "main"
        subpath     = "stacks/platform"
        auth_secret = "!enc:v1:aes-gcm:..."
        ca_cert_pem = "!file:certs/internal-ca.pem"
      }

      verify {
        public_keys = ["!file:keys/ops.asc"]
      }

      webhook {
        secret_key      = "!enc:v1:aes-gcm:..."
        events          = ["push"]
        filter_branches = ["main"]
      }

      policy {
        mode  = "apply"
        prune = false
      }

      values = {
        replicas = 5
      }
    }
  }
}
```

| Setting of a binding | |
| --- | --- |
| `namespace`, `region` | Where the stack is sent: those of the `rigger` block of its `stack.hcl`. Without them the `default` namespace, and the region of the server that is asked. A `region` is a check: a run, and `gitops destroy`, whose `region` is not the region of the servers it reaches is refused before anything is fetched or changed, since every region is its own cluster ([Multi-region](multi-region.md)). `validate` warns of a binding of the plan whose `region` is not `metadata.region`. |
| `values` | Values of the variables of the stack. `!enc:` values are decrypted; the generated forms (`!generate:`, `!nkey-seed:`, `!nkey-public:`) are the values `apply` made, which `gitops run` and the daemon read from the state directory of the plan and never make: before the first `apply` such a binding fails with "run apply first" ([Secrets and policies](secrets-and-policies.md)). |
| `forgejo`, `gitea`, `github`, `gitlab` | The repository; exactly one of them. |
| `provider` | The provider, when it is not the name of the repository block: `forgejo`, `gitea`, `github` or `gitlab`. It decides the forge API the binding uses: the archive API of a fetch, the status, and the webhook signature the binding takes (a push signed by another provider is refused; Forgejo and Gitea signatures fit a binding of either). Any provider goes with any repository block: the block only gives the URL, the credentials and the other repository settings (the `api_url` of a `github` or `gitlab` block and the `project_path` of a `gitlab` block are read from those blocks only). Rarely needed: a Gitea server described in a `forgejo` block, for example. |
| `verify` | The keys a commit or tag must be signed with; see [below](#signed-commits-and-tags). |
| `webhook` | The pushes that run the binding in the [daemon](#gitops-daemon). |
| `policy` | What a run does; see [below](#policy). |

A stack names its releases, and sets `atomic` and `max_history` for each module, in its `stack.hcl`: a binding
has no key for them. A key that a binding or its `policy` does not have is refused.

The repository block has:

| Setting | |
| --- | --- |
| `url` | Repository URL, http(s) or SSH. Required. |
| `branch`, `ref` | What to fetch: a branch, or any revision; not both. Without `branch`, `ref` or a tag the binding follows `main`, on every path (the fetch, the poll, the webhook filter), whatever the default branch of the repository is; a repository without `main` is an error that says to set `branch`. A `ref` is a full reference name, a branch or a tag, in this order, and a commit only as a whole 40-digit ID: `ref = "2024"` is the tag or branch `2024`, never a commit whose ID starts so. A binding pinned with `ref` takes no `webhook.filter_branches`. |
| `subpath` | The directory of the stack. Symbolic links in it are skipped, whether the stack is cloned or read from an archive. `${region}` in it is the region of the run, as in `values_files`: `stacks/regions/${region}` fetches `stacks/regions/eu` in region `eu` ([one repository for several regions](#one-repository-for-several-regions)). |
| `auth_secret` | Token of the provider. |
| `ssh_private_key`, `known_hosts` | Deploy key of an SSH URL. Without `known_hosts`, those of the user apply; with it, no known_hosts file of the machine is read, and the client asks for the key types the lines have. Hashed hosts (`ssh-keyscan -H`) are found, a key under `@revoked` is refused, and a `@cert-authority` line trusts no host key (host certificates are not taken). |
| `ca_cert_pem`, `insecure_skip_verify` | TLS of the provider. |
| `api_url` (`github`, `gitlab`) | API of a GitHub Enterprise Server, by default `https://<host>/api/v3`; of a GitLab, by default `https://<host>/api/v4`. A Forgejo or Gitea under a path prefix (`https://<host>/forgejo/<owner>/<repo>.git`) has its API found under the prefix. When the archive API fails, the repository is cloned and the run says why. |
| `project_path` (`gitlab`) | Project, if it differs from the path of the URL. |

`!enc:` values are decrypted with the master key, and a value that can't be is an error. `!file:` reads a file
relative to the plan, for `ca_cert_pem`, `ssh_private_key`, `known_hosts`, `auth_secret` and `secret_key`. The
line break at the end of an `auth_secret` or `secret_key` file is not part of the secret. The generated forms
(`!generate:`, `!nkey-seed:`, `!nkey-public:`) are refused in these secrets and in `verify.public_keys`: `apply` makes
them for `values` only.

## Policy

```hcl
policy {
  mode          = "plan-only"   # apply (default) | plan-only
  prune         = true          # default false
  prune_data    = false         # true: also delete the secrets of a namespace that is deleted
  full          = false         # true: send every stack, without asking the servers which changed
  poll_interval = "60s"         # default 60s, at least 10s; "off" polls never
  max_failures  = 3             # failed runs in a row before the binding is Degraded; 0 never
  drift         = "report"      # report (default) | heal: set drifted releases back to their deployed revision
  drift_interval = "5m"         # default 5m, at least 1m; "off" never
  window        = "Mon-Fri 07:00-19:00 Europe/Budapest"   # optional change window
}
```

- `mode = "apply"` has the servers apply the stack. `mode = "plan-only"` stops after the plan and logs it: the
  releases to install, upgrade and remove, the secrets and the generated values.
- `prune = true` uninstalls the releases the stack owns and no longer has. Without it they stay, and the plan
  says so; a stack that differs from the cluster only by such releases is in sync.
- `prune_data = true`, with `prune`, lets a run delete data. When an apply would delete a namespace that has secrets
  or secret engines, the plan says how many of each go, and without `prune_data` the run fails at the plan, before
  anything is applied, and names the namespaces. With it they are deleted with the namespace and can't be restored.
  For a workbook binding it is `--prune-data` of `workbook apply`: it also allows the deletes of Variables, CSI
  volumes and Consul KV keys.
- `full = true` sends every stack of a run to the servers, which plan it, instead of only those that changed
  since their last apply ([only the stacks that changed](#only-the-stacks-that-changed)).

### Unsigned stacks

**A binding with `mode = "apply"`, and a `plan-only` binding that a webhook or the poll runs, need a `verify`
block unless the servers evaluate stacks in a process of their own.** Servers that evaluate the code of a stack in
their own process, to plan it as to apply it, end when a stack exhausts their memory or overflows its call stack,
and running every push would put that within reach of everyone who can push: they are sent only what a signed
commit or tag vouches for. Norca servers that evaluate the modules and stacks of Rigger in a child process with
memory and time limits lose only that process, and are sent an unsigned stack too.

- Validation can't know the servers: `validate` takes such a binding and warns of the rule ("... checked when the
  binding runs"). A run asks the servers of the region `GET /v1/rigger/info`, with the token and the namespace of
  the stack, before it sends the stack, and sends it only when they report the evaluation mode `process`.
- Servers without that endpoint (Norca before the evaluation in a process of their own: HTTP 404), another mode, or
  a question that fails (no answer, no right to read releases in the namespace) refuse the run, with the reason;
  nothing is sent. The daemon records the reason as the last error of the binding, which fails as any run does.
- The servers of a region are asked once per run: `apply` asks once for all its bindings, a workbook binding once
  for all its stacks, the daemon once per run of a binding.
- A run by hand of a `plan-only` binding (`apply`, `gitops run`, `gitops sync` of the daemon) asks nothing: a
  person chose the commit. A binding with a `verify` block, and a binding of a published stack (its registry signs
  it), ask nothing either.

## Status, retries and pause

The daemon keeps the status of each binding in the cluster, in the Variable `gitops/<binding>/status` of the
binding's namespace, so that a restarted daemon (or one on another machine) goes on where the last stopped. Its
token needs `read` and `write` on that Variable path. The status holds the phase (`InSync`, `OutOfSync` after a
plan-only run with changes, `Applying`, `Failed`, `Degraded`, `AwaitingApproval`), the last commit seen, applied and
good, the last operation, the last error and the failures in a row.

- **Poll.** Next to the webhook the daemon asks the Git host for the head of the binding's branch or tag every
  `poll_interval` (with a jitter), the way `git ls-remote` does, with the credentials of the binding. A head that
  is not the good commit starts a run, as a push would; a lost webhook is caught up this way. A binding whose
  `filter_tags` or `filter_branches` deployed another tag or branch is polled on that one (the status keeps it as
  `lastGoodRef`), so the poll never puts the head of the binding's branch in place of a tag the webhook deployed; a
  push to the binding's branch, or `gitops sync`, makes the branch the polled one again. `--no-poll` turns polling
  off for the whole daemon.
- **Retries.** A failure that may pass by itself (the servers or the Git host unreachable, a 5xx or 429 answer, a
  time-out) is retried after 1 minute, doubling up to 30. A stack the servers refuse, a failed operation, a
  signature that does not verify wait for a new commit.
- **Degraded.** After `max_failures` failed runs of a commit in a row the binding is `Degraded`: it keeps being
  watched and stops retrying that commit. A new commit runs, and so does `gitops sync`.
- **Pause.** `gitops pause` stops the runs of a binding, pushes and polls included; it is still watched.
- **Approval.** A job with `gate { approval = true }` does not roll out a submitted version until an operator
  approves its deployment (`norca deployment run <id>`) or rejects it (`norca deployment fail <id>`). An apply that
  ends at such a gate is no failure: the servers record the release as deployed, with the `Ready` condition
  `Unknown` and the reason `AwaitingApproval`, and the binding is `AwaitingApproval`. The commit is applied, not yet
  the good one, and no poll runs it again. The status names the releases and the deployments that wait
  (`Approval:` in `gitops status`, `awaitingApproval` in the JSON). A release that can't be read after its apply
  is read once more, then taken as waiting (without a deployment ID) until the next look reads it: its commit is
  never the good one on a guess. The poll and the drift check look at the releases again: when their deployments
  succeeded the binding is `InSync` and the commit its good one. A rejection (`Rejected:`), or a deployment that a
  newer version of the job replaced, approved or not (`Ready` `False` / `Superseded`, `Replaced:`), leaves it
  `OutOfSync`: its commit is not run again by itself, since a run would submit the same version for approval
  again; a new commit or `gitops sync` submits it. A deployment that fails after the approval fails the run, as a failed apply
  does. No drift is healed while the deployments wait, after a rejection, or while the binding is `Failed` after
  such a failure (a heal would submit the version again), and the tests of `policy.test` skip a release that
  waits. A binding with neither a poll nor a drift check (`poll_interval` and `drift_interval` off) looks again
  only at its next run. A gate can also close after the release was ready, when a scale up of a version at count 0
  or a later evaluation creates the deployment to approve: the servers then read the release `Unknown` /
  `AwaitingApproval` again, and the drift check of an `InSync` binding makes it `AwaitingApproval` (an
  `awaiting-approval` notification, no run, no heal). Before it heals, the drift check reads each drifted release
  once more: one that a rejection (or a newer version, or a failure after the approval) left drifted is taken to
  the approval check instead of being healed.
- **Approval in a workbook.** A workbook binding applies the stacks after a stack whose release waits for approval,
  as the servers apply the releases after it within a stack. The later stacks see the outputs of the submitted
  version even while it waits, and a rejection does not roll them back: they stay as applied, on the outputs of a
  version that never ran. A stack that must not go ahead of an approval goes into a later commit, pushed once the
  deployment is approved.
- **Change window.** With `policy.window` a binding applies only inside the window: a run outside it only plans,
  the status says when the window opens (`Window:` in `gitops status`), and a run when it opens applies the head
  of the branch. `gitops sync` applies outside the window too: a person asked for it. Drift is not healed outside
  the window; the first drift check inside it heals it. A window is one or more spans separated by `;`, each
  `DAYS HH:MM-HH:MM [ZONE]`: `DAYS` is `*` or days and ranges (`Mon-Fri`, `Sat,Sun`, `Fri-Mon`), a span whose end
  is not after its start runs over midnight and belongs to the day it starts on, `24:00` ends a day, and the zone
  is an IANA name (`UTC`, `Europe/Budapest`; the local time of the daemon without one).
- **Freeze.** A file named `freeze` at the root of the stack directory (of the workbook, for a workbook binding) freezes
  the binding while a commit has it: its runs only plan, `gitops sync` included, and no drift is healed. The
  first line of the file is the reason, shown in the log and the status (`Frozen:`). A commit that removes the
  file ends the freeze. It is the way to stop the controller from Git, during an incident or an upgrade, without
  access to the daemon; `gitops pause` is the way without a commit.
- **Drift.** Every `drift_interval` the daemon asks the servers for the drift of the releases the binding's
  stack owns (`GET /v1/release/<name>/drift`). A drift is recorded in the status (`drifted`, with the resources
  and whether they are missing or modified) and logged when it changes. With `drift = "heal"` a binding that
  applies rolls each drifted release back to its deployed revision, once per new drift, which writes its
  resources again. A release whose drift includes the secrets of a CSI volume (`volume`) or the OIDC client
  secret of an auth method (`acl-auth-method`) is not rolled back: no revision holds these secrets, so the
  servers would keep the changed secret and record it as the release's, and the drift would vanish unrestored.
  It stays drifted, and the log and a `drifted` notification say why; only an apply that sends the secrets
  restores them (a workbook binding heals it that way: [Workbook](workbook.md)). A plan-only binding only
  reports. Fields the autoscaler owns are no drift. The token needs `read` on the releases, and `write` on
  them to heal.

```shell
norca-deployer gitops pause platform --reason "database migration"   # writes the status in the cluster
norca-deployer gitops resume platform                                 # also clears the failures of a Degraded binding
norca-deployer gitops sync platform                                   # the running daemon runs it now
norca-deployer gitops status                                          # the configuration and the status of each binding
```

`gitops pause`, `resume` and `status` talk to the cluster (`--server`, `NORCA_ADDR`, `NORCA_TOKEN`); `gitops sync`
talks to the daemon (`--addr`, `POST /v1/gitops/sync/<binding>`, with the token of the daemon API).

A binding with a `workbook {}` block applies a whole workbook of `norca-deployer workbook` instead of one stack: see
[Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon).

## Registries, values files, outputs and cancel

- `sync_registries = ["global"]` has the servers sync these registries before the plan, in that order; a sync
  that fails stops the run. Syncing moves what a registry offers, never the versions of the stack: its lock
  file names them.
- `values_files = ["values/prod.vars.hcl"]` are files of the fetched subpath, merged in their order; `values` of
  the binding win per variable. A values file holds plain values only, no secrets: those belong in the secret
  store or in a `secret` block of the stack.
  - `${region}` in an entry is the region of the run: the binding's `region`, else the region of the servers. The
    servers' region is read (`GET /v1/regions`, which needs no token right) before the fetch, when the binding names
    no region and an entry or the `subpath` names it. No other `${...}` is accepted.
  - An entry that ends in `?` is optional: a missing file is skipped. Without `?` a missing file fails the run.
- After an apply the outputs of the stack are logged, the sensitive ones left out, and an output `next_steps` is
  shown as text, as `rigger` does after an install. The binding status keeps them, up to 16 KiB together (in the
  order of their names): one that does not fit is noted there with its size.
- `gitops cancel <binding>` cancels the running operation of the binding's stack (each stack of a workbook binding);
  the servers stop it before its next release. With `policy.cancel_on_shutdown = true` the daemon does so when it
  stops; by default an operation runs on.

### One repository for several regions

Rigger reads `regions/<region>.vars.hcl` of a stack by itself, without an entry in `values_files`: the servers
apply it below every value of the run. A repository bound in every region needs no `${region}` for that file.
The placeholder is for values files kept outside that convention, or for making the region file a value of the
run, which then wins over the entries before it:

```hcl
# the same binding in the plan of each region
binding "shop" {
  namespace    = "shop"
  # no region: ${region} is the region of the servers of the plan
  values_files = ["values/prod.vars.hcl", "regions/${region}.vars.hcl?"]

  forgejo {
    url     = "https://git.example.com/apps/shop.git"
    branch  = "main"
    subpath = "stack"
  }
}
```

In region `eu`, `regions/eu.vars.hcl` wins over `values/prod.vars.hcl`; a region without a file of its own runs
with `values/prod.vars.hcl` alone. Without the entry, the region file still applies, but below
`values/prod.vars.hcl`.

The region of the servers is read before the repository is fetched: servers that do not answer fail the run there,
and so does a region that is no region name (letters, digits, `_`, `.` and `-`, not first). An entry has no
empty or `..` element and ends with the file, so it names a file below the subpath whatever the region is.

`${region}` in the `subpath` picks a directory per region instead: one binding, the same in the plan of every region,
fetches `stacks/regions/eu` in region `eu` and `stacks/regions/us` in region `us`. A workbook binding does so too,
for a [workbook per region](workbook.md#layers-one-fleet-many-regions) (`subpath = "workbook/regions/${region}"`),
whose stacks are built for the same region. The region is read as for the values files, before the fetch; a subpath
with another `${...}` or a `..` element is refused when the plan is checked. A region that has no directory fails
the run, as a missing subpath does.

## Release tests

`policy.test = "after-apply"` runs, after an applied operation, the tests of every release it installed or upgraded
(`PUT /v1/release/<name>/test`, the `test` hooks of the module); a release without test hooks passes. A failed
test fails the run: it is reported, counts toward `max_failures`, and is not retried on the same commit.
`policy.on_test_failure = "rollback"` then rolls the upgraded releases back to the revision they had before the
run, newest first; a release the run installed stays installed, since removing it is a prune. The default,
`report`, leaves them as they are. A workbook binding has `limits.test` and `limits.on_failure` in its workbook
configuration instead.

## Pending image updates

An image updater (a separate tool, not part of the deployer) opens a pull request when a newer image appears.
The daemon and the updater meet in a marker per image, the Norca Variable `gitops/<binding>/image-updates` in
the namespace of the binding, item `entries`, a JSON list:

```json
[{"image": "registry.example/acme/api", "from": "1.4.2", "to": "1.4.3",
  "pull_request": "https://git.example/acme/env/pulls/7", "proposed": "2026-11-28T10:00:00Z",
  "state": "applying", "failures": 0}]
```

- **The updater** writes `proposed` when it opens the pull request and `applying` when it is merged, removes the
  entry of a pull request closed without a merge, and proposes no version that has an entry.
- **The daemon** looks at the `applying` entries after each run of a binding that applies. When a task of a job of
  the binding's releases runs the image (the same repository, or one ending in `/<image>`) at the new tag and the
  job's latest deployment succeeded (it waits up to 5 minutes for a running one), the entry is deleted, logged
  (phase `IMAGE`) and notified (`image-updated`). An image that does not run yet stays `applying`.
- **A failure** of the operation or of a [release test](#release-tests), or a deployment that failed or did not end,
  marks the entry `failed` and counts it; it is logged and notified (`image-failed`). A run that failed before the
  servers' operation (a fetch, a signature) leaves the entries alone. The updater does not propose a failed version
  again until someone deletes the marker: `gitops images <binding> --delete <image>`.
- `gitops images <binding>` lists the markers with their state, failures and pull request.

## Destroy and rollback

- `gitops destroy <binding>` uninstalls every release the stack of the binding owns (each stack of a workbook binding,
  in reverse order) through the servers' stack destroy, after it listed them and asked (or with `--yes`), and
  pauses the binding, so that the next push or poll does not install it again; `gitops resume` lets it run, and the
  next poll installs the head again (no commit counts as good after a destroy). It is never started by a push, a poll
  or a drift.
- `gitops destroy --object <namespace>/<name>` does the same for a Binding object of the operator
  [norca-gitops](gitops-operator.md#the-cli): the binding and its status are those of the object, and the servers are
  asked with the token of the command (`--norca-token-env`), not with one of the Binding; the token also needs
  `write-status` on the object, which the command checks first. The object is paused in its spec (`paused`,
  `pause_reason`) before anything is uninstalled, as the operator would install the stack again otherwise; the
  command waits until the operator took the pause and runs nothing, and destroys only when the stacks and releases
  are still the ones it listed. The object stays paused when the destroy fails; `gitops resume --object` lets the
  operator install it again. The [steps](gitops-operator.md#the-cli) say what each refusal leaves.
- `gitops rollback <binding>` applies the last good commit of the binding (or `--commit C`): the last applied one
  when a later commit failed (an apply or a test), else the one applied before the last. It is verified as a run
  is, and pauses the binding until a commit other than the head of that moment arrives, so the
  next poll does not apply the head again; `gitops resume` ends the pause at once. A binding whose run only plans
  (mode `plan-only`, a freeze file in the commit) is not rolled back: the command fails and leaves the status alone.
  A rollback of one release is `norca rigger release rollback`, or `workbook rollback` for a workbook.
- `gitops status --releases` lists the releases the stacks of each binding own, with their revision and phase.

## Signed commits and tags

A `verify` block runs a stack only from a commit or tag signed with one of its keys:

```hcl
binding "platform" {
  # ...
  verify {
    public_keys = ["!file:keys/release.asc", "!file:keys/ci.asc"]
    # enabled = false turns the check off and keeps the keys.
  }
}
```

- `public_keys` are armored PGP public keys, inline or with `!file:`. PGP signatures only: commits signed with SSH
  keys or X.509 certificates are refused.
- A branch or commit needs a signed commit. A tag needs a signed annotated tag that points at its commit, or a signed
  commit; so does a `ref` that names a tag, by its name or its full name (`refs/tags/v1`), on every path (the poll,
  the webhook, `gitops sync`, a heal and a rollback).
- Only the fetched commit is checked, not its history: an unsigned ancestor is accepted.
- An archive has no signatures, so a verified binding always clones, which takes longer and more memory.
- A failure stops the run, on `apply`, `gitops run` and in the daemon, where it shows in the logs; a success
  is the `VERIFY` phase of the logs.
- The check runs in the deployer. The servers record who signed as the deployer says and verify nothing of it:
  a token with the right to write releases can send them any stack.

`gitops run` takes `--verify-key-file` (repeatable), and `--no-verify` to skip the check of a binding once: the
run then applies only on servers that evaluate stacks in a process of their own ([unsigned stacks](#unsigned-stacks)),
and `--mode plan-only` plans on any.

## On apply

`apply` runs every binding after the stack of the plan: it fetches the stack, the servers plan
it, and a stack that is not in sync is applied (or, with `plan-only`, its plan is shown). It runs through the
CLI of the first server, which must run Linux.

## gitops run

```shell
norca-deployer gitops run \
  --provider forgejo --url https://forgejo.internal/acme/platform-env.git \
  --branch main --subpath stacks/platform --token-env GIT_TOKEN \
  --verify-key-file keys/ops.asc \
  --namespace platform --var replicas=5
```

Without `--url` it runs a binding of the plan (`--binding`, by default the first), and the flags override it.
With `--url` and without `--provider`, the provider comes from the host of the URL: `github.com` is `github`, a
host with `gitlab` or `gitea` in its name is that one, any other `forgejo`.
`--tag`, `--ref` and `--commit` select other revisions. `--ssh-key-file`, `--known-hosts-file`, `--ca-cert`,
`--insecure-skip-tls-verify` and `--api-url` match the settings above.

- `--mode apply` or `--mode plan-only`, `--prune`, and `--full`, are the [policy](#policy) of the run. A run that applies
  needs `--verify-key-file`, or the `verify` block of its binding, unless the servers evaluate stacks in a process
  of their own ([unsigned stacks](#unsigned-stacks)).
- `--var name=value` gives a variable of the stack as text; the servers convert it to the type of the variable.
- `--adopt` takes over the objects that exist and no release owns and the releases another stack or package manager
  owns, for this run only, of a stack binding and of a workbook binding alike. A binding never does it by itself: a
  push must not take over releases.

The cluster comes from `--server` or `NORCA_ADDR`, its token from `NORCA_TOKEN` (`--norca-token-env`), its CA from
`--norca-ca-cert` or `NORCA_CACERT`. A cluster that verifies its clients (`security.verify_https_client`) takes the
client certificate of `--norca-client-cert` and `--norca-client-key`, or of `NORCA_CLIENT_CERT` and
`NORCA_CLIENT_KEY` (`certs/cli.pem` and `certs/cli-key.pem` of the plan directory, for an operator). The same
flags serve `gitops daemon` and the other `gitops` commands that reach the cluster.

**Region links.** A run of a binding of a plan with `security.region_links` first keeps the link CA of the region,
as `apply` does, but never creates the link root: with the root of `ca_dir` it installs the first intermediate of
the region, or renews it ([Region links](multi-region.md#region-links)), and does the steps of a rotation of the
link root that are due, as `gitops daemon` does ([Rotating the link root](multi-region.md#rotating-the-link-root)). A
plan-only run (`--mode plan-only`, or a binding whose policy is plan-only) only reports an intermediate and the steps
of a rotation that are due, and writes, requests and installs nothing. An
error of this step stops the run before the binding. The token then needs `operator:read`, and `operator:write` when
an intermediate is installed; an encrypted root key needs the master key, only to sign. A root key in the clear is
warned about. A run with `--url` reads no plan and does not do it.

## gitops daemon

The daemon runs where you run it, outside the cluster. The same engine runs as a job of the cluster, with bindings
that are objects, in [the GitOps operator](gitops-operator.md).

```shell
NORCA_GITOPS_API_TOKEN=... norca-deployer gitops daemon --addr :9095 \
  --tls-cert daemon.pem --tls-key daemon-key.pem
```

Point the webhook of the provider at `POST /v1/gitops/webhook`. A shared URL finds the bindings by their secret;
`?binding=<name>` names one; a name that is not a binding is answered `401`, as a wrong signature is.

- **Authentication.** Each binding has its `secret_key`, and the provider of the signature must fit the binding;
  Forgejo and Gitea signatures fit a binding of either (Forgejo sends both headers). Secrets don't leave the
  memory of the daemon.
- **Filters.** `events` defaults to `push`; `release` counts published releases, and needs `filter_tags`; any
  other event is refused when the plan is loaded. A branch push needs
  `filter_branches`, or the `branch` of the binding (by default `main`). A tag needs `filter_tags`. `*` stops at a
  `/`. The repository of the event must have the path of the binding (an event that names none runs nothing and
  is logged), and pings and deleted refs run nothing. A binding pinned by `ref` follows no branch: only a push to the branch its `ref` names, or of the tag it names
  (`filter_tags` need not name that tag), runs it, and the run fetches the `ref` as the poll resolves it, never the
  branch or tag of the event: a tag pushed with the name of the branch, or a branch named `refs/tags/v1`, deploys
  nothing of its own.
- **Debounce.** Pushes within `debounce_duration` (5s) become one run of the latest. A push during a run waits for
  it. Runs of a stack directory are serialized. Of the triggers in one window the run keeps the one that weighs most:
  `gitops sync` over a push or the opening of a change window, those over a poll, and a heal least: a push after
  `gitops sync` stays a sync, and a heal does not replace a run that waits (which applies the stack, and heals too).
- **What runs.** An event is a trigger only: the run takes the head its branch, or its tag, has on the Git host
  when the run starts (as the poll reads it), never the commit named in the payload. A replayed or redelivered
  old push runs the current head, which is usually already in sync.
- **Credentials of the sources.** The stacks' sources are fetched with the credentials of each binding and
  `RIGGER_GIT_*`, `RIGGER_OCI_*` only. `--use-login-credentials` adds those of `rigger login` and the ssh agent of
  the person who runs the daemon; the risk is that a run a webhook starts may then read every repository that
  person may read.
- **Sources on the daemon's machine.** A source of a stack that is a `file://` URL, a local path or `dir://` is
  refused; `--allow-local-sources` takes them, and everyone who can push to a binding may then read the
  repositories and directories of that machine. The binding's own repository may still be a `file://` URL.
- **The cache of the sources** in the cache directory of the user is shared by the daemon and `gitops run`, but
  only the fetches of one process wait for each other: don't run `gitops run` as the same user while the daemon
  fetches.
- **Proxies.** With `--workbook-config`, the daemon (and `gitops run`) reaches the API through the `placement` of
  that startup configuration and the Git servers through its `git.proxy`: HTTP CONNECT, SOCKS5 or an SSH bastion
  ([Placement and proxies](workbook.md#placement-and-proxies)). The sources of a stack on the binding's git host
  take the same hop; one over ssh there is refused (write it as `https://`), and an OCI source there is fetched
  directly, not through the hop. `placement.inbound = "none"` says no webhook can
  reach the daemon: the bindings poll.
- **Region links.** With `security.region_links` in the plan, the daemon keeps the link CA of the region when it
  starts and then every hour, whatever the bindings do and whatever their mode: it renews the intermediate of the
  region when less than a third of its lifetime is left or a request is pending (`norca mtls link-ca request`), and
  never creates the link root ([Region links](multi-region.md#region-links)). It rotates an `AUTO_GENERATE` link root
  on its own: it prepares the next root in `ca_dir`, has the region trust it, switches the region after the
  activation delay and lets the previous root go a day later
  ([Rotating the link root](multi-region.md#rotating-the-link-root)); commit `ca_dir` after a pass that says it
  changed it. A pass that changed something, or whose
  warnings (a root key in the clear, the end of a root it does not rotate) differ from those of the pass before, is logged with the
  phase `MAINTAIN`, a failed one with `FAILED`; these entries name no binding, so `gitops logs` without a binding
  shows them. It needs the token and the master key that `gitops run` needs for it. The daemon reads the plan and
  the master key when it starts: restart it after adding or changing `security.region_links` or the master key.
- **Logs and status.** `GET /v1/gitops/logs`, `/v1/gitops/status` (with the binding status of each binding) and
  `POST /v1/gitops/sync/<binding>` need `Authorization: Bearer <token>` with the
  token of `NORCA_GITOPS_API_TOKEN` (`--api-token-env`). Without one they answer on the loopback interface only.
  Behind a reverse proxy on the same host set a token: every client looks local.

```shell
norca-deployer gitops logs platform --tail 50
norca-deployer gitops logs platform -f
```

An entry of the log names the binding, the commit and, once the run knows them, the stack and the operation.
Its phases are `TRIGGER`, `FETCH`, `VERIFY`, `PLAN`, `APPLY`, `OPERATION` (a record of the log of the operation)
and `SUCCESS` or `FAILED`, `MAINTAIN` for the link CA of region links, and `NODES` for the
[check of the nodes](#check-the-nodes). `-f` prints every entry logged after the ones shown (`GET /v1/gitops/logs?after=log-<n>`
gives them all, with the newest ID in the `X-Gitops-Log-Last` header); when the log dropped entries before they
were read (more than `log_buffer_size` in between), it says how many (`X-Gitops-Log-Missed`). When the daemon
restarted (its IDs start again at `log-1`), it says so and prints the new log from its start
(`X-Gitops-Log-Restarted`).

The logs are in memory (`log_buffer_size` entries, shared by the bindings) and are lost when the daemon stops, as
are pending events; the binding status is in the cluster and stays. A webhook request with a wrong signature is
logged at most once a minute, with the count of those refused in between, so that it can't push the runs out of the
log; the metric `norca_deployer_gitops_webhook_deliveries_total{result="unauthorized"}` counts each. The daemon
runs where you start it; it isn't installed into the cluster by `apply`.

### Check the nodes

The daemon can also compare the installed nodes with the plan, as
[`norca-deployer plan`](how-apply-works.md#see-the-changes-first-with-plan) does. So you hear of a node that
somebody changed by hand, or that an `apply` did not finish. The daemon only reports and changes nothing on a node.

```hcl
rigger {
  gitops {
    enabled             = true
    node_drift_interval = "6h"

    notification "ops" {
      url    = "https://hooks.example/norca"
      events = ["node-drifted"]
    }
  }
}
```

Without `node_drift_interval` there is no check, and the shortest interval is `10m`. The first check starts with
the daemon. Each later one starts this long after the end of the one before, so two checks never run at the same
time. A check ends after 24 hours at the latest. The nodes that it did not get to by then count as not compared.

The check needs more than the bindings do:

- a login to the nodes and to their [bastions](configuration.md#bastions) that works without a person,
- the master key, if the plan or the files of `apply` are encrypted with it,
- the directories `.norca-deployer/` and `certs/` beside the plan file. The key of the CA is not needed.

The best login for a daemon is a key file. An [SSH agent](configuration.md#ssh-agent-and-certificates) usually ends
with the session of its user, and a token can want a touch. A certificate ends after some hours, so another tool must
renew it in time. If the agent is gone or a certificate ended, the nodes that need it count as not reached, and the log
gives the reason. The other nodes are compared as usual.

If something is missing when the daemon starts, such as the file of a key or of a certificate, the daemon does not
start and says why. A certificate that ended, or an agent that is away or lacks the key, does not stop it, because
that can change later and the bindings do not need these logins. Then a warning is in the log, with the phase `WARN`,
and on the standard error. The check reaches these nodes again when the login works.

The check asks the servers nothing, so it needs no ACL token. Because the machine of the daemon can log in to each
node, protect it like the machine where you run `apply`. If a node has a host key that this machine does not know, the
log shows the key, and the daemon does not record it.

The daemon reads the plan file when it starts. If you change the plan file or a file of its
[inventory directory](inventory.md), each check fails with `the plan changed since the daemon started; restart the
daemon` until you restart the daemon. Until then the [metrics](#metrics) of the nodes keep their old values and no
event is sent. So nothing says that a node is well again, even if the `apply` of the changed plan repaired it.
Restart the daemon after each `apply` of a changed plan.

The daemon does not notice an `apply` from another machine with another plan file. Healthy nodes then differ from
the plan that the daemon has. What `plan` [cannot see](how-apply-works.md#what-plan-cannot-see), the daemon does
not see either.

Each check is an entry of the log with the phase `NODES`, for example:

```text
4 nodes compared with the plan, 3 of them for the first time since the start: 1 differs, 1 not reached. Differs: norca-worker-01 (update /etc/norca.d/norca.hcl; the agent restarts: the configuration changes). Not reached: norca-worker-03 (connection error: failed to dial SSH target (10.8.0.22:22): dial tcp 10.8.0.22:22: i/o timeout)
```

A check that failed has the phase `FAILED`. The [metrics](#metrics) have the numbers of the last check that
ended well.

The event `node-drifted` goes to the [notifications](#notifications) when other nodes differ from the plan than at
the last event, when a node differs in another way, and once when no node differs any more. The same difference is
not sent again. A node that was not reached or not compared is no reason for an event, but if it differed before,
it still counts.

An `apply` that runs during a check looks like an `apply` that left the restart of an agent open. So an open
restart counts as a difference only when the next check finds it too. It then counts by mistake if one `apply`
takes longer than the time between two checks, or if two `apply` runs meet two checks in a row. Choose an interval
that is longer than an `apply` usually takes.

Other changes of an `apply` that runs during a check can cause an event at once, and the next check corrects it.

Some files are only named in the plan, for example the file with the Consul token or the `config_file` of `docker`.
A check reads them once, at its start. If one of them changes during the check, the daemon does not use the result,
and one more check begins at once. If a file changes during that one too, an entry of the log names the file, and
the next check begins after the usual interval. This is no failure. It sends no event and leaves the metrics as they
are. The daemon does not notice a change of a program, a module or a script during a check.

The daemon keeps these results in memory only. After a restart it sends an event again for a node that still
differs. It does not send one when the difference went away in the meantime, so close such an alert by hand.

If the address of a node is on a [network card](networking-and-tuning.md#the-address-of-a-node), each check reads it
again. For a node that does not answer, the address of an earlier check or of its last `apply` counts.

A check looks at 5 nodes at a time. A node that does not answer takes 15 to 30 seconds, and one that hangs takes
about 3 minutes. The connections stay open until the check ends. Each of them takes an open file and about 0.2 MB
of memory, so by calculation 1000 nodes need 0.2 GB and 10000 nodes 1.7 GB. If somebody lowered the limit of open
files (`LimitNOFILE` of systemd, `ulimit -n` of a shell), it must be higher than the number of nodes. The SSH
server of a bastion also has one open file for each node behind it.

Two daemons with this setting both send each event. [The GitOps operator](gitops-operator.md) does not have this
check.

## Notifications

The daemon posts an outgoing webhook when a binding is `applied`, a run `failed`, a binding turns `degraded` (it
failed `max_failures` times and waits for a new commit or `gitops sync`), its releases `drifted` (when the drift
changes, not at every check), a drift is `healed`, or a [pending image update](#pending-image-updates) is
applied (`image-updated`) or failed (`image-failed`). An apply whose deployments wait for an operator's approval
is `awaiting-approval` (no failure); when they succeed the binding is `applied`, a rejection is `rejected` (so is a
deployment a newer version replaced: its summary says "was replaced by a newer version", a rejection's "was not
approved"), and a deployment that fails after the approval is `failed`. The event `node-drifted` comes from the
[check of the nodes](#check-the-nodes) and belongs to no binding.

```hcl
rigger {
  gitops {
    enabled = true

    notification "ops" {
      url      = "!enc:..."              # a secret: the URL of a Slack webhook holds its token
      format   = "slack"                 # json (default), slack or mattermost
      events   = ["failed", "degraded", "drifted"]   # default: all
      bindings = ["platform"]            # default: all
    }
  }
}
```

- `json` posts the notification as an object: `event`, `binding`, `commit`, `operation`, `summary`, `error`,
  `drifted` (the drifted releases and resources), `nodes` (of `node-drifted`, see below) and `time`. `slack` and
  `mattermost` post a text message.
- `url` takes `!enc:` and `!file:` like the other secrets, and it is never logged: a delivery that failed is logged
  with the name of the notification.
- A delivery never holds a run up. A network error, a 5xx or a 429 is tried again twice; a 4xx is not. The
  deliveries under way are waited for when the daemon stops. An event whose third try failed is lost. The metric
  `norca_deployer_gitops_notifications_total` counts it, and the log has an entry.
- A notification with `bindings` does not get the event `node-drifted`, and one that names both is refused. Use a
  notification of its own for the nodes. `validate` warns when a notification names the event and
  `node_drift_interval` is not set.

A `node-drifted` event as `json`, formatted for this page:

```json
{
  "event": "node-drifted",
  "binding": "",
  "summary": "1 of 4 nodes differs from the plan, 1 of 4 was not reached",
  "nodes": {
    "checked": 4,
    "drifted_count": 1,
    "drifted": [
      {
        "node": "norca-worker-01",
        "changes": ["update /etc/norca.d/norca.hcl", "the agent restarts: the configuration changes"]
      }
    ],
    "unreachable_count": 1,
    "unreachable": ["norca-worker-03"],
    "not_compared_count": 0,
    "not_compared": []
  },
  "time": "2026-12-29T09:38:37.4323114Z"
}
```

The counts are complete, but each list has at most 20 nodes, and a node at most 5 changes. `more_changes` of a node
is the number of the others. A node can be in `drifted` and in one of the other lists at the same time, when an
earlier check found the difference and the last one did not get to the node.

## Metrics

`GET /metrics` of the daemon serves Prometheus metrics, behind the API token as the status is (a scraper sends
`Authorization: Bearer <token>`).

| Metric | Type | Labels |
|---|---|---|
| `norca_deployer_gitops_runs_total` | counter | `binding`, `result`: `applied`, `in-sync`, `planned`, `failed`, `skipped` |
| `norca_deployer_gitops_run_duration_seconds` | histogram | `binding` |
| `norca_deployer_gitops_last_applied_timestamp_seconds` | gauge | `binding` |
| `norca_deployer_gitops_drifted_releases` | gauge | `binding` |
| `norca_deployer_gitops_consecutive_failures` | gauge | `binding` |
| `norca_deployer_gitops_degraded`, `norca_deployer_gitops_paused` | gauge (0 or 1) | `binding` |
| `norca_deployer_gitops_polls_total` | counter | `binding`, `result`: `ok`, `error` |
| `norca_deployer_gitops_webhook_deliveries_total` | counter | `provider`, `result`: `accepted`, `ignored`, `unauthorized`, `invalid` |
| `norca_deployer_gitops_notifications_total` | counter | `notification`, `result`: `sent`, `failed` |
| `norca_deployer_node_checks_total` | counter | `result`: `ok`, `error` |
| `norca_deployer_nodes_drifted` | gauge | |
| `norca_deployer_nodes_unreachable` | gauge | |
| `norca_deployer_nodes_not_compared` | gauge | |
| `norca_deployer_certificate_expiry_timestamp_seconds` | gauge | `certificate` |

The gauges of the bindings come from the binding status whenever the daemon reads or writes it, so after a restart
they appear with the first poll or drift check. The time since the last good apply is
`time() - norca_deployer_gitops_last_applied_timestamp_seconds`; an alert on
`norca_deployer_gitops_degraded == 1` catches a binding that stopped trying.

The last five metrics are there only with the [check of the nodes](#check-the-nodes), and its gauges appear after
the first check that ended well. They count the nodes that differ from the plan, that were not reached, and that
were reached but not compared to the end. A check that fails leaves the gauges as they are, so also make an alert
on `increase(norca_deployer_node_checks_total{result="error"}[1d]) > 0`. One node that is away can leave many
others not compared, because the firewall rules of a node can need an address that only another node knows. This
happens only when neither an earlier check nor an `apply` kept that address.

`norca_deployer_certificate_expiry_timestamp_seconds` is the end of a certificate in Unix seconds. Its label is
`cluster_ca`, `node_ca`, `libvirt_ca`, `link_root`, `local/<file>` for a client certificate beside the plan, or
`node/<name>`. The query `norca_deployer_certificate_expiry_timestamp_seconds - time() < 14 * 86400` finds those that
end within 14 days. The machines of the node scaling operator are not here.
[`norca-deployer status`](status.md#certificates) shows them.

## Pull requests: checks in CI

A pull request is checked before it is merged, in the CI of the repository. The first checks need no cluster, only
the `rigger` program:

```shell
rigger fmt --check .                       # every .hcl file formatted
rigger stack validate stacks/platform      # the stack evaluates, its lock file fits
rigger module test modules/web             # the tests of the stack's own modules
```

A plan against the cluster needs a token that may read (the plan-only token of the binding is enough):

```shell
NORCA_ADDR=https://norca.example:4646 NORCA_TOKEN=$PLAN_TOKEN \
  norca rigger stack plan stacks/platform --values values/prod.vars.hcl
```

`norca rigger stack plan` exits with 0 when nothing would change, 2 when something would, and 1 on an error; a CI step
that should fail on an error only treats 2 as a success. For a workbook, `norca-deployer workbook plan --detailed-exitcode --out plan.json`
does the same for every stack and keeps the plan for the apply (doc/workbook.md).

## Without a network: a vendored stack

A deployer that reaches no module source packs only what the repository holds; the daemon then needs a Git server it
can reach and nothing else. Vendor the stack, so that its every module and part is local:

1. Where the sources are reachable, after `rigger stack sync` has written the lock file:
   `rigger stack vendor stacks/platform`. The modules go into `vendor/modules/` of the stack, the published parts
   into `parts/`, and the lock file is removed. A region stack with a fleet part outside it (`../../fleet`) can't be
   vendored: keep the modules in `modules/` of the fleet and of the region stack.
2. Push the vendored stack to the Git server the daemon watches. The run packs it from the repository alone;
   `sync_registries` stays empty.

A vendored module is a local source: it is never signed for the servers, and an admission policy that asks for signed
modules of a registry refuses it. A cluster that requires signed modules needs a registry it can sync, such as a
mirror of the global registry on the internal Git server. A bundle imported into the cluster
(`norca rigger bundle import`) serves what the servers fetch by name: a published stack bound with `source`, and
installs from the catalog.
