# Platform workbook

`norca-deployer workbook` manages the objects of a running Norca platform from a workbook: a directory of
files, usually a Git repository: namespaces, quotas, node pools, ACL policies, roles, auth methods and binding
rules, network policies, service intentions, admission policies, object kinds, jobs, Variables, secrets,
external services, objects, and Rigger stacks written by hand. The workbook is applied as [Rigger](rigger.md)
stacks: the deployer turns each part of the workbook into a stack and sends it to the servers, and the release
engine of the servers applies it, owns what it created, and finds drift. The deployer keeps no state.

The [runbook](workbook-runbook.md) takes a platform under a workbook step by step:

```sh
norca-deployer workbook init -d cluster-config
norca-deployer workbook validate -d cluster-config
norca-deployer workbook plan -d cluster-config
norca-deployer workbook apply -d cluster-config
```

## The layout

```text
cluster-config/
├── workbook.hcl                      # the manifest: name, format version, stack order
├── shared/                       # the objects outside the namespaces: the stack workbook-shared
│   ├── namespaces/apps.namespace.hcl
│   ├── quotas/apps.quota.hcl
│   ├── node-pools/gpu.pool.hcl
│   ├── network-policies/no-metadata.admin-network.hcl
│   ├── acl/policies/developer.acl.hcl
│   ├── acl/roles/developer.role.hcl
│   ├── acl/auth-methods/sso.auth.hcl
│   ├── acl/binding-rules/developers.binding.hcl
│   ├── admission-policies/no-latest.admission.hcl
│   ├── object-kinds/database.kind.hcl
│   ├── operator/default.scheduler.hcl
│   └── operator/default.autopilot.hcl
├── namespaces/                   # one directory per namespace: the stack workbook-ns-<ns>
│   └── apps/
│       ├── jobs/api.norca.hcl
│       ├── variables/api-config.var.hcl
│       ├── services/billing.external.hcl
│       ├── objects/orders-db.object.hcl
│       ├── network-policies/api-ingress.network.hcl
│       ├── intentions/web-to-api.intention.hcl
│       ├── volumes/data.volume.hcl
│       └── secrets/api/db.hcl    # a secret of the stack: items, never in plain text
├── kv/                           # keys of the built-in Consul KV (in workbook-shared)
│   ├── _kv.hcl                   # the key space and the prefixes the workbook manages
│   └── app/config/db.json        # key app/config/db.json, value = the file content
├── stacks/                       # Rigger stacks written by hand
│   └── data/
│       ├── stack.hcl
│       ├── variables.hcl
│       └── values/default.vars.hcl
└── modules/                      # local Rigger modules the written stacks share
    └── postgres/
```

- **The extension decides the kind**, the directory only sorts: `.norca.hcl` job, `.namespace.hcl` namespace,
  `.quota.hcl` quota, `.pool.hcl` node pool, `.acl.hcl` ACL policy, `.role.hcl` ACL role, `.auth.hcl` ACL auth
  method, `.binding.hcl` ACL binding rule, `.admin-network.hcl` admin network policy, `.network.hcl` network
  policy, `.intention.hcl` service intention, `.var.hcl` Variable, `.volume.hcl` CSI volume, `.kind.hcl` object
  kind, `.admission.hcl` admission policy, `.external.hcl` external service, `.object.hcl` object,
  `.scheduler.hcl` scheduler configuration, `.autopilot.hcl` autopilot configuration. `shared/` takes namespaces,
  quotas, node pools, the ACL kinds, admin network policies, admission policies, object kinds and the scheduler
  and autopilot configuration; `namespaces/<ns>/` takes jobs, Variables, CSI volumes, external services, objects,
  network policies and intentions. A file of another kind is refused.
- `shared/` was `global/` (deployer v0.1.0), then `cluster/`: a workbook with a `global/` or `cluster/` directory is
  refused, with the request to rename it to `shared/`.
- One object per file. Files and directories whose names start with `_` or `.` are left out (drafts). Inside the
  directory of a written stack or module (`stacks/<name>/`, `modules/<name>/`) only those with `.` are: a
  `files/_helpers.tpl` is one of its files, as `rigger` reads it.
- The file name before the extension is the name of the object, by Rigger's rule: lower case letters, digits, `-`
  and `_`, starting with a letter or digit, at most 63 characters. The block is labelled with the same name
  (`developer.acl.hcl` holds `policy "developer"`); the scheduler and autopilot configurations have no label.
- A namespace directory name is lower case letters, digits and `-`, at most 51 characters, so that its stack
  `workbook-ns-<ns>` stays within the 63 characters of a stack name.
- The directory is the namespace of its objects. A `namespace` attribute in a file of `namespaces/<ns>/` may only be
  `"<ns>"`, written as a plain string; another one is refused, because the servers keep the namespace a job names.
- The paths are checked before any file is read: no symbolic link, no two paths that differ only by case, no
  character or name Windows refuses (`<>:"|?*`, a trailing dot or space, `CON`, `NUL`, ...), at most 240
  characters.
- A node pool is in the format of `norca node pool apply`. It is removed from the workbook only after its nodes and
  jobs have left it: the servers refuse to delete a pool in use, and the built-in pools `all` and `default` can't be
  in a workbook.
- Network policies are in the format of `norca network-policy apply` (`-admin` for the admin ones), stored per
  region. An intention has no name in Norca: the release knows it by its namespace, source namespace, source and
  destination, so a change of one of them creates a new intention and then deletes the old one; its action and
  description change in place.
- A CSI volume is a `volume "<name>"` block that holds what `norca volume register` reads (named by its `id`, or
  the label). It is **registered, never created**: the storage exists already (`external_id`), and its plugin
  must be running when the stack is applied, so the plugin job belongs to another stack applied before
  (`stack_order`) or to the cluster's own setup; a plan of a volume whose plugin is not registered fails.
  Removing the file deregisters the volume and leaves the data in the storage; it needs `--prune-data`, as a
  Variable does, and the servers refuse it while allocations use the volume (never forced). The values of its
  `secrets` block may be value forms (`!env:`, `@file`, `!enc:`), resolved by the deployer and sent as sensitive
  values like the client secret of an auth method; the servers keep them out of the revisions of the release.
  Written as an attribute (`secrets = { ... }`), they are taken only in plain text, with a warning.
- The scheduler and the autopilot configuration (`operator/<name>.scheduler.hcl` with a `scheduler_config`
  block, `operator/<name>.autopilot.hcl` with an `autopilot_config` block, the fields of `norca operator
  scheduler` and `norca operator autopilot`) exist once per region. The workbook owns the fields its file sets;
  the others keep their values and are not compared. One workbook at most may hold each; removing the file leaves
  the values as they are. The autopilot configuration holds the standby settings (`target_voters`,
  `standby_failover_after`), so a change of it changes how the servers fail over.
- `_ignore.hcl` is read only at the root of the workbook ([layers](#layers-one-fleet-many-regions)); one in another
  directory is refused, so that it is not taken for a draft.

## Layers: one fleet, many regions

Every region is its own cluster with its own workbook. What all regions share is kept once, in a **fleet** directory
that each region's workbook takes as a lower **layer**:

```text
platform/workbook/
├── fleet/                        # what every region has: no manifest of its own
│   ├── shared/acl/policies/dev.acl.hcl
│   ├── shared/quotas/apps.quota.hcl
│   └── namespaces/apps/jobs/api.norca.hcl
└── regions/
    ├── eu/
    │   ├── workbook.hcl          # layers = ["../../fleet", "."]
    │   ├── _ignore.hcl           # what eu leaves out of the fleet
    │   └── shared/quotas/apps.quota.hcl    # eu's own quota wins over the fleet's
    └── us/
        └── workbook.hcl
```

```hcl
# regions/eu/workbook.hcl
workbook {
  name    = "eu"
  version = "norca.io/workbook/v1alpha1"
}

layers = ["../../fleet", "."]
```

- `layers` are directories relative to the workbook, written with `/`, the lowest first. The last is `"."`, the
  workbook's own directory, and only the last. Each is named once.
- **A later layer wins per file**: the files of all layers are merged by their path below the layer, and a path a
  later layer has replaces the earlier one whole (files are not merged inside). The merged files are then read as
  one workbook, with every rule of this page.
- **Only the manifest of the root counts.** A layer with a `workbook.hcl` (or `.yaml`) of its own is refused, and so
  is one with an `_ignore.hcl`. A path that is a file in one layer and a directory in another is refused, and so
  are two paths of two layers that differ only by case, naming both layers; drafts (names that start with `_`) are
  not compared, and of those the later layer wins. A layer with no files is warned about.
- **A layer stays in the repository.** For a binding that is the fetched repository: the daemon fetches the
  workbook's `subpath`, reads its manifest and fetches the layers too, at the same commit. For the workbook commands
  it is the Git checkout the workbook is in (the nearest directory with `.git`), and for the `workbook` line of a
  node plan the directory of the plan. A layer that leaves it is refused:
  `layers: ../../../fleet is outside the repository`. Outside a Git checkout the layers stay in the workbook's own
  directory: `layers: ../../fleet is outside the workbook directory; run inside a Git checkout to use layers above it`.
  So do those of a node plan's workbook outside the directory of the plan.
- **A link on the way to the workbook is followed.** The workbook directory (and the directory of the plan) are
  taken with their symbolic links and Windows junctions resolved, and the checkout is the one above where the links
  lead: a checkout reached through a link works as any other, and a workbook that a link places into another
  checkout takes its layers from that one. A workbook that links lead out of any checkout has no layer outside
  itself. Other Windows reparse points, such as OneDrive placeholders, are plain directories.
- **No symbolic link in a layer's path.** A layer whose path in the repository is, or passes, a symbolic link (or a
  Windows junction) is refused, as a link inside the workbook is:
  `layers: ../../fleet is a symbolic link (the workbook has none)`.
- Directories whose names start with `.` (`.git`) are not part of a layer.
- **A change of a layer is a change of the workbook.** A commit that changes only the fleet runs every region's
  binding, as any new commit does, and `workbook validate --changed-since REF` lists the changed files of the lower
  layers too (`../../fleet/namespaces/apps/jobs/api.norca.hcl`), except those a later layer has itself or
  `_ignore.hcl` leaves out.

### `_ignore.hcl`

A region leaves out what it does not want of the fleet in `_ignore.hcl` at the root of its workbook:

```hcl
paths = [
  "shared/quotas/apps.quota.hcl",   # one file
  "namespaces/legacy/",             # a directory and everything below it
]
```

- An entry is an exact path below the root of the workbook, or a directory ending in `/`. No globs, no `..`, never
  the manifest, each once.
- It applies first, to the files of all layers (also a workbook without layers): a path it leaves out is not read
  and not checked, so a file of the fleet that a region leaves out can't fail the region (a name a checkout refuses,
  a case clash, a file where the region has a directory). An entry that matches nothing is warned about:
  `_ignore.hcl: shared/x.hcl is in no layer`.
- A file left out is a file removed: an object the workbook applied before is left over, and the next apply with
  `--prune` (and `--prune-jobs`, `--prune-data` for its kind) deletes it, as for a deleted file. A namespace
  directory left out whole is a stack gone, planned as such.

## Consul KV

`kv/` holds keys of the **built-in** Consul KV of Norca: the KV the Consul-compatible API of the clients
(`consul_compat`) keeps on the servers, in the bucket of the system bus (backend `bus`) or in Variables (backend
`variables`). An external NATS and a real Consul are not supported. The keys are resources of the release of
`workbook-shared` (kind `kv-entry`, applied right after the Variables, so a job finds its keys); they need Norca
servers whose Rigger has the kind.

```hcl
# kv/_kv.hcl
namespace             = "default"    # the key space: the namespace and the Variables path of the clients'
path                  = "consul/kv"  # kv block (these are its defaults)
backend               = "auto"       # auto (bus when the servers run a system bus, else variables) | bus | variables
trim_trailing_newline = true         # remove one final newline from a file (editors add it)

prefix "app/" {
  mode = "sync"                      # the workbook's value wins: a change by hand is drift
}

prefix "feature/" {
  mode = "create-only"               # created once, then left to the applications: never drift
}

entry "feature/dark-mode" {          # a value without a file
  value = "false"
  flags = 0                          # variables backend only
}
```

- **The path below `kv/` is the key, the content of the file the value** (any bytes). A key is letters, digits and
  `. _ / -`, without a leading `/` or a `..` segment. A key with a segment that starts with `_` or `.`, or that
  ends with `/`, can't be a file: write it as an `entry` block.
- **Every key is under a declared `prefix`**; the longest one gives its mode. A key outside every prefix is refused,
  so a stray file never becomes a key.
- **The workbook owns its keys one by one**, as Variables: a key removed from `kv/` is deleted by the next apply with
  `--prune` and `--prune-data`. A key the workbook never applied is never read, written or deleted, also below a
  managed prefix, so an application may keep its own keys next to them.
- **One key space per workbook**; its `path` follows the rule of the clients' `kv` block (letters, digits and
  `- _ ~ /`, at most 64 characters), and it must be the one of the clients that read the keys (clients with the same
  `namespace` and `path` share their keys). `auto` resolves as the clients' `auto` does; name the backend when the
  clients name theirs.
- Limits, checked before anything is sent: a value of at most 512 KiB (64 KiB on `variables`), no `flags` on `bus`.
  The values are also stored in the release `workbook-shared`, whose revision content is at most about 224 KiB
  compressed: values that compress to more are refused (the servers would refuse them only when they apply).
  The servers check them again in their plan.
- **Not a secret store**: a file whose whole content is an encrypted value (`!enc:...`) is decrypted by the deployer
  and sent as a value of the request, in no file of the stack; but it is stored in the key and in the revisions of
  the release in clear, readable by whoever may read the key. Secrets belong in `secrets/`. A key whose name looks
  like a secret (`password`, `secret`, `token`) in plain text is warned about.
- The rights are the Variables rules of the key's path: `write` and `read` on `<path>/<key>` in the namespace,
  `destroy` to delete; a plan needs `read`.

## The manifest

```hcl
workbook {
  name        = "acme-prod"
  version     = "norca.io/workbook/v1alpha1"
  environment = "prod" # optional: shown in the plan and its JSON, changes nothing
}

# Stacks applied right after workbook-shared, in this order; the others follow by name.
stack_order = ["workbook-ns-platform", "data"]

# Optional: the versions the files were written for, checked before every run.
requires {
  norca    = ">=0.3.0 <0.5.0"
  deployer = ">=0.9.0"
}

# Optional: the lower layers whose files the workbook takes, the workbook itself last.
layers = ["../../fleet", "."]
```

`workbook.hcl` (or `workbook.yaml`) holds only what the files mean. How the program reaches the cluster and what it
may do is in the startup configuration, outside the workbook, so that a commit can never widen it.
`workbook.namespace` is the namespace of the stack `workbook-shared` and can only be `default` for now.

## The startup configuration

The workbook commands read `--config FILE`, else the file `NORCA_DEPLOYER_WORKBOOK_CONFIG` names, else
`./norca-workbook.hcl` when it exists. Flags win over the file. `workbook init` writes a commented template with mode
`0600`. A configuration inside the workbook, or one that others may read, is warned about.

```hcl
region "eu-1" {
  address   = "https://10.0.0.11:4646"
  token_env = "NORCA_TOKEN" # or token_file, or token (which may be encrypted, !enc:...)
  ca_cert   = "certs/ca.pem"

  # Values of the written stacks, over their values/default.vars.hcl.
  values = {
    replicas = 3
  }

  # A token used only for the stacks it names (names or patterns of path.Match).
  scoped_token "apps" {
    token_env = "NORCA_TOKEN_APPS"
    stacks    = ["workbook-ns-app-*"]
  }

  # A token for the reads of plans and statuses.
  scoped_token "readonly" {
    token_env = "NORCA_TOKEN_READ"
    for       = ["plan"]
  }
}

# Registries the servers sync before the plans.
sync_registries = ["global"]

values {
  key_file = "workbook.key" # the workbook's own key for !enc: values
  dir      = "values"   # where @path values are read from
  env      = ["APP_*"]  # the environment variables !env: values may read
}

limits {
  kinds          = ["foundation", "job"] # the kinds a run may change
  prune          = false                 # refuse --prune
  max_changes    = 50                    # a larger run needs --yes-really
  on_failure     = "rollback"            # rollback (generated stacks atomic) or stop
  rollback_scope = "release"             # release or run
  test           = "off"                 # off or after-apply
}
```

- **Several regions** mean one `region` block each, and one run per region (`--region`). With one block,
  `--region` can be left out.
- **Tokens.** A stack is planned and applied with the most specific scoped token that names it (a name wins
  over a pattern), else with the token of its region. A plan uses the `for = ["plan"]` token when there is
  one. `--norca-token-env` overrides them all. Without any, `NORCA_TOKEN` is used.
- **The key** of the workbook's encrypted values is never the master key of the node plan: a value encrypted for
  the plan does not decrypt in the workbook. An encrypted `token` of the configuration is the operator's
  credential and is decrypted with the master key (`--secret-key`, `--secret-key-file`).

## Placement and proxies

Where the tool runs decides how it reaches the cluster. The startup configuration says it
once, and the workbook commands, `gitops run` and `gitops daemon` (with `--workbook-config`) follow it.

| Placement | Where the tool runs | How it reaches the API |
| --- | --- | --- |
| `local` | on a machine with a Norca agent | the agent at `127.0.0.1`, no proxy |
| `proxy` | a workstation, a CI runner, a management host | the region's `address`, directly or through a proxy |
| `node` | on a client node of the cluster (an OS service, or a job) | the node's agent at `127.0.0.1`, which must be a client |

`auto` (the default) is `node` inside a Norca task (`NORCA_ALLOC_ID`), `local` for a loopback address, `proxy`
otherwise. `local` and `node` with a remote address, or with a proxy, are refused.

```hcl
placement {
  type    = "proxy"   # auto | local | proxy | node
  proxy   = "corp"    # a proxy block below; none: direct
  inbound = "none"    # can a webhook reach the daemon? direct | none (polling only)
}

proxy "corp" {
  type         = "http"                      # HTTP CONNECT
  url          = "http://proxy.corp.example:3128"
  username     = "svc-norca"
  password     = "!enc:v1:aes-gcm:..."       # decrypted with the master key
  no_proxy     = ["127.0.0.1", "*.internal", "10.0.0.0/8"]
  ca_cert      = "certs/proxy-ca.pem"        # a TLS proxy, or one that inspects TLS (trusted next to the cluster CA)
  idle_timeout = "60s"                       # what the proxy cuts, if known
}

proxy "socks" {
  type       = "socks5"
  url        = "socks5://10.0.0.5:1080"
  remote_dns = true                          # the proxy resolves the names (default)
}

proxy "bastion" {
  type              = "ssh"
  host              = "bastion.example.com"
  ssh_user          = "deploy"
  ssh_key_path      = "~/.ssh/norca_deployer"
  host_key_checking = "strict"               # strict | tofu (with tofu_file) | off
  known_hosts_file  = "known_hosts"
}

git {
  proxy = "none"      # the Git servers of the GitOps bindings; often outside the cluster's proxy
}

region "eu-1" {
  address = "https://10.0.0.11:4646"   # as the bastion's network sees it, for an ssh proxy
  placement {
    proxy           = "bastion"
    tls_server_name = "server.eu-1.norca"  # an address by IP, a load balancer, a tunnel end
  }
}
```

- **TLS stays end to end** through every hop: the proxy sees only `host:port`. The certificate is checked against
  `tls_server_name`, else the host of the address.
- **The order:** `--proxy NAME` (or `none`), then the region's placement, then the process's. `--placement`
  overrides the type for one run.
- **The environment** (`HTTPS_PROXY`, `NO_PROXY`) is read only by a profile with `use_env = true`. A configuration
  without `placement`, `proxy` and `git` blocks changes nothing: the flows connect directly or through the
  variables of the environment, as before.
- **The sources of the stacks** on the git host of a binding (a `module`, a `part` or a `registry` at the same
  host name, any port) go through `git.proxy` too, as the fetch of the binding does; the binding's CA and
  `insecure_skip_verify` still cover its own scheme, host and port only. Sources on other hosts connect as before.
  The hop takes `https://` and `http://` sources only: a source over ssh on that host (`git@git.internal:o/r`) is
  refused with the hop named; write it as an `https://` URL of the same repository. An OCI source on that host
  (`oci://git.internal/...`) does not take the hop: it is fetched directly.
- **A bastion** is one SSH session per region with a keepalive; each request is a `direct-tcpip` channel. The
  bastion needs no SFTP. A session that broke is opened again at the next request; a connection the bastion refuses
  (no route, a forwarding it does not allow) fails alone, and the session stays.
- **The login to a bastion** is `ssh_key_path`, `ssh_agent = true` or `ssh_password`. `ssh_certificate_path` names a
  user certificate for the key, or for a key of the agent. They mean what they mean in the
  [connection of a node](configuration.md#ssh-agent-and-certificates), and the paths are relative to the startup
  configuration. A command checks the agent and the certificate before it connects. It warns if the certificate ends
  within 10 minutes, is not valid yet, does not name the `ssh_user` or does not allow port forwarding. A
  daemon logs in again whenever the session broke, so give it a login that works without a person: a key file, or a
  certificate that another tool renews in time.
- **Not supported:** NTLM and Kerberos proxy authentication, and PAC scripts (Basic only; use an SSH bastion or a
  reverse proxy). A reverse proxy or a load balancer in front of the API is no hop: give its address, and
  `tls_server_name` when it terminates TLS.

`workbook connect test [--region R] [--wait D] [--format json]` probes each region through its placement, read-only:

| Probe | Why |
| --- | --- |
| TLS name | a wrong `tls_server_name` is the most common failure behind a load balancer; the probe names the fix |
| identity | the endpoint is of the region; for `node`, the local agent is a client |
| blocking query | held past the proxy's `idle_timeout` (20s when not known): a proxy that cuts idle answers is found |
| event stream | a buffering proxy swallows its heartbeats |

The results go into `placement.json` in the cache directory of the user, by region, and `workbook status` shows how
the last probe reached the region; a changed placement makes the record stale. A probe that failed exits with 1.

| | `local` | `proxy` | `node` |
| --- | --- | --- | --- |
| Source changes | webhook on loopback or a reverse proxy, or polling | polling, unless an inbound path exists | polling, or a webhook through the node |
| Token | the file of the deployer's ACL bootstrap | `!enc:` in the startup configuration, a file, a variable | a local token file |
| High availability | none | the operator form (later) | the operator form (later) |
| Main risk | the host is the single point | proxy limits: timeouts, body size, ports | the tool dies with the cluster |

## How the workbook is applied

| Part of the workbook | Becomes | Namespace of the stack | Releases |
| --- | --- | --- | --- |
| `shared/` | the stack `workbook-shared` | `default` | one release `workbook-shared` |
| `namespaces/<ns>/` | the stack `workbook-ns-<ns>` | `<ns>` | one release `workbook-<ns>` |
| `stacks/<name>/` | that stack, as written | its `rigger` block | its module blocks |
| `modules/<name>/` | copied into each written stack that uses it | – | – |

- **Order.** `workbook-shared` first, then the stacks of `stack_order`, then the other `workbook-ns-*` stacks by name,
  then the other written stacks by name. One stack at a time: the first stack that fails stops the run.
- **Only the stacks that changed.** Before the plans, the run asks the servers in one check which of its stacks
  changed since their last apply ([GitOps](gitops.md#only-the-stacks-that-changed)). A stack they answer unchanged
  is neither sent nor planned: the plan shows it as `unchanged (not sent)`, the outcome of a binding's run as
  `unchanged`, and it is in sync. A stack they have sent for a reason shows it (`sent: its values changed since
  its last apply`). `--full` plans every stack without asking; servers without the check have every stack sent,
  with a warning. Without `--full`, `workbook plan` does not report drift: use `workbook diff`, or `--full`
  (and `workbook apply --full` to set a drifted object back).
- **Generated stacks.** The files of a directory become one module; the deployer writes its `stack.hcl` and
  `metadata.hcl`. The region of the stack is the region of the run.
- **Written stacks** are sent as they are. The directory name is the stack's name and must be the `name` of its
  `rigger` block. Its namespace is the block's `namespace` (default `default`), its region the block's `region`,
  which must be the region of the run; a block without one is of the region of the run. A module used as `source = "./modules/<name>"` that
  the stack does not have is copied from the workbook's `modules/`; a module in both places is an error. A child
  module that a module calls from its `modules.hcl` as a sibling (`source = "../helper"`) is copied the same way.
- **Values of a written stack** are its `values/default.vars.hcl`, then the `values` of the region block for
  the variables the stack declares; a later source wins per variable. A value of the region that no written
  stack declares is warned about.
- **Reserved names.** The stacks `workbook-shared` and `workbook-ns-*` and the releases `workbook-*` are the
  deployer's; a written stack that uses one is refused.
- **Prune is the servers'.** Every release names its stack as its owner. A file removed from `namespaces/apps/`
  is a resource removed from the release `workbook-apps`, deleted by the next apply with `--prune`. A namespace
  directory removed altogether leaves its release behind: the plan shows it as `remove`, and an apply with
  `--prune` uninstalls it.
- **A namespace removed** (its file in `shared/namespaces/` and its directory below `namespaces/`) goes in one
  apply with `--prune` (`--prune-jobs` and `--prune-data` for its jobs, Variables and CSI volumes): the stack of the
  directory is uninstalled first, before `workbook-shared`, which then deletes the namespace. The ended
  operations of the stack go with the namespace (Norca deletes them with it); a running one keeps it.
  **Its secrets need `--prune-data`**: when the namespace still has secrets or secret engines, with whatever tool
  they were written, the plan shows how many (`deletes its secrets too: 2 secret(s), 1 secret engine(s)`), and
  without the flag the stack is blocked before anything is applied. With it they go together with the namespace,
  every version of them, and nothing brings them back: a rollback restores the namespace without them. An engine
  with leases that still run keeps the namespace also then, until the leases end or are revoked, and so do external
  services that no release owns.
- **A written stack directory removed** leaves its releases installed: the servers do not know that the
  stack is gone, and the deployer cannot tell its releases from those of other stacks yet. Retire it with
  `workbook destroy --stack S` (or remove its module blocks and apply with `--prune`), then delete the directory.
- **A secret block removed** leaves the secret in the store: a stack never deletes a secret.
- **Objects nobody owns are taken over only with `--adopt`.** An object that exists and that no release owns (made
  by hand, left by an uninstall, or created by `norca-deployer apply` of a node plan) is in the plan as one the
  release takes over: `(takes over: no release)` after its change in the text plan, `"owner": "(no release)"` in
  the JSON plan. A resource of another release is marked `(takes over: <namespace>/<release>)`, and a release
  another stack owns `(takes over <owner>)` after its release line, so no take-over of `--adopt` goes unshown. The servers refuse the apply of its stack (HTTP
  409, with their reason, which the run shows as it is) unless the run gives `--adopt`: `workbook apply --adopt`,
  `gitops run --adopt` of a workbook binding, or `norca-deployer apply --adopt` for the `workbook` block of a node
  plan. The same flag takes over a release another stack or tool owns. The refusal then ends with a line that names
  the flag of the command that ran (`take it over with norca-deployer apply --adopt, for this run only`).
  `--adopt` is of one run: no binding, `Binding` object or saved plan keeps it, and `workbook apply plan.json`
  takes it from its own command line. The objects Norca makes itself need none: the namespaces `default` and
  `norca-system`, the node pools `all` and `default`, the scheduler and the autopilot configuration. A refused
  stack is not recorded as applied, so the next run sends it again without `--full`.
- **A fresh cluster.** The namespaces, node pools and ACL policies that `norca-deployer apply` of the node plan
  created belong to no release. When `shared/` declares them, the first workbook run needs `--adopt` once. When
  the refused object is one the node plan declares (a run of a binding of the plan: `gitops run` without `--url`,
  the daemon, or the `workbook` block of the plan), the refusal ends with the line
  `run once with --adopt: the plan created these objects before the workbook declared them`, or, after the line
  that names the flag of the command, `the plan created these objects before the workbook declared them, so no
  release owns them yet`.
  `--deploy-plan` and the `workbook` block of the node plan refuse an object both declare before anything is
  sent ([next to a node plan](#next-to-a-node-plan)).

## Secrets and value forms

A file below `namespaces/<ns>/secrets/` is a secret of the stack of that namespace, its path below `secrets/`
the path of the secret:

```hcl
# namespaces/apps/secrets/api/db.hcl
items = {
  user     = "api"
  password = "!enc:v1:aes-gcm:..." # decrypted with values.key_file
  ca       = "@certs/ca.pem"       # read from values.dir
  token    = "!env:APP_DB_TOKEN"   # an allowed environment variable
  session  = "!generate:session"   # made once by the servers and kept
}

overwrite = false
```

A resolved value travels only in the values of the request, as a sensitive variable of the stack; it is never
written to the files of the stack, and it is removed from the errors the servers answer. The same forms work in the
values of written stacks. A text that starts with `@` is written `@@` (`"@@daily"` is the text `@daily`), as in the
plan.

The client secret of an OIDC auth method takes the same forms:

```hcl
# shared/acl/auth-methods/sso.auth.hcl
auth_method "sso" {
  type = "OIDC"

  config {
    oidc_discovery_url = "https://sso.example.com"
    oidc_client_id     = "norca"
    oidc_client_secret = "!env:APP_OIDC_CLIENT_SECRET"
  }
}
```

The deployer resolves it and hands it to the stack as a sensitive value. The servers apply it and never store it
in a release: it is in no plan, revision or answer, and an update without it keeps the secret the servers have. A client secret
in plain text is taken with a warning (it is in the workbook already); `!generate:` is refused, as the servers
can't make the secret of a provider. Only the `config` block takes the forms: `config = { ... }` and a `dynamic
"config"` block are sent as they are, so a value form in them is refused (write the `config` block).

A binding rule has no name in Norca: the release knows it by its auth method, bind type, bind name and selector.
A change of one of them creates a new rule and then deletes the old one, so a login always finds a rule; a change
of the description is made in place.

## Guards and limits

Every stack is planned before any is applied. Nothing is applied when the run is **blocked**:

- the delete of a resource needs `--prune`; the delete of a job (which purges it) also `--prune-jobs`, and of
  a Variable, a CSI volume or a Consul KV key also `--prune-data`, as does the delete of a namespace that has
  secrets or secret engines (the block names each such namespace and how many). This holds for the resources of a
  release that is removed as a whole,
- the namespace `default` and the ACL policy `anonymous` are never deleted,
- a stack whose plan changes a kind outside `limits.kinds` or `--kind` (kind identifiers, or the groups
  `acl`, `network`, `data`, `foundation`, `all`; an unknown word is an error),
- more changes than `limits.max_changes` (default 50), unless `--yes-really`,
- `--prune` when `limits.prune = false`.

The plan the apply of each stack is made of passes the same guards again.

**The size of a namespace.** A namespace directory is one release (`workbook-<ns>`), and Norca takes **at most 256
resources in one release**: a namespace directory holds at most 256 objects (one per file: jobs, Variables,
external services, objects; the secret manifests of `secrets/` are not counted, they are secrets of the stack).
The compressed content of a release revision is also bounded, by about 224 KiB, which very large job files can
reach before the count. `validate`, `build`, `plan` and `apply` refuse a larger namespace before anything is sent:

```text
the stack workbook-ns-apps has 257 objects, and its release workbook-apps can hold at most 256: move some of them into a written stack (stacks/)
```

That is far more than a team usually keeps in one namespace (a plan of 250 jobs takes the servers about 0.2 s).
For more, put a group of objects (an application, a team's services) into a written stack below `stacks/`,
whose modules are releases of their own. `shared/` is one release too (`workbook-shared`), with the same limit.

A delete and a create of the same kind in one release are noted as a possible rename: the plan carries no
content to compare, and the delete still needs its flags.

### Versions

Before the plans, the deployer reads the agent of the endpoint and the servers of the region (it needs
`agent:read` and `node:read`; a token without them skips the check with a warning, unless the workbook has a `requires` block):

- an endpoint that answers for another region than the run's is an error,
- the `requires` block of `workbook.hcl` must hold for every server of the region (`norca`) and for this program
  (`deployer`; a build without a version is not checked). A range is written as `">=0.3.0 <0.5.0"`; a
  prerelease counts as its version,
- servers on different `major.minor` versions mean an upgrade runs: `plan` warns, `apply` is blocked unless
  `--allow-mixed-versions`.

`workbook status --versions` shows the versions of the region.

### When a stack fails

- `--on-failure rollback` (default, `limits.on_failure`): the generated stacks are applied atomic, so the
  servers restore a failed release to what it was. `stop`: the release stays as far as it got. Written
  stacks are sent with their own settings.
- `--rollback-scope release` (default, `limits.rollback_scope`): the run stops, the stacks applied before
  stay. `run`: the releases the run upgraded before the failure are rolled back to the revisions they had
  before the run, newest first; those of the failing stack too, read from its status after the failed or
  interrupted operation (a release whose revision rose). A release the run installed stays installed, and the output says so. The
  list is kept in memory only: if the deployer itself stops, the next run simply goes forward.
- `--test` or `limits.test = "after-apply"`: after each stack's operation succeeded, the test hooks of the
  releases it installed or upgraded run; a failed test fails the run, and with `on_failure = rollback` those
  releases are rolled back (with scope `run`, the earlier ones too). A release without test hooks passes.
- A rollback that fails ends the run with exit code 4. The next `plan` shows the live state against the workbook.

### Saved plans

`workbook plan --out plan.json` saves the plan: a hash of the built stacks (their files and values), the versions of
the program and of the servers, the prune flags, `--full`, the time, per stack the changes the servers planned, and
the stacks the servers' check had not sent (`not_sent`). No secret
value is in it; the values that hold a secret are hashed together through scrypt, so the file gives no fast way to
try guesses at one. `workbook apply plan.json` makes the plan again and applies it, without asking, only when it is
the same: the same workbook, region, values and changes, the same `major.minor` versions, flags no wider, and not older than
`--max-plan-age` (24 hours, must be positive). Otherwise it names the differences as a stale plan (exit code 3).
A plan that does less than the saved one, with no change of its own, is the same: a release or a secret the saved plan
changed may be unchanged now, so an apply of the plan that was interrupted is finished with the same file. A stack
the saved plan did not send was approved as changing nothing: planned now, it may only keep what it has.
`workbook apply plan.json` plans as the plan was made, with `--full` when it was made with it; a `--full` on its
command line that differs is a usage error.
The plan of each stack's apply is compared with the saved one again. `--replan` only says whether the saved plan
still holds; it needs `PLAN_FILE`, and without it the command is a usage error, not an apply.
A pull request flow: CI runs `workbook validate --changed-since origin/main` and
`workbook plan --detailed-exitcode --format json --out plan.json`; the merge job runs `workbook apply plan.json`.

## Commands

| Command | What it does |
| --- | --- |
| `workbook init [-d DIR]` | writes `workbook.hcl`, `README.md`, `.gitattributes`, `.gitignore`, and a startup configuration template |
| `workbook validate [--rigger] [--format json]` | checks the workbook offline: paths, names, kinds, manifest, written stacks, value forms, HCL syntax; `--rigger` also evaluates each built stack with the Rigger library of the deployer, as `rigger stack validate` does (no `rigger` program is needed), with each of its value files and the values of the run over them; the variables of resolved values and the secrets are placeholders (never the secrets). The sources of the stacks are fetched as for an apply. Offline, this checks the structure of the stacks only: the servers check their jobs at `workbook plan` |
| `workbook build --out DIR` | writes the stacks the workbook is applied as, to read or to validate |
| `workbook validate --changed-since REF` | also lists the files changed since a Git ref by the stacks and kinds they change (`modules/<name>/` counts for every written stack that uses it, the manifest and `_ignore.hcl` for every stack, and a changed file of a lower layer counts as the workbook's) |
| `workbook graph [--format text\|dot\|mermaid]` | the order of the stacks and, per written stack, which releases wait for which; from the files |
| `workbook plan [--detailed-exitcode] [--format json] [--out FILE] [--full]` | the servers' plan of every stack that changed since their last apply, and what is blocked; `--full` plans every stack; `--out` saves it |
| `workbook apply [PLAN_FILE] [--yes] [--prune] [--prune-jobs] [--prune-data] [--yes-really] [--test] [--allow-mixed-versions] [--max-plan-age D] [--replan] [--full] [--adopt]` | plans, shows the plans, asks, and applies the stacks in order; with `PLAN_FILE` applies a saved plan; `--adopt` takes over, for this run, the objects nobody owns and the releases of another owner ([above](#how-the-workbook-is-applied)) |
| `workbook status [--versions] [--format json] [--addr A]` | the releases of each stack, their revision, status and drift, its last operation, orphan releases, and the versions; with `--addr`, the state of a running `workbook watch` |
| `workbook diff [--detailed-exitcode]` | only the drift of the releases (2 with `--detailed-exitcode` when a release drifted) |
| `workbook runs` | the operations of the workbook's stacks, the newest first |
| `workbook test` | runs the test hooks of every release of the workbook's stacks (exit code 1 when one failed) |
| `workbook cancel` | cancels the running operation of each stack; the servers stop it before its next release |
| `workbook rollback --stack S [--release R] [--revision N] [--yes]` | re-applies an earlier revision of the releases of one stack (the one before the deployed one by default) |
| `workbook destroy --stack S [--stack-namespace NS] [--yes]` | uninstalls every release of one stack; never part of a plan or an apply |
| `workbook import [--kind K]` | writes the live objects of the region as the files of the workbook (below) |
| `workbook fmt [--check]` | formats the HCL files of the workbook (only whitespace); `--check` writes nothing and exits with 2 when a file would change |
| `workbook convert --to hcl\|yaml` | rewrites the manifest (`workbook.hcl` or `workbook.yaml`) in the other format; never a native Norca file; comments are not carried over |
| `workbook rekey --old-key-file F\|--old-key-env N --new-key-file F\|--new-key-env N [--dry-run]` | encrypts every `!enc:` value of the workbook again with a new key, in place; all or nothing |
| `workbook connect test [--wait D]` | probes how each region is reached through its placement and remembers it ([above](#placement-and-proxies)) |
| `workbook watch [--mode plan-only] [--listen A]` | the watcher: the workbook binding of the `watch` block, applied continuously ([the watcher](workbook-watch.md)) |
| `workbook sync`, `workbook pause [--reason R]`, `workbook resume` | a run of the running watcher now; stop and start its applies |

`--stack` and `--namespace` narrow the commands that talk to the cluster to whole stacks; the order of the workbook
is kept. In `plan` and `apply` they may also name the stack of a namespace directory that is gone: its release is
planned for removal (applied with `--prune`). Without them, `plan` and `apply` look for the releases of every
namespace directory that is gone (a list of the releases of all namespaces); a search that fails is a warning,
and with `--prune` an error: nothing is applied. `--on-failure` is a flag of `plan` and `apply` (it changes what is sent), `--rollback-scope` of `apply` only (what a
failure rolls back is no part of a plan).
`--placement` and `--proxy` choose how the region is reached for one run. A command has only the flags it reads:
`workbook import` has `--kind` but neither `--stack` nor `--namespace` (it imports every namespace), `status`, `diff`,
`runs`, `test`, `cancel`, `destroy` and `rollback` have neither `--kind` nor the prune and failure flags (`destroy`,
`rollback` and `cancel` no `--format` either), and `connect test` reads no workbook; a flag a
command would ignore is an unknown flag. `workbook status --addr` (the running watcher) and `--object` (the Binding
object) read no workbook either: a flag of the workbook with them (`-d`, `--stack`, `--versions`) is a usage error.

**Exit codes**

| Code | Meaning |
| --- | --- |
| 0 | done; with `plan --detailed-exitcode`: nothing to change |
| 1 | an error |
| 2 | a command line the program could not use; with `plan --detailed-exitcode`: changes pending |
| 3 | the run is blocked: a guard, mixed versions, or a stale saved plan |
| 4 | a rollback after a failure failed |

`--format json` writes the plan as `norca.io/workbook/plan/v1` (a stack not sent has `not_sent`, one sent for a
reason `send_reason`), the status as `norca.io/workbook/status/v1`, the
result of `validate` as `norca.io/workbook/validate/v1`, of `test` as `norca.io/workbook/test/v1`, the drift as
`norca.io/workbook/diff/v1` and the operations as `norca.io/workbook/runs/v1`; a saved plan is
`norca.io/workbook/savedplan/v1`.

## Taking over an existing platform

`workbook import` reads the live objects of the region and writes them as the plain files of the workbook:

```sh
norca-deployer workbook init -d cluster-config
norca-deployer workbook import -d cluster-config            # everything but Variables and the operator configurations
norca-deployer workbook import -d cluster-config --kind variable   # Variables, on request
norca-deployer workbook import -d cluster-config --kind scheduler-config,autopilot-config
norca-deployer workbook import -d cluster-config --kind kv-entry --kv-namespace default --kv-path consul/kv
norca-deployer workbook plan -d cluster-config
norca-deployer workbook apply -d cluster-config --adopt   # the imported objects belong to no release yet
```

- Namespaces, quotas, node pools, ACL policies, roles, auth methods and binding rules, admin network policies,
  network policies, service intentions, admission policies, object kinds, CSI volumes, external services and objects
  are written from the API, in the form a module of Rigger takes them; jobs from the HCL source the servers keep of them (a job
  submitted as JSON, through the API without its source, or installed by a release of Rigger, which keeps no source, is
  listed and left for you to write; so is a job submitted with values of its variables, `-var` or a var file, as its
  source alone is another job: the list names the `-var` variables, never their values).
- A quota is written in the file format of `norca quota init`, an external service in the one of `norca service
  apply` (one file per registration, named by its ID, with `id` when it is not the name of the service), a node pool in the one of `norca node pool apply` and the two network policy kinds in the one of `norca
  network-policy apply`; a quota with cores, disk, networks or devices in a region limit, and a node pool or a
  network policy whose meta or selector has a key that is no name of an attribute, is left out with the reason.
- The directories are those of the layout above: `shared/node-pools/`, `shared/acl/roles/`,
  `shared/acl/auth-methods/`, `shared/acl/binding-rules/`, `shared/network-policies/` (admin network policies),
  `namespaces/<ns>/network-policies/`, `namespaces/<ns>/intentions/`, `namespaces/<ns>/volumes/` and
  `shared/operator/`. A name that a resource file can't have
  (upper case, spaces, dots) gets a file of its label and keeps its name in a `name` attribute, namespaces and ACL
  policies too; a Variable keeps its path in `path`. A quota or a job is named by its own text, so one with such a
  name is left out with the reason. A binding rule and
  an intention have no name in Norca: a binding rule's file is named after its auth method and bind name, an
  intention's after its source and destination (`web-to-db`, `any` for `*`), with `-2`, `-3` when two would have
  one name. The built-in node pools `all` and `default` are never written.
- **The client secret of an auth method is never written into a file**, although a management token can read it.
  Its file reads it from the environment: `oidc_client_secret = "!env:NORCA_AUTH_<METHOD>_CLIENT_SECRET"` (the name
  of the method in upper case, other characters `_`), and the import warns with the name of the variable. Set it
  where the deployer runs and allow it in `values.env` of the startup configuration (`env = ["NORCA_AUTH_*"]`), or
  the apply refuses the value.
- **Nor are the secrets of a CSI volume**: the servers never return them, so a volume is written without a
  `secrets` block, with a warning; the servers keep the secrets it has, since a release that sends a volume without
  secrets leaves them as they are. For the workbook to own them, add the block with each value read from the
  environment, e.g. `token = "!env:NORCA_VOLUME_<NAMESPACE>_<ID>_TOKEN"` (`env = ["NORCA_VOLUME_*"]`). A volume is written as
  `volume "<id>" { ... }` with what `norca volume register` reads, its capacity in binary units (`10GiB`).
- **The scheduler and the autopilot configuration** are written only with `--kind scheduler-config` or
  `autopilot-config`, with every field (the autopilot options Norca refuses left out), because a file of them makes
  the workbook own each field it sets. Remove the fields the workbook should leave alone before the first apply.
  The two switches an operator sets by hand, `reject_job_registration` and `pause_eval_broker`, are never written,
  on or off: the file leaves them as they are. A switch that is on gets a warning.
- An object kind is written as `shared/object-kinds/<kind>-<group>.kind.hcl` with `name = "<Kind>"`; one with
  webhooks is left for you to write (its URLs and certificates). The kinds of Norca and its operators
  (`norca.io`, `*.norca.io`) and their objects are never written. An object is written as
  `namespaces/<ns>/objects/<name>.object.hcl` (`kind = "<group>/<Kind>"`, `labels`, `spec`); an object a
  controller manages (`managed_by`, owners), an object of a cluster kind and an external service of the kind
  `alias` are left out with the reason. A name that a resource file can't have (upper case, dots) is left out too.
- Variables are imported only with `--kind variable`: their items are written in plain text, so move the secret
  ones into `secrets/` of their namespace before the workbook goes into Git.
- **The keys of the built-in Consul KV** only with `--kind kv-entry`, from the key space `--kv-namespace`,
  `--kv-path` and `--kv-backend` (defaults `default`, `consul/kv`, `auto`): an application may keep run-time state in
  its keys, and an imported key becomes the workbook's. Each key is a file below `kv/` (with one more final newline,
  which the load removes), and `kv/_kv.hcl` gets the key space and a `sync` prefix per first segment; a key that
  can't be a file, or that has flags, becomes an `entry` block when its value is text without control characters
  or `${` and `%{`. A key a release owns, a key outside the key rule and a binary value neither form holds are left
  out with the reason; keys that look like secrets are warned about.
- An object a release owns is of its stack and is left out, as is the `default` namespace itself (it is built in);
  the jobs and Variables in it are written under `namespaces/default/` like those of any namespace. The namespace
  `norca-system` is left out with the reason: `norca-deployer apply` creates it for the operator modules. The rules
  of an ACL policy are written as a heredoc (`rules = <<-EOT`) when one keeps them byte for byte. A file that
  exists is not overwritten. A kind the servers refuse to list (ACLs off) is left out with the answer.
- **The first apply takes the objects over, with `--adopt`.** The imported objects exist and no release owns them,
  so the servers refuse the first apply without `--adopt`. A release takes such an object as it is: the plan
  right after an import shows no change to the imported objects except the owner marks. A job gets the owner marks
  of its release (`norca.owner`, `pack.release`) in its meta, which the plan shows; an object of a custom kind gets
  its release as an owner reference (`rigger.norca.io/Release`), which the plan shows as an update without a
  difference. Those are the only changes. An object of another release is never taken over: the servers refuse it.

## A workbook binding of the GitOps daemon

A workbook in Git is applied by the GitOps daemon of [GitOps](gitops.md) through a **workbook binding**: a binding whose
`subpath` is the root of a workbook (its `workbook.hcl`) and that has a `workbook {}` block. A push or a poll fetches the workbook
into memory, verifies the commit, builds the stacks, checks the whole workbook, plans every stack and applies them in
order, as `workbook apply` does; the commit goes into each operation and release.

```hcl
rigger {
  gitops {
    enabled = true

    binding "cluster" {
      region = "eu-1"
      values = { replicas = 3 } # the values of the written stacks

      forgejo {
        url     = "https://git.example.com/acme/platform.git"
        branch  = "main"
        subpath = "cluster-config"
      }

      workbook {}

      verify {
        public_keys = ["!file:keys/ops.asc"]
      }

      policy {
        mode          = "apply"
        poll_interval = "60s"
        prune         = false
        auto_apply    = ["job", "data", "custom-object"] # the kinds a run applies by itself
        heal          = ["admission-policy", "acl"]      # the kinds whose drift is healed
      }
    }
  }
}
```

- A workbook binding has no `namespace`: each stack has its own.
- **Its region.** The stacks are built for the binding's `region`, else for the region of the servers it runs
  against, read before the fetch (`GET /v1/regions`, which needs no token right): every region is its own cluster.
  Servers that do not answer fail the run with the request to set `region`. A stack binding without `region` goes
  to the region of its servers too.
- `gitops daemon --workbook-config FILE` (and `gitops run --workbook-config FILE`) reads a startup configuration of the
  workbook commands: its `values` block is what the value forms of the workbook may read, its `limits` what a run may do
  (`kinds`, `prune`, `max_changes`, `on_failure`, `rollback_scope`, `test`). Without it a workbook may hold plain and
  generated values only.
- **Tokens per stack.** With a `region` block of the binding's region (or of its servers' region) in the workbook
  configuration, each stack is
  planned and applied with its `scoped_token` (the plans with a `for = ["plan"]` one), else with the token of
  the region block, else with the daemon's. A token that is named and gives nothing (an empty variable, a file
  that can't be read) blocks the run: a stack is never applied with another token. An encrypted token is not
  read by a workbook binding: use `token_env` or `token_file`.
- **`auto_apply`** (kind identifiers and groups) decides per stack, as a release is applied whole: a stack whose
  plan changes only those kinds is applied; a stack whose plan changes another kind is planned and **held** for
  a `workbook apply` by a person, and every stack after it is held too, as it may rely on it. Unset applies every
  stack; `[]` holds them all. The binding status names the held stacks and why; the binding is `OutOfSync` then.
- **Drift** of the releases of the workbook's stacks is checked every `drift_interval` and recorded in the status, as
  for a stack binding. **`heal`** (kind identifiers and groups) decides whether a drift is healed: when every
  drifted resource is of a kind it names, each drifted release is rolled back to its deployed revision, which
  writes its resources again (with the daemon's token, not the scoped tokens). Jobs are not healed unless
  named, so an operator's emergency `job scale` or `job stop` is not undone.
- **Secrets in the drift.** The secrets of a CSI volume and the OIDC client secret of an auth method are in no
  revision, so a rollback can't restore them (the servers would keep the changed secret and record it, and the
  drift would vanish). A drifted release whose drift includes a `volume` or an `acl-auth-method` is healed
  otherwise: the stack that owns it is applied again from the binding's last good commit, which resolves the value
  forms of its secrets and sends them. Only the stacks of such releases are planned and applied, with the daemon's
  token, and `auto_apply` does not hold them (the heal policy decided). Their plans must apply exactly the drifted
  releases again with their deployed content (Norca servers plan a drifted release as an upgrade): a plan that
  installs, upgrades to other content or removes a release, writes a secret, generates a value or changes the
  watcher's own job heals nothing, and the guards of a run (`prune` and the deletes it does not allow,
  `limits.kinds`, `max_changes`) block it as they block a run. The binding's other drifted releases are rolled back as before.
  After the apply the servers record the drift hash with the workbook's secrets, so the next check is clean.
- Stage A holds for the whole workbook: an invalid file, a version outside `requires`, or a stack a guard blocks
  applies nothing, and the commit is not retried until a new one. Servers on mixed versions are retried later.
- The binding status keeps the outcome and the operation of each stack.
- **Adopt.** A binding never takes over an object nobody owns or a release of another owner by itself: its run is
  refused for it, with the servers' reason. `gitops run --adopt --binding NAME` takes it over in that one run.

## Next to a node plan

The post-cluster sections of a node plan (`security.acl.policies`, `secrets.bootstrap`, `namespaces`, `node_pools`,
the stack of `rigger`) and a workbook must not claim the same object. `--deploy-plan cluster-deploy.yaml` on
`validate`, `build`, `plan` and `apply` makes such an object an error: an ACL policy, a secret or Variable path, a
namespace (also `norca-system`, which `apply` always creates for the operator modules), a node pool or a stack name
both have. The stacks of the plan's GitOps bindings are in their repositories and are not checked.

A node plan can also apply the workbook as its last stage, after the `rigger` section, with its management token:

```hcl
workbook {
  path   = "./cluster-config"
  config = "./norca-workbook.hcl" # optional: values block and limits
  prune  = false
}
```

The same checks run there, before anything is sent ([configuration](configuration.md#workbook)). `prune`, `prune_jobs`
and `prune_data` of the block are the flags `--prune`, `--prune-jobs` and `--prune-data`: `norca-deployer apply` deletes a
namespace that still has secrets, and these with it, only when the plan has both `prune = true` and
`prune_data = true`.

**The node plan raises the cluster, the workbook keeps it.** `secrets.bootstrap` of the node plan and the workbook
are both supported. The plan's `security.acl.policies`, `namespaces` and `node_pools` still work, but `norca-deployer
validate` warns about each entry and names the workbook file to write it as, for example
`namespaces: apps is written in the plan; write it as shared/namespaces/apps.namespace.hcl of the workbook instead
(moving it there needs --adopt once: the first apply of the workbook takes over what the plan made)`
(`shared/acl/policies/<name>.acl.hcl`, `shared/node-pools/<name>.pool.hcl` for the others; `norca-system`,
`default` and the pools `all` and `default` give no warning). Objects can move from the plan into the workbook one
by one; an object both claim is an error of `--deploy-plan`. An object the plan created belongs to no release, so
the first workbook run that declares it needs `--adopt` once ([how the workbook is applied](#how-the-workbook-is-applied)):
`norca-deployer apply --adopt` when the node plan's `workbook` block applies the workbook, else
`workbook apply --adopt`.

## Tokens on the servers

The servers check the request of each stack in its namespace and write each release with the caller's token.
A token needs object `write` on `rigger.norca.io/Release` and `read` on `rigger.norca.io/Operation` in every
namespace its stacks write to; `workbook-shared` writes namespaces and ACL policies, which needs a management
token. A plan or a status needs `read` on `rigger.norca.io/Release`. A written stack with modules of a
registry also needs `read` on `rigger.norca.io/Registry`. Every plan and apply reads the generated values of its
stack, a secret of the stack's namespace (`read-secret`), and Variables need a `variables` block in the policy:
the `policy` of a namespace rule gives no right on them. The [runbook](workbook-runbook.md#1-tokens) has example
policies.

A plan compares only what its token may read. A change it could not compare is shown as an update with the
reason under it (`not checked: the token may not read acl-policy`, `the token may not write job`): it says
nothing about the object, only that the token could not see it, and an apply with a token that may write it either
makes the change or is refused for it.

## Not yet

`--keep-going`, the outputs of the stacks after an apply, the kind support table of the version preflight,
and what is listed above as not supported.
