# Platform workbook

`norca-deployer workbook` manages the objects of a running Norca platform from a workbook. A workbook is a directory of files that describe the objects of the platform, and it is usually a Git repository.

The objects are namespaces, quotas, node pools, ACL policies, roles, auth methods and binding rules, network policies, service intentions, admission policies, object kinds, jobs, Variables, secrets, external services, CSI volumes, keys of the built-in Consul KV, the scheduler and the autopilot configuration, objects, and written stacks. The written stacks are the Rigger stacks that you write by hand.

The workbook is applied as [Rigger](rigger.md) stacks. The deployer turns each part of the workbook into a stack and sends it to the servers. The release engine of the servers applies the stack, owns what it created, and finds drift, that is, the resources that are missing or modified in the cluster. The deployer keeps no state.

The [runbook](workbook-runbook.md) brings a platform under a workbook step by step, with these commands:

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

### The kind of a file

The extension of a file decides its kind. The directory only sorts the files.

`shared/` takes these files:

- `.namespace.hcl`: a namespace
- `.quota.hcl`: a quota
- `.pool.hcl`: a node pool
- `.acl.hcl`: an ACL policy
- `.role.hcl`: an ACL role
- `.auth.hcl`: an ACL auth method
- `.binding.hcl`: an ACL binding rule
- `.admin-network.hcl`: an admin network policy
- `.admission.hcl`: an admission policy
- `.kind.hcl`: an object kind
- `.scheduler.hcl`: the scheduler configuration
- `.autopilot.hcl`: the autopilot configuration

`namespaces/<ns>/` takes these files:

- `.norca.hcl`: a job
- `.var.hcl`: a Variable
- `.volume.hcl`: a CSI volume
- `.external.hcl`: an external service
- `.object.hcl`: an object
- `.network.hcl`: a network policy
- `.intention.hcl`: a service intention

In each of the two directories, the deployer refuses a file of another kind.

`shared/` was `global/` in the deployer v0.1.0, and then `cluster/`. The deployer refuses a workbook with a directory `global/` or `cluster/`, and asks you to rename it to `shared/`.

### Names and paths

A file holds one object.

The deployer leaves out files and directories whose names start with `_` or `.` (drafts). Inside the directory of a written stack or module (`stacks/<name>/`, `modules/<name>/`), it leaves out only those that start with `.`. A `files/_helpers.tpl` there is one of the files of the stack or module, as `rigger` reads it.

The file name before the extension is the name of the object. The rule for this name comes from Rigger: lower case letters, digits, `-` and `_`, a letter or a digit at the start, and at most 63 characters. The label of the block in the file is the same name, so `developer.acl.hcl` holds `policy "developer"`. The scheduler and autopilot configurations have no label.

The name of a namespace directory has lower case letters, digits and `-`, and at most 51 characters. So its stack `workbook-ns-<ns>` stays within the 63 characters of a stack name.

The directory is the namespace of its objects. A `namespace` attribute in a file of `namespaces/<ns>/` may only be `"<ns>"`, written as a plain string. The deployer refuses another one, because the servers keep the namespace that a job names.

The deployer checks the paths before it reads any file. It refuses:

- a symbolic link
- two paths that differ only by case
- a character or a name that Windows refuses (`<>:"|?*`, a trailing dot or space, `CON`, `NUL`, ...)
- a path with more than 240 characters. It warns about a path with more than 200

`_ignore.hcl` is read only at the root of the workbook ([layers](#layers-one-fleet-many-regions)). The deployer refuses one in another directory, so that nobody takes it for a draft.

### Node pools

A node pool is in the format of `norca node pool apply`. Remove it from the workbook only after its nodes and jobs left it, because the servers refuse to delete a pool that is in use. The built-in pools `all` and `default` cannot be in a workbook.

### Network policies and intentions

Network policies are in the format of `norca network-policy apply` (`-admin` for the admin network policies). They are stored per region.

An intention has no name in Norca. The release knows it by its namespace, its source namespace, its source and its destination. So if you change one of these, the release creates a new intention and then deletes the old one. The action and the description of an intention change in place.

### CSI volumes

A CSI volume is a `volume "<name>"` block that holds what `norca volume register` reads. Its name is its `id`, or else the label.

The release registers the volume and never creates it, because the storage exists already (`external_id`). The plugin of the volume must run when the stack is applied. So the job of the plugin belongs to another stack that is applied before (`stack_order`), or to the setup of the cluster itself. If the plugin of a volume is not registered, the plan of this volume fails.

If you remove the file, the volume is deregistered and the data stays in the storage. This needs `--prune-data`, as for a Variable. The servers refuse it while allocations use the volume, and it is never forced.

The values of the `secrets` block of a volume can be value forms (`!env:`, `@file`, `!enc:`). The deployer resolves them and sends them as sensitive values, like the client secret of an auth method. The servers keep them out of the revisions of the release. If you write the secrets as an attribute (`secrets = { ... }`), the deployer takes them only in plain text, with a warning.

### The scheduler and the autopilot configuration

Each of these two configurations exists once per region:

- `operator/<name>.scheduler.hcl` has a `scheduler_config` block with the fields of `norca operator scheduler`.
- `operator/<name>.autopilot.hcl` has an `autopilot_config` block with the fields of `norca operator autopilot`.

The workbook owns the fields that its file sets. The other fields keep their values and are not compared. At most one workbook may hold each of the two configurations. If you remove the file, the values stay as they are.

The autopilot configuration holds the standby settings (`target_voters`, `standby_failover_after`). So a change of it changes how the servers fail over.

## Layers: one fleet, many regions

Every region is a cluster of its own with a workbook of its own. What all regions share is kept once, in a fleet directory. The workbook of each region takes this directory as a lower layer:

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

### The rules for layers

`layers` are directories relative to the workbook, written with `/`. The lowest layer is the first one. The last one is `"."`, the directory of the workbook itself, and no other one can be `"."`. Each directory is named once.

A later layer wins per file. The files of all layers are merged by their path below the layer. If a later layer has a path that an earlier one has too, its file replaces the whole earlier file. The deployer does not merge the content of the two files. It then reads the merged files as one workbook, with every rule of this page.

Only the manifest of the root counts. The deployer refuses these layers:

- a lower layer that has a `workbook.hcl` (or `.yaml`) of its own
- a lower layer that has an `_ignore.hcl`
- two layers in which the same path is a file in one and a directory in the other
- two layers with two paths that differ only by case. The error names both layers

Drafts (names that start with `_`) are not compared. If two layers have the same draft, the later layer wins. The deployer warns about a layer that has no files.

Directories whose names start with `.` (`.git`) are not part of a layer.

### Where a layer can be

A layer stays in the repository. What counts as the repository depends on who reads the workbook:

- For a binding, it is the fetched repository. The daemon fetches the `subpath` of the workbook, reads its manifest, and fetches the layers too, at the same commit.
- For the workbook commands, it is the Git checkout that the workbook is in, that is, the nearest directory with `.git`.
- For the `workbook` line of a node plan, which is the plan file of a cluster, it is the directory of the plan.

The deployer refuses a layer that leaves the repository: `layers: ../../../fleet is outside the repository`.

Outside a Git checkout, the layers stay in the directory of the workbook itself: `layers: ../../fleet is outside the workbook directory; run inside a Git checkout to use layers above it`. The same holds for the workbook of a node plan if this workbook is outside the directory of the plan.

### Links

The deployer follows the symbolic links and Windows junctions on the way to the directory of the workbook, and on the way to the directory of the plan. The checkout is the one above the place to which the links lead:

- A checkout that you reach through a link works as any other checkout.
- If a link places a workbook into another checkout, the workbook takes its layers from that checkout.
- If links lead a workbook out of any checkout, it has no layer outside itself.

Other Windows reparse points, such as OneDrive placeholders, are plain directories.

In the path of a layer, there can be no symbolic link. The deployer refuses a layer whose path in the repository is a symbolic link (or a Windows junction) or passes one, as it refuses a link inside the workbook: `layers: ../../fleet is a symbolic link (the workbook has none)`.

### A change of a layer

A change of a layer is a change of the workbook. A commit that changes only the fleet runs the binding of every region, as any new commit does.

`workbook validate --changed-since REF` lists the changed files of the lower layers too (`../../fleet/namespaces/apps/jobs/api.norca.hcl`). It leaves out the files that a later layer has itself, and those that `_ignore.hcl` leaves out.

### `_ignore.hcl`

In `_ignore.hcl` at the root of its workbook, a region leaves out what it does not want of the fleet:

```hcl
paths = [
  "shared/quotas/apps.quota.hcl",   # one file
  "namespaces/legacy/",             # a directory and everything below it
]
```

An entry is an exact path below the root of the workbook, or a directory that ends in `/`. An entry can have no globs and no `..`, it can never be the manifest, and it can be in the file only once.

The entries apply first, to the files of all layers. They also apply in a workbook without layers. The deployer does not read or check a path that an entry leaves out. So a file of the fleet that a region leaves out cannot make the region fail, for example with a name that a checkout refuses, with a path that differs from another one only by case, or with a file where the region has a directory. If an entry matches nothing, the deployer warns: `_ignore.hcl: shared/x.hcl is in no layer`.

A file that you leave out is a removed file. If the workbook applied its object before, the object is left over, and the next apply with `--prune` (and `--prune-jobs`, `--prune-data` for its kind) deletes it, as for a deleted file. If you leave out a whole namespace directory, its stack is gone, and the plan shows it as such.

## Consul KV

`kv/` holds keys of the built-in Consul KV of Norca. This is the KV that the Consul-compatible API of the clients (`consul_compat`) keeps on the servers, in the bucket of the system bus (backend `bus`) or in Variables (backend `variables`). An external NATS and a real Consul are not supported.

The keys are resources of the release of `workbook-shared` (kind `kv-entry`). They are applied directly after the Variables, so a job finds its keys. They need Norca servers whose Rigger has this kind.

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

### Keys and prefixes

The path below `kv/` is the key, and the content of the file is the value (any bytes). A key has letters, digits and `. _ / -`, without a leading `/` or a `..` segment. If a key has a segment that starts with `_` or `.`, or if it ends with `/`, it cannot be a file. Write it as an `entry` block.

Every key is under a declared `prefix`. If several prefixes fit, the longest one gives the mode of the key. The deployer refuses a key outside every prefix, so a stray file never becomes a key.

The workbook owns its keys one by one, as it owns Variables. If you remove a key from `kv/`, the next apply with `--prune` and `--prune-data` deletes it. A key that the workbook never applied is never read, written or deleted, also below a managed prefix. So an application may keep its own keys next to those of the workbook.

The rights for the keys are the Variables rules of their path: `write` and `read` on `<path>/<key>` in the namespace, and `destroy` to delete a key. A plan needs `read`.

### The key space

A workbook has one key space. It must be the key space of the clients that read the keys. Clients with the same `namespace` and `path` share their keys. The `path` follows the rule of the `kv` block of the clients: letters, digits and `- _ ~ /`, at most 64 characters.

`auto` finds the backend in the same way as the `auto` of the clients. If the clients name their backend, name it here too.

### Limits of the values

The deployer checks these limits before it sends anything:

- A value has at most 512 KiB, or 64 KiB with `backend = "variables"`.
- There are no `flags` with `backend = "bus"`.
- The values are also stored in the release `workbook-shared`, and the content of a revision of this release is at most about 224 KiB compressed. The deployer refuses values that compress to more, because the servers refuse them only when they apply.

The servers check the limits of the backend again in their plan. With `backend = "auto"`, only they know which backend it is. So a value over 64 KiB, or a key with `flags`, can pass `validate` and still be refused by the plan.

On `variables`, the servers have two more rules. The `path` and the key together, with the `/` between them, have at most 128 characters. And the 64 KiB hold for the value in the form in which it is stored. A value that is not UTF-8 is longer there, because it is in base64.

### Secrets in the KV

The KV is not a store for secrets. Secrets belong in `secrets/`.

If the whole content of a file is an encrypted value (`!enc:...`), the deployer decrypts it and sends it as a value of the request. So it is in no file of the stack. But it is stored in clear text in the key and in the revisions of the release, and everyone who may read the key can read it.

The deployer warns about a key in plain text whose name looks like a secret (`password`, `secret`, `token`).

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

`workbook.hcl` (or `workbook.yaml`) holds only what the files mean. How the program reaches the cluster, and what it may do, is in the startup configuration outside the workbook. So a commit can never widen it.

`workbook.namespace` is the namespace of the stack `workbook-shared`. It can only be `default`.

## The startup configuration

The workbook commands read the startup configuration from the first of these files:

1. The file that `--config FILE` names.
2. The file that `NORCA_DEPLOYER_WORKBOOK_CONFIG` names.
3. `./norca-workbook.hcl`, if it exists.

Flags win over the file. `workbook init` writes a commented template with mode `0600`. The commands warn about a configuration that is inside the workbook, or that others may read.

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

### Regions and tokens

For several regions, write one `region` block for each of them, and make one run for each region (`--region`). If there is only one block, you can leave out `--region`.

A stack is planned and applied with the most specific scoped token that names it, or else with the token of its region. A name wins over a pattern. If there is a token with `for = ["plan"]`, a plan uses that one. `--norca-token-env` overrides them all. If there is no token at all, `NORCA_TOKEN` is used.

### The key of the encrypted values

The key of the encrypted values of the workbook is never the master key of the node plan. A value that is encrypted for the node plan does not decrypt in the workbook.

An encrypted `token` of the startup configuration is different, because it is the credential of the operator. It is decrypted with the master key (`--secret-key`, `--secret-key-file`).

## Placement and proxies

The place where the deployer runs decides how it reaches the cluster. The startup configuration says it once. The workbook commands follow it, and so do `gitops run` and `gitops daemon` (with `--workbook-config`).

| Placement | Where the deployer runs | How it reaches the API |
| --- | --- | --- |
| `local` | On a machine with a Norca agent | Through the agent at `127.0.0.1`, without a proxy |
| `proxy` | On a workstation, a CI runner or a management host | At the `address` of the region, directly or through a proxy |
| `node` | On a client node of the cluster (as an OS service, or as a job) | Through the agent of the node at `127.0.0.1`, which must be a client |

`auto` is the default. It is `node` inside a Norca task (`NORCA_ALLOC_ID`), `local` for a loopback address, and `proxy` otherwise. The deployer refuses `local` and `node` with a remote address, or with a proxy.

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

### The way to the API

TLS stays end to end through every hop, that is, through every proxy or bastion on the way. The proxy sees only `host:port`. A proxy that inspects TLS is the exception: if you trust its CA with `ca_cert`, it can read the requests and the token. The certificate is checked against `tls_server_name`, or else against the host of the address.

The deployer takes the proxy from the first of these places that names one:

1. `--proxy NAME` (or `none`)
2. the placement of the region
3. the placement of the process

`--placement` overrides the type of the placement for one run.

If the startup configuration has no `placement`, `proxy` and `git` blocks, the deployer connects directly or through the proxy variables of the environment (`HTTPS_PROXY`, `NO_PROXY`). If it has such blocks, the environment is read only for a proxy with `use_env = true`.

### The sources of the stacks

A stack can have sources (a `module`, a `part` or a `registry`) on the git host of a binding, that is, at the same host name and any port. These sources go through `git.proxy` too, as the fetch of the binding does. The CA and the `insecure_skip_verify` of the binding still cover only its own scheme, host and port. Nothing changes for the sources on other hosts.

The hop takes only `https://` and `http://` sources:

- The deployer refuses a source over ssh on that host (`git@git.internal:o/r`), and the error names the hop. Write the source as an `https://` URL of the same repository.
- An OCI source on that host (`oci://git.internal/...`) does not take the hop. It is fetched directly.

### A bastion

For a bastion, the deployer opens one SSH session per region, with a keepalive. Each request is a `direct-tcpip` channel. The bastion needs no SFTP. If a session broke, the next request opens it again. If the bastion refuses a connection (no route, or a forwarding that it does not allow), only this connection fails, and the session stays.

The login to a bastion is `ssh_key_path`, `ssh_agent = true` or `ssh_password`. `ssh_certificate_path` names a user certificate for the key, or for a key of the agent. All of these mean what they mean in the [connection of a node](configuration.md#ssh-agent-and-certificates), and the paths are relative to the startup configuration.

A command checks the agent and the certificate before it connects. It warns if the certificate ends within 10 minutes, is not valid yet, does not name the `ssh_user` or does not allow port forwarding.

A daemon logs in again whenever the session broke. So give it a login that works without a person: a key file, or a certificate that another tool renews in time.

### Proxies that are not supported

NTLM and Kerberos authentication at a proxy are not supported, and neither are PAC scripts. At a proxy, the deployer supports only Basic authentication. If this is not enough, use an SSH bastion or a reverse proxy.

A reverse proxy or a load balancer in front of the API is no hop. Give its address, and also `tls_server_name` if it terminates TLS.

### Test the connection

`workbook connect test [--region R] [--wait D] [--format json]` probes each region through its placement, and it only reads. These are the probes:

| Probe | Why |
| --- | --- |
| TLS name | A wrong `tls_server_name` is the most common failure behind a load balancer. The probe names the fix |
| identity | It shows that the endpoint is of the region. For `node`, it shows that the local agent is a client |
| blocking query | The probe holds the query longer than the `idle_timeout` of the proxy (20s if it is not known). So it finds a proxy that cuts idle answers |
| event stream | A proxy that buffers swallows the heartbeats of the stream |

The results go into `placement.json` in the cache directory of the user, by region. `workbook status` shows how the last probe reached the region. A changed placement makes the record stale. If a probe failed, the command exits with 1.

### The placements compared

| | `local` | `proxy` | `node` |
| --- | --- | --- | --- |
| Source changes | A webhook on loopback or through a reverse proxy, or polling | Polling, unless there is an inbound path | Polling, or a webhook through the node |
| Token | The file of the ACL bootstrap of the deployer | `!enc:` in the startup configuration, a file or a variable | A local token file |
| High availability | None | None. The [GitOps operator](gitops-operator.md) has it | None. The [GitOps operator](gitops-operator.md) has it |
| Main risk | The host is the single point of failure | Limits of the proxy: timeouts, body size, ports | The deployer dies with the cluster |

## How the workbook is applied

| Part of the workbook | Becomes | Namespace of the stack | Releases |
| --- | --- | --- | --- |
| `shared/` | The stack `workbook-shared` | `default` | One release `workbook-shared` |
| `namespaces/<ns>/` | The stack `workbook-ns-<ns>` | `<ns>` | One release `workbook-<ns>` |
| `stacks/<name>/` | That stack, as you wrote it | The one of its `rigger` block | Its module blocks |
| `modules/<name>/` | A copy in each written stack that uses it | None | None |

The stacks of `shared/` and of the directories of `namespaces/` are the generated stacks.

### The order of the stacks

The stacks are applied one at a time. With `--prune`, the stacks of removed namespace directories go first ([a removed namespace](#a-removed-namespace)). Then comes this order:

1. `workbook-shared`
2. the stacks of `stack_order`
3. the other `workbook-ns-*` stacks, by name
4. the other written stacks, by name

The first stack that fails stops the run.

### Only the stacks that changed

Before the plans, the run asks the servers in one check which of its stacks changed since their last apply ([GitOps](gitops.md#only-the-stacks-that-changed)):

- If the servers answer that a stack is unchanged, the deployer does not send it and the servers do not plan it. The stack is in sync. The plan shows it as `unchanged (not sent)`, and the outcome of the run of a binding shows it as `unchanged`.
- If the servers want a stack and give a reason, the plan shows the reason (`sent: its values changed since its last apply`).

`--full` plans every stack without asking. If the servers do not have the check, the deployer sends every stack, with a warning.

Without `--full`, `workbook plan` does not report drift. To see it, use `workbook diff`, or `--full`. To set a drifted object back, use `workbook apply --full`.

### Generated stacks

The files of a directory become one module. The deployer writes `stack.hcl` and `metadata.hcl` for it. The region of the stack is the region of the run.

### Written stacks

Written stacks are sent as they are:

- The name of the directory is the name of the stack, and it must be the `name` of its `rigger` block. It has lower case letters, digits and `-` (no `_`), and at most 63 characters. The same rule holds for the directories of `modules/`.
- The namespace of the stack is the `namespace` of the block (default `default`).
- The region of the stack is the `region` of the block, which must be the region of the run. If the block has no region, the stack is of the region of the run.

If a stack uses a module as `source = "./modules/<name>"` and does not have it, the deployer copies the module from the `modules/` of the workbook. A module in both places is an error. A module can call a child module as a sibling from its `modules.hcl` (`source = "../helper"`). The deployer copies this child module in the same way.

The values of a written stack are its `values/default.vars.hcl`, and then the `values` of the region block for the variables that the stack declares. For each variable, the later source wins. The deployer warns about a value of the region that no written stack declares.

The stack names `workbook-shared` and `workbook-ns-*` and the release names `workbook-*` are reserved for the deployer. It refuses a written stack that uses one of them.

### Removed files and directories

The servers do the prune. Every release names its stack as its owner. What happens depends on what you remove:

- A file of `namespaces/apps/`: the resource leaves the release `workbook-apps`, and the next apply with `--prune` deletes it. Without `--prune`, the whole run is blocked, and nothing is applied.
- A whole namespace directory: its release stays. The plan shows it as `remove`, and an apply with `--prune` uninstalls it.
- The directory of a written stack: its releases stay installed. The servers do not know that the stack is gone, and the deployer cannot tell its releases from those of other stacks. To retire the stack, first run `workbook destroy --stack S` (or remove its module blocks and apply with `--prune`), and then delete the directory.
- A secret block: the secret stays in the store, because a stack never deletes a secret.

### A removed namespace

To remove a namespace, remove its file in `shared/namespaces/` and its directory below `namespaces/`. Both go in one apply with `--prune` (`--prune-jobs` and `--prune-data` for its jobs, Variables and CSI volumes). The stack of the directory is uninstalled first, before `workbook-shared`, which then deletes the namespace.

The operations of the stack that ended go with the namespace, because Norca deletes them with it. An operation that still runs keeps the namespace.

The secrets of the namespace need `--prune-data`. If the namespace still has secrets or secret engines, no matter with which tool they were written, the plan shows how many (`deletes its secrets too: 2 secret(s), 1 secret engine(s)`). Without the flag, the stack is blocked before anything is applied. With the flag, the secrets go together with the namespace, every version of them, and nothing brings them back. A rollback restores the namespace without them.

Two things keep the namespace also with the flag:

- an engine with leases that still run, until the leases end or are revoked
- external services that no release owns

### Objects that nobody owns

A release takes over an object that nobody owns only with `--adopt`. Such an object exists, but no release owns it, because somebody made it by hand, because an uninstall left it, or because `norca-deployer apply` of a node plan created it. The same flag takes over a release that another stack or tool owns, and the resources of other releases that the workbook also has.

The plan shows every take-over of `--adopt`:

- An object that no release owns has `(takes over: no release)` after its change in the text plan, and `"owner": "(no release)"` in the JSON plan.
- A resource of another release has the mark `(takes over: <namespace>/<release>)`.
- A release that another stack owns has `(takes over <owner>)` after its line.

Without `--adopt`, the servers refuse the apply of the stack (HTTP 409). The run shows their reason as it is. The refusal ends with a line that names the flag of the command that ran (`take it over with norca-deployer apply --adopt, for this run only`).

Give the flag to the command that applies the workbook:

- `workbook apply --adopt`
- `gitops run --adopt` for a workbook binding
- `norca-deployer apply --adopt` for the `workbook` block of a node plan

`--adopt` is only for one run. No binding, `Binding` object or saved plan keeps it, and `workbook apply plan.json` takes it from its own command line.

The objects that Norca makes itself do not need the flag. These are the namespaces `default` and `norca-system`, the node pools `all` and `default`, and the scheduler and the autopilot configuration.

A refused stack is not recorded as applied. So the next run sends it again without `--full`.

### A fresh cluster

The namespaces, node pools and ACL policies that `norca-deployer apply` of the node plan created belong to no release. If `shared/` declares them, the first run of the workbook needs `--adopt` once.

If the node plan declares the refused object, the refusal ends with one of the next two lines. This holds for a run of a binding of the plan (`gitops run` without `--url`, or the daemon) and for the `workbook` block of the plan:

- `run once with --adopt: the plan created these objects before the workbook declared them`
- after the line that names the flag of the command: `the plan created these objects before the workbook declared them, so no release owns them yet`

`--deploy-plan` and the `workbook` block of the node plan refuse an object that both the node plan and the workbook declare, before anything is sent ([next to a node plan](#next-to-a-node-plan)).

## Secrets and value forms

A file below `namespaces/<ns>/secrets/` is a secret of the stack of that namespace. Its path below `secrets/` is the path of the secret:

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

A resolved value travels only in the values of the request, as a sensitive variable of the stack. It is never written to the files of the stack, and it is removed from the errors that the servers answer. The same forms work in the values of written stacks. The stack must then declare the variable with `sensitive = true`. Otherwise the deployer refuses it, because the servers show the value of any other variable in plans and outputs.

If a text starts with `@`, write `@@` for this `@`: `"@@daily"` is the text `@daily`. The node plan has the same rule.

### The client secret of an auth method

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

The deployer resolves the secret and hands it to the stack as a sensitive value. The servers apply it and never store it in a release, so it is in no plan, revision or answer. An update without it keeps the secret that the servers have.

The deployer takes a client secret in plain text with a warning, because it is in the workbook already. It refuses `!generate:`, because the servers cannot make the secret of a provider.

Only the `config` block takes the forms. `config = { ... }` and a `dynamic "config"` block are sent as they are, so the deployer refuses a value form in them. Write the `config` block.

### Binding rules

A binding rule has no name in Norca. The release knows it by its auth method, bind type, bind name and selector. If you change one of these, the release creates a new rule and then deletes the old one, so a login always finds a rule. A change of the description is made in place.

## Guards and limits

Every stack is planned before any stack is applied. If a guard blocks the run, nothing is applied. These are the guards:

- The delete of a resource needs `--prune`. The delete of a job, which purges the job, also needs `--prune-jobs`. The delete of a Variable, a CSI volume or a Consul KV key also needs `--prune-data`. So does the delete of a namespace that has secrets or secret engines, and the message names each such namespace and how many it has. If a release is removed as a whole, the first rule is different: without `--prune`, the release stays, and the run is not blocked. With `--prune`, the deletes of its jobs and data need `--prune-jobs` and `--prune-data` in the same way.
- The namespace `default` and the ACL policy `anonymous` are never deleted.
- A stack is blocked if its plan changes a kind outside `limits.kinds` or `--kind`. Both take identifiers of kinds, or these groups:

  - `acl`: ACL policies, roles, auth methods and binding rules
  - `network`: network policies and admin network policies, but not service intentions
  - `data`: Variables, secrets, keys of the Consul KV and CSI volumes
  - `foundation`: every kind except jobs and objects
  - `all`: every kind

  An unknown word is an error.
- A run with more changes than `limits.max_changes` (default 50) is blocked, unless you give `--yes-really`.
- If `limits.prune = false`, `--prune` is an error, and the command stops before the plans (exit code 1). A run of a binding with `prune = true` fails in the same way.

The apply of each stack makes a plan of its own, and this plan passes the same guards again.

If one release has a delete and a create of the same kind, the plan notes them as a possible rename. The plan cannot say more, because it carries no content to compare. The delete still needs its flags.

### The size of a namespace

A namespace directory is one release (`workbook-<ns>`), and Norca takes at most 256 resources in one release. So a namespace directory holds at most 256 objects. There is one object per file: jobs, Variables, external services, objects. The secret manifests of `secrets/` do not count, because they are secrets of the stack.

`validate`, `build`, `plan` and `apply` refuse a namespace with more objects before anything is sent:

```text
the stack workbook-ns-apps has 257 objects, and its release workbook-apps can hold at most 256: move some of them into a written stack (stacks/)
```

That is far more than a team usually keeps in one namespace. A plan of 250 jobs takes the servers about 0.2 s.

If you need more, put a group of objects (an application, or the services of a team) into a written stack below `stacks/`. The modules of this stack are releases of their own. The compressed content of a revision of the release has a limit too, about 224 KiB. Very large job files can reach it before the directory has 256 objects. The deployer does not check this, and a plan does not show it. The servers refuse the stack at the apply.

`shared/` is one release too (`workbook-shared`), with the same limits. Each key of `kv/` counts as one of its objects.

### Versions

Before the plans, the deployer reads the agent of the endpoint and the servers of the region. The token needs `agent:read` and `node:read` for this. If it does not have them, the deployer skips the check with a warning, unless the workbook has a `requires` block.

The check has these rules:

- If the endpoint answers for another region than that of the run, this is an error.
- The `requires` block of `workbook.hcl` must hold for every server of the region (`norca`) and for this program (`deployer`). A build of the program without a version is not checked. A range is written as `">=0.3.0 <0.5.0"`. A prerelease counts as its version.
- If the servers have different `major.minor` versions, an upgrade runs. `plan` then warns, and `apply` is blocked unless you give `--allow-mixed-versions`.

`workbook status --versions` shows the versions of the region.

### When a stack fails

The failure policy (`limits.on_failure`, or the flag) says what happens to the stack that failed:

- `--on-failure rollback` is the default. The generated stacks are applied atomic, so the servers restore a failed release to what it was.
- With `stop`, the release stays as far as it got.

Written stacks are sent with their own settings.

The scope of the rollback (`limits.rollback_scope`, or the flag) says what happens to the stacks that the run applied before the failure:

- `--rollback-scope release` is the default. The run stops, and the stacks that it applied before stay.
- With `run`, the releases that the run upgraded before the failure are rolled back to the revisions that they had before the run, the newest first. This includes the releases of the stack that failed. The deployer reads them from the status of this stack after the failed or interrupted operation (a release whose revision rose). A release that the run installed stays installed, and the output says so. The deployer keeps the list only in memory. If the deployer itself stops, the next run goes forward.

With `--test` or `limits.test = "after-apply"`, the test hooks run after the operation of each stack succeeded, for the releases that it installed or upgraded. A failed test fails the run. With `on_failure = rollback`, these releases are then rolled back, and with the scope `run` the earlier ones too. A release without test hooks passes.

If a rollback fails, the run ends with exit code 4. The next `plan` shows the live state against the workbook.

### Saved plans

`workbook plan --out plan.json` saves the plan. The file has:

- a hash of the built stacks (their files and values)
- the versions of the program and of the servers
- the prune flags, `--full` and the time
- for each stack, the changes that the servers planned
- the stacks that were not sent because of the check of the servers (`not_sent`)

No secret value is in the file. The values that hold a secret are hashed together through scrypt, so the file gives no fast way to try guesses at one.

`workbook apply plan.json` makes the plan again. It applies the plan, without asking, only if it is the same as the saved one:

- The workbook, the region, the values and the changes are the same.
- The `major.minor` versions are the same.
- The flags are not wider.
- The saved plan is not older than `--max-plan-age` (24 hours, must be positive).

Otherwise the command names the differences as a stale plan (exit code 3).

A plan that does less than the saved one, and has no change of its own, counts as the same. The reason is that a release or a secret that the saved plan changed may be unchanged by now. So you can finish an interrupted apply of the plan with the same file. A stack that the saved plan did not send was approved as one that changes nothing. If the new plan has this stack, the stack may only keep what it has.

`workbook apply plan.json` plans in the same way as the saved plan was made: with `--full` if it was made with it. Give it the same `--prune`, `--prune-jobs` and `--prune-data` as `workbook plan`, because these flags are the consent to a delete. Other prune flags, or a different `--full`, are a usage error (exit code 2), which names the flags of the plan. Also give the same `--stack`, `--namespace`, `--region` and `--on-failure` again. The plan of the apply of each stack is compared with the saved one again.

`--replan` only says whether the saved plan still holds. It needs `PLAN_FILE`. Without it, the command is a usage error, and not an apply.

This is a flow for a pull request:

1. CI runs `workbook validate --changed-since origin/main` and `workbook plan --detailed-exitcode --format json --out plan.json`.
2. The merge job runs `workbook apply plan.json`.

## Commands

| Command | What it does |
| --- | --- |
| `workbook init [-d DIR]` | Writes `workbook.hcl`, `README.md`, `.gitattributes`, `.gitignore`, and a template of the startup configuration |
| `workbook validate [--rigger] [--format json]` | Checks the workbook offline: paths, names, kinds, manifest, written stacks, value forms, HCL syntax. With `--rigger`, it also evaluates each built stack with the Rigger library of the deployer, as `rigger stack validate` does (no `rigger` program is needed). It does this with each value file of the stack and the values of the run over them. The variables of resolved values and the secrets are placeholders, and never the secrets. The sources of the stacks are fetched as for an apply. Offline, this checks only the structure of the stacks. The servers check their jobs at `workbook plan` |
| `workbook build --out DIR` | Writes the stacks as which the workbook is applied, so that you can read or check them |
| `workbook validate --changed-since REF` | Also lists the files that changed since a Git ref, by the stacks and kinds that they change. `modules/<name>/` counts for every written stack that uses it. The manifest and `_ignore.hcl` count for every stack. A changed file of a lower layer counts as one of the workbook |
| `workbook graph [--format text\|dot\|mermaid]` | Shows the order of the stacks and, for each written stack, which releases wait for which others. It reads this from the files |
| `workbook plan [--detailed-exitcode] [--format json] [--out FILE] [--full]` | Shows the plan of the servers for every stack that changed since its last apply, and what is blocked. `--full` plans every stack. `--out` saves the plan |
| `workbook apply [PLAN_FILE] [--yes] [--prune] [--prune-jobs] [--prune-data] [--yes-really] [--test] [--allow-mixed-versions] [--max-plan-age D] [--replan] [--full] [--adopt]` | Plans, shows the plans, asks, and applies the stacks in order. With `PLAN_FILE`, it applies a saved plan. `--adopt` takes over, for this run, the objects that nobody owns, the objects of other releases and the releases of another owner ([above](#how-the-workbook-is-applied)) |
| `workbook status [--versions] [--format json] [--addr A]` | Shows the releases of each stack, their revision, status and drift, the last operation of the stack, the orphan releases, and the versions. With `--addr`, it shows the state of a running `workbook watch` |
| `workbook diff [--detailed-exitcode]` | Shows only the drift of the releases. With `--detailed-exitcode`, it exits with 2 if a release drifted |
| `workbook runs` | Lists the operations of the stacks of the workbook, the newest first |
| `workbook test` | Runs the test hooks of every release of the stacks of the workbook (exit code 1 if one failed) |
| `workbook cancel` | Cancels the running operation of each stack. The servers stop it before its next release |
| `workbook rollback --stack S [--release R] [--revision N] [--yes]` | Applies an earlier revision of the releases of one stack again. By default, this is the revision before the deployed one |
| `workbook destroy --stack S [--stack-namespace NS] [--yes]` | Uninstalls every release of one stack. It is never part of a plan or an apply |
| `workbook import [--kind K]` | Writes the live objects of the region as the files of the workbook (see the next section) |
| `workbook fmt [--check]` | Formats the HCL files of the workbook (only whitespace). `--check` writes nothing, and exits with 2 if a file is not formatted |
| `workbook convert --to hcl\|yaml` | Rewrites the manifest (`workbook.hcl` or `workbook.yaml`) in the other format, and never a native Norca file. Comments are not carried over |
| `workbook rekey --old-key-file F\|--old-key-env N --new-key-file F\|--new-key-env N [--dry-run]` | Encrypts every `!enc:` value of the workbook again with a new key, in place. It does this for all of them or for none |
| `workbook connect test [--wait D]` | Probes how each region is reached through its placement, and remembers it ([above](#placement-and-proxies)) |
| `workbook watch [--mode plan-only] [--listen A]` | The watcher: it applies the workbook binding of the `watch` block continuously ([the watcher](workbook-watch.md)) |
| `workbook sync`, `workbook pause [--reason R]`, `workbook resume` | The first one starts a run of the running watcher now. The other two stop and start its applies |

### Flags of the commands

`--stack` and `--namespace` narrow the commands that talk to the cluster to whole stacks. The order of the workbook stays the same. In `plan` and `apply`, they may also name the stack of a namespace directory that is gone. The release of this stack is then planned for removal, and an apply with `--prune` removes it.

Without these two flags, `plan` and `apply` look for the releases of every namespace directory that is gone. For this, they list the releases of all namespaces. If this search fails, `plan` and `apply` warn. With `--prune`, it is an error, and nothing is applied.

`--on-failure` is a flag of `plan` and `apply`, because it changes what is sent. `--rollback-scope` is a flag of `apply` only, because what a failure rolls back is no part of a plan. `--placement` and `--proxy` choose how the region is reached for one run.

A command has only the flags that it reads. A flag that a command does not use is an unknown flag:

- `workbook import` has `--kind`, but neither `--stack` nor `--namespace`, because it imports every namespace.
- `status`, `diff`, `runs`, `test`, `cancel`, `destroy` and `rollback` have neither `--kind` nor the prune and failure flags. `destroy`, `rollback` and `cancel` have no `--format` either.
- `connect test` reads no workbook.

`workbook status --addr` (the running watcher) and `--object` (the Binding object) read no workbook either. If you give a flag of the workbook with them (`-d`, `--stack`, `--versions`), this is a usage error.

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Done. With `plan --detailed-exitcode`: nothing to change. Without this flag, `plan` ends with 0 also for pending changes and for a blocked run |
| 1 | An error. Also if you answer the question of `apply` with no |
| 2 | A command line that the program cannot use. With `plan --detailed-exitcode`: changes are pending. With `diff --detailed-exitcode`: a release drifted. With `fmt --check`: a file is not formatted |
| 3 | The run is blocked: a guard, mixed versions (only `apply`), or a stale saved plan. `plan` gives this code only with `--detailed-exitcode` |
| 4 | A rollback after a failure failed |

### The JSON output

`--format json` writes these outputs, each with the name of its format:

- the plan as `norca.io/workbook/plan/v1`
- the status as `norca.io/workbook/status/v1`
- the result of `validate` as `norca.io/workbook/validate/v1`
- the result of `test` as `norca.io/workbook/test/v1`
- the drift as `norca.io/workbook/diff/v1`
- the operations as `norca.io/workbook/runs/v1`

In the plan, a stack that was not sent has `not_sent`, and a stack that was sent for a reason has `send_reason`. A saved plan is `norca.io/workbook/savedplan/v1`.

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

### What the import writes

The import writes these objects from the API, in the form in which a module of Rigger takes them: namespaces, quotas, node pools, ACL policies, roles, auth methods and binding rules, admin network policies, network policies, service intentions, admission policies, object kinds, CSI volumes, external services and objects.

It writes jobs from the HCL source that the servers keep of them. Some jobs have no such source, or the source alone is not the job. The import lists these jobs and leaves them for you to write:

- a job that was submitted as JSON, or through the API without its source
- a job that a release of Rigger installed, because a release keeps no source
- a job that was submitted with values of its variables (`-var` or a var file), because its source alone is another job. The list names the `-var` variables, and never their values.

Some kinds have the file format of a command:

- A quota is in the format of `norca quota init`. The import leaves out a quota with cores, disk, networks or devices in a region limit, with the reason.
- An external service is in the format of `norca service apply`. There is one file per registration, named by its ID, with `id` if the ID is not the name of the service.
- A node pool is in the format of `norca node pool apply`, and the two kinds of network policies are in the format of `norca network-policy apply`. If the meta or a selector has a key that cannot be the name of an attribute, the import leaves the node pool or the policy out, with the reason.

The import writes a CSI volume as `volume "<id>" { ... }` with what `norca volume register` reads, and its capacity in binary units (`10GiB`).

It writes an object kind as `shared/object-kinds/<kind>-<group>.kind.hcl` with `name = "<Kind>"`. It leaves an object kind with webhooks for you to write, because of its URLs and certificates. It writes an object as `namespaces/<ns>/objects/<name>.object.hcl` (`kind = "<group>/<Kind>"`, `labels`, `spec`).

It writes the rules of an ACL policy as a heredoc (`rules = <<-EOT`) if a heredoc keeps them byte for byte.

The import does not overwrite a file that exists.

### The names of the files

The directories are those of the layout above: `shared/node-pools/`, `shared/acl/roles/`, `shared/acl/auth-methods/`, `shared/acl/binding-rules/`, `shared/network-policies/` (admin network policies), `namespaces/<ns>/network-policies/`, `namespaces/<ns>/intentions/`, `namespaces/<ns>/volumes/` and `shared/operator/`.

A resource file cannot have every name, for example one with upper case letters, spaces or dots. What the import does with such a name depends on the object:

- In general, the file gets a label that is allowed, and a `name` attribute keeps the name of the object. This holds for namespaces and ACL policies too.
- A Variable keeps its path in `path`.
- A quota or a job is named by its own text, so the import leaves it out with the reason.
- An admission policy, an object of an object kind and an external service with such a name or ID (upper case, dots) are left out too, with the reason.

If the name of a namespace cannot be the name of a namespace directory, the import leaves out what is in this namespace, with the reason.

A binding rule and an intention have no name in Norca. The file of a binding rule is named after its auth method and bind name. The file of an intention is named after its source and destination (`web-to-db`, with `any` for `*`). If two files get the same name, the next ones have `-2`, `-3`.

### Secrets that the import does not write

The import never writes the client secret of an auth method into a file, although a management token can read it. The file reads it from the environment: `oidc_client_secret = "!env:NORCA_AUTH_<METHOD>_CLIENT_SECRET"`. The name of the method is there in upper case, with `_` for other characters. The import warns with the name of the variable. Set the variable where the deployer runs, and allow it in `values.env` of the startup configuration (`env = ["NORCA_AUTH_*"]`). Otherwise the apply refuses the value.

The import does not write the secrets of a CSI volume either, because the servers never return them. It writes the volume without a `secrets` block, with a warning. The servers keep the secrets that the volume has, because a release that sends a volume without secrets leaves them as they are. If you want the workbook to own them, add the block and read each value from the environment, for example `token = "!env:NORCA_VOLUME_<NAMESPACE>_<ID>_TOKEN"` (`env = ["NORCA_VOLUME_*"]`).

### The configurations of the operator

The import writes the scheduler and the autopilot configuration only with `--kind scheduler-config` or `autopilot-config`, because a file of them makes the workbook own each field that the file sets. It writes them with every field, except the autopilot options that Norca refuses. Before the first apply, remove the fields that the workbook must leave alone.

The import never writes the two switches that an operator sets by hand, `reject_job_registration` and `pause_eval_broker`, on or off. The file leaves them as they are. If a switch is on, the import warns.

### Variables and keys of the KV

The import writes Variables only with `--kind variable`. It writes their items in plain text. So before the workbook goes into Git, move the secret ones into `secrets/` of their namespace.

It writes the keys of the built-in Consul KV only with `--kind kv-entry`, because an application may keep run-time state in its keys, and an imported key becomes a key of the workbook. The keys come from the key space `--kv-namespace`, `--kv-path` and `--kv-backend` (defaults `default`, `consul/kv`, `auto`).

Each key is a file below `kv/`. The file has one more final newline, which the deployer removes when it loads the workbook. `kv/_kv.hcl` gets the key space and a `sync` prefix for each first segment. A key that cannot be a file, or that has flags, becomes an `entry` block if its value is text without control characters and without `${` and `%{`. If such a value does not fit and the key can be a file, the import writes the file without the flags, with a warning. An apply of this file then removes the flags of the key.

The import leaves out these keys, with the reason:

- a key that a release owns
- a key outside the rule for keys
- a binary value that neither form can hold

It warns about keys that look like secrets.

### What the import leaves out

The import does not write these objects:

- An object that a release owns, because it is of the stack of this release.
- The namespace `default` itself, because it is built in. The import writes the jobs and Variables in it under `namespaces/default/`, like those of any namespace.
- The namespace `norca-system`, because `norca-deployer apply` creates it for the operator modules. The import gives this reason.
- The built-in node pools `all` and `default`.
- The kinds of Norca and its operators (`norca.io`, `*.norca.io`) and their objects.
- An object that a controller manages (`managed_by`, owners), an object of a cluster kind, and an external service of the kind `alias`. The import gives the reason.
- The Variables below `gitops/`, because they are the state of the GitOps bindings.
- A kind that the servers refuse to list (ACLs off). The import shows their answer.

### The first apply after an import

The first apply takes the objects over, with `--adopt`. The imported objects exist and no release owns them, so the servers refuse the first apply without `--adopt`.

A release takes such an object as it is. The plan directly after an import shows no change to the imported objects except the marks of the owner:

- A job gets the marks of its release (`norca.owner`, `pack.release`) in its meta, and the plan shows them.
- An object of a custom kind gets its release as an owner reference (`rigger.norca.io/Release`). The plan shows this as an update without a difference.

Those are the only changes. The import leaves out an object that a release owns. But if the workbook has an object of another release for another reason, `--adopt` takes it away from that release. So before you give the flag, look in the plan for the mark `(takes over: <namespace>/<release>)`. Only the objects of a tenant are never taken over, because the servers refuse it.

## A workbook binding of the GitOps daemon

The GitOps daemon of [GitOps](gitops.md) applies a workbook in Git through a workbook binding. This is a binding whose `subpath` is the root of a workbook (its `workbook.hcl`) and that has a `workbook {}` block.

On a push or a poll, the daemon does this. From step 2 on, it works as `workbook apply` does:

1. It fetches the workbook into memory and checks the signature of the commit.
2. It builds the stacks and checks the whole workbook.
3. It plans every stack.
4. It applies the stacks in order.

The commit goes into each operation and release.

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

A workbook binding has no `namespace`, because each stack has its own.

### The region of a binding

The stacks are built for the `region` of the binding, or else for the region of the servers against which the binding runs, because every region is a cluster of its own. The daemon reads the region of the servers before the fetch (`GET /v1/regions`, which needs no token right). If the servers do not answer, the run fails and asks you to set `region`.

A stack binding without `region` also goes to the region of its servers.

### The startup configuration of a binding

`gitops daemon --workbook-config FILE` (and `gitops run --workbook-config FILE`) reads a startup configuration of the workbook commands. Its `values` block says what the value forms of the workbook may read. Its `limits` say what a run may do (`kinds`, `prune`, `max_changes`, `on_failure`, `rollback_scope`, `test`). Without this file, a workbook may hold only plain and generated values.

### Tokens per stack

The startup configuration can have a `region` block for the region of the binding, or for the region of its servers. If it does, each stack is planned and applied with the first of these tokens:

1. its `scoped_token` (for the plans, one with `for = ["plan"]`)
2. the token of the region block
3. the token of the daemon

If the startup configuration has no `region` block at all, the token of the daemon is used for every stack. If it has `region` blocks but none for this region, the run fails.

If a token is named and gives nothing (an empty variable, or a file that cannot be read), it blocks the run, because a stack is never applied with another token.

A workbook binding does not read an encrypted token. Use `token_env` or `token_file`.

### What a run applies by itself

`auto_apply` (identifiers and groups of kinds) decides per stack, because a release is applied whole:

- If the plan of a stack changes only those kinds, the stack is applied.
- If the plan of a stack changes another kind, the stack is planned and held for a `workbook apply` by a person. Every stack after it is held too, because it may rely on this one.

If `auto_apply` is not set, every stack is applied. `[]` holds all of them. The status of the binding names the held stacks and the reason, and the binding is `OutOfSync` then.

### The drift of a binding

Every `drift_interval`, the daemon checks the drift of the releases of the stacks and records it in the status, as for a stack binding.

`heal` (identifiers and groups of kinds) decides whether a drift is healed. If every drifted resource is of a kind that `heal` names, each drifted release is rolled back to its deployed revision, which writes its resources again. This uses the token of the daemon, and not the scoped tokens. Jobs are not healed unless `heal` names them, so an emergency `job scale` or `job stop` of an operator is not undone.

### Secrets in the drift

The secrets of a CSI volume and the OIDC client secret of an auth method are in no revision, so a rollback cannot restore them. With a rollback, the servers keep the changed secret and record it, and the drift vanishes.

So if the drift of a release includes a `volume` or an `acl-auth-method`, the release is healed in another way. The daemon applies the stack that owns the release again, from the last good commit of the binding. This resolves the value forms of the secrets and sends them. After the apply, the servers record the hash of the drift with the secrets of the workbook, so the next check is clean.

Only the stacks of such releases are planned and applied, with the token of the daemon. `auto_apply` does not hold them, because the heal policy decided.

The plans of these stacks must apply exactly the drifted releases again, with their deployed content. The Norca servers plan a drifted release as an upgrade. A plan heals nothing if it does one of these:

- It installs or removes a release, or upgrades a release to other content.
- It writes a secret.
- It generates a value.
- It changes the job of the watcher itself.

The guards of a run (`prune` and the deletes that it does not allow, `limits.kinds`, `max_changes`) block these plans as they block a run.

The other drifted releases of the binding are rolled back, as "The drift of a binding" describes.

### A commit that is not applied

The checks before the first apply hold for the whole workbook. If a file is invalid, if a version is outside `requires`, or if a guard blocks a stack, the run applies nothing. The commit is not retried by itself. A new commit runs, or the same one after `gitops resume`.

The policy of a binding has `prune` and `prune_data`, but no key for the deletes of jobs. So a commit that removes the file of a job blocks the whole run. A person must apply this commit with `workbook apply --prune --prune-jobs`. If the servers are on mixed versions, the run is retried later.

The status of the binding keeps the outcome and the operation of each stack.

### Take-overs in a binding

A binding never takes over an object that nobody owns, an object of another release, or a release of another owner, by itself. The servers refuse its run because of it, and the run shows their reason. `gitops run --adopt --binding NAME` takes the object or the release over in that one run.

## Next to a node plan

A node plan and a workbook must not claim the same object. This is about the post-cluster sections of the node plan: `security.acl.policies`, `secrets.bootstrap`, `namespaces`, `node_pools` and the stack of `rigger`.

With `--deploy-plan cluster-deploy.yaml`, the commands that read the stacks of the workbook (`validate`, `build`, `plan`, `apply`, and also `status`, `diff` and others) make each of these an error if both have it:

- an ACL policy
- the path of a secret or a Variable
- a namespace (also `norca-system`, which `apply` always creates for the operator modules)
- a node pool
- the name of a stack

The stacks of the GitOps bindings of the plan are in their repositories and are not checked.

The `autopilot` section of a node plan and an autopilot file of a workbook exclude each other too. If the plan has a `workbook` block, the plan itself is refused then. `--deploy-plan` does not check it.

### The workbook block of a node plan

A node plan can also apply the workbook as its last stage, after the `rigger` section, with its management token:

```hcl
workbook {
  path   = "./cluster-config"
  config = "./norca-workbook.hcl" # optional: values block and limits
  prune  = false
}
```

The same checks run there, before anything is sent ([configuration](configuration.md#workbook)). The first server of the plan must run Linux, because the workbook is sent through its CLI. If it runs Windows, use `workbook apply`.

`prune`, `prune_jobs` and `prune_data` of the block are the flags `--prune`, `--prune-jobs` and `--prune-data`. `norca-deployer apply` deletes a namespace that still has secrets, and these secrets with it, only if the plan has both `prune = true` and `prune_data = true`.

### Move objects into the workbook

The node plan raises the cluster, and the workbook keeps it. `secrets.bootstrap` of the node plan and the workbook are both supported.

`security.acl.policies`, `namespaces` and `node_pools` of the node plan work too, but `norca-deployer validate` warns about each entry. The warning names the workbook file in which to write it, for example `namespaces: apps is written in the plan; write it as shared/namespaces/apps.namespace.hcl of the workbook instead (moving it there needs --adopt once: the first apply of the workbook takes over what the plan made)`. For the others, the files are `shared/acl/policies/<name>.acl.hcl` and `shared/node-pools/<name>.pool.hcl`. `norca-system`, `default` and the pools `all` and `default` give no warning.

You can move objects from the plan into the workbook one by one. An object that both claim is an error of `--deploy-plan`.

An object that the plan created belongs to no release. So the first run of the workbook that declares it needs `--adopt` once ([how the workbook is applied](#how-the-workbook-is-applied)). If the `workbook` block of the node plan applies the workbook, use `norca-deployer apply --adopt`. Otherwise, use `workbook apply --adopt`.

## Tokens on the servers

The servers check the request of each stack in its namespace, and they write each release with the token of the caller. The token needs these rights:

- In every namespace to which its stacks write, it needs object `write` on `rigger.norca.io/Release` and `read` on `rigger.norca.io/Operation`.
- `workbook-shared` writes namespaces and ACL policies, which needs a management token.
- A plan or a status needs `read` on `rigger.norca.io/Release`.
- A written stack with modules of a registry also needs `read` on `rigger.norca.io/Registry`.
- Every plan and apply reads the generated values of its stack. They are a secret of the namespace of the stack, so the token needs `read-secret`.
- Variables need a `variables` block in the policy, because the `policy` of a namespace rule gives no right on them.

The [runbook](workbook-runbook.md#1-tokens) has example policies.

A plan compares only what its token may read. If it could not compare a change, it shows the change as an update with the reason under it (`not checked: the token may not read acl-policy`, `the token may not write job`). This says nothing about the object. It says only that the token could not see it. An apply with a token that may write the object either makes the change or is refused for it.

## Not yet

These parts do not exist yet: `--keep-going`, the outputs of the stacks after an apply, the kind support table of the version preflight, and what this page names as not supported.
