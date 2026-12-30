# The GitOps operator

<!-- description: norca-gitops runs the GitOps controller inside the cluster as the operator of the Binding objects. A Binding names a repository, a workbook or a published stack, and the secrets of its credentials and tokens. The page describes the install, the Binding, the secrets and allowed_urls, the webhook, high availability and the CLI. -->

`norca-gitops` is the [GitOps](gitops.md) controller that runs in the cluster. It is a job of Norca, and the Rigger module `norca-gitops` installs it. On this page, "the operator" always means this job.

The operator serves the objects of the kind `gitops.norca.io/Binding`. A binding of the GitOps daemon ties a stack of a repository to a namespace and a region. A Binding, with a capital letter, is such a binding written as an object of the cluster, with the names of secrets in place of its credentials. A stack Binding applies one stack into its own namespace. A workbook Binding applies a workbook, which is a directory of files, and writes into many namespaces.

The operator fetches a source, checks its signature, plans, applies, heals, tests, rolls back and notifies as `gitops daemon` does. It has the same engine and the same [policy](gitops.md#policy). The difference is that the bindings live in the cluster: you change them with `norca object apply`, and each one keeps its status in its own object.

This table compares the operator with the daemon (`gitops daemon`) and the watcher (`workbook watch`):

| | `gitops daemon` / `workbook watch` | `norca-gitops` |
| --- | --- | --- |
| Runs | on a machine that you keep outside the cluster, or as a job that you set up | as a job of the cluster, from a module |
| Bindings | in a plan or a startup configuration file | objects, in the namespace of the team |
| Credentials | in the file, or with `!enc:` or `!file:` | in the secrets of the namespace, which the operator reads at every run |
| Status | the Variable `gitops/<binding>/status` | the object of the Binding (`status`), and its events |
| High availability | none, because it is one process | `count = 2` or more, with one leader |
| Works when the cluster is down | yes | no, because it is part of the cluster |
| Regions | any, with one block per region | the region of the agent on which it runs |

To bring a cluster up, use the daemon or the watcher. If a platform must be repaired even when the cluster is down, use one of these two for it as well. If the teams of a running cluster want to connect their own repositories without a machine for the deployer, use the operator. Each team then uses the secrets and tokens of its own namespace. Both can run side by side, but they must not claim the same release or object.

## Install

The operator is the module `norca/norca-gitops` of the global registry. The module registers the kind of the objects, binds an ACL policy to its job and runs one instance, or several with leader election.

The module needs the namespace `norca-system`, which is the namespace of the operator modules. It does not create this namespace, so the first of these commands creates it once:

```shell
norca namespace apply -description "Norca operators" norca-system   # once
norca rigger registry sync global
norca operator api -namespace norca-system -X PUT /v1/rigger/install <<'EOF'
{"Release": "norca-gitops", "Registry": "global", "Module": "norca/norca-gitops", "Version": "~> 0.1"}
EOF
norca rigger release status norca-gitops -namespace norca-system
```

### The binary

The job runs the binary `norca-gitops` from the nodes, or an image with `driver = "docker"`. If you use the binary, it must be on the nodes, by default at `/usr/local/bin/norca-gitops`.

To build it, run `go build -o norca-gitops ./cmd/norca-gitops` in a checkout of this repository (Go 1.27.5 or newer). The build needs [bacanoo-io/norca](https://github.com/bacanoo-io/norca) checked out beside this repository (`../norca`), because `go.mod` takes the Norca API client and the controller SDK from there.

The module has these variables for it:

- `binary` is the path on the nodes.
- `image` is the container image, with the binary as its entrypoint.
- `driver` is `exec` (the default), `raw_exec` or `docker`. The module refuses `raw_exec` unless you also set `allow_raw_exec_nodes = true`, because a task on a node with this driver can read the token of the operator. With `docker`, you must set `image`.

### High availability

With `count = 2` (up to 5), the instances run on different nodes with `-leader-election`. They share a lease, which is the Variable `controller-lease/norca-gitops` in the lease namespace (`norca-system`). Only the instance that holds the lease runs the Bindings. This instance is the leader, and the others are standbys. When the leader stops renewing the lease, a standby takes it over.

If the old leader could not finish a run, this is no failure. The old leader writes no status and sends no `failed` or `degraded` notification for it, and the Binding stays `Applying`. The new leader polls every Binding at once. It takes such a Binding for an interrupted run and runs it again, also at a commit that was already applied.

If you uninstall the release, the lease stays, because it is not a resource of the release.

### The region and the flags

One operator serves one region, which is the region of the agent on which it runs. The `spec.region` of a Binding is empty or that region.

These flags of the operator are variables of the module:

- `-namespace` is the variable `namespace`. The default is `*`, which means every namespace.
- `-workbook-namespace` is the variable `workbook_namespace`. The default is `norca-system`.
- `-lease-namespace` is the variable `lease_namespace`.
- `-workers` is the variable `workers`.
- `-resync` is the variable `resync`.
- `-listen` is the variable `port`.

If you set `namespace` to one namespace that is not the workbook namespace, set `workbook_namespace` to it too. If you do not, the operator does not serve workbook Bindings.

### Sources and repositories

The operator fetches the sources of the stacks into `rigger-sources/` of its data directory, which stays from one run to the next. The flag `-data-dir` sets the data directory. By default it is `data/` of the allocation directory (`NORCA_ALLOC_DIR/data`), which a restart of the task keeps. Without a task environment and without the flag, each pack fetches into a temporary directory.

For the sources, the operator uses only the credentials and the CA of the repository of the Binding, and only for sources at the origin of that repository (scheme, host and port).

A source can be on the node of the operator. It is then a `file://` URL or a local path, for example the copy of the repository of another Binding in the data directory. The operator refuses such a source, unless it runs with `-allow-file-urls`.

The operator also refuses a Binding whose repository is on its node (a `file://` URL or a local path). Such a Binding is `Degraded`. Use `-allow-file-urls` (the variable `allow_file_urls`) only in a lab. With this flag the operator takes these repositories, so every author of a Binding can read the Git repositories of the node. Under `raw_exec`, these are the repositories of the whole node.

### The identity of the operator

The operator never applies with its own identity. With this identity it reads, and it writes only two things:

- the status, the events and the finalizers of the Binding objects, with the capabilities `write-status`, `write-events` and `manage-finalizers` of its policy
- its lease

The API client with which it reads refuses every request that is not a GET. Everything else that changes the cluster goes with the tokens of the Binding: the plans, the applies, the heals and the markers of the pending image updates. The part "Secrets and tokens" of this page describes these tokens. There is no status Variable, because the status is in the object.

The README of the module in the registry lists the variables and the ACL policy that the module binds.

## A Binding

A Binding has exactly one source, `repository` or `published`. You write it like any object:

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

The Binding of this example is a stack Binding. It applies the stack at `stack/` of the repository into the namespace of the Binding (`apps`), with the token that `tokens.default` names.

A workbook Binding has `workbook {}`. Its `subpath` is the root of a [platform workbook](workbook.md), and it writes into the namespaces of the stacks of the workbook. Because these are many namespaces, a workbook Binding is allowed only in the workbook namespace (`norca-system` by default):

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
| `repository` | The Git repository: `url`, `branch` or `ref`, `subpath`, `provider`, `api_url` (GitHub Enterprise, GitLab), `project_path` (GitLab), `known_hosts`, `ca_cert_pem` and `auth_secret`. The `provider` is the forge, that is, the kind of the Git host: `forgejo`, `gitea`, `github` or `gitlab`. If it is empty, the operator guesses it from the host. `auth_secret` is the secret of the credential of the repository. `${region}` in the `subpath` is the region of the operator, as [in the daemon](gitops.md#one-repository-for-several-regions) |
| `published` | A published stack of a registry instead of a repository: `source`, `version` and `registry`, as in [a published stack](gitops.md#a-published-stack) |
| `workbook` | `{}` makes the Binding a workbook Binding (only in the workbook namespace) |
| `region` | Empty, or the region of the operator. Another region is refused |
| `values` | Plain values of the variables of the stack or workbook |
| `values_secret` | A secret of which every item is a value too, for sensitive values. An item that is also in `values` is refused |
| `key_secret` | The secret with the master key of the `!enc:` values |
| `values_files` | Values files (`*.vars.hcl`) of the `subpath`, merged in their order below `values`. `${region}` is the region of the operator, and a `?` at the end makes a file optional, as [in the daemon](gitops.md#registries-values-files-outputs-and-cancel). A workbook Binding and a Binding with a published stack cannot have them |
| `tokens.default` | The secret with the Norca token with which every run applies |
| `tokens.scoped[]` | In a workbook Binding: `name`, `secret` and the `stacks` (names or patterns) for which the token is used |
| `tokens.plan` | In a workbook Binding: the token of the plans and reads (a read-only token) |
| `verify` | `public_keys` holds the armored PGP keys. One of them must sign the commit or the tag |
| `webhook` | `secret` (the secret with the key of the signatures of the forge), `events`, `filter_branches` and `filter_tags` |
| `policy` | The `policy` block of a binding of the daemon (`mode`, `prune`, `prune_data`, `poll_interval`, `drift`, `max_failures`, `window`, and so on). A key that this block does not have is refused. Without `prune_data`, a run never deletes the secrets of a namespace: it fails at the plan and names the namespaces ([GitOps](gitops.md#policy)) |
| `limits` | In a workbook Binding: the `limits` block of the startup configuration of the workbook (`max_changes`, `prune`, `kinds`, `on_failure`, `rollback_scope`, `test`) |
| `sync_registries` | The registries that the servers sync before the plan, in this order |
| `notifications[]` | Outgoing webhooks of the events of the Binding: `name`, `url_secret`, `format` (`json`, `slack`, `mattermost`) and `events` |
| `paused`, `pause_reason` | Stop the runs, and say why. See [The CLI](#the-cli) |
| `sync_request`, `resume_request` | A new value of `sync_request` runs the Binding once. A new value of `resume_request` clears its failures. The CLI sets them to the time |

If you write a bad spec, the schema and the rules of the kind refuse it. Examples are a secret outside its prefix, or two sources. The operator checks the spec again. If it cannot run the spec, the status of the object says `Degraded`.

### One repository for several regions

Each region runs its own `norca-gitops`, and a Binding is an object of its region. If you apply the same Binding in every region, one repository serves all of them.

Rigger itself reads `regions/<region>.vars.hcl` of the stack, below the values of the run. Use `${region}` in `values_files` for files that you keep outside that convention, or to lift the region file over the entries before it.

In a JSON spec, write `${region}` as it is. In an HCL object file, `${` starts an expression, so write `$${region}`:

```hcl
spec {
  # ...
  values_files = ["values/prod.vars.hcl", "regions/$${region}.vars.hcl?"]
}
```

## Secrets and tokens

A Binding never holds a credential. It names secrets of its own namespace. The operator reads each secret at every run and keeps none, so a rotated or revoked secret counts from the next run on. The key of a webhook is the exception. The operator reads it when a push arrives and keeps it for 30 seconds.

A Binding can name only secrets with these paths:

- `gitops/<name of the Binding>/...` is for the secrets of this Binding.
- `gitops/shared/...` is for secrets that the Bindings of the namespace share, for example a chat webhook.

The schema and the operator refuse any other path, and also a `.` or `..` segment. The operator reads these items of the secrets:

| Secret of the Binding | Items |
| --- | --- |
| `tokens.default`, `tokens.plan`, `tokens.scoped[].secret` | `token`: a Norca token |
| `repository.auth_secret` | `token` (an HTTP token of the repository) or `ssh_private_key`, and `allowed_urls` |
| `notifications[].url_secret` | `url` and `allowed_urls` |
| `webhook.secret` | `key`: the key of the signatures of the webhook of the forge |
| `key_secret` | `key`: the master key of the `!enc:` values |
| `values_secret` | Every item is the value of the variable with the same name. In a workbook Binding the items are value forms, as the values of a workbook are. A leading `@`, `!env:`, `!generate:` or `!enc:` changes what the item means, and there is no escape. `@` and `!env:` are refused |

For example, these commands write secrets for the first Binding of this page:

```shell
norca secret put -namespace apps gitops/shop/repo \
  token=... allowed_urls=$'https://git.example.com/apps\nhttps://git.example.com/api/v1/repos/apps'
norca secret put -namespace apps gitops/shop/token token=...
norca secret put -namespace apps gitops/shop/webhook key=...
norca secret put -namespace apps gitops/shared/chat \
  url=https://chat.example.com/hooks/... allowed_urls=https://chat.example.com/hooks
```

### allowed_urls

A repository secret and a notification secret have the item `allowed_urls`, which holds URL prefixes, one per line. The operator sends a credential only to a URL that has one of these prefixes. The URL must have the same scheme and host as the prefix. Its path must be equal to the path of the prefix, or below it at a segment boundary:

| `allowed_urls` | The URL | Sent? |
| --- | --- | --- |
| `https://git.example.com/apps` | `https://git.example.com/apps/shop.git` | yes |
| `https://git.example.com/apps` | `https://git.example.com/apps-evil/x.git` | no, because it is not at a path boundary |
| `https://git.example.com/apps` | `http://git.example.com/apps/shop.git` | no, because it has another scheme |

The operator does not use a secret without `allowed_urls`. If no prefix covers the URL of a Binding, the Binding fails with an error that names the secret, and the operator sends nothing to that host. For a repository, the error also names the URL that was refused, without the credentials in it. For a notification, the error names only the host.

If the secret holds an HTTP token, the prefixes must also cover the URL of the API of the forge, and not only the URL of the repository. The operator sends the token to this API to read the head and to fetch the archive. The URL of the API depends on the forge:

- For Forgejo and Gitea, it is `<base>/api/v1/repos/<owner>/<repo>`, for example `https://git.example.com/api/v1/repos/apps/shop`.
- For github.com, it is `https://api.github.com/...`.
- For a GitHub Enterprise or GitLab Binding, it is the `api_url`.

So the secret of the example above needs two prefixes, and the command writes two lines:

```text
https://git.example.com/apps
https://git.example.com/api/v1/repos/apps
```

The error `repository.auth_secret <path>: the API of the forge: ...` means that the second prefix is missing.

If the operator reads a repository with an SSH key (`ssh_private_key`, no `token`), it uses no API. The secret then needs only the prefix of the URL of the repository, for example `ssh://git@git.example.com/apps`.

### The security rule

The right to write a Binding in a namespace is the right to use the GitOps secrets of that namespace, each of them only towards its `allowed_urls`. A person who writes a Binding can make the operator read `gitops/<name>/...` and `gitops/shared/...` of the namespace. This person can make the operator send them to the URLs that the owner of the secret allowed, and to no other place.

Everything else follows from this rule:

- The operator never applies with its own identity. It reads the Bindings and the secrets that they name, and it writes only the status, the events and the finalizers of the objects. So a Binding can change only what its token may change.
- A stack Binding without `tokens.default` is `Degraded` with "no token for stack \<namespace>/\<name>".
- If no token covers a stack of a workbook Binding, that is, if no scoped token names it and there is no `tokens.default`, the run is blocked. Nothing is applied, the Binding is `Failed` with "no token for stack \<name>", and the operator does not retry it.
- In a workbook Binding, each stack goes with its own token. This is the scoped token that names the stack, or else `tokens.default`. The operator uses it for everything that it does to the stack, and not only for its plans and applies. With this token it also sets a release back to its deployed revision (a heal), cancels the running operations of the stack, and reads what the stack runs to settle the image updates. If no token covers the stack, the operator does none of this and leaves the stack alone ("no token for stack \<name>"), so a heal that includes this stack heals nothing.
- The marker of the image updates belongs to the Binding and not to a stack, so it goes with `tokens.default`. Without this token, the operator does not settle the image updates and writes a warning to the log.
- The operator refuses a repository on its node (`file://`, a local path), as the repository of a Binding and as a source of its stacks, unless it runs with `-allow-file-urls`. With this flag, every author of a Binding can read the Git repositories of that node. The copies of the sources of the other Bindings in the data directory of the operator are among them.
- A reference to a secret is a path in the namespace of the Binding, below the prefix of the Binding or `gitops/shared/`. A Binding that names `gitops/other/token` is `Degraded`, and the operator reads nothing.
- A workbook Binding is allowed only in the workbook namespace, to which only the people who run the platform write.
- The ACL policy of the operator grants `read-secret` on `gitops/*` of the served namespaces. It grants this only on the path rule, and never on a whole namespace. If the operator must not see the other namespaces, serve one namespace with `namespace = "apps"`.
- To rotate a secret, write it again. To revoke it, delete the secret, or delete the token.

## The webhook and the leader

The operator listens on the port `http` of its job, with the service `norca-gitops`. The webhook of a forge goes to this address:

```text
http://<address of the service>/webhook?binding=<namespace>.<name>
```

For the first Binding of this page, the query is `?binding=apps.shop`.

The forge signs the webhook with the `key` of the `webhook.secret` of the Binding, as it does for the [webhook of the daemon](gitops.md#gitops-daemon). A push or a release that matches runs the Binding. An unknown Binding, a Binding without a webhook and a wrong signature all get the same answer, 401.

Only the leader takes a webhook. The check of the service is `/healthz/leader`, which only the leader passes, so a route that follows the healthy instances of the service reaches the leader. The standbys fail this check by design. If a push reaches a standby, the answer is 503, and the next poll of the leader (`policy.poll_interval`) finds the change.

`GET /healthz` says that the process is alive. `GET /metrics` serves the series of the operator and the [metrics of the daemon](gitops.md#metrics).

## The CLI

These commands take `--object <namespace>/<name>` for a Binding object, in place of the name of a binding:

- `gitops status`, `pause`, `resume`, `sync` and `destroy`
- `workbook status`, `pause`, `resume` and `sync`

They use the HTTP API of the cluster. For `status`, the token of the CLI needs `read` on the object. For the other commands it needs `read` and `write`. For `destroy` it also needs `write-status`, which is the right to write the status of the object, and the rights that the destroy of the stacks needs.

All commands except `status` change the object with a check-and-set. If somebody else writes the object at the same moment, the command reads it again and tries once more. After a second conflict it ends with an error. Run the command again then. A change of `paused` or of a request does not restart the Binding.

`gitops rollback --object` is refused. To roll back, make a revert commit in the repository. The operator then applies the new head.

### How the commands reach the API

`gitops ... --object` reaches the API directly. It uses the cluster flags (`--server`, `--norca-token-env`, the CA and the client certificate), or `NORCA_ADDR`, `NORCA_TOKEN`, and so on. Run it where the API is reachable.

`workbook ... --object` reaches the API as the other workbook commands do, through the region block of the [startup configuration](workbook.md#the-startup-configuration) (`--config`, `--region`). It uses the address, the token and the CA of this block, and also its placement and proxy, so it works from a laptop through the bastion of the configuration. The flags `--server`, `--norca-token-env`, `--norca-ca-cert`, `--placement` and `--proxy` win over the region block. If there is no region block, the command uses the flags and `NORCA_ADDR`, `NORCA_TOKEN` and `NORCA_CACERT`.

Without `--object`, `gitops sync` and `workbook sync` ask the running daemon or watcher (`--addr`), and refuse a flag that reaches the API (`--server`, `--norca-*`). With `--object`, they refuse `--addr` and `--api-token-env`.

```shell
norca-deployer gitops status --object apps/shop
norca-deployer gitops pause  --object apps/shop --reason "release freeze"
norca-deployer gitops resume --object apps/shop
norca-deployer gitops sync   --object apps/shop

# a workbook Binding, from a laptop through the bastion of the startup configuration
norca-deployer workbook pause  --object norca-system/platform --config norca-workbook.hcl --reason "release freeze"
norca-deployer workbook resume --object norca-system/platform --config norca-workbook.hcl
```

### Show the status

`status` prints the status of the object as `gitops status` prints the status of a binding. `workbook status --object ... --format json` prints it as one JSON object with these keys:

- The keys of the [status](#status) are `phase`, `lastAppliedCommit`, `consecutiveFailures`, `stacks`, and so on.
- `binding` is the name that the operator gives to the Binding (`<namespace>.<name>`).
- `object` is `<namespace>/<name>`.
- `spec_paused` and `spec_pause_reason` are the pause of the spec. It is possible that the operator did not see this pause yet. After it saw the pause, the status says `paused`.

### Pause, resume and sync

`pause` sets `spec.paused` and `spec.pause_reason`. The Binding goes to `Paused`, and neither a push nor a poll runs it.

`resume` ends the pause and also clears the failures, so a Binding that stopped at `max_failures` runs again. If you change the spec while the Binding is paused, for example its values or its policy, the Binding runs when the pause ends. It then runs the [tag or branch that it follows](gitops.md#the-tag-or-branch-that-a-binding-follows). Only a sync request goes back to the branch of the spec. If a person rejected a deployment of the commit and the change leaves alone what the Binding deploys, the commit does not run again.

`sync` sets a new `spec.sync_request`, so that the operator runs the Binding once, at the branch or `ref` of the spec. A paused Binding does not run on this request, so `resume` it first.

A sync request stays pending until a run ended it. The operator records the request in the status (`syncRequestPending`) before it starts a run. If the operator cannot record a request, it starts no run and makes the reconcile again.

A run that applies the branch or `ref` of the spec carries the request. This can also be the retry of a run that failed, the run of a new leader, or the run of a restarted operator. If something else comes first, for example the push of a tag, the sync runs before it. After the sync, the Binding still follows a tag that was pushed later than the request. If a request is pending while only a heal runs, the request gets a run of its own after the heal.

These events end a request, which is then served (`syncRequestServed`):

- A run that carries it succeeded.
- A run that carries it failed at its commit and is not retried. For example, the servers refuse the plan, a signature is missing, or the Binding became `Degraded`. Correct the cause and ask again.
- The repository did not have the branch or `ref` for `max_failures` runs in a row. `lastError` says this. With `max_failures = 0`, the request waits until the branch is there.
- Somebody paused the Binding.

If the Git host, the secrets or the servers cannot be read, the request stays pending.

You can take a pending request back: remove `sync_request` from the spec, or set it back to the served value. The operator then drops the request from the status. The request is not served, and the retries and later runs do not carry it. A run that already started with the request does not stop.

### Destroy

`destroy` uninstalls the releases of the stacks of the Binding through the stack destroy of the servers. It runs in the CLI with the token of the CLI, and it reads no token of the Binding. Each of its steps can refuse before the next one starts:

1. It reads the object and tries the write of its status as a dry run. The real write comes last and needs `write-status`, so a token without this right is refused here, before anything is paused or destroyed. The command also refuses these Bindings:
   - a Binding that did not run yet, because it has no stack to destroy
   - a Binding whose phase is `Applying`: wait for the end of the run
   - a Binding whose status names a stack outside the namespace of the object, unless it is a workbook Binding, the only kind that the operator lets write to other namespaces
2. It lists the stacks, each as `<namespace>/<name>`, and the releases that they own. Then it asks you, unless you give `--yes`.
3. It sets `spec.paused` and `spec.pause_reason`, so that the operator does not install the stack again. From here on the object stays paused, whatever fails. `gitops resume --object` ends the pause.
4. It waits, up to 30 seconds, until the status says that the operator took the pause and that no run is under way, and reads the object again. If the operator does not answer in this time, if a run that started before the pause is still under way at its end, or if the stacks or their releases are not the ones from the list, nothing is destroyed. In each of these cases, run the command again.
5. It destroys the stacks. It does not send a stack that owns no release anymore to the servers.
6. It writes the status of a destroyed binding and leaves the other fields of the status as they are. This status has `paused` and no `lastGoodCommit`, so the run after `resume` installs the stack again. If other writers get in the way, the command tries this write five times.

If the write of step 6 fails, the error says that the stacks are destroyed, that the object is paused and that the status is not written. Run the command again. It uninstalls nothing more and writes the status. Without this status, a `resume` does not install the stacks again.

## Status

The status is in the object. To see it, run `norca object get gitops.norca.io/Binding shop -namespace apps`. It has these parts:

- the [status of a binding](gitops.md#status-retries-and-pause): `phase`, `lastAppliedCommit`, `lastRun`, `consecutiveFailures`, `lastError`, the drift and the operation
- the common fields of the operator SDK: `conditions` and `observedGeneration`
- the events of the Binding

`norca object list` shows four columns:

| Column | Meaning |
| --- | --- |
| `Phase` | `InSync`, `OutOfSync`, `Applying`, `Failed`, `Degraded`, `Paused` or `AwaitingApproval` |
| `Commit` | The commit that was applied last |
| `Last run` | The time of the last run |
| `Failures` | The number of failures in a row |

The object has these conditions:

- `Ready` is true in the phase `InSync`.
- `Progressing` is true while the Binding applies, or while a failed run is retried.
- `Degraded` is true when the operator stopped retrying. The cause is one of these: a spec that it cannot use (also a repository on its node without `-allow-file-urls`), a stack Binding without a token, or `max_failures` failed runs of a commit in a row.

If a secret is missing or not allowed, the run fails. The Binding is then `Failed`, and the run is retried until the secret is there. If a stack of a workbook has no token, the Binding is `Failed` at once. The run is blocked and not retried. The message of the failure is the last error, without the values of secrets.

If the deployments of a Binding wait until a person [approves](gitops.md#status-retries-and-pause) them, the Binding is `AwaitingApproval`. It is then not `Ready`, not `Progressing` and not `Degraded`. The reason is `AwaitingApproval`, and the message names the releases and deployments that wait. The status names them in `awaitingApproval`.

If a person rejects a deployment, or if a newer version replaces it, the Binding is `OutOfSync` afterwards. `rejectedCommit` then names the commit, and `rejectedReason` is `Rejected` or `Superseded`.

## What differs from the watcher

- The operator refuses `@file` and `!env:` values: "not available in the operator; use !enc: or values_secret". It has neither files nor an environment of the Binding to read. `!enc:` values need `key_secret`, because the master key is not a file of the machine.
- The credentials are secrets that the Binding names, with `allowed_urls`. They are not `auth_secret` text or a `secret_key` in a file. The webhook key of a Binding is `webhook.secret`.
- One operator serves one region. There is no `region` block, no `placement` and no proxy, because the operator is where the cluster is.
- Workbook Bindings are allowed only in `-workbook-namespace`. A stack Binding goes into the namespace of its object.
- The status is in the object of the Binding, and not in the Variable `gitops/<binding>/status`.
- The marker of the pending image updates of a Binding is the Variable `gitops/<namespace>.<name>/image-updates`. The operator reads and writes it with the token of the Binding (`tokens.default`), so this token needs `read` and `write` on it. The operator reads the releases, jobs and deployments of a stack with the token of the stack.
- Pause, resume and sync are fields of the spec. So you can also change them with `norca object apply`, or with a GitOps workbook that holds the Binding objects.
- `policy.cancel_on_shutdown` has no effect with leader election (`count` above 1, or `leader_election`). When the GitOps loop of the leader stops, its term is already over. An instance that does not lead changes nothing, so the operation of the servers runs on. One instance without leader election cancels the operation as the daemon does.
- The operator never applies, heals or prunes its own job, like [the watcher](workbook-watch.md#the-watchers-own-job). If the plan of a stack of a workbook Binding changes this job, the stack is held until a person runs `workbook apply`. A drift of the job is reported and never healed. The job is the one of the task environment (`NORCA_JOB_ID`, `NORCA_NAMESPACE`), and there is no `self` block.
