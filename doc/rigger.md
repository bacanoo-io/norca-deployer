# Rigger stacks

<!-- description: `apply` can apply one stack of Rigger modules after the cluster is up: the deployer packs it and the servers evaluate and apply it. -->

[Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/) is the package manager of Norca: modules written in HCL, deployed as a stack with a lock file of versions and digests. `apply` can apply one Rigger stack after the cluster is up, so a new cluster comes with its base services from modules. How to write the stack and its modules is in the Rigger section of the Norca documentation: [writing a stack](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-stack/), [writing a module](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-module/), [the stack language](https://bacanoo-io.github.io/norca-doc/docs/rigger/stack-language/), [versions and lock files](https://bacanoo-io.github.io/norca-doc/docs/rigger/versions/) and [registries](https://bacanoo-io.github.io/norca-doc/docs/rigger/registries/).

```hcl
rigger {
  stack_dir       = "stacks/platform"                        # directory of stack.hcl (and rigger.lock.hcl)
  values          = ["stacks/platform/values/prod.vars.hcl"]
  vars            = { count = "3" }                          # as --var name=value
  prune           = true                                     # destroy releases removed from the stack
  pass_nodes      = true                                     # the nodes as var.deployer_nodes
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
  sync_registries: [global]
```

`apply` never deletes the secrets of a namespace: when a release of the stack no longer has a namespace that still has secrets or secret engines, or `prune` would uninstall such a release, the stage stops at the plan and names the namespaces, and nothing of the stack is applied. Move the secrets first, or apply that change once with `norca rigger stack apply --purge-secrets`, which deletes them with the namespace.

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

## How the stack is applied

Every stack is evaluated by the servers. The deployer packs the stack with the Rigger library of Norca, the packer of `norca rigger stack apply`, and sends the package to the servers through the `norca` CLI of the first server (`norca operator api`), with the management token; the API does not have to be reachable from the operator machine. The servers plan the stack, apply it as an operation, and the deployer follows the log of the operation to its end, as it does for a [GitOps binding](gitops.md).

The package holds:

- the files of the stack directory, its lock file included, without the files and directories whose name starts with a dot (`.rigger/`, `.git/`, `.env`), and its local modules and parts;
- every module and part of a source (a registry, Git, OCI) that the lock file pins, as the deployer fetched it, under `.rigger-sources/`;
- `rigger.package.json`, the manifest of those sources with their digests and the signatures of their versions.

The servers take no stack without the manifest. They fetch nothing: they compute the digest of every source in the package again, check it against the lock file and the manifest, and evaluate exactly what was sent. A stack that the library refuses to pack (a module that is not in the lock file, a file that is no file of a stack) stops the apply before anything is sent.

The sources are fetched on the operator machine into the cache `.norca-deployer/cache/rigger/` next to the plan, which stays from one apply to the next: a later apply asks each repository only whether it changed, and transfers only what is new. They are fetched with the credentials the rigger program has, those of its environment first:

- a Git repository over https with `RIGGER_GIT_USERNAME` and `RIGGER_GIT_PASSWORD`, when its host is the one `RIGGER_GIT_HOST` names, over https only (http on `localhost`); a password without `RIGGER_GIT_HOST` is an error;
- a Git repository over ssh with the keys of the ssh agent;
- an OCI registry with `RIGGER_OCI_USERNAME` and `RIGGER_OCI_PASSWORD`, for the host of `RIGGER_OCI_HOST`.

For a host the environment names no credentials for, those `rigger login` keeps for it are taken (the file of `RIGGER_CREDENTIALS_FILE`, else `rigger/credentials.json` in the configuration directory of the user), over https only (http on `localhost`).

## Modules of a registry

`sync_registries` names the registries the servers sync before the stack is sent, in the order of the list, so that what they know of each registry is current at every apply:

```hcl
rigger {
  stack_dir       = "stacks/platform"
  sync_registries = ["global"]
}
```

- `global` is the global registry, which every cluster has. Another name is a registry of the cluster (an object of the kind `rigger.norca.io/Registry`), which must exist: the deployer does not create it.
- The deployer syncs each name through the API of the first server (`PUT /v1/rigger/registry/<name>/sync`), in the region the stack names, else the region of the servers. A sync that fails stops the apply, before the stack is sent.
- The versions of the stack do not move with a registry: its lock file names them.
- **A stack with modules of a registry needs the registry synced**, even though the package holds the modules. The servers check each source of the package: a source counts as a module of a registry only against the index of the global registry they synced, or the mirror tag of a registry of the cluster. While the index of the global registry is not synced the servers refuse the stack with HTTP 503 rather than take its modules unchecked. Name the registries of the stack in `sync_registries`, or sync them otherwise (`norca rigger registry sync <name>`) before the apply.
- A stack of only the modules of its own directory needs no registry. Rigger has no built-in modules: `builtin/<name>` is refused, and the redis module is `norca/redis` of the global registry.

## What happens

In the post-cluster stage, after the secrets and the node scaling Variables and before GitOps.

1. `stack_dir` is checked: a directory of its own with a `stack.hcl`. With `stack`, the stack is the `stack.hcl` written to `.norca-deployer/rigger-stack/` on the operator machine, and the deployer syncs it first, as `norca rigger stack sync` does: the lock file it writes stays in `.norca-deployer/rigger-stack/`, so the versions stay from one run to the next.
2. The stack is packed, and the package loaded as the servers load it: the name, the namespace, the region and the variables of the stack come from it.
3. The values are read: the files of `values` in their order, the nodes of the inventory (`pass_nodes`) and `vars`, a later one winning per variable. They go to the servers with the package, as JSON values.
4. The deployer waits until the servers answer their API (`GET /v1/regions`), for `upgrade.health_timeout` at most. Servers that do not answer fail the stage with `the servers did not answer within <timeout>: the Rigger stack runs after the cluster is up`.
5. The registries of `sync_registries` are synced.
6. The servers plan the stack in its namespace and region. A plan with nothing to do ends there; otherwise they apply it as an operation, and the deployer shows the records of its log as they come and waits for its end.

Rigger decides itself what is unchanged: it compares the digest of each release with the one in the cluster, so the deployer keeps no marker for the stack. A failed operation stops the apply.

**Taking over.** The servers refuse an apply that would take over a release another stack or tool owns, or an object that exists and that no release owns (made by hand, or by an earlier `apply` of the plan's `namespaces`, `node_pools` or ACL policies), and the refusal names `norca-deployer apply --adopt`. `apply --adopt` takes them over in the Rigger stack and the workbook of the plan, for that apply only: nothing keeps it, and the GitOps bindings of the plan never take over.

With ACLs enabled and no management token, the stack is skipped with a warning. A Windows first server is refused: the stack goes through the CLI of the first server, as the stacks of GitOps bindings do.

## The region of the stack

A stack whose `rigger` block names no region is applied in the region of the plan (`metadata.region`), so the same stack serves the plan of every region: the servers the deployer reaches take it as one of their own region, the region of the plan.

A stack may name the region of the plan:

```hcl
rigger {
  name   = "platform"
  region = "eu"
}
```

The servers refuse a stack that names another region: every region is its own cluster, and nothing is forwarded between regions (see [Multi-region](multi-region.md)). Apply the stack of a region with the plan of that region, and let the stack name no region or its own.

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
| `address` | The [address in the cluster](networking-and-tuning.md#the-address-of-a-node), on which the other nodes reach it |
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

- **The value goes with the values of the stack**, after those of the files of `values`, to the servers with the package. Nothing is written to the operator machine; a `.norca-deployer/deployer-nodes.vars.hcl` an earlier deployer wrote is removed.
- **`pass_nodes` needs `stack_dir`.** Rigger refuses a value of a variable the stack does not declare, and a stack declares its variables in `variables.hcl`; a stack written in the plan (`stack`) has only its `stack.hcl`.
- **The variable is the deployer's**: `deployer_nodes` in `vars` is refused, and every node needs a name of its own (two nodes of one hostname are refused, case does not matter).
- The value changes when the inventory does, and Rigger upgrades the releases whose values changed with it at the next `apply`.
- `address` is the one that the deployer read, if the address of the node is on a network card. For a client that does not answer it is the address of the last `apply`. If nobody knows it, `address` is the `host` of the node, which can be a name or the address of SSH, and the `apply` warns and names the node. `cluster_address` avoids that.
- The stacks of GitOps bindings do not get the variable: they are applied by the daemon, from their repositories.

## The directory of the stack

- `stack_dir` is a directory with a `stack.hcl`, relative to the plan file; a directory that is missing stops the apply, and the error names it.
- **The stack has a directory of its own.** All of its files go to the servers in the package, so a `stack_dir` that is the directory of the plan, or one that holds it, is refused: the keys of the cluster (`certs/`) are next to the plan.
- The modules of the stack may be in its directory (`source = "./modules/api"`) or beside it (`source = "../modules/api"`). The stack is packed from the root of the Git checkout that holds the plan, or from the directory of the plan when it is in none, and a module source may lead anywhere inside that root, never out of it. Only the files of the stack and the modules and parts it uses are packed, not the rest of the root.
- A link (a symbolic link, a junction on Windows) on the way to `stack_dir` is followed, and the root is taken where it leads. Inside the root no link leads a read out of it. A `stack_dir` outside the root is packed from its own directory only.

## Notes

- **Secrets come first.** The secrets and Variables a module reads are written before the stack is applied: put them into `secrets.bootstrap` (generated or encrypted, see [Bootstrap secrets](secrets-and-policies.md)), not into the values of the stack as plain text. The namespace `norca-system` of the operator modules exists by then too.
- **Modules are fetched on the operator machine**, which must reach the sources of the stack (Git, OCI, the registries it names); the servers fetch nothing for the stack. They are kept in `.norca-deployer/cache/rigger/`; removing it makes the next apply fetch them again.
- A stack in a directory (`stack_dir`) uses its own `rigger.lock.hcl`; run `rigger stack sync` (or `norca rigger stack sync`) there and commit the lock before `apply`. A module that is not in the lock file stops the apply.
- `vars` are texts, read as `norca rigger` reads a `--var`: for a variable of the type `string`, `number` or `bool` the text itself, which the servers convert; for another type (`list(string)`, `map(number)`, an object) an HCL expression (`'["a", "b"]'`). The values of a sensitive variable are taken out of the outputs the deployer shows.
- `RIGGER_VAR_<name>` of the operator machine does not reach the stack: its values are those of `values`, `pass_nodes` and `vars`. Only the credentials of sources are taken from the environment (above).
- `rigger.run_on`, `rigger.mode` and `rigger.binary` are no longer keys of the plan: every stack is evaluated by the servers. A plan that still has one is refused, and the error names the key.
- `stack destroy` is not run by the deployer; removing the `rigger` section leaves the releases in place.
