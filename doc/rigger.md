# Rigger stacks

<!-- description: `apply` can apply one stack of Rigger modules after the cluster is up, with norca rigger on the first server or a rigger program on the operator machine. -->

[Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/) is the package manager of Norca: modules written in HCL, deployed as a stack with a lock file of versions and digests. `apply` can apply one Rigger stack after the cluster is up, so a new cluster comes with its base services from modules. How to write the stack and its modules is in the Rigger section of the Norca documentation: [writing a stack](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-stack/), [writing a module](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-module/), [the stack language](https://bacanoo-io.github.io/norca-doc/docs/rigger/stack-language/), [versions and lock files](https://bacanoo-io.github.io/norca-doc/docs/rigger/versions/) and [registries](https://bacanoo-io.github.io/norca-doc/docs/rigger/registries/).

```hcl
rigger {
  stack_dir       = "stacks/platform"                        # directory of stack.hcl (and rigger.lock.hcl)
  values          = ["stacks/platform/values/prod.vars.hcl"]
  vars            = { count = "3" }                          # -var name=value
  prune           = true                                     # destroy releases removed from the stack
  pass_nodes      = true                                     # the nodes as var.deployer_nodes
  run_on          = "server"                                 # server (default) | local
  mode            = "embedded"                               # embedded (default) | standalone
  sync_registries = ["global"]                               # registries the servers sync before the apply
}
```

The same in YAML:

```yaml
rigger:
  stack_dir: stacks/platform
  values: [stacks/platform/values/prod.vars.hcl]
  vars: {count: "3"}
  prune: true
  pass_nodes: true
  run_on: server
  mode: embedded
  sync_registries: [global]
```

A short stack can be written in the plan with `stack` instead of `stack_dir`. In an HCL plan it is a `stack` block, whose body is the `stack.hcl`:

```hcl
rigger {
  sync_registries = ["global"]

  stack {
    rigger {
      name      = "platform"
      namespace = "platform"
    }

    module "cache" {
      source  = "norca/redis"
      version = "~> 0.4"
    }
  }
}
```

The body is taken as it is written, one level of indentation less: comments, heredocs, `${...}`, `$${...}` and `%{...}` reach Rigger unchanged. A heredoc string (`stack = <<EOT ... EOT`) works too. The block needs the whole plan to be HCL2 syntax; a plan that is not (for example a shell `${VAR:-default}` in a script written in the plan) gets an error that says where, and can give the stack as a heredoc string instead. The deployer's errors about the block name the plan file and its line; Rigger's own errors name the lines of the `stack.hcl` it was given (`.norca-deployer/rigger-stack/stack.hcl`).

YAML and JSON have no blocks: there `stack` is a string with the text of the `stack.hcl` (see [content and reference keys](configuration.md#content-and-reference-keys)):

```yaml
rigger:
  sync_registries: [global]
  stack: |
    rigger {
      name      = "platform"
      namespace = "platform"
    }

    module "cache" {
      source  = "norca/redis"
      version = "~> 0.4"
    }
```

`stack_dir` and `stack` exclude each other. `values`, `vars` and `pass_nodes` need `stack_dir`: a stack declares its variables in its `variables.hcl`, and a stack written in the plan has only its `stack.hcl`, so Rigger would refuse every value given to it (`Undeclared variable`). Write the values of such a stack into its module blocks. A `stack` that looks like a directory (one line, without `{` or `=`) is refused: a directory is `stack_dir`.

The section also holds the GitOps bindings (`rigger.gitops`), which apply stacks of Git repositories; it may hold them alone, without a stack of the plan. See [GitOps](gitops.md).

## Where the program runs, and who applies

The stack is applied with the command `stack apply` of Rigger. Two settings choose how:

| `run_on` | The program | On the operator machine |
| --- | --- | --- |
| `server` (default) | `norca rigger` on the first server, on a copy of the stack | Nothing to install: the `norca` binary of the server has the commands of Rigger |
| `local` | The `rigger` program on the operator machine | `rigger` on the `PATH`, or `binary` names it (a path is relative to the plan file) |

| `mode` | Who applies the stack |
| --- | --- |
| `embedded` (default) | The servers. The program sends them the stack (`stack apply -server`); they fetch the modules, evaluate the stack and apply it as an operation, and the program follows its log to the end |
| `standalone` | The program. It fetches and evaluates the modules where it runs, and sends the resources of each release to the cluster (`stack apply -server=false`) |

The four combinations work. The deployer always gives `-server` or `-server=false`, so `RIGGER_SERVER` of an environment never chooses. With `run_on: local` the program reaches the cluster through a port the deployer opens on `127.0.0.1` for the run: the deployer sends the calls on with the management token, and answers only requests that carry a random token of the run, which the program gets as `NORCA_TOKEN` (other processes of the machine get 403).

## Modules of a registry

With `embedded` the servers fetch the modules of the stack, and they fetch only from a registry they have synced: its modules are what it offered at the commit of its last sync. A new cluster has synced none, so a stack with a module of the global registry (`source = "norca/nats"`) stops there:

```text
Unexpected response code: 409 (the registry "global" has not been synced: sync it first (rigger registry sync global))
```

`sync_registries` names the registries the servers sync before the stack is applied, in the order of the list:

```hcl
rigger {
  stack_dir       = "stacks/platform"
  sync_registries = ["global"]
}
```

- `global` is the global registry, which every cluster has. Another name is a registry of the cluster (an object of the kind `rigger.norca.io/Registry`), which must exist: the deployer does not create it.
- The program runs `registry sync <name>` for each name where it runs (`run_on`), against the region of the first server. A sync that fails stops the apply, before the stack is sent.
- The registries are synced at every apply, so the servers move to what a registry offers now. The versions of the stack do not move with it: its lock file names them.
- A stack of only the modules of its own directory needs no registry. Rigger has no built-in modules: `builtin/<name>` is refused, and the redis module is `norca/redis` of the global registry.
- With `standalone` the program fetches the modules itself, and the key is refused.

## What happens

In the post-cluster stage, after the secrets and the node scaling Variables and before GitOps.

With `run_on: server`:

1. The stack is copied to the first server, into `/var/lib/norca-deployer/rigger/`: every regular file of its directory, without the files and directories whose name starts with a dot (`.rigger/`, `.git/`, `.env`), and the value files. What an interrupted run left there is removed first. The files are private (`0600`); a stack of more than 4096 files or 64 MiB is refused.
2. With `stack`, the stack is the `stack.hcl` written to `.norca-deployer/rigger-stack/` on the operator machine. `norca rigger stack sync` runs on the copy first, and the lock file it writes comes back into `.norca-deployer/rigger-stack/`, so the versions stay from one run to the next.
3. `norca rigger stack apply <copy> [-f values]... [-f nodes] [-var name=value]... [-prune] -server` runs on the first server like every `norca` command of the deployer: against the agent of that server, with the TLS files of the node and the management token, which is in a private file and not on the command line. The output is shown when the program has ended.
4. The copy is removed, after a failure too.

With `run_on: local`:

1. The deployer serves the HTTP API of the cluster on a local port (`127.0.0.1`, a random port). Each request goes to the first server through the `norca` CLI (`norca operator api`), with the management token, one at a time; the API does not have to be reachable from the operator machine.
2. With `stack`, the stack is written to `.norca-deployer/rigger-stack/stack.hcl` and `rigger stack sync` runs first, so its lock file lives in the local state and keeps its versions from one run to the next.
3. `rigger stack apply <dir> [-f values]... [-f nodes] [-var name=value]... [-prune] -server` runs with `NORCA_ADDR` set to the local port. Its output is shown as it runs. The `NORCA_*` and `NOMAD_*` variables of the environment are not passed on; the `RIGGER_*` variables reach the program (credentials of sources, the cache directory, `RIGGER_VAR_<name>`).

Rigger decides itself what is unchanged: it compares the digest of each release with the one in the cluster, so the deployer keeps no marker for the stack. A failure of the program stops the apply.

With ACLs enabled and no management token, the stack is skipped with a warning.

## The region of the stack

A stack whose `rigger` block names no region is applied in the region of the plan (`metadata.region`), so the same stack serves the plan of every region. With `run_on: server` the `norca` CLI of the first server gets the region of the plan as `NORCA_REGION`; with `run_on: local` the program gets no region and reads none from its environment, and the servers the deployer reaches take the stack as one of their own region, the region of the plan.

A stack that names a region is applied there:

```hcl
rigger {
  name   = "platform"
  region = "eu"
}
```

When the plan is of another region, the request is forwarded to the servers of `eu` over Serf, with the management token of the plan. With ACLs that token is valid in its own region only, so `eu` refuses it unless the plans share their management token file (see [Multi-region](multi-region.md)). Manage the stack of a region from the plan of that region, or from a GitOps binding run in that region, and let the stack name no region or its own.

## The nodes of the inventory

With `pass_nodes`, the deployer gives the stack the nodes of the inventory as the variable `deployer_nodes`, so a stack reaches a node by its name instead of an IP address written into its values:

```hcl
rigger {
  stack_dir  = "stacks/platform"
  pass_nodes = true
}
```

The same in YAML:

```yaml
rigger:
  stack_dir: stacks/platform
  pass_nodes: true
```

The stack declares the variable in its `variables.hcl`, with the attributes it uses; the others are dropped:

```hcl
# stacks/platform/variables.hcl
variable "deployer_nodes" {
  type = map(object({
    address = string
    server  = bool
  }))
}
```

and uses it like any variable:

```hcl
# stacks/platform/stack.hcl
module "app" {
  source = "./modules/app"

  values = {
    database_address = var.deployer_nodes["db-1"].address
    servers          = [for name, n in var.deployer_nodes : n.address if n.server]
  }
}
```

`deployer_nodes` is a map from the name of a node, its `hostname` or else its `host`, to an object with every attribute set:

| Attribute | Value |
| --- | --- |
| `address` | The address the other nodes reach it on: `cluster_address`, else `host` |
| `host` | The address the deployer reaches it on (SSH) |
| `hostname` | The `hostname` of the plan; `""` when it has none |
| `datacenter` | Its datacenter: its own `datacenter`, else `metadata.datacenter` |
| `server` | `true` on a master |
| `client` | `true` on a client, and on a master with `client_settings` |
| `role` | The role of a server: `voter`, `standby` or `observer`; `""` on a node without a server |
| `node_pool` | The node pool of its client, `default` when the plan names none; `""` on a node without a client |
| `node_class` | The node class of its client; `""` when it has none |
| `meta` | The `meta` of its client, an object of strings; `{}` when it has none |

The masters come first, then the clients; the nodes of `decommission` are not in it, and neither are the machines of the node scaling operator, which are not in the inventory.

- **The deployer writes the value into a values file**, `.norca-deployer/deployer-nodes.vars.hcl`, and gives it to the program as the last `-f`, after the files of `values` (with `run_on: server` it is copied to the first server with them and removed after the run). A file and not a `-var`: one argument of a command may have 128 KiB on Linux.
- **`pass_nodes` needs `stack_dir`.** Rigger refuses a value of a variable the stack does not declare, and a stack declares its variables in `variables.hcl`; a stack written in the plan (`stack`) has only its `stack.hcl`.
- **The variable is the deployer's**: `deployer_nodes` in `vars` is refused, and every node needs a name of its own (two nodes of one hostname are refused, case does not matter).
- The value changes when the inventory does, and Rigger upgrades the releases whose values changed with it at the next `apply`.
- `address` is what the plan says: a node of `network.interface_prefix` or `bind_address` without `cluster_address` has its `host` there, which may be a name or the address of SSH. Give such a node `cluster_address`.
- The stacks of GitOps bindings do not get the variable: they are applied by the daemon, from their repositories.

## The directory of the stack

- `stack_dir` is a directory with a `stack.hcl`, checked before the program runs, and the program gets it as an absolute path. The program takes a name that is no directory for a published stack (`stacks/platform` would be the stack `platform` of the namespace `stacks` in the global registry), so a directory that is missing stops the apply here.
- **The stack has a directory of its own.** All of its files are copied to the first server or sent to the servers, so a `stack_dir` that is the directory of the plan, or one that holds it, is refused: the keys of the cluster (`certs/`) are next to the plan.
- With `run_on: server`, the modules of the stack itself are in its directory (`source = "./modules/api"`). A module from beside the directory (`source = "../modules/api"`) is not copied, and the program stops with `Source outside the root`; apply such a stack with `run_on: local`.

## Notes

- **Secrets come first.** The secrets and Variables a module reads are written before the stack is applied: put them into `secrets.bootstrap` (generated or encrypted, see [Bootstrap secrets](secrets-and-policies.md)), not into the values of the stack as plain text. The namespace `norca-system` of the operator modules exists by then too.
- **Modules are fetched where the program runs**, also with `embedded`: the program loads the stack with the modules its lock file names before it sends it. With `run_on: server` that is the first server, which must reach the Git and OCI sources of the stack; its cache is the cache directory of the user the commands of the deployer run as there (`~/.cache/rigger`). With `embedded` the servers fetch the modules too.
- A stack in a directory (`stack_dir`) uses its own `rigger.lock.hcl`; run `rigger stack sync` (or `norca rigger stack sync`) there and commit the lock before `apply`.
- `vars` are arguments of the program, visible in the process list of the machine it runs on: no secrets in them. A value file is copied to the first server as a private file and removed with the copy.
- A Windows first server takes no copy of a stack: use `run_on: local`.
- With `run_on: server` the environment of the operator machine does not reach the program (`RIGGER_VAR_<name>`, credentials of sources).
- `stack destroy` is not run by the deployer; removing the `rigger` section leaves the releases in place.
