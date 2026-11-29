# Platform tree: runbook

The order in which a platform is brought under a tree of `norca-deployer tree` ([Platform tree](tree.md)), from
an empty or an existing cluster to a GitOps daemon that applies the tree on every push. Each step has a check,
each can be repeated, and the steps go from read-only to write-enabled in small steps: the first runs of a new
tool are where people get hurt.

The tree commands are experimental: `export NORCA_DEPLOYER_EXPERIMENTAL=tree`.

## 0. Cluster

`norca-deployer apply` installs the nodes and bootstraps the ACLs ([Getting started](getting-started.md)). Keep
the management token out of Git.

**Check:** `norca status` shows a healthy cluster, and `norca-deployer tree status --versions` shows every server
of the region on the same `major.minor`.

## 1. Tokens

A run of a tree needs, per stack, a token that may write the releases of the stack's namespaces
(object `write` on `rigger.norca.io/Release`, `read` on `rigger.norca.io/Operation`) and every object its releases
hold. `tree-global` writes namespaces and ACL policies, which needs a management token. A plan or a status needs
`read` on the releases; the version preflight `agent:read` and `node:read`. See
[Tokens on the servers](tree.md#tokens-on-the-servers).

Put the tokens in the startup configuration, one per stack where a team owns a namespace:

```hcl
region "global" {
  address   = "https://10.0.0.11:4646"
  token_env = "NORCA_TOKEN"            # the management token, for tree-global

  scoped_token "apps" {
    token_env = "NORCA_TOKEN_APPS"     # release write in the namespace apps
    stacks    = ["tree-ns-apps"]
  }

  scoped_token "read" {
    token_env = "NORCA_TOKEN_READ"     # read only: the plans
    for       = ["plan"]
  }
}
```

**Check:** `tree status` answers with the read token; a stack whose named token is empty is blocked, never
applied with another token.

## 2. Tree

A new platform: `tree init -d cluster-config`. An existing one:

```sh
norca-deployer tree init -d cluster-config
norca-deployer tree import -d cluster-config
norca-deployer tree validate -d cluster-config
norca-deployer tree plan -d cluster-config
```

`tree import` writes namespaces, quotas, ACL policies and jobs (from the HCL source the servers keep); Variables
only with `--kind variable`. The first apply takes the imported objects over as they are: a release takes an
object no release owns.

When a node plan still has `security.acl.policies` or `secrets.bootstrap`, give it with `--deploy-plan`: an
object both claim is an error. Move the objects one by one.

**Check:** `tree validate` is clean; `tree plan` right after the import shows **no change** to the imported
objects, except the owner marks a job gets in its meta. Any other difference is a finding of the release engine:
never change the cluster to hide it.

## 3. Pull requests

```sh
norca-deployer tree validate -d cluster-config --changed-since origin/main --format json
norca-deployer tree plan -d cluster-config --detailed-exitcode --format json --out plan.json   # 0, 2 changes, 3 blocked
```

Post the summary on the pull request; the merge job runs `tree apply -d cluster-config plan.json`, which refuses a
plan the cluster or the tree no longer matches (exit code 3). A `CODEOWNERS` file gives `global/` and `modules/`
to the platform team, `namespaces/<ns>/` to the team of the namespace, `stacks/<name>/` to its owner.

**Check:** a pull request with a deliberate error fails; one with a change shows the plan.

## 4. The daemon, read only

A tree binding with `mode = "plan-only"` and the safe kinds only ([A tree binding](tree.md#a-tree-binding-of-the-gitops-daemon)):

```hcl
rigger {
  gitops {
    enabled = true

    binding "cluster" {
      region = "global"

      forgejo {
        url     = "https://git.example.com/acme/platform.git"
        branch  = "main"
        subpath = "cluster-config"
      }

      tree {}

      policy {
        mode          = "plan-only"
        poll_interval = "60s"
      }
    }
  }
}
```

```sh
norca-deployer -c cluster-deploy.hcl gitops daemon --tree-config norca-tree.hcl
```

**Check:** `gitops status` shows the plan of every commit (`OutOfSync` with the stacks that would change) and the
drift; nothing is written.

The same with `tree watch`: the binding goes into the `watch` block of `norca-tree.hcl`, and
`tree watch --mode plan-only` runs it; `tree status --addr :9096` shows the state
([the watcher](tree-watch.md)).

## 5. First apply: the foundation

```sh
norca-deployer tree apply -d cluster-config --stack tree-global
```

without `--prune`.

**Check:** the operation shows what was created; a second `tree plan --stack tree-global` is in sync.

## 6. Workloads

`tree apply --namespace apps` for one namespace, then the others, then the written stacks. Try one failure on
purpose (a job that does not become healthy) in a namespace whose generated stack is applied atomic (the default,
`limits.on_failure = "rollback"`) and see the release restored; `tree rollback --stack S` re-applies a revision.

**Check:** a failed release is restored; `tree status` shows each release `deployed` and in sync.

## 7. Let the daemon apply

Commits must be signed for `mode = "apply"` (a `verify` block). Then raise `auto_apply` step by step: one
non-sensitive kind first (`job`), then more; `acl` and `quota` stay for a person unless the team decides otherwise.
A stack that changes a kind outside `auto_apply` is held for `tree apply`, and the stacks after it too.

**Check:** each step runs a few days before the next; any surprise returns the binding to `plan-only`, or
`gitops pause cluster` stops it at once.

## 8. Prune

Only after the plans are trusted: `--prune` (or `policy.prune`), then `--prune-jobs` and `--prune-data` last and
by hand.

**Check:** the plan lists exactly the deletes the team expects.

## 9. Drift

`policy.heal` names the kinds whose drift the daemon heals by setting the drifted release back to its deployed
revision; the drift of
every release is in the binding status either way. Jobs are not healed unless named.

## What goes wrong most often

| Symptom | Answer |
| --- | --- |
| A plan shows changes right after `import` | A difference of the release engine's normalisation: report it, never change the cluster to hide it |
| `version preflight: a server of the region runs Norca 0.2.4, the tree requires ...` | Upgrade the cluster first with `norca-deployer apply` |
| `the scoped token apps gives no token` | The variable or file of that token is empty or unreadable in the environment of the run |
| `blocked: the run changes 80 resources, more than limits.max_changes (50)` | Check the plan; `--yes-really` when it is meant, or raise the limit |
| `blocked: the delete of the job ... needs --prune-jobs` | A file was removed: give the flag when the delete is meant, or restore the file |
| `the stack tree-ns-<ns> has 257 objects, and its release tree-<ns> can hold at most 256` | A namespace directory is one release of at most 256 objects: move a group of them into a written stack below `stacks/` ([size of a namespace](tree.md#guards-and-limits)) |
| The binding is `Degraded` | `gitops status` shows the last error; fix it in a new commit, or `gitops resume` after the cause is gone |

