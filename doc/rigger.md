# Rigger stacks

<!-- description: After the cluster is up, `apply` can apply one stack of Rigger modules. The deployer packs the stack, and the servers evaluate and apply it. -->

[Rigger](https://bacanoo-io.github.io/norca-doc/docs/rigger/) is the package manager of Norca. Its modules are written in HCL, and you deploy them as a stack with a lock file of versions and digests. `apply` can apply one Rigger stack after the cluster is up, so a new cluster comes with its base services from modules.

The Rigger section of the Norca documentation describes how you write a stack and its modules:

- [Writing a stack](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-stack/)
- [Writing a module](https://bacanoo-io.github.io/norca-doc/docs/rigger/writing-a-module/)
- [The stack language](https://bacanoo-io.github.io/norca-doc/docs/rigger/stack-language/)
- [Versions and lock files](https://bacanoo-io.github.io/norca-doc/docs/rigger/versions/)
- [Registries](https://bacanoo-io.github.io/norca-doc/docs/rigger/registries/)

The plan names the stack in its `rigger` section:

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

The section also holds the GitOps bindings (`rigger.gitops`), which apply stacks of Git repositories. It can hold the bindings alone, without a stack of the plan. See [GitOps](gitops.md).

`apply` never deletes the secrets of a namespace. A change of the stack can delete a namespace that still has secrets or secret engines, because a release of the stack no longer has this namespace, or because `prune` would uninstall the release that has it. The stage then stops at the plan of the stack and names the namespaces, and nothing of the stack is applied. Move the secrets first, or apply that change once with `norca rigger stack apply --purge-secrets`, which deletes the secrets with the namespace.

## A stack written in the plan

You can write a short stack in the plan, with `stack` instead of `stack_dir`. In an HCL plan it is a `stack` block, and the body of the block is the `stack.hcl`:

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

The deployer takes the body as you wrote it, with one level of indentation less. Comments, heredocs, `${...}`, `$${...}` and `%{...}` reach Rigger unchanged. A heredoc string (`stack = <<EOT ... EOT`) works too.

The block works only if the whole plan is HCL2 syntax. If the plan is not, for example because a script in the plan has a shell `${VAR:-default}`, you get an error that says where. Such a plan can give the stack as a heredoc string instead.

An error of the deployer about the block names the plan file and its line. An error of Rigger itself names the line of the `stack.hcl` that the deployer gave to Rigger (`.norca-deployer/rigger-stack/stack.hcl`).

YAML and JSON have no blocks. There, `stack` is a string with the text of the `stack.hcl` (see [content and reference keys](configuration.md#content-and-reference-keys)):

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

A plan cannot have both `stack_dir` and `stack`. If a `stack` looks like a directory (one line, without `{` or `=`), the deployer refuses it, because the key for a directory is `stack_dir`.

`values`, `vars` and `pass_nodes` need `stack_dir`. A stack declares its variables in its `variables.hcl`, and a stack written in the plan has only its `stack.hcl`. So Rigger would refuse every value that you give to it (`Undeclared variable`). Write the values of such a stack into its module blocks.

## How the stack is applied

The servers evaluate every stack. The deployer packs the stack and sends it to them:

1. The deployer packs the stack with the Rigger library of Norca. This is the packer that `norca rigger stack apply` uses.
2. It sends the package to the servers through the `norca` CLI of the first server (`norca operator api`), with the management token. So the API does not have to be reachable from the machine of the operator.
3. The servers plan the stack and apply it as an operation. The deployer follows the log of the operation to its end, as it does for a [GitOps binding](gitops.md).

The package holds:

- The files of the stack directory with its lock file, and the local modules and parts of the stack. Files and directories whose name starts with a dot (`.rigger/`, `.git/`, `.env`) are left out.
- Every module and part of a source (a registry, Git, OCI) that the lock file pins, as the deployer fetched it. They are under `.rigger-sources/`.
- `rigger.package.json`, the manifest of those sources with their digests and the signatures of their versions.

The servers take no stack without the manifest, and they fetch nothing. They compute the digest of every source in the package again, compare it with the lock file and the manifest, and evaluate exactly what was sent.

If the library refuses to pack a stack, the apply stops before anything is sent. Examples are a module that is not in the lock file, or a file that is no file of a stack.

### The sources and their credentials

The deployer fetches the sources on the machine of the operator, into the cache `.norca-deployer/cache/rigger/` next to the plan. The cache stays from one apply to the next. A later apply asks each repository only whether it changed, and transfers only what is new.

The deployer uses the credentials that the rigger program has, and those of its environment come first:

- For a Git repository over https, it uses `RIGGER_GIT_USERNAME` and `RIGGER_GIT_PASSWORD`, if the host of the repository is the one that `RIGGER_GIT_HOST` names. It sends them over https only (http on `localhost`). A password without `RIGGER_GIT_HOST` is an error.
- For a Git repository over ssh, it uses the keys of the ssh agent.
- For an OCI registry, it uses `RIGGER_OCI_USERNAME` and `RIGGER_OCI_PASSWORD`, for the host of `RIGGER_OCI_HOST`.

If the environment names no credentials for a host, the deployer takes those that `rigger login` keeps for this host. It sends these too over https only (http on `localhost`). `rigger login` keeps them in the file of `RIGGER_CREDENTIALS_FILE`, or else in `rigger/credentials.json` in the configuration directory of the user.

## Modules of a registry

`sync_registries` names the registries that the servers sync before the deployer sends the stack, in the order of the list. So what the servers know of each registry is current at every apply:

```hcl
rigger {
  stack_dir       = "stacks/platform"
  sync_registries = ["global"]
}
```

A stack with modules of a registry needs this registry to be synced, even though the package holds the modules. The servers check each source of the package. A source counts as a module of a registry only against the index of the global registry that the servers synced, or against the mirror tag of a registry of the cluster. While the index of the global registry is not synced, the servers refuse the stack with HTTP 503, because they do not take its modules unchecked. Name the registries of the stack in `sync_registries`, or sync them in another way (`norca rigger registry sync <name>`) before the apply.

- `global` is the global registry, which every cluster has. Any other name is a registry of the cluster (an object of the kind `rigger.norca.io/Registry`). This registry must exist, because the deployer does not create it.
- The deployer syncs each name through the API of the first server (`PUT /v1/rigger/registry/<name>/sync`), in the region that the stack names, or else in the region of the servers. If a sync fails, the apply stops before the stack is sent.
- A sync does not move the versions of the stack, because the lock file of the stack names them.
- A stack that has only the modules of its own directory needs no registry. Rigger has no built-in modules: `builtin/<name>` is refused, and the redis module is `norca/redis` of the global registry.

## What happens

The stack is applied in the post-cluster stage, after the secrets and the node scaling Variables and before GitOps:

1. The deployer waits until the servers answer their API (`GET /v1/regions`), but at most for `upgrade.health_timeout`. If the servers do not answer in this time, the stage fails with `the servers did not answer within <timeout>: the Rigger stack runs after the cluster is up`. If a [restore](restore.md#after-the-restore) holds the stack back, the stage ends here.
2. The deployer checks `stack_dir`, which must be a directory of its own with a `stack.hcl`. If the plan has `stack` instead, the deployer writes the `stack.hcl` to `.norca-deployer/rigger-stack/` on the machine of the operator and syncs this stack first, as `norca rigger stack sync` does. The lock file of the sync stays in `.norca-deployer/rigger-stack/`, so the versions stay from one run to the next.
3. The deployer packs the stack and loads the package as the servers load it. The name, the namespace, the region and the variables of the stack come from the package.
4. The deployer reads the values: the files of `values` in their order, then the nodes of the inventory (`pass_nodes`), then `vars`. If several of them set the same variable, the later one wins. The values go to the servers with the package, as JSON values.
5. The servers sync the registries of `sync_registries`.
6. The servers plan the stack in its namespace and region. If the plan has nothing to do, the stage ends there. Otherwise the servers apply the plan as an operation. The deployer shows the records of the log of the operation as they come, and waits for its end.

Rigger itself decides what is unchanged. It compares the digest of each release with the one in the cluster, so the deployer keeps no marker for the stack. A failed operation stops the apply.

If ACLs are enabled and there is no management token, the deployer skips the stack with a warning.

If the first server runs on Windows, the deployer cannot apply the stack, because the stack goes through the CLI of the first server, as the stacks of GitOps bindings do. `apply` then stops with an error in the post-cluster stage, after the nodes are done. `validate` does not find this fault. Put a Linux server first in `inventory.masters`.

### Taking over releases and objects

The servers refuse an apply that would take over one of these:

- A release that another stack or another tool owns.
- An object that exists and that no release owns. It was made by hand, or by an earlier `apply` of the `namespaces`, the `node_pools` or the ACL policies of the plan.

The refusal names `norca-deployer apply --adopt`. `apply --adopt` takes them over in the Rigger stack and in the workbook of the plan, for that apply only. The flag is stored nowhere, and the GitOps bindings of the plan never take over.

## The region of the stack

If the `rigger` block of a stack names no region, the stack is applied in the region of the plan (`metadata.region`). So the same stack serves the plan of every region. The servers that the deployer reaches take it as a stack of their own region, which is the region of the plan.

A stack can also name the region of the plan:

```hcl
rigger {
  name   = "platform"
  region = "eu"
}
```

The servers refuse a stack that names another region, because every region is its own cluster and nothing is forwarded between regions (see [Multi-region](multi-region.md)). Apply the stack of a region with the plan of that region, and let the stack name no region or its own.

## The nodes of the inventory

With `pass_nodes`, the deployer gives the stack the nodes of the inventory as the variable `deployer_nodes`. The stack can then name a node, so its values need no IP address:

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

The stack declares the variable in its `variables.hcl`, with the attributes that it uses. The other attributes are dropped:

```hcl
# stacks/platform/variables.hcl
variable "deployer_nodes" {
  type = map(object({
    address = string
    server  = bool
  }))
}
```

The stack then uses it like any variable:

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

`deployer_nodes` is a map. A key of the map is the name of a node, which is its `hostname` or else its `host`. The value is an object that always has all of these attributes:

| Attribute | Value |
| --- | --- |
| `address` | The [address in the cluster](networking-and-tuning.md#the-address-of-a-node), on which the other nodes reach the node |
| `host` | The address on which the deployer reaches the node (SSH) |
| `hostname` | The `hostname` of the plan, or `""` if the node has none |
| `datacenter` | The `datacenter` of the node, or else `metadata.datacenter` |
| `server` | `true` on a master |
| `client` | `true` on a client, and on a master with `client_settings` |
| `role` | The role of a server: `voter`, `standby` or `observer`. It is `""` on a node without a server |
| `node_pool` | The node pool of the client of the node, or `default` if the plan names none. It is `""` on a node without a client |
| `node_class` | The node class of the client, or `""` if it has none |
| `meta` | The `meta` of the client, as an object of strings, or `{}` if it has none |

The masters come first, then the clients. The nodes of `decommission` are not in the map. The machines of the node scaling operator are not in it either, because they are not in the inventory.

- `pass_nodes` needs `stack_dir`. Rigger refuses a value of a variable that the stack does not declare, and a stack declares its variables in `variables.hcl`. A stack written in the plan (`stack`) has only its `stack.hcl`.
- The variable belongs to the deployer, so the deployer refuses `deployer_nodes` in `vars`.
- Every node needs a name of its own. The deployer refuses two nodes with one hostname, also if the names differ only in upper and lower case.
- The value goes to the servers with the package, among the values of the stack and after those of the files of `values`. The deployer writes nothing of it to the machine of the operator. If a `.norca-deployer/deployer-nodes.vars.hcl` of an earlier deployer is there, the deployer deletes it.
- The value changes when the inventory changes. At the next `apply`, Rigger upgrades the releases whose values changed with it.
- If the deployer finds the address of a node by its network card or by its range, `address` is the one that it read on the machine. For a client that does not answer, it is the address of the last `apply`. If nobody knows the address, `address` is the `host` of the node, which can be a name or the address of SSH, and the `apply` warns and names the node. If the node has a `cluster_address`, this does not happen.
- The stacks of GitOps bindings do not get the variable, because the daemon applies them from their repositories.

## The directory of the stack

`stack_dir` is a directory with a `stack.hcl`, relative to the plan file. If the directory is missing, the apply stops with an error that names it.

The stack must have a directory of its own. All files of this directory go to the servers in the package, and the keys of the cluster (`certs/`) are next to the plan. So the deployer refuses a `stack_dir` that is the directory of the plan, or that holds the directory of the plan.

The modules of the stack can be in its directory (`source = "./modules/api"`) or beside it (`source = "../modules/api"`). The deployer packs the stack from the root of the Git checkout that holds the plan. If the plan is in no checkout, the root is the directory of the plan. A module source can lead anywhere inside that root, but never out of it. The package gets only the files of the stack and the modules and parts that the stack uses, and not the rest of the root.

If there is a link on the way to `stack_dir` (a symbolic link, or a junction on Windows), the deployer follows it. The root stays the one of the plan. If the link leads out of this root, also into another Git checkout, the deployer packs the stack from its own directory only, and a source such as `../modules/api` is an error. The same is true for a `stack_dir` outside the root without a link. Inside the root, no link leads a read out of the root.

## Notes

- The secrets come first. The deployer writes the secrets and Variables that a module reads before it applies the stack. Put them into `secrets.bootstrap` (generated or encrypted, see [Bootstrap secrets](secrets-and-policies.md)), and not as plain text into the values of the stack. The namespace `norca-system` of the operator modules exists by then too.
- The modules are fetched on the machine of the operator, so this machine must reach the sources of the stack (Git, OCI, the registries that the stack names). The servers fetch nothing for the stack. The deployer keeps the modules in `.norca-deployer/cache/rigger/`. If you delete this directory, the next apply fetches them again.
- A stack in a directory (`stack_dir`) uses its own `rigger.lock.hcl`. Run `rigger stack sync` (or `norca rigger stack sync`) in the directory and commit the lock file before `apply`. A module that is not in the lock file stops the apply.
- `vars` are texts, and the deployer reads them as `norca rigger` reads a `--var`. For a variable of the type `string`, `number` or `bool`, the value is the text itself, and the servers convert it. For another type (`list(string)`, `map(number)`, an object), the text is an HCL expression (`'["a", "b"]'`).
- The deployer takes the value of a sensitive variable out of the outputs that it shows, but only if the value is a text of at least 4 characters. A list, an object, or a number from a file of `values` stays in the output. So mark an output that can hold a secret as sensitive in the stack. Such an output is not shown at all.
- `RIGGER_VAR_<name>` of the machine of the operator does not reach the stack. The values of the stack are those of `values`, `pass_nodes` and `vars`. The deployer takes only the credentials of the sources from the environment, as "The sources and their credentials" on this page describes.
- `rigger.run_on`, `rigger.mode` and `rigger.binary` are not keys of the plan, because the servers evaluate every stack. The deployer refuses a plan that has one of them, and the error names the key.
- The deployer does not run `stack destroy`. If you remove the `rigger` section, the releases stay in place.
