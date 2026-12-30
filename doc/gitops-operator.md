# The GitOps operator

<!-- description: norca-gitops runs the GitOps controller inside the cluster as the operator of the Binding objects: a Binding names a repository, a workbook or a published stack and the secrets of its credentials and tokens. Install, the Binding, secrets and allowed_urls, the webhook, high availability and the CLI. -->

`norca-gitops` is the [GitOps](gitops.md) controller **run in the cluster**. It is a job of Norca, installed by the
Rigger module `norca-gitops`, and it is the operator of the objects of the kind `gitops.norca.io/Binding`: a
**Binding** is a binding of the GitOps daemon written as an object of the cluster, with the names of secrets in
place of its credentials. The operator fetches, verifies, plans, applies, heals, tests, rolls back and notifies as
`gitops daemon` does, with the same engine and the same [policy](gitops.md#policy); what it adds is that the
bindings live in the cluster, are changed with `norca object apply`, and keep their status in their own object.

**When to use which:**

| | `gitops daemon` / `workbook watch` | `norca-gitops` |
| --- | --- | --- |
| Runs | on a machine you keep, outside the cluster, or as a job you set up | as a job of the cluster, from a module |
| Bindings | in a plan or a startup configuration file | objects, in the namespace of the team |
| Credentials | in the file, `!env:`, `@file`, `!enc:` | in the secrets of the namespace, read at every run |
| Status | the Variable `gitops/<binding>/status` | the object of the Binding (`status`), and its events |
| High availability | none; one process | `count = 2` or more, one leader |
| Works when the cluster is down | yes | no: it is part of the cluster |
| Regions | any, one block per region | the region of the agent it runs on |

Use the daemon or the watcher to **bring a cluster up** and to keep a platform that must be repaired even when the
cluster is down. Use the operator when the teams of a running cluster should connect their own repositories
**without a deployer machine**, each with the secrets and tokens of its own namespace. Both can run side by side;
they must not claim the same release or object.

## Install

The operator is the module `norca/norca-gitops` of the global registry. It registers the object kind, binds an ACL
policy to its job and runs one instance, or several with leader election. The module needs the namespace
`norca-system` (the namespace of the operator modules), which it does not create:

```shell
norca namespace apply -description "Norca operators" norca-system   # once
norca rigger registry sync global
norca operator api -namespace norca-system -X PUT /v1/rigger/install <<'EOF'
{"Release": "norca-gitops", "Registry": "global", "Module": "norca/norca-gitops", "Version": "~> 0.1"}
EOF
norca rigger release status norca-gitops -namespace norca-system
```

- **The binary** `norca-gitops` must be on the nodes (`/usr/local/bin/norca-gitops` by default), built in a checkout
  of this repository with `go build -o norca-gitops ./cmd/norca-gitops` (Go 1.27.4), or the job runs an image with
  `driver = "docker"`. **The build needs [bacanoo-io/norca](https://github.com/bacanoo-io/norca) checked out beside
  this repository** (`../norca`): `go.mod` takes the Norca API client and the controller SDK from there. The
  variables of the module are `binary` (the path on the nodes), `image` (the container image, with the binary as
  its entrypoint) and `driver` (`exec`, `raw_exec`, `docker`).
- **High availability:** `count = 2` (up to 5) runs the instances on different nodes with `-leader-election`. They
  share a lease, the Variable `controller-lease/norca-gitops` in the lease namespace (`norca-system`), and only the
  holder of the lease runs the Bindings; a standby takes it over when the leader stops renewing it. A run the old
  leader could not finish is no failure: it writes no status and sends no `failed` or `degraded` notification. Its
  Binding stays `Applying` until the new leader, which polls every Binding at once, takes that for an interrupted
  run and runs the Binding again, also at the commit it already applied. The lease is not a resource of the
  release, so uninstalling leaves it.
- **One operator serves one region**, the region of the agent it runs on. A Binding's `spec.region` is empty or that
  region.
- The flags `-namespace` (`*`, every namespace, by default), `-workbook-namespace` (`norca-system`),
  `-lease-namespace`, `-workers`, `-resync` and `-listen` are the variables `namespace`, `workbook_namespace`,
  `lease_namespace`, `workers`, `resync` and `port` of the module. With one `namespace` that is not the workbook
  namespace, set `workbook_namespace` to it too, or workbook Bindings are not served.
- **The sources of the stacks** are fetched into `rigger-sources/` of the data directory, which stays from one run to
  the next: `-data-dir`, by default `data/` of the allocation directory (`NORCA_ALLOC_DIR/data`), kept across
  restarts of the task. Without a task environment and without the flag, each pack fetches into a temporary
  directory. Only the credentials and the CA of a Binding's repository are used, for the sources at its origin
  (scheme, host and port). A source on the operator's node (`file://`, a local path, such as the copy of another
  Binding's repository in that directory) is refused unless the operator runs with `-allow-file-urls`.
- **A repository on the operator's node** (a `file://` URL or a local path) is refused: such a Binding is `Degraded`.
  `-allow-file-urls` (the variable `allow_file_urls`) takes them, for a lab only: every author of a Binding may then
  read the Git repositories of the node, all of the node under `raw_exec`.

The module's README in the registry lists the variables and the ACL policy it binds. **The operator's own identity
never applies**: with it the operator reads, and writes only the status, the events and the finalizers of the
Binding objects (the capabilities `write-status`, `write-events` and `manage-finalizers` of its policy) and its
lease; the API client it reads with refuses every request that is not a GET. Everything else that changes the
cluster, the plans, applies, heals and the markers of the image updates, goes with the tokens of the Binding
(below). There is no status Variable: the status is in the object.

## A Binding

A Binding has **exactly one source**, `repository` or `published`, and is written like any object:

```hcl
kind      = "gitops.norca.io/Binding"
name      = "shop"
namespace = "apps"

spec {
  repository {
    url         = "https://git.example.com/apps/shop.git"
    branch      = "main"
    subpath     = "stack"
    auth_secret = "gitops/shop/repo"
  }

  tokens {
    default = "gitops/shop/token"
  }

  values = {
    replicas = 3
  }
  values_secret = "gitops/shop/values"

  webhook {
    secret = "gitops/shop/webhook"
    events = ["push"]
  }

  policy = {
    mode          = "apply"
    poll_interval = "5m"
  }

  notifications = [
    { name = "chat", url_secret = "gitops/shared/chat", format = "slack" },
  ]
}
```

```shell
norca object apply shop.binding.hcl
norca object list gitops.norca.io/Binding -namespace apps
```

The binding of this example is a **stack binding**: it applies the stack at `stack/` of the repository into the
namespace of the Binding (`apps`), with the token named in `tokens.default`.

A **workbook Binding** has `workbook {}`: its `subpath` is the root of a [platform workbook](workbook.md), and it
writes into the namespaces of the workbook's stacks. It is allowed **only in the workbook namespace**
(`norca-system` by default), since it writes into many namespaces:

```hcl
kind      = "gitops.norca.io/Binding"
name      = "platform"
namespace = "norca-system"

spec {
  repository {
    url         = "https://git.example.com/platform/workbook.git"
    branch      = "main"
    subpath     = "workbook"
    auth_secret = "gitops/platform/repo"
  }

  workbook {}

  tokens {
    default = "gitops/platform/token"
    plan    = "gitops/platform/read-token"
    scoped = [
      { name = "apps", secret = "gitops/platform/apps-token", stacks = ["workbook-ns-apps"] },
    ]
  }

  key_secret = "gitops/platform/key"

  limits = {
    max_changes = 50
    prune       = false
  }

  policy = {
    mode          = "apply"
    poll_interval = "2m"
  }
}
```

### The fields of the spec

| Field | Meaning |
| --- | --- |
| `repository` | The Git repository: `url`, `branch` or `ref`, `subpath`, `provider` (`forgejo`, `gitea`, `github`, `gitlab`; guessed from the host when empty), `api_url` (GitHub Enterprise, GitLab), `project_path` (GitLab), `known_hosts`, `ca_cert_pem`, and `auth_secret`, the secret of its credential. `${region}` in the `subpath` is the region of the operator, as [in the daemon](gitops.md#one-repository-for-several-regions) |
| `published` | A published stack of a registry instead of a repository: `source`, `version`, `registry`, as [a published stack](gitops.md#a-published-stack) |
| `workbook` | `{}` makes the Binding a workbook Binding (the workbook namespace only) |
| `region` | Empty or the region of the operator; another one is refused |
| `values` | Plain values of the variables of the stack or workbook |
| `values_secret` | A secret whose every item is a value too (for sensitive ones); an item that is also in `values` is refused |
| `key_secret` | The secret with the master key of the `!enc:` values |
| `values_files` | Values files (`*.vars.hcl`) of the `subpath`, merged in their order below `values`; `${region}` is the region of the operator and a trailing `?` makes a file optional, as [in the daemon](gitops.md#registries-values-files-outputs-and-cancel); not of a workbook or published Binding |
| `tokens.default` | The secret with the Norca token every run applies with |
| `tokens.scoped[]` | A workbook Binding: `name`, `secret` and the `stacks` (names or patterns) the token is used for |
| `tokens.plan` | A workbook Binding: the token of the plans and reads (a read-only token) |
| `verify` | `public_keys`: the armored PGP keys; a commit or tag must be signed by one of them |
| `webhook` | `secret` (the secret with the key of the forge's signatures), `events`, `filter_branches`, `filter_tags` |
| `policy` | The `policy` block of a binding of the daemon (`mode`, `prune`, `prune_data`, `poll_interval`, `drift`, `max_failures`, `window`, and so on); a key it does not have is refused. Without `prune_data` a run never deletes the secrets of a namespace: it fails at the plan and names them ([GitOps](gitops.md#policy)) |
| `limits` | A workbook Binding: the `limits` block of the workbook's startup configuration (`max_changes`, `prune`, `kinds`, `on_failure`, `rollback_scope`, `test`) |
| `sync_registries` | The registries the servers sync before the plan, in this order |
| `notifications[]` | `name`, `url_secret`, `format` (`json`, `slack`, `mattermost`) and `events`: outgoing webhooks of the Binding's events |
| `paused`, `pause_reason` | Stop the runs, and say why: [below](#the-cli) |
| `sync_request`, `resume_request` | A new value runs the Binding once, or clears its failures: the CLI sets them to the time |

**The schema and the rules of the kind refuse a bad spec when it is written** (a secret outside its prefix, two
sources); the operator checks it again and shows a spec it cannot run as `Degraded` in the status of the object.

### One repository for several regions

Each region runs its own `norca-gitops`, and a Binding is an object of its region: the same Binding, applied in
every region, serves them all from one repository. Rigger already reads `regions/<region>.vars.hcl` of the stack
by itself, below the values of the run; `${region}` in `values_files` is for files kept outside that convention,
or to lift the region file over the entries before it. In an HCL object file `${` starts an expression, so it is
written `$${region}`; a JSON spec has `${region}` as it is:

```hcl
spec {
  # ...
  values_files = ["values/prod.vars.hcl", "regions/$${region}.vars.hcl?"]
}
```

## Secrets and tokens

A Binding never holds a credential. It names **secrets of its own namespace**, and the operator reads each one at
every run and keeps none, so a rotated or revoked secret counts from the next run on. The paths are only:

- `gitops/<name of the Binding>/...`, the secrets of this Binding, and
- `gitops/shared/...`, secrets the namespace shares between its Bindings (a chat webhook, say).

Any other path, and a `.` or `..` segment, is refused by the schema and by the operator. The items it reads:

| Secret of the Binding | Items |
| --- | --- |
| `tokens.default`, `tokens.plan`, `tokens.scoped[].secret` | `token`: a Norca token |
| `repository.auth_secret` | `token` (an HTTP token of the repository) **or** `ssh_private_key`, and `allowed_urls` |
| `notifications[].url_secret` | `url` and `allowed_urls` |
| `webhook.secret` | `key`: the key of the signatures of the forge's webhook |
| `key_secret` | `key`: the master key of the `!enc:` values |
| `values_secret` | every item is the value of a variable of the same name. In a workbook Binding the items are value forms, as the values of a workbook: a leading `@`, `!env:`, `!generate:` or `!enc:` changes what the item means (`@` and `!env:` are refused), and there is no escape |

```shell
norca secret put -namespace apps gitops/shop/repo \
  token=... allowed_urls=$'https://git.example.com/apps\nhttps://git.example.com/api/v1/repos/apps'
norca secret put -namespace apps gitops/shop/token token=...
norca secret put -namespace apps gitops/shop/webhook key=...
norca secret put -namespace apps gitops/shared/chat \
  url=https://chat.example.com/hooks/... allowed_urls=https://chat.example.com/hooks
```

### allowed_urls

A repository secret and a notification secret have the item **`allowed_urls`**: URL prefixes, one per line. **A
credential is sent only to a URL that has one of them as its prefix**: the same scheme and host, and a path that is
equal or below at a segment boundary.

| `allowed_urls` | The URL | Sent? |
| --- | --- | --- |
| `https://git.example.com/apps` | `https://git.example.com/apps/shop.git` | yes |
| `https://git.example.com/apps` | `https://git.example.com/apps-evil/x.git` | no, not at a path boundary |
| `https://git.example.com/apps` | `http://git.example.com/apps/shop.git` | no, another scheme |

**A secret without `allowed_urls` is not used.** A Binding whose URL is not covered fails with an error that names
the secret, and nothing is sent to that host. The error of a repository names the URL it refused too (with
credentials removed); the error of a notification names the host only.

**For an HTTP token the forge API URL must be covered too**, not only the repository URL: the operator sends the
token to the API of the forge to read the head and fetch the archive. For Forgejo and Gitea that is
`<base>/api/v1/repos/<owner>/<repo>` (`https://git.example.com/api/v1/repos/apps/shop`), for github.com
`https://api.github.com/...`, and the `api_url` of a GitHub Enterprise or GitLab Binding. So the secret of the
example above needs two prefixes, which is why the command writes two lines:

```text
https://git.example.com/apps
https://git.example.com/api/v1/repos/apps
```

An error `repository.auth_secret <path>: the API of the forge: ...` means the second one is missing. A repository
read with an **SSH key** (`ssh_private_key`, no `token`) uses no API: its secret needs only the prefix of the
repository URL, for example `ssh://git@git.example.com/apps`.

### The security rule

**The right to write a Binding in a namespace is the right to use that namespace's GitOps secrets**, each of them
only towards its `allowed_urls`: whoever writes a Binding can make the operator read `gitops/<name>/...` and
`gitops/shared/...` of the namespace and send them to the URLs the secret's owner allowed, and to nowhere else.
Everything follows from that:

- **The operator's own identity never applies.** It reads the Bindings and the named secrets, and writes only the
  status, the events and the finalizers of the objects. A stack Binding without `tokens.default` is `Degraded` with
  "no token for stack <namespace>/<name>". A stack of a workbook Binding that no token covers (no scoped token
  names it and there is no `tokens.default`) blocks the run: nothing is applied, and the Binding is `Failed` with
  "no token for stack <name>", not retried. Neither is **ever** applied with the operator's identity. What a
  Binding may change is what its token may.
- **In a workbook Binding each stack goes with its own token**: the scoped token that names it, else
  `tokens.default`. That holds for everything done to the stack, not only its plans and applies: a heal that sets a
  release back to its deployed revision, the cancel of its running operations and the reads of what it runs when
  the image updates are settled. A stack that no token covers is left alone ("no token for stack <name>": a heal
  that would touch it heals nothing). The marker of the image updates is the Binding's, not a stack's: it goes with
  `tokens.default`, and without one the image updates are not settled (a warning in the log).
- **A repository on the operator's node** (`file://`, a local path), a Binding's or a source of its stacks, is
  refused unless the operator runs with `-allow-file-urls`, which lets every author of a Binding read the Git
  repositories of that node, the copies of the other Bindings' sources in its data directory among them.
- **A secret reference is a path in the Binding's own namespace**, below its own prefix or `gitops/shared/`. A
  Binding naming `gitops/other/token` is `Degraded` and reads nothing.
- **A workbook Binding is only in the workbook namespace**, which only operators of the platform write to.
- **The ACL policy of the operator** grants `read-secret` on `gitops/*` of the served namespaces on the path rule
  only, never on a whole namespace. Serve one namespace with `namespace = "apps"` when the operator should not see
  the others.
- Rotate by writing the secret again; revoke by deleting it, or the token.

## The webhook and the leader

The operator listens on the port `http` of its job, with the service `norca-gitops`. A forge's webhook goes to

```text
http://<address of the service>/webhook?binding=<namespace>.<name>
```

for example `?binding=apps.shop`. It is signed with the `key` of the Binding's `webhook.secret`, as the
[daemon's webhook](gitops.md#gitops-daemon), and runs the Binding on a matching push or release; an unknown
Binding, one without a webhook and a wrong signature are all answered with the same 401.

- **Only the leader takes a webhook.** The service check is `/healthz/leader`, which only the leader passes, so a
  route that follows the healthy instances of the service reaches the leader. A push that reaches a standby is
  answered with 503, and the next poll of the leader (`policy.poll_interval`) catches it up. The standbys fail the
  check by design.
- `GET /healthz` says the process is alive, `GET /metrics` serves the series of the operator and of the
  [daemon's metrics](gitops.md#metrics).

## The CLI

`gitops status`, `pause`, `resume`, `sync` and `destroy`, and `workbook status`, `pause`, `resume` and `sync`, take
**`--object <namespace>/<name>`** for a Binding object instead of a binding name, over the HTTP API of the cluster;
the token of the CLI needs `write` on the object, and for `destroy` also `write-status`, the right to write its
status, beside what the destroy of the stacks needs.

- **`gitops ... --object`** reaches the API with the cluster flags (`--server`, `--norca-token-env`, the CA and the
  client certificate, or `NORCA_ADDR`, `NORCA_TOKEN`, ...), directly: run it where the API is reachable.
- **`workbook ... --object`** reaches the API as the other workbook commands do: through the region block of the
  [startup configuration](workbook.md#the-startup-configuration) (`--config`, `--region`), with its address, token
  and CA, and its **placement and proxy**, so it works from a laptop through the bastion of the configuration. The
  flags `--server`, `--norca-token-env`, `--norca-ca-cert`, `--placement` and `--proxy` win over the region block;
  without one, the flags and `NORCA_ADDR`, `NORCA_TOKEN` and `NORCA_CACERT` are used.
- `gitops sync` and `workbook sync` without `--object` ask the running daemon or watcher (`--addr`): a flag that
  reaches the API (`--server`, `--norca-*`) is refused there, and with `--object` so are `--addr` and
  `--api-token-env`.

```shell
norca-deployer gitops status --object apps/shop
norca-deployer gitops pause  --object apps/shop --reason "release freeze"
norca-deployer gitops resume --object apps/shop
norca-deployer gitops sync   --object apps/shop

# a workbook Binding, from a laptop through the bastion of the startup configuration
norca-deployer workbook pause  --object norca-system/platform --config norca-workbook.hcl --reason "release freeze"
norca-deployer workbook resume --object norca-system/platform --config norca-workbook.hcl
```

- `status` prints the status of the object as `gitops status` prints that of a binding. `workbook status --object
  ... --format json` prints it as one JSON object: the keys of the [status](#status) (`phase`, `lastAppliedCommit`,
  `consecutiveFailures`, `stacks`, ...), `binding` (`<namespace>.<name>`, the name the operator gives it),
  `object` (`<namespace>/<name>`), and `spec_paused` and `spec_pause_reason`, the pause of the spec, which the
  operator may not have seen yet (the status says `paused` once it has).
- `pause` sets `spec.paused` and `spec.pause_reason`: the Binding goes `Paused`, and neither a push nor a poll runs
  it. `resume` ends the pause **and clears the failures**, so a Binding that stopped at `max_failures` runs again.
  A spec changed while the Binding is paused (its values, its policy) runs when the pause ends.
- `sync` sets a new `spec.sync_request`, which has the operator run the Binding once. **A paused Binding does not
  run** on it: `resume` first.
- **A sync request stays pending until a run ended it.** The operator records it in the status (`syncRequestPending`)
  before it starts a run. A run that applies the branch or `ref` of the spec carries it: the retry of a run that
  failed, the run of a new leader, the run of a restarted operator. When something else comes first, such as the push
  of a tag, the sync runs before it. A push that came after the request stays what the Binding follows. The request is
  served (`syncRequestServed`) when such a run succeeded, and when it failed at its commit and is not retried: the
  servers refuse the plan, a signature is missing, or the Binding became `Degraded`. Fix the cause and ask again. An
  outage of the Git host, the secrets or the servers before that does not end the request. A branch or `ref` that is
  not in the repository ends it after `max_failures` failures, and `lastError` says so. With `max_failures = 0` the
  request waits until the branch is there. A pause ends the pending request too. A request the operator cannot record
  starts no run; its reconcile is made again. A request that is pending while only a heal runs gets a run of its own
  after the heal.
- **A request you take back is dropped.** Removing `sync_request` from the spec, or setting it back to the served
  value, while it is pending drops it from the status: it is not served, and the retries and later runs do not
  carry it. A run that already started with it is not stopped.
- `destroy` uninstalls the releases of the Binding's stacks through the servers' stack destroy. It runs in the CLI,
  with the token of the CLI; no token of the Binding is read. Its steps, each refusing before the next:
  1. It reads the object and tries the write of its status as a dry run. That write comes last and needs
     `write-status`: a token without it is refused here, before anything is paused or destroyed. A Binding that has
     not run has no stack to destroy; one whose phase is `Applying` is refused (wait for the end of the run); a
     stack the status names outside the namespace of the object is refused unless the Binding is a workbook
     Binding, the only kind the operator lets write elsewhere.
  2. It lists the stacks, each as `<namespace>/<name>`, and the releases they own, and asks (or `--yes`).
  3. It sets `spec.paused` and `spec.pause_reason`, so the operator does not install the stack again. From here on
     the object stays paused whatever fails; `gitops resume --object` ends the pause.
  4. It waits, up to 30 seconds, until the status says the operator took the pause and no run is under way, and
     reads the object again. When the operator does not answer, when a run started before it saw the pause, or
     when the stacks or their releases are not the ones that were listed, nothing is destroyed: run the command
     again.
  5. It destroys the stacks. Stacks that own no release any more are not sent to the servers.
  6. It writes the status of a destroyed binding (`paused`, no `lastGoodCommit`, so the run after `resume` installs
     the stack again) and leaves the other fields of the status as they are. When this write fails (it is tried
     five times against other writers), the error says that the stacks are destroyed, the object is paused and the
     status is not written: **run the command again**, which uninstalls nothing more and writes it. Without that
     status a `resume` would not install the stacks again.
- **A rollback is a revert commit** in the repository: `gitops rollback --object` is refused. The operator applies
  the new head.

All of them change the object with a check-and-set; they conflict, and say so, with someone who writes the spec at
the same moment. Changing `paused` or a request does not restart the Binding.

## Status

The status is in the object, `norca object get gitops.norca.io/Binding shop -namespace apps`: the
[status of a binding](gitops.md#status-retries-and-pause) (`phase`, `lastAppliedCommit`, `lastRun`,
`consecutiveFailures`, `lastError`, the drift, the operation), the common fields of the operator SDK (`conditions`,
`observedGeneration`) and the events of the Binding. `norca object list` shows four columns:

| Column | Meaning |
| --- | --- |
| `Phase` | `InSync`, `OutOfSync`, `Applying`, `Failed`, `Degraded`, `Paused` or `AwaitingApproval` |
| `Commit` | The commit last applied |
| `Last run` | When the last run was |
| `Failures` | The failures in a row |

`Ready` is true in `InSync`, `Progressing` while it applies or a failed run is retried, and `Degraded` when the
operator stopped retrying: a spec it can't use (a repository on its node without `-allow-file-urls` too), a stack
Binding without a token, or `max_failures` failed runs in a row. A secret that is missing or not allowed fails the
run: the Binding is `Failed` until `max_failures` makes it `Degraded`. A workbook stack without a token is
`Failed` at once, blocked and not retried. The message of the failure is the last error, free of secret values.
A Binding whose deployments wait for an operator's [approval](gitops.md#status-retries-and-pause) is
`AwaitingApproval`: not `Ready` (the reason `AwaitingApproval`, the message names the releases and deployments that
wait), not `Progressing`, not `Degraded`. The status names them in `awaitingApproval`, and `rejectedCommit` the
commit a rejection, or a deployment a newer version replaced, left `OutOfSync` (`rejectedReason` `Rejected` or
`Superseded`).

## What differs from the watcher

- **`@file` and `!env:` values are refused**: "not available in the operator; use !enc: or values_secret". The
  operator has neither files nor an environment of the Binding to read. `!enc:` values need `key_secret`, the
  master key is no file of the machine.
- **Credentials are secrets** named in the Binding, with `allowed_urls`, not `auth_secret` text or `secret_key` in a
  file. The webhook key of a Binding is `webhook.secret`.
- **One operator, one region**: no `region` block, no `placement`, no proxy; the operator is where the cluster
  is.
- **Workbook Bindings only in `-workbook-namespace`.** A stack Binding goes into the namespace of its object.
- **The status is in the object of the Binding**, not in the Variable `gitops/<binding>/status`. The marker of
  the pending image updates of a Binding is the Variable `gitops/<namespace>.<name>/image-updates`, read and written
  with the Binding's token (`tokens.default`), so that token needs `read` and `write` on it; the releases, jobs and
  deployments of a stack are read with the stack's token.
- **Pause, resume and sync are fields of the spec**, so they are also changed with `norca object apply` or a
  GitOps workbook that holds the Binding objects.
- **`policy.cancel_on_shutdown` has no effect with leader election** (`count` above 1, or `leader_election`): when
  the gitops loop of the leader stops, its term is already over, and an instance that does not lead changes
  nothing, so the operation of the servers runs on. One instance without leader election cancels it as the daemon
  does.
- **The operator never applies, heals or prunes its own job**, like
  [the watcher](workbook-watch.md#the-watchers-own-job): a stack of a workbook Binding whose plan changes it is
  held for a `workbook apply` by a person, and a drift of it is reported, never healed. The job is the one of the
  task environment (`NORCA_JOB_ID`, `NORCA_NAMESPACE`); there is no `self` block.
