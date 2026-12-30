# GitOps

`norca-deployer` applies [Rigger](rigger.md) stacks directly from Git repositories. It does this once with `gitops run`, on every `apply`, and on every push with `gitops daemon`, which listens for webhooks. The deployer reads the repositories of the bindings into memory and never stores them on disk. Only the sources of modules that a stack takes from elsewhere stay in a cache on the disk (see [The package and its sources](#the-package-and-its-sources)).

## How a stack reaches the cluster

A binding ties one stack directory of a repository to a namespace and a region. A run of a binding has these steps:

1. The run fetches the directory into memory through the archive API of the provider, that is, of the Git host. If this fails, it uses an in-memory clone.
2. If the binding has a `verify` block, the run checks the [signature](#signed-commits-and-tags) of the commit or tag. If the binding has none, and the run applies or nobody started it by hand, the run first asks the servers whether they evaluate stacks in a process of their own (see [Unsigned stacks](#unsigned-stacks)).
3. The run packs the stack as `norca rigger stack apply` packs it (see [Rigger stacks](rigger.md#how-the-stack-is-applied)). Then it [asks the servers](#only-the-stacks-that-changed) whether the stack changed since their last apply. A stack that did not change is not sent, and it is in sync.
4. The run sends the package to the servers with `PUT /v1/rigger/stack/plan`. The servers evaluate the stack and answer what an apply would do to each release.
5. If the plan has nothing to do, the stack is in sync and the run stops. The run also stops here if the binding [only plans](#policy).
6. Otherwise the run starts the apply with `PUT /v1/rigger/stack/apply`. The servers run the apply as an operation, which is an object of the kind `rigger.norca.io/Operation`. The run passes on the log of the operation and waits for its end.

### The package and its sources

`stack.hcl` must be at the root of the `subpath`. The package holds:

- The directory of the `subpath`. Files and directories whose name starts with a dot (`.env`, `.rigger/`) are not sent.
- The stack's own modules and parts.
- Every module and part of a source that the lock file of the stack pins (a registry, Git, OCI). The deployer fetches them.

The stack's own modules can be outside the `subpath` (`source = "../../modules/db"`), anywhere in the repository. The run fetches the directories of these modules at the commit of the stack, within the limits that "Limits, namespace and region" on this page gives. It packs the stack from the root of the repository. The result is the package that `norca rigger stack apply` sends from a checkout.

The servers fetch nothing for the package, but they check each source against the registries that they synced (see [Rigger stacks](rigger.md#modules-of-a-registry)).

The sources stay in a cache between the runs, so a run asks each repository only whether it changed. The cache of the CLI is in the cache directory of the user (`norca-deployer/rigger`), and the cache of the operator is in its data directory (`-data-dir`). A run packs each stack once, for its plan, its apply and its status.

### The credentials of the sources

The credentials of a binding go only to the origin of the repository of the binding, that is, to its scheme, host and port:

- The token or password, `ca_cert_pem` and `insecure_skip_verify` of the binding are used for the sources with the scheme, host and port of its repository. They are used over https, and over http only if the repository of the binding is http.
- The SSH key of the binding goes to the ssh sources on the same host and port. The passphrase of the key only opens the key.
- Any other source is read without these credentials. The deployer reads it anonymously and checks its server against the CAs of the system.

If the binding gives no credentials for a source, each program has its own rule:

- A run of the CLI (`gitops run`) also takes the credentials that the rigger program has: `RIGGER_GIT_*` and `RIGGER_OCI_*`, then those of `rigger login`, and the ssh agent (see [Rigger stacks](rigger.md#how-the-stack-is-applied)).
- `gitops daemon` and `workbook watch` run without a person, so they take only `RIGGER_GIT_*` and `RIGGER_OCI_*`. The flag `--use-login-credentials` adds the credentials of `rigger login` and the ssh agent. With this flag, a run that a webhook starts can read every repository that the person who runs the daemon may read.
- The operator in the cluster takes none of them. It reads a source on its node (`file://`, a local path) only with `-allow-file-urls`.

### Only the stacks that changed

Before a run sends its stacks, it asks the servers in one request (`POST /v1/rigger/stack/check`) which of them changed since the servers last applied them in full. For each stack, the request holds its namespace, its name, the digest of its package and the hash of its values. Nothing is rendered for it.

If the servers answer `unchanged` for a stack, the run does not send the stack and shows it as `unchanged (not sent)`. The stack is in sync, like a stack whose plan has nothing to do.

The servers want a stack to be sent in these cases, and they give a reason that the run shows:

- They have no record of an apply of the stack.
- The package or the values of the stack changed.
- The servers evaluate stacks in another way since then (a new version, other settings).
- The last apply of the stack did not do all that it planned: it failed, it still runs, or it kept a release to remove without `prune`.
- Something that this apply put in place is gone or changed: a release was uninstalled, rolled back or taken over, or a secret was written.

More details of the check:

- A workbook run asks once for all its stacks, and a stack binding asks once for its stack. A check holds at most 1000 stacks, so a larger run sends several checks.
- If the last apply of a stack kept a release because `prune` was off, the stack is sent on every run until an apply with `prune` removes the release. Without `prune` the stack stays in sync, and its outcome gives the reason why it was sent.
- If the token may not apply a stack, the servers answer that the stack must be sent, and they give no reason. This is so for the token of a binding that only plans, which has only `read`. With such a token, each run sends and plans every stack. If the token has no `read` either, the plan fails with the error of the servers.
- A release whose resources drifted is no change for the check. The [drift](#status-retries-and-pause) check and the heal see it, and a heal asks nothing.
- A published stack is always sent, because the servers fetch it themselves.
- If the servers do not have the check (HTTP 404), every stack is sent, and each run gives one warning: `the servers cannot check stacks; every stack is sent`. If a check fails in another way, the stacks are sent too, with a warning that names the failure.
- `--full` (`gitops run`, `workbook plan`, `workbook apply`) and the policy key `full = true` send every stack and ask nothing.

### Limits, namespace and region

A stack directory can have at most 4096 files and 64 MiB, and at most 16 MiB compressed. The directories of its modules outside the `subpath` count too. If such a module needs further directories, the run follows them at most 8 deep. A fetch takes at most 3 minutes, and a clone over HTTP reads at most 512 MiB. A binding with a `verify` block always clones, and in the daemon it clones the whole history. So keep its repository below this size.

The `rigger` block of the stack names the namespace and the region of the stack. The `namespace` and the `region` of the binding say where the request is sent. They must be the same as in the stack, because the servers refuse a stack of another namespace or region. A stack without a region belongs to the region of the servers to which it is sent, so one stack serves every region (see [One repository for several regions](#one-repository-for-several-regions)).

The servers compare the stack with the releases of the cluster. So "in sync" does not depend on the machine on which the deployer runs, and the deployer keeps no state of a binding.

### The rights of the token

The ACL token of a run needs these rights:

- Object `write` on `rigger.norca.io/Release` in the namespace, and object `read` on `rigger.norca.io/Operation` to follow the operation.
- The right to write every resource of the releases, because the servers write each of them with this token. Examples are `submit-job` for jobs, `write` on the paths of Variables, and `read-secret` and `write-secret` for the secrets and generated values of the stack (see the [permissions of Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/permissions/#what-each-operation-needs)). Without such a right, the apply fails.
- For `sync_registries`, object `write` on `rigger.norca.io/Registry`. For a [published stack](#a-published-stack), object `read` on it. If a registry has an `authSecret`, both also need `read` on the Variable of this secret. A stack from a repository needs no right on the registries for its modules, because the deployer sends the modules in the package.
- If the binding only plans (`mode = "plan-only"`), object `read` on `rigger.norca.io/Release` instead of `write`, and the right to read what the plan compares. This is `read-job` for jobs, `read` on the paths of Variables, and `read-secret` for the secrets and generated values of the stack (see the [permissions of Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/permissions/#what-each-operation-needs)). Such a token cannot apply.
- If the binding has no `verify` block, and it applies or a webhook or the poll runs it, the run also asks `GET /v1/rigger/info`. This needs object `read` on `rigger.norca.io/Release` in the namespace.
- For a binding of the plan, `read` on the path of the Variable `gitops/<binding>/status` in the namespace of the binding. The daemon also needs `write` on it, because it keeps the [status](#status-retries-and-pause) there. Without the right to read it, `gitops run` prints a warning and runs the binding, but it does not know whether the binding is paused or which tag it follows.
- If a deployment of the binding waits for an [approval](#approval), object `read` on `rigger.norca.io/Release` tells the run whether a person rejected the deployment. Without an answer, the run prints a warning, and only what the status says counts.

### The operation and the end of a run

The servers record where a stack came from. The operation has the repository (without credentials), the branch or tag, the commit and, if the signature was checked, who signed. The releases of the stack's own modules have the commit.

The end of the operation decides how the run ends:

| The operation ends | The run |
| --- | --- |
| `Succeeded` | succeeds |
| `Failed`, `Cancelled` | fails, with the error of the operation |
| `Interrupted` (the leader of the servers changed) | applies again at once, but starts at most three operations. The releases that are already done come back unchanged. They count as changed by the run (for their tests, their approval gates and the applied commit), also if nothing is left to do. |

- One operation of a stack runs at a time. While another one runs, the servers answer 409 and name it. The run then waits and plans again every 5 seconds, and it fails after 10 minutes. The commit is good, so the next poll tries it again and does not wait for a new commit.
- If a stack has a module of a registry that the servers never synced, the servers refuse the stack and the run fails at once. Sync the registry first (`norca rigger registry sync <name>`), or name it in `sync_registries` of the binding.
- If a read of the log fails, the run tries it again after 2 seconds, because some reads fail when the leader changes. The tenth read in a row that fails ends the run.
- The run does not pass on the records of the log below `INFO`. The servers keep the full log. To see it, run `norca rigger operation follow <name>`.
- The wait for the end of an operation has no time limit of its own. If you stop the deployer, a running operation runs on. To stop the operation, run `norca rigger operation cancel <name>`.
- The run does not take over a release that another stack owns or that another tool applied, or an object that exists and that no release owns. The run fails and names it, with the reason of the servers. `gitops run --adopt` takes it over for one run.

## A published stack

If a binding has a `source` instead of a repository, it applies a stack that is published in a registry. The servers fetch this stack and check its signatures against the trusted keys of the registry. So the binding needs no `verify` block, even in the mode `apply`.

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

- For each run, the deployer asks the servers which version the constraint names (`GET /v1/rigger/registry/<registry>/stack`). This is the newest version that meets the constraint in the registry as the servers last synced it. The deployer sends the source with that exact version, so the plan and the apply agree on it. In the status, the log and the notifications, the version takes the place of the commit.
- The poll resolves the constraint and runs a version that the binding did not apply yet. The servers do not sync a registry by themselves. If the registry is in `sync_registries`, the poll syncs it first, and the token then needs the right to sync registries. If it is not, the poll sees a new version only after somebody syncs the registry (`norca rigger registry sync`).
- A published stack has no webhook, no `verify` block, no `values_files` and no `workbook`. Its variables get their values from `values`.
- `gitops rollback` takes a version for `--commit`. By default, it takes the version that was applied before.

## Configuration

Bindings are under `rigger.gitops` or under a top-level `gitops`, in YAML or HCL. Nothing runs without `enabled = true`. A `rigger` section can hold only bindings, without a stack of the plan.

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
| `namespace`, `region` | Where the stack is sent: the namespace and the region of the `rigger` block of its `stack.hcl`. Without them, it is sent to the `default` namespace and to the region of the server that is asked. A `region` is also a check, because every region is its own cluster ([Multi-region](multi-region.md)). If the `region` is not the region of the servers that a run or a `gitops destroy` reaches, the run or the destroy is refused before anything is fetched or changed. `validate` warns of a binding of the plan whose `region` is not `metadata.region`. |
| `values` | Values of the variables of the stack. `!enc:` values are decrypted. The generated forms (`!generate:`, `!nkey-seed:`, `!nkey-public:`) stand for the values that `apply` made. `gitops run` and the daemon read these values from the state directory of the plan, and never make them. So before the first `apply`, a binding with such a form fails with "run apply first" ([Secrets and policies](secrets-and-policies.md)). |
| `forgejo`, `gitea`, `github`, `gitlab` | The repository. A binding has exactly one of them. |
| `provider` | The provider, if it is not the name of the repository block: `forgejo`, `gitea`, `github` or `gitlab`. It decides which API of the Git host the binding uses: the archive API of a fetch, the status, and the webhook signature that the binding takes. A push that another provider signed is refused, but Forgejo and Gitea signatures fit a binding of either of these two. Any provider goes with any repository block, because the block only gives the URL, the credentials and the other data of the repository. The `api_url` of a `github` or `gitlab` block and the `project_path` of a `gitlab` block are read from those blocks only. You rarely need `provider`. An example is a Gitea server that is described in a `forgejo` block. |
| `verify` | The keys with which a commit or tag must be signed. See [Signed commits and tags](#signed-commits-and-tags). |
| `webhook` | The pushes that run the binding in the [daemon](#gitops-daemon). |
| `policy` | What a run does. See [Policy](#policy). |

A stack names its releases in its `stack.hcl`, and sets `atomic` and `max_history` there for each module. A binding has no key for them. The deployer refuses a key that a binding or its `policy` does not have.

The repository block has these keys:

| Setting | |
| --- | --- |
| `url` | The URL of the repository, http(s) or SSH. Required. |
| `branch`, `ref` | What to fetch: `branch` is a branch, and `ref` is any revision. A binding cannot have both. Without `branch`, `ref` or a tag, the binding follows `main` on every path (the fetch, the poll, the webhook filter), whatever the default branch of the repository is. If the repository has no `main`, this is an error that says to set `branch`. A `ref` is a full reference name, a branch or a tag, tried in this order. It is a commit only if it is a whole ID of 40 digits. So `ref = "2024"` is the tag or branch `2024`, and never a commit whose ID starts with these digits. A binding that is pinned with `ref` takes no `webhook.filter_branches`. |
| `subpath` | The directory of the stack. Symbolic links in it are skipped, both when the stack is cloned and when it is read from an archive. `${region}` in it is the region of the run, as in `values_files`: `stacks/regions/${region}` fetches `stacks/regions/eu` in region `eu` ([one repository for several regions](#one-repository-for-several-regions)). |
| `auth_secret` | The token of the provider. |
| `ssh_private_key`, `known_hosts` | The deploy key of an SSH URL, and the known hosts. Without `known_hosts`, those of the user apply. With `known_hosts`, no known_hosts file of the machine is read, and the client asks for the key types that the lines have. Hashed hosts (`ssh-keyscan -H`) are found. A key under `@revoked` is refused. A `@cert-authority` line trusts no host key, because host certificates are not taken. |
| `ca_cert_pem`, `insecure_skip_verify` | The TLS configuration for the provider. |
| `api_url` (`github`, `gitlab`) | The API of a GitHub Enterprise Server, by default `https://<host>/api/v3`, or of a GitLab, by default `https://<host>/api/v4`. If a Forgejo or Gitea is under a path prefix (`https://<host>/forgejo/<owner>/<repo>.git`), its API is found under the prefix. If the archive API fails, the repository is cloned, and the run says why. |
| `project_path` (`gitlab`) | The project, if it differs from the path of the URL. |

The deployer decrypts `!enc:` values with the master key. A value that it cannot decrypt is an error.

`!file:` reads a file relative to the plan, for `ca_cert_pem`, `ssh_private_key`, `known_hosts`, `auth_secret`, `secret_key`, `verify.public_keys` and the `url` of a notification. The line break at the end of an `auth_secret` or `secret_key` file is not part of the secret.

The generated forms (`!generate:`, `!nkey-seed:`, `!nkey-public:`) are refused in these secrets and in `verify.public_keys`, because `apply` makes them for `values` only.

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

- With `mode = "apply"`, the servers apply the stack. With `mode = "plan-only"`, the run stops after the plan and logs it: the releases to install, upgrade and remove, the secrets and the generated values.
- `prune = true` uninstalls the releases that the stack owns and that are no longer in it. Without it they stay, and the plan says so. If a stack differs from the cluster only by such releases, it is in sync. For a workbook binding with `prune = true`, the token needs the right to list the releases of all namespaces, because a run that cannot list them fails.
- `prune_data = true`, together with `prune`, lets a run delete data. If an apply would delete a namespace that has secrets or secret engines, the plan says how many of each would go. Without `prune_data`, the run then fails at the plan, before anything is applied, and names the namespaces. With `prune_data`, the secrets and secret engines are deleted with the namespace, and you cannot restore them. For a workbook binding, `prune_data` is what `--prune-data` is for `workbook apply`: it also allows the deletes of Variables, CSI volumes and Consul KV keys.
- `full = true` sends every stack of a run to the servers, which plan it. Without it, a run sends only the stacks that changed since their last apply (see [Only the stacks that changed](#only-the-stacks-that-changed)).

### Unsigned stacks

A binding with `mode = "apply"` needs a `verify` block, unless the servers evaluate stacks in a process of their own. The same is true for a `plan-only` binding that a webhook or the poll runs.

There are servers that evaluate the code of a stack in their own process, both to plan it and to apply it. Such a server ends if a stack exhausts its memory or overflows its call stack. If the deployer ran every push on such servers, everyone who can push could end them. So these servers are sent only a stack for which a signed commit or tag vouches.

Other Norca servers evaluate the modules and stacks of Rigger in a child process with memory and time limits. They lose only that process, so they are sent an unsigned stack too.

- `validate` cannot know the servers. It takes such a binding and warns of the rule ("... checked when the binding runs").
- Before a run sends the stack, it asks the servers of the region `GET /v1/rigger/info`, with the token and the namespace of the stack. It sends the stack only if the servers report the evaluation mode `process`.
- The run is refused with the reason, and nothing is sent, if the servers do not have that endpoint (HTTP 404, a Norca from before the evaluation in a process of its own), if they report another mode, or if the question fails (no answer, or no right to read releases in the namespace). The daemon records the reason as the last error of the binding, and the binding fails as after any run that fails.
- The servers of a region are asked once per run. `apply` asks once for all its bindings, a workbook binding asks once for all its stacks, and the daemon asks once for each run of a binding.
- If a person runs a `plan-only` binding by hand (`apply`, `gitops run`, `gitops sync` of the daemon), the run asks nothing, because a person chose the commit. A binding with a `verify` block asks nothing either, and neither does a binding of a published stack, because its registry signs the stack.

## Status, retries and pause

The daemon keeps the status of each binding in the cluster, in the Variable `gitops/<binding>/status` of the namespace of the binding. So a restarted daemon, or a daemon on another machine, goes on where the last one stopped. The token of the daemon needs `read` and `write` on the path of this Variable.

`apply` and `gitops run` read this status too, before they run a binding of the plan. So they do not run what the daemon holds back either (see [On apply](#on-apply)). They write nothing into it.

The status holds the phase, the last commit that was seen, applied and good, the last operation, the last error and the number of failures in a row. The phase is `InSync`, `OutOfSync` (after a plan-only run with changes), `Applying`, `Failed`, `Degraded` or `AwaitingApproval`.

### The poll

Beside the webhook, the daemon asks the Git host for the head of the branch or tag of the binding every `poll_interval`, with a jitter. It asks as `git ls-remote` does, with the credentials of the binding. If the head is not the good commit, the poll starts a run, as a push does. In this way the daemon catches up with a webhook that was lost. This is so only for the tag or branch that the poll follows. If the webhook of a new tag, or of another branch that a filter lets in, is lost, the poll does not find it. Deliver the webhook again from the Git host.

`--no-poll` turns the polls off for the whole daemon.

### The tag or branch that a binding follows

The `filter_tags` or `filter_branches` of a binding can deploy another tag or branch than the one that the binding names. From this push on, the binding follows the pushed tag or branch, which the status names as `followedRef` and `gitops status` shows in the row `Follows:`. The poll, the retry of a failed run, the change window, `gitops rollback`, `apply` and `gitops run` all use it. So the poll never puts the head of the branch of the binding in place of a tag that the webhook deployed. A push to the branch of the binding, or `gitops sync`, makes the binding follow this branch again.

The filters do not replace the `branch` of the binding. A binding that has only `filter_tags` still follows its `branch` (by default `main`). Before the first tag is pushed, the poll applies the head of this branch, and every push to it is applied. If only released versions may reach the cluster, set `branch` to a branch that has only released commits, or name the version with `ref`.

The choice of a push is in the status before the run starts, and it stays there also if the run fails or waits for the change window. The daemon tries to write it before it answers the webhook, for which it waits up to 3 seconds. If the servers do not answer, the daemon tries again every 30 seconds. If several daemons run the same bindings, the latest push or `gitops sync` decides. So keep the clocks of their machines in step, and give all of them the same plan.

If you change the filters or the repository of a binding later, its tag or branch may no longer count, because the filters do not let it in or because it is from the other repository:

- In place of a branch, the binding follows the branch of the plan again. The same is true for a tag if the binding has no `filter_tags` left.
- If the binding still has `filter_tags`, the tag stays, but the binding runs nothing by itself, because nobody released the head of the branch. `gitops status` gives the reason. A push that the filters let in ends this, and so does `gitops sync`.

### Retries and the phase Degraded

A run is retried if its failure can pass by itself: the servers or the Git host cannot be reached, the answer is a 5xx or a 429, or there is a time-out. The first retry comes after 1 minute at the earliest, and this wait doubles up to 30 minutes. The poll starts the retry, so it comes with the first poll after the wait. With `poll_interval = "off"` or `--no-poll`, nothing is retried before the next push or `gitops sync`. A new tag whose run failed is retried too. The binding does not go back to the version before by itself.

If a run ends before it knows its commit, for example because the Git host does not answer or a secret is missing, this says nothing about the version. Such a run is retried in the same way, whatever the reason is, and it does not make the binding `Degraded`.

A stack that the servers refuse, a failed operation and a failed signature check are not retried. After `max_failures` failed runs of a commit in a row, the binding is `Degraded`, and that commit is not retried either. In both cases the daemon still watches the binding, and one of these ends the wait:

- A new commit runs. If somebody sets the branch back to the last good commit, this commit runs too.
- `gitops resume` clears the failures. The failed commit then runs at the next poll, or at the next push if the polls are off.
- If you change what the binding deploys, the commit runs again. This is its repository, its `subpath`, its values or its target. Restart the daemon after such a change, because it reads the plan when it starts.
- `gitops sync` runs the binding at once, but at the branch or `ref` of the plan. If the binding follows a tag that somebody pushed, this can be a version that nobody released. In that case, use `gitops resume`.

### Pause

`gitops pause` stops the runs of a binding: those of pushes and polls, and also `gitops sync`, `apply` and `gitops run`. The daemon still watches the binding. If somebody pushes a tag during the pause and the filters let it in, the binding runs this tag after the pause.

The pause holds until `gitops resume`, also if a `gitops rollback` comes before or after it. The pause of `gitops destroy` holds in the same way. Only the pause of a `gitops rollback` alone ends with the next commit.

[`norca-deployer restore`](restore.md#after-the-restore) also pauses all bindings, because Git is newer than the backup.

#### Pause the workbook of the plan

With `--workbook` in place of a name, `gitops pause` and `gitops resume` are for the workbook that the `workbook` block of the plan names. It is not a binding, and only `apply` runs it. While it is paused, `apply` leaves it out and gives the reason. A binding with the name `workbook` is another thing, with a pause of its own.

```sh
norca-deployer gitops pause --workbook --reason "database migration"
norca-deployer gitops resume --workbook
```

The pause is in the Variable `gitops/_workbook/status` of the namespace `default`, and all plans of the region with a `workbook` block share it. It does not stop a `workbook apply` that a person runs. A [restore of the region](restore.md#why-the-workbook-waits-an-example) writes this pause too, also for a region without a workbook.

### Approval

If a job has `gate { approval = true }`, a submitted version is not rolled out until a person approves its deployment (`norca deployment run <id>`) or rejects it (`norca deployment fail <id>`).

An apply that ends at such a gate is no failure. The servers record the release as deployed, with the `Ready` condition `Unknown` and the reason `AwaitingApproval`, and the binding is `AwaitingApproval`. The commit is applied, but it is not the good commit yet, and no poll runs it again. The status names the releases and the deployments that wait (`Approval:` in `gitops status`, `awaitingApproval` in the JSON).

If a release cannot be read after its apply, it is read once more. If this fails too, the release is taken as waiting (without a deployment ID) until the next look reads it. So its commit is never the good commit on a guess.

The poll and the drift check look at the releases again:

- If their deployments succeeded, the binding is `InSync`, and the commit is its good commit.
- If a deployment was rejected (`Rejected:`), the binding is `OutOfSync`. The same is true if a newer version of the job replaced the deployment, approved or not (`Ready` `False` / `Superseded`, `Replaced:`). The commit is not run again by itself, because a run would submit the same version for approval again. A new commit runs.
- If a deployment fails after the approval, the run fails, as it does after a failed apply.

A rejected version stays rejected for `apply`, for `gitops run` and after `gitops resume` too. To submit it again, run `gitops run --force`. If the binding follows its own branch, `gitops sync` does it too. If a newer version replaced the deployment and nobody rejected it, `apply` and `gitops run` submit the commit again, because a person starts them.

A rejection counts only for what the binding deployed at that time. If you change the repository, the `subpath`, the values or the target of the binding, the commit is another version, and it runs again.

No drift is healed while the deployments wait, after a rejection, or while the binding is `Failed` because a deployment failed after the approval. In these cases a heal would submit the version again. The tests of `policy.test` skip a release that waits.

A binding with neither a poll nor a drift check (`poll_interval` and `drift_interval` off) looks at the deployments again only at its next run.

A gate can also close after the release was ready. This happens when a scale up of a version at count 0, or a later evaluation, creates the deployment that needs an approval. The servers then read the release as `Unknown` / `AwaitingApproval` again, and the drift check of an `InSync` binding makes the binding `AwaitingApproval`. It sends an `awaiting-approval` notification, and it starts no run and no heal.

Before the drift check heals, it reads each drifted release once more. If a rejection, a newer version or a failure after the approval left the release drifted, the release goes to the approval check and is not healed.

### Approval in a workbook

If the release of a stack waits for approval, a workbook binding still applies the stacks after this stack, as the servers still apply the releases after it within a stack. The later stacks see the outputs of the submitted version even while it waits. A rejection does not roll the later stacks back. They stay as they were applied, on the outputs of a version that never ran.

If a stack must not go ahead of an approval, put it into a later commit, and push this commit after the deployment is approved.

### The change window

With `policy.window`, a binding is applied only inside the window. Outside of it, a run of the daemon only plans, and the status says when the window opens (`Window:` in `gitops status`). `apply` leaves the binding out, and `gitops run` refuses to run it (see [On apply](#on-apply)). A binding that only plans does not wait for the window.

When the window opens, a run of the daemon applies the head of the tag or branch that the binding follows. If `filter_tags` or `filter_branches` let in a push before the window, this is the tag or branch of the last such push. This run does not apply a rejected version, or one that failed and is not retried.

`gitops sync` and `gitops run --force` apply outside the window too, because a person asked for it. Drift is not healed outside the window. The first drift check inside the window heals it.

A window is one or more spans, separated by `;`. Each span has the form `DAYS HH:MM-HH:MM [ZONE]`:

- `DAYS` is `*`, or days and ranges (`Mon-Fri`, `Sat,Sun`, `Fri-Mon`).
- If the end of a span is not after its start, the span runs over midnight and belongs to the day on which it starts. `24:00` ends a day.
- The zone is an IANA name (`UTC`, `Europe/Budapest`). Without a zone, the span is in the local time of the machine that asks: that of the daemon, or the computer on which you run `apply` or `gitops run`. These can differ, so we recommend that you name the zone.

### The freeze file

A file named `freeze` at the root of the stack directory freezes the binding while a commit has this file. For a workbook binding, the file is at the root of the workbook. The runs of a frozen binding only plan, also with `gitops sync`, and no drift is healed. The first line of the file is the reason, which the log and the status show (`Frozen:`). A commit that removes the file ends the freeze.

The file is the way to stop the controller from Git, during an incident or an upgrade, without access to the daemon. `gitops pause` is the way without a commit.

### Drift and heal

Every `drift_interval`, the daemon asks the servers for the drift of the releases that the stack of the binding owns (`GET /v1/release/<name>/drift`). It records a drift in the status (`drifted`, with the resources and whether they are missing or modified), and it logs the drift when it changes.

With `drift = "heal"`, a binding that applies rolls each drifted release back to its deployed revision, once per new drift. The rollback writes the resources of this revision again. A plan-only binding only reports.

A release is not rolled back if its drift includes the secrets of a CSI volume (`volume`) or the OIDC client secret of an auth method (`acl-auth-method`). No revision holds these secrets. If the release were rolled back, the servers would keep the changed secret and record it as the secret of the release, and the drift would vanish although nothing was restored. So the release stays drifted, and the log and a `drifted` notification say why. Only an apply that sends the secrets restores them. A workbook binding heals such a release that way ([Workbook](workbook.md)).

Fields that the autoscaler owns are no drift. The token needs `read` on the releases, and to heal it also needs `write` on them.

### The commands for a binding

```shell
norca-deployer gitops pause platform --reason "database migration"   # writes the status in the cluster
norca-deployer gitops resume platform                                 # also clears the failures of a Degraded binding
norca-deployer gitops sync platform                                   # the running daemon runs its branch or ref now
norca-deployer gitops status                                          # the configuration and the status of each binding
```

`gitops pause`, `resume` and `status` talk to the cluster (`--server`, `NORCA_ADDR`, `NORCA_TOKEN`). `gitops sync` talks to the daemon (`--addr`, `POST /v1/gitops/sync/<binding>`, with the token of the daemon API).

`gitops resume` starts no run. It says what runs the binding next, for example the next poll, or that nothing runs it by itself.

A binding with a `workbook {}` block applies a whole workbook of `norca-deployer workbook` instead of one stack. See [Platform workbook](workbook.md#a-workbook-binding-of-the-gitops-daemon).

## Registries, values files, outputs and cancel

- With `sync_registries = ["global"]`, the servers sync these registries before the plan, in that order. If a sync fails, the run stops. A sync moves what a registry offers, and never the versions of the stack, because the lock file of the stack names them.
- `values_files = ["values/prod.vars.hcl"]` names files of the fetched subpath, which are merged in their order. The `values` of the binding win over them, variable by variable. A values file holds plain values only, and no secrets. Secrets belong in the secret store or in a `secret` block of the stack.
  - `${region}` in an entry is the region of the run: the `region` of the binding, or else the region of the servers. If the binding names no region, and an entry or the `subpath` has the placeholder, the region of the servers is read before the fetch (`GET /v1/regions`, which needs no token right). No other `${...}` is accepted.
  - An entry that ends in `?` is optional: a missing file is skipped. Without `?`, a missing file fails the run.
- After an apply, the outputs of the stack are logged, but not the sensitive ones. An output `next_steps` is shown as text, as `rigger` shows it after an install. The status of the binding keeps the outputs, up to 16 KiB together, in the order of their names. If an output does not fit, the status has a note with its size in its place.
- `gitops cancel <binding>` cancels the running operation of the stack of the binding, or of each stack of a workbook binding. The servers stop the operation before its next release. With `policy.cancel_on_shutdown = true`, the daemon does this when it stops. By default, an operation runs on.

### One repository for several regions

Rigger reads `regions/<region>.vars.hcl` of a stack by itself, without an entry in `values_files`. The servers apply this file below every value of the run. So a repository that is bound in every region needs no `${region}` for that file.

Use the placeholder for values files that you keep outside that convention, or to make the region file a value of the run. The region file then wins over the entries before it:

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

In region `eu`, `regions/eu.vars.hcl` wins over `values/prod.vars.hcl`. A region without a file of its own runs with `values/prod.vars.hcl` alone. Without the entry, the region file still applies, but below `values/prod.vars.hcl`.

The region of the servers is read before the repository is fetched. If the servers do not answer, the run fails there. It also fails there if the region is no region name (letters, digits, `_`, `.` and `-`, but none of these three signs first). An entry has no empty or `..` element and ends with the file, so it names a file below the subpath whatever the region is.

`${region}` in the `subpath` picks a directory for each region instead. One binding, which is the same in the plan of every region, fetches `stacks/regions/eu` in region `eu` and `stacks/regions/us` in region `us`. A workbook binding does so too, for a [workbook per region](workbook.md#layers-one-fleet-many-regions) (`subpath = "workbook/regions/${region}"`), whose stacks are built for the same region.

For the `subpath` too, the region is read before the fetch. A subpath with another `${...}` or a `..` element is refused when the plan is checked. If a region has no directory, the run fails, as it does for a missing subpath.

## Release tests

`policy.test = "after-apply"` runs the tests of releases after an applied operation. These are the `test` hooks of the module, for every release that the operation installed or upgraded (`PUT /v1/release/<name>/test`). A release without test hooks passes.

A failed test fails the run. The failure is reported, it counts toward `max_failures`, and the run is not retried on the same commit.

If a test fails and `policy.on_test_failure = "rollback"` is set, the upgraded releases are rolled back to the revision that they had before the run, the newest first. A release that the run installed stays installed, because its removal is a prune. The default, `report`, leaves the releases as they are.

A workbook binding has `limits.test` and `limits.on_failure` in its workbook configuration instead.

## Pending image updates

An image updater opens a pull request when a newer image appears. It is a separate tool and not a part of the deployer. The daemon and the updater meet in a marker for each image. The markers are in the Norca Variable `gitops/<binding>/image-updates` in the namespace of the binding, as a JSON list in the item `entries`:

```json
[{"image": "registry.example/acme/api", "from": "1.4.2", "to": "1.4.3",
  "pull_request": "https://git.example/acme/env/pulls/7", "proposed": "2026-11-28T10:00:00Z",
  "state": "applying", "failures": 0}]
```

- The updater writes `proposed` when it opens the pull request, and `applying` when the pull request is merged. If a pull request is closed without a merge, the updater removes its entry. It proposes no version that has an entry.
- The daemon looks at the `applying` entries after each run of a binding that applies. An entry is done when a task of a job of the binding's releases runs the image at the new tag, and the latest deployment of the job succeeded. The image counts if it is the same repository, or one that ends in `/<image>`. If a deployment runs, the daemon waits for it up to 5 minutes. The daemon deletes an entry that is done, logs this (phase `IMAGE`) and sends a notification (`image-updated`). The entry of an image that does not run yet stays `applying`.
- If the operation or a [release test](#release-tests) fails, or if a deployment failed or did not end, the daemon marks the entry `failed` and counts the failure. It logs the failure and sends a notification (`image-failed`). A run that failed before the operation of the servers (a fetch, a signature) leaves the entries alone. The updater does not propose a failed version again until somebody deletes the marker: `gitops images <binding> --delete <image>`.
- `gitops images <binding>` lists the markers with their state, failures and pull request.

## Destroy and rollback

`gitops status --releases` lists the releases that the stacks of each binding own, with their revision and phase.

### Destroy a binding

`gitops destroy <binding>` uninstalls every release that the stack of the binding owns. For a workbook binding, it does this for each stack, in reverse order. The command lists the releases and asks you, unless you give `--yes`. Then it uninstalls the releases through the stack destroy of the servers and pauses the binding, so that the next push or poll does not install the stack again. The pause comes after the last release. If the destroy fails, or if a push comes while it runs, the binding is not paused, and the daemon can install the stack again. To prevent this, run `gitops pause` before `gitops destroy`.

`gitops resume` lets the binding run. The next poll then installs the head again, because no commit counts as good after a destroy. A push, a poll or a drift never starts a destroy.

### Destroy a Binding object

`gitops destroy --object <namespace>/<name>` does the same for a Binding object of the operator [norca-gitops](gitops-operator.md#the-cli). The binding and its status are then those of the object. The servers are asked with the token of the command (`--norca-token-env`), and not with a token of the Binding. The token of the command also needs `write-status` on the object, which the command checks first.

The command pauses the object in its spec (`paused`, `pause_reason`) before it uninstalls anything, because otherwise the operator would install the stack again. It then waits until the operator took the pause and runs nothing. It destroys only if the stacks and releases are still the ones that it listed.

If the destroy fails, the object stays paused. `gitops resume --object` lets the operator install the stack again. The [steps](gitops-operator.md#the-cli) say what each refusal leaves.

### Roll back a binding

`gitops rollback <binding>` applies the last good commit of the binding, or the commit that you give with `--commit C`. If a later commit failed (an apply or a test), the last good commit is the last applied one. Otherwise it is the one that was applied before the last.

The rollback checks the signature of this commit as a run does. It pauses the binding until the tag or branch that the binding follows gets another commit, or until another tag is pushed that `filter_tags` lets in. So neither the next poll nor an `apply` puts the head there again. `gitops resume` ends the pause at once. If the binding was paused before by `gitops pause` or `gitops destroy`, only `gitops resume` ends its pause.

If the run of a binding only plans (the mode is `plan-only`, or the commit has a freeze file), the binding is not rolled back. The command fails and leaves the status alone.

To roll back one release, use `norca rigger release rollback`, or `workbook rollback` for a workbook.

## Signed commits and tags

A binding with a `verify` block runs a stack only from a commit or tag that is signed with one of the keys of the block:

```hcl
binding "platform" {
  # ...
  verify {
    public_keys = ["!file:keys/release.asc", "!file:keys/ci.asc"]
    # enabled = false turns the check off and keeps the keys.
  }
}
```

- `public_keys` are armored PGP public keys, inline or with `!file:`. Only PGP signatures count. A commit that is signed with an SSH key or an X.509 certificate is refused.
- A branch or commit needs a signed commit. A tag needs a signed annotated tag that points at its commit, or a signed commit. The rule for a tag is also the rule for a `ref` that names a tag, by its name or by its full name (`refs/tags/v1`). It holds on every path (the poll, the webhook, `gitops sync`, a heal and a rollback). A rollback, a heal and `gitops run --commit` also accept a commit that a signed tag of `filter_tags` points at. A signed tag counts only under the name that is inside the tag. So a person who can push, but who has no key, cannot give an old signed tag a new name.
- Only the fetched commit is checked, and not its history. So an unsigned ancestor is accepted.
- An archive has no signatures, so a binding with a `verify` block always clones the repository. This takes longer and needs more memory.
- If the check fails, the run stops. This is so in `apply`, in `gitops run` and in the daemon, where the logs show the failure. If the check succeeds, the logs show it with the phase `VERIFY`.
- The check runs in the deployer. The servers record who signed as the deployer says it, and they check nothing of it. So a token with the right to write releases can send them any stack.

`gitops run` has the flag `--verify-key-file`, which you can give more than once. With `--no-verify`, it skips the check of a binding once. The run then applies only on servers that evaluate stacks in a process of their own ([unsigned stacks](#unsigned-stacks)). With `--mode plan-only` it plans on any servers.

## On apply

`apply` runs every stack binding after the stack of the plan. It skips a workbook binding and says so, because only `gitops daemon` and `gitops run` can apply one. For a stack binding, it fetches the stack of the binding, and the servers plan it. If the stack is not in sync, it is applied, or with `plan-only` its plan is shown. `apply` does this through the CLI of the first server, which must run Linux.

Before `apply` runs a binding, it reads the [status](#status-retries-and-pause) of the binding. So it takes the head of the [tag or branch that the binding follows](#the-tag-or-branch-that-a-binding-follows), and not always the branch of the plan. In these cases it leaves the binding out, gives the reason, and goes on with the next one:

- The binding is [paused](#pause), also by `gitops destroy`. After a `gitops rollback`, the binding is left out until there is a new commit.
- It is outside its [change window](#the-change-window).
- A person [rejected](#approval) a deployment of the version.
- The filters or the repository of the binding changed, and its tag [no longer counts](#the-tag-or-branch-that-a-binding-follows).

`apply` has no flag to run such a binding. Use `gitops run --force`. A [freeze file](#the-freeze-file) counts in both: the binding is only planned.

If somebody deleted the tag on the Git host, `apply` stops at the binding and names the tag. `gitops sync` makes the binding follow the branch of the plan again.

## gitops run

```shell
norca-deployer gitops run \
  --provider forgejo --url https://forgejo.internal/acme/platform-env.git \
  --branch main --subpath stacks/platform --token-env GIT_TOKEN \
  --verify-key-file keys/ops.asc \
  --namespace platform --var replicas=5
```

Without `--url`, the command runs a binding of the plan (`--binding`, by default the first), and the flags override the binding. It runs the binding at the [tag or branch that it follows](#the-tag-or-branch-that-a-binding-follows), unless you name another one with `--branch`, `--tag`, `--ref` or `--commit`.

For the reasons for which [`apply`](#on-apply) leaves a binding out, this command does not run it either. It names each reason and ends with the exit code `3`. To run the binding anyway, add `--force`:

- `--force` runs the binding once. It does not end a pause, so the daemon still runs nothing.
- A [freeze file](#the-freeze-file), the mode `plan-only` and `prune` count also with `--force`.
- If you name the version yourself, for example with `--tag`, it does not matter which tag the binding follows. The other reasons still count.
- `--mode plan-only` needs no `--force`, because such a run changes nothing.

A repository of `--url` has no status, so nothing holds its run back.

If you give `--url` and no `--provider`, the provider comes from the host of the URL: `github.com` is `github`, a host with `gitlab` or `gitea` in its name is that one, and any other host is `forgejo`.

`--ssh-key-file`, `--known-hosts-file`, `--ca-cert`, `--insecure-skip-tls-verify` and `--api-url` match the keys of the repository block, which "Configuration" on this page describes.

- `--mode apply` or `--mode plan-only`, `--prune` and `--full` are the [policy](#policy) of the run. A run that applies needs `--verify-key-file` or the `verify` block of its binding, unless the servers evaluate stacks in a process of their own ([unsigned stacks](#unsigned-stacks)).
- `--var name=value` gives a variable of the stack as text. The servers convert it to the type of the variable.
- `--adopt` takes over the objects that exist and that no release owns, and the releases that another stack or another package manager owns. This is for this run only, and it works for a stack binding and for a workbook binding. A binding never takes over by itself, because a push must not take over releases.

### The address and the token of the cluster

The cluster comes from `--server` or `NORCA_ADDR`, its token from `NORCA_TOKEN` (`--norca-token-env`), and its CA from `--norca-ca-cert` or `NORCA_CACERT`.

If the cluster checks the certificates of its clients (`security.verify_https_client`), the command also needs a client certificate. It comes from `--norca-client-cert` and `--norca-client-key`, or from `NORCA_CLIENT_CERT` and `NORCA_CLIENT_KEY`. If you operate the cluster, use `certs/cli.pem` and `certs/cli-key.pem` of the directory of the plan.

`gitops daemon` and the other `gitops` commands that reach the cluster have the same flags.

### The link CA in gitops run

If the plan of the binding has `security.region_links`, the run first looks after the link CA of the region, as `apply` does. But it never creates the link root:

- With the root of `ca_dir`, it installs the first intermediate of the region, or renews the intermediate ([Region links](multi-region.md#region-links)).
- It does the steps of a rotation of the link root that are due, as `gitops daemon` does ([Rotating the link root](multi-region.md#rotating-the-link-root)).

A plan-only run (`--mode plan-only`, or a binding whose policy is plan-only) only reports an intermediate and the steps of a rotation that are due. It writes, requests and installs nothing.

An error of this step stops the run before the binding. For this step, the token needs `operator:read`, and also `operator:write` if an intermediate is installed. If the root key is encrypted, the step needs the master key, but only to sign. If the root key is in the clear, the run warns about it.

The switch to the next root of a rotation needs the master key too if the key of this root is encrypted. Without it, the region stays on its present root, a warning names the last day of this root, and the run goes on.

A run with `--url` reads no plan and does not do this step.

## gitops daemon

The daemon runs where you run it, outside the cluster. The same engine also runs as a job of the cluster, with bindings that are objects. This is [the GitOps operator](gitops-operator.md).

```shell
NORCA_GITOPS_API_TOKEN=... norca-deployer gitops daemon --addr :9095 \
  --tls-cert daemon.pem --tls-key daemon-key.pem
```

Point the webhook of the provider at `POST /v1/gitops/webhook`. If several bindings share this URL, the daemon finds the bindings by their secret. `?binding=<name>` names one binding. If the name is not a binding, the answer is `401`, as it is for a wrong signature.

### The signature of a webhook

Each binding has its own `secret_key`, and the provider of the signature must fit the binding. GitLab sends no signature. It sends the `secret_key` itself, in the header `X-Gitlab-Token`. So use HTTPS for the webhook of a GitLab binding, or everyone who can read the traffic can start runs. Forgejo and Gitea signatures fit a binding of either of these two, because Forgejo sends both headers. The secrets do not leave the memory of the daemon.

### The events that run a binding

- `events` is `push` by default. `release` counts published releases, and it needs `filter_tags`. Any other event is refused when the plan is loaded.
- The push of a branch needs a match in `filter_branches`. Without `filter_branches`, it must be a push of the `branch` of the binding (by default `main`). The push of a tag needs a match in `filter_tags`. In a filter, `*` stops at a `/`.
- The repository of the event must have the path of the repository of the binding. An event that names no repository runs nothing and is logged. Pings and deleted refs run nothing.
- A binding that is pinned by `ref` follows no branch. Only a push to the branch that its `ref` names, or of the tag that it names, runs the binding. `filter_tags` does not have to name that tag. The run fetches the `ref` as the poll resolves it, and never the branch or tag of the event. So a tag that somebody pushes with the name of the branch, or a branch with the name `refs/tags/v1`, deploys nothing of its own.

### Debounce

Pushes within `debounce_duration` (5s) become one run of the latest push. A push during a run waits for the end of the run. Runs of one stack directory go one after the other.

If several triggers come within one `debounce_duration`, they become one run too. `gitops sync` counts first, then a push, then the opening of the change window, then a poll, and a heal comes last. So a push of the branch of the plan after `gitops sync` becomes a part of the sync. But if the push chooses another tag or branch, it runs after the sync, and the binding then follows it.

### The commit of a run

An event is only a trigger. The run takes the head that its branch or its tag has on the Git host when the run starts, as the poll reads it. It never takes the commit that the payload names. So an old push that is replayed or delivered again runs the current head, which is usually already in sync.

### The sources of the stacks

The daemon fetches the sources of the stacks only with the credentials of each binding and with `RIGGER_GIT_*` and `RIGGER_OCI_*`. `--use-login-credentials` adds the credentials of `rigger login` and the ssh agent of the person who runs the daemon. The risk is that a run that a webhook starts can then read every repository that this person may read.

If a source of a stack is a `file://` URL, a local path or `dir://`, it is on the machine of the daemon, and the daemon refuses it. With `--allow-local-sources` the daemon takes such sources, and everyone who can push to a binding can then read the repositories and directories of that machine. The repository of the binding itself can still be a `file://` URL.

The daemon and `gitops run` share the cache of the sources in the cache directory of the user, but only the fetches of one process wait for each other. So do not run `gitops run` as the same user while the daemon fetches.

### Proxies

With `--workbook-config`, the daemon (and `gitops run`) reaches the API through the `placement` of that startup configuration. It reaches the Git servers through the `git.proxy` of the configuration: HTTP CONNECT, SOCKS5 or an SSH bastion ([Placement and proxies](workbook.md#placement-and-proxies)).

The sources of a stack on the Git host of the binding take the same hop. A source over ssh on this host is refused, so write it as `https://`. An OCI source on this host is fetched directly, and not through the hop.

`placement.inbound = "none"` says that no webhook can reach the daemon, so the bindings poll.

### The link CA in the daemon

If the plan has `security.region_links`, the daemon looks after the link CA of the region when it starts and then every hour. It does this whatever the bindings do and whatever their mode is:

- It renews the intermediate of the region if less than a third of the lifetime of the intermediate is left, or if a request is pending (`norca mtls link-ca request`). It never creates the link root ([Region links](multi-region.md#region-links)).
- It rotates an `AUTO_GENERATE` link root on its own. It prepares the next root in `ca_dir`, makes the region trust it, switches the region after the activation delay, and lets the previous root go after 24 hours and `previous_root_grace` (default `1h`) ([Rotating the link root](multi-region.md#rotating-the-link-root)). If a pass says that it changed `ca_dir`, commit `ca_dir` after it.

A pass is logged with the phase `MAINTAIN` if it changed something, or if its warnings differ from those of the pass before. Such a warning is about a root key in the clear, or about the end of a root that the daemon does not rotate. A failed pass is logged with `FAILED`. These entries name no binding, so `gitops logs` without a binding shows them.

For this, the daemon needs the token and the master key that `gitops run` needs for it. The daemon reads the plan and the master key when it starts. Restart it after you add or change `security.region_links` or the master key.

### The API of the daemon

`GET /v1/gitops/logs`, `/v1/gitops/status` (with the status of each binding) and `POST /v1/gitops/sync/<binding>` need `Authorization: Bearer <token>` with the token of `NORCA_GITOPS_API_TOKEN` (`--api-token-env`). If the daemon has no such token, they answer on the loopback interface only. The request must then name `localhost` or a loopback address as its host, and the daemon refuses requests that a web page sends. If the daemon is behind a reverse proxy on the same machine, set a token, because every client then looks local.

### The log of the daemon

```shell
norca-deployer gitops logs platform --tail 50
norca-deployer gitops logs platform -f
```

An entry of the log names the binding, the commit and, as soon as the run knows them, the stack and the operation. Its phases are:

- `TRIGGER`, `FETCH`, `VERIFY`, `PLAN`, `APPLY`, `OPERATION` (a record of the log of the operation) and `SUCCESS` or `FAILED` for a run.
- `MAINTAIN` for the link CA of region links.
- `NODES` for the [check of the nodes](#check-the-nodes).

`-f` prints every entry that is logged after the ones shown (`GET /v1/gitops/logs?after=log-<n>` gives them all, with the newest ID in the header `X-Gitops-Log-Last`). If the log dropped entries before they were read, because there were more than `log_buffer_size` in between, `-f` says how many (`X-Gitops-Log-Missed`). When the daemon restarted, its IDs start again at `log-1`. `-f` then says so and prints the new log from its start (`X-Gitops-Log-Restarted`).

The logs are in memory (`log_buffer_size` entries, which the bindings share). When the daemon stops, the logs and the pending events are lost. The status of the bindings is in the cluster and stays.

A webhook request with a wrong signature is logged at most once a minute, with the number of those that were refused in between. So such requests cannot push the runs out of the log. The metric `norca_deployer_gitops_webhook_deliveries_total{result="unauthorized"}` counts each of them.

The daemon runs where you start it. `apply` does not install it into the cluster.

### Check the nodes

The daemon can also compare the installed nodes with the plan, as [`norca-deployer plan`](how-apply-works.md#see-the-changes-first-with-plan) does. So you hear of a node that somebody changed by hand, or that an `apply` did not finish. The daemon only reports and changes nothing on a node.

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

Without `node_drift_interval` there is no check. The shortest interval is `10m`. The first check starts with the daemon. Each later one starts this long after the end of the one before, so two checks never run at the same time. A check ends after 24 hours at the latest. The nodes that it did not get to by then count as not compared.

#### What the check needs

The check needs more than the bindings do:

- A login to the nodes and to their [bastions](configuration.md#bastions) that works without a person.
- The master key, if the plan or the files of `apply` are encrypted with it.
- The directories `.norca-deployer/` and `certs/` beside the plan file. The key of the CA is not needed. If the daemon runs on another machine than `apply`, copy `certs/` there again after each step of a [rotation of the cluster CA](ca-rotation.md), and restart the daemon.

The best login for a daemon is a key file. An [SSH agent](configuration.md#ssh-agent-and-certificates) usually ends with the session of its user, and a token can want a touch. A certificate ends after some hours, so another tool must renew it in time. If the agent is gone or a certificate ended, the nodes that need it count as not reached, and the log gives the reason. The other nodes are compared as usual.

If something is missing when the daemon starts, such as the file of a key or of a certificate, the daemon does not start and says why. A certificate that ended, or an agent that is away or lacks the key, does not stop the daemon, because this can change later and the bindings do not need these logins. In this case a warning is in the log, with the phase `WARN`, and on the standard error. The check reaches these nodes again when the login works.

The check asks the servers nothing, so it needs no ACL token. Because the machine of the daemon can log in to each node, protect it like the machine on which you run `apply`. If a node has a host key that this machine does not know, the log shows the key, and the daemon does not record it.

#### When the plan changes

The daemon reads the plan file when it starts. If you change the plan file or a file of its [inventory directory](inventory.md), each check fails with `the plan changed since the daemon started; restart the daemon` until you restart the daemon. Until then, the [metrics](#metrics) of the nodes keep their old values and no event is sent. So nothing says that a node is well again, even if the `apply` of the changed plan repaired it. Restart the daemon after each `apply` of a changed plan.

The daemon does not notice an `apply` from another machine with another plan file. Healthy nodes then differ from the plan that the daemon has. What `plan` [cannot see](how-apply-works.md#what-plan-cannot-see), the daemon does not see either.

#### What a check reports

Each check is an entry of the log with the phase `NODES`, for example:

```text
4 nodes compared with the plan, 3 of them for the first time since the start: 1 differs, 1 not reached. Differs: norca-worker-01 (update /etc/norca.d/norca.hcl; the agent restarts: the configuration changes). Not reached: norca-worker-03 (connection error: failed to dial SSH target (10.8.0.22:22): dial tcp 10.8.0.22:22: i/o timeout)
```

A check that failed has the phase `FAILED`. The [metrics](#metrics) have the numbers of the last check that ended well.

The event `node-drifted` goes to the [notifications](#notifications) in these cases:

- Other nodes differ from the plan than at the last event.
- A node differs in another way.
- No node differs anymore. This event is sent once.

The same difference is not sent again. A node that was not reached or not compared is no reason for an event, but if it differed before, it still counts.

The daemon keeps these results only in memory. After a restart it sends an event again for a node that still differs. It sends no event if the difference went away in the meantime, so close such an alert by hand.

#### Changes during a check

An `apply` that runs during a check looks like an `apply` that left the restart of an agent open. So an open restart counts as a difference only when the next check finds it too. It then counts by mistake if one `apply` takes longer than the time between two checks, or if two `apply` runs meet two checks in a row. Choose an interval that is longer than an `apply` usually takes.

Other changes of an `apply` that runs during a check can cause an event at once, and the next check corrects it.

Some files are only named in the plan, for example the file with the Consul token or the `config_file` of `docker`. A check reads them once, at its start. If one of them changes during the check, the daemon does not use the result, and one more check begins at once. If a file changes during this second check too, an entry of the log names the file, and the next check begins after the usual interval. This is no failure. It sends no event and leaves the metrics as they are.

The daemon does not notice a change of a program, a module or a script during a check.

#### Addresses, time and memory

If the deployer finds the address of a node by its [network card or a range](networking-and-tuning.md#the-address-of-a-node), each check reads it again. For a node that does not answer, the address of an earlier check or of its last `apply` counts.

A check looks at 5 nodes at a time. A node that does not answer takes 15 to 30 seconds, and one that hangs takes about 3 minutes.

The connections stay open until the check ends. Each of them takes an open file and about 0.2 MB of memory, so by calculation 1000 nodes need 0.2 GB and 10000 nodes need 1.7 GB. If somebody lowered the limit of open files (`LimitNOFILE` of systemd, `ulimit -n` of a shell), make sure that it is higher than the number of nodes. The SSH server of a bastion also has one open file for each node behind it.

If two daemons check the nodes, both send each event. [The GitOps operator](gitops-operator.md) does not have this check.

## Notifications

The daemon posts an outgoing webhook for these events:

- `applied`: a binding is applied, or deployments that waited for an approval succeeded.
- `failed`: a run failed, or a deployment failed after its approval.
- `degraded`: a binding turned `Degraded`. It failed `max_failures` times and waits for a new commit or `gitops resume`.
- `drifted`: the drift of the releases of a binding changed. The event is not sent at every check.
- `healed`: a drift is healed.
- `image-updated`, `image-failed`: a [pending image update](#pending-image-updates) is applied, or it failed.
- `awaiting-approval`: the deployments of an apply wait for the approval of a person. This is no failure.
- `rejected`: a deployment was rejected, or a newer version replaced it. The summary of a replaced deployment says "was replaced by a newer version", and the summary of a rejection says "was not approved".
- `node-drifted`: this event comes from the [check of the nodes](#check-the-nodes) and belongs to no binding.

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

- `json` posts the notification as an object: `event`, `binding`, `commit`, `operation`, `summary`, `error`, `drifted` (the drifted releases and resources), `nodes` (of `node-drifted`, see below) and `time`. `slack` and `mattermost` post a text message.
- `url` takes `!enc:` and `!file:` like the other secrets, and it is never logged. If a delivery fails, the log has the name of the notification.
- A delivery never holds a run up. After a network error, a 5xx or a 429, the daemon tries it again twice, but not after another 4xx. When the daemon stops, it waits for the deliveries under way. If the third try fails, the event is lost. The metric `norca_deployer_gitops_notifications_total` counts it, and the log has an entry.
- A notification with `bindings` does not get the event `node-drifted`, and the deployer refuses one that names both. Use a notification of its own for the nodes. `validate` warns if a notification names the event and `node_drift_interval` is not set.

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

The counts are complete, but each list has at most 20 nodes, and a node has at most 5 changes. `more_changes` of a node is the number of the others. A node can be in `drifted` and in one of the other lists at the same time, if an earlier check found the difference and the last one did not get to the node.

## Metrics

`GET /metrics` of the daemon serves Prometheus metrics. It is behind the API token, as the status is, so a scraper sends `Authorization: Bearer <token>`.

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

The gauges of the bindings come from the status of the binding, whenever the daemon reads or writes it. So after a restart they appear with the first poll or drift check. The time since the last good apply is `time() - norca_deployer_gitops_last_applied_timestamp_seconds`. An alert on `norca_deployer_gitops_degraded == 1` finds a binding that stopped trying.

The last five metrics are there only with the [check of the nodes](#check-the-nodes), and its gauges appear after the first check that ended well. They count the nodes that differ from the plan, the nodes that were not reached, and the nodes that were reached but not compared to the end. A check that fails leaves the gauges as they are, so also make an alert on `increase(norca_deployer_node_checks_total{result="error"}[1d]) > 0`.

One node that is away can leave many others not compared, because the firewall rules of a node can need an address that only another node knows. This happens only when neither an earlier check nor an `apply` kept that address.

`norca_deployer_certificate_expiry_timestamp_seconds` is the end of a certificate in Unix seconds. Its label is `cluster_ca`, `node_ca`, `libvirt_ca`, `link_root`, `local/<file>` for a client certificate beside the plan, or `node/<name>`. The query `norca_deployer_certificate_expiry_timestamp_seconds - time() < 14 * 86400` finds the certificates that end within 14 days. The certificates of the machines of the node scaling operator are not here. [`norca-deployer status`](status.md#certificates) shows them.

## Pull requests: checks in CI

You can check a pull request before it is merged, in the CI of the repository. The first checks need no cluster, only the `rigger` program:

```shell
rigger fmt --check .                       # every .hcl file formatted
rigger stack validate stacks/platform      # the stack evaluates, its lock file fits
rigger module test modules/web             # the tests of the stack's own modules
```

A plan against the cluster needs a token that may read. The plan-only token of the binding is enough:

```shell
NORCA_ADDR=https://norca.example:4646 NORCA_TOKEN=$PLAN_TOKEN \
  norca rigger stack plan stacks/platform --values values/prod.vars.hcl
```

`norca rigger stack plan` ends with exit code 0 if nothing would change, with 2 if something would change, and with 1 after an error. If a CI step must fail only on an error, let it take a 2 as a success. For a workbook, `norca-deployer workbook plan --detailed-exitcode --out plan.json` does the same for every stack and keeps the plan for the apply (doc/workbook.md).

## Without a network: a vendored stack

If the deployer reaches no module source, it packs only what the repository holds. The daemon then needs a Git server that it can reach, and nothing else. Vendor the stack, so that each of its modules and parts is local:

1. On a machine that reaches the sources, run `rigger stack sync`, which writes the lock file. Then run `rigger stack vendor stacks/platform`. The modules go into `vendor/modules/` of the stack, the published parts go into `parts/`, and the lock file is removed. You cannot vendor a region stack with a fleet part outside it (`../../fleet`). In this case, keep the modules in `modules/` of the fleet and of the region stack.
2. Push the vendored stack to the Git server that the daemon watches. The run packs it from the repository alone, and `sync_registries` stays empty.

A vendored module is a local source, so it is never signed for the servers. An admission policy that asks for signed modules of a registry refuses it. A cluster that requires signed modules needs a registry that it can sync, such as a mirror of the global registry on the internal Git server.

A bundle that you import into the cluster (`norca rigger bundle import`) serves what the servers fetch by name. This is a published stack that is bound with `source`, and the installs from the catalog.
