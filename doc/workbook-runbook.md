# Platform workbook: runbook

The order in which a platform is brought under a workbook of `norca-deployer workbook` ([Platform workbook](workbook.md)), from
an empty or an existing cluster to a GitOps daemon that applies the workbook on every push. Each step has a check,
each can be repeated, and the steps go from read-only to write-enabled in small steps: the first runs of a new
tool are where people get hurt.

## 0. Cluster

`norca-deployer apply` installs the nodes and bootstraps the ACLs ([Getting started](getting-started.md)). Keep
the management token out of Git.

**Check:** `norca server members` shows every server `alive` with one leader and `norca node status` every client
`ready` (`norca status` lists only the jobs), and `norca-deployer workbook status --versions` shows every server
of the region on the same `major.minor`.

## 1. Tokens

A run of a workbook needs, per stack, a token that may write the releases of the stack's namespaces
(object `write` on `rigger.norca.io/Release`, `read` on `rigger.norca.io/Operation`) and every object its releases
hold. `workbook-shared` writes namespaces and ACL policies, which needs a management token. A plan or a status needs
`read` on the releases; the version preflight `agent:read` and `node:read`. Two rights are easy to miss: every
plan and apply of a workbook stack reads the generated values of the stack, a secret of the stack's namespace
(`read-secret`), and the `policy` of a namespace rule gives no right on Variables, which need a `variables` block
of their own. See [Tokens on the servers](workbook.md#tokens-on-the-servers).

The policies of a team's token and of the read token, for example. The team's token covers a namespace
directory with jobs and Variables; one that also holds secrets needs `write-secret`, and custom objects,
external services, network policies or intentions need the rights of those kinds (the permissions of Rigger).

```hcl
# NORCA_TOKEN_APPS: the stack workbook-ns-apps (jobs and Variables)
namespace "apps" {
  policy       = "write"           # jobs
  capabilities = ["read-secret"]   # the generated values of the stack

  variables {
    path "*" {
      capabilities = ["read", "write", "list", "destroy"]
    }
  }

  object "rigger.norca.io/Release" {
    capabilities = ["read", "write"]
  }

  object "rigger.norca.io/Operation" {
    capabilities = ["read"]
  }
}

agent {
  policy = "read"
}

node {
  policy = "read"
}
```

```hcl
# NORCA_TOKEN_READ: the plans of every stack
namespace "*" {
  policy       = "read"
  capabilities = ["read-secret"]

  variables {
    path "*" {
      capabilities = ["read", "list"]
    }
  }

  object "rigger.norca.io/Release" {
    capabilities = ["read"]
  }

  object "rigger.norca.io/Operation" {
    capabilities = ["read"]
  }
}

agent {
  policy = "read"
}

node {
  policy = "read"
}
```

A token without one of these rights is refused with the right it lacks (`Generated values not read; namespace
apps: Permission denied`, `the token may not write variable ...`). Once `workbook-shared` owns these policies (after
an import), change them in the workbook: the next apply writes a policy back to its file, a change made by hand
included.

Put the tokens in the startup configuration, one per stack where a team owns a namespace:

```hcl
region "global" {
  address   = "https://10.0.0.11:4646"
  token_env = "NORCA_TOKEN"            # the management token, for workbook-shared

  scoped_token "apps" {
    token_env = "NORCA_TOKEN_APPS"     # release write in the namespace apps
    stacks    = ["workbook-ns-apps"]
  }

  scoped_token "read" {
    token_env = "NORCA_TOKEN_READ"     # read only: the plans
    for       = ["plan"]
  }
}
```

**Check:** `workbook status` answers with the read token; a stack whose named token is empty is blocked, never
applied with another token.

## 2. Workbook

A new platform: `workbook init -d cluster-config`. An existing one:

```sh
norca-deployer workbook init -d cluster-config
norca-deployer workbook import -d cluster-config
norca-deployer workbook validate -d cluster-config
norca-deployer workbook plan -d cluster-config
```

`workbook import` writes namespaces, quotas, ACL policies and jobs (from the HCL source the servers keep); Variables
only with `--kind variable`. The first apply takes the imported objects over as they are, with `--adopt`: they exist
and no release owns them, and without it the servers refuse the apply. `norca-system`, which `norca-deployer apply`
creates for the operator modules, is left out.

When a node plan still has `security.acl.policies`, `secrets.bootstrap`, `namespaces` or `node_pools`, give it with
`--deploy-plan`: an object both claim is an error. Move the objects one by one; the first apply of a moved object
needs `--adopt` too, as the plan created it.

**Check:** `workbook validate` is clean; `workbook plan` right after the import shows **no change** to the imported
objects, except the owner marks a job gets in its meta and the owner reference an object of a custom kind gets
(an update without a difference). Any other difference is a finding of the release engine:
never change the cluster to hide it. Make this check with a token that may read everything the plan compares,
the management token for `workbook-shared`: a change the token may not read (or write) is shown with
`not checked: the token may not read acl-policy`, which is no finding, only what the token could not see.

## 3. Pull requests

```sh
norca-deployer workbook validate -d cluster-config --changed-since origin/main --format json
norca-deployer workbook plan -d cluster-config --detailed-exitcode --format json --out plan.json   # 0, 2 changes, 3 blocked
```

Post the summary on the pull request; the merge job runs `workbook apply -d cluster-config plan.json`, which refuses a
plan the cluster or the workbook no longer matches (exit code 3). A `CODEOWNERS` file gives `shared/` and `modules/`
to the platform team, `namespaces/<ns>/` to the team of the namespace, `stacks/<name>/` to its owner.

**Check:** a pull request with a deliberate error fails; one with a change shows the plan.

## 4. The daemon, read only

A workbook binding with `mode = "plan-only"` and the safe kinds only ([A workbook binding](workbook.md#a-workbook-binding-of-the-gitops-daemon)):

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

      workbook {}

      policy {
        mode          = "plan-only"
        poll_interval = "60s"
      }
    }
  }
}
```

```sh
norca-deployer -c cluster-deploy.hcl gitops daemon --workbook-config norca-workbook.hcl
```

**Check:** `gitops status` shows the plan of every commit (`OutOfSync` with the stacks that would change) and the
drift; nothing is written.

The same with `workbook watch`: the binding goes into the `watch` block of `norca-workbook.hcl`, and
`workbook watch --mode plan-only` runs it; `workbook status --addr :9096` shows the state
([the watcher](workbook-watch.md)).

## 5. First apply: the foundation

```sh
norca-deployer workbook apply -d cluster-config --stack workbook-shared --adopt
```

without `--prune`. `--adopt` takes over the imported objects and those the node plan created; a later apply
needs it only for an object that exists and that no release owns yet.

**Check:** the operation shows what was created; a second `workbook plan --stack workbook-shared` is in sync.

## 6. Workloads

`workbook apply --namespace apps` for one namespace, then the others, then the written stacks. Try one failure on
purpose (a job that does not become healthy) in a namespace whose generated stack is applied atomic (the default,
`limits.on_failure = "rollback"`) and see the release restored; `workbook rollback --stack S` re-applies a revision.

After such a rollback the objects are those of the last good revision, but `workbook status` shows the failed one
(`revision 2, failed, in sync`) until a commit applies cleanly: fix the commit (or revert it) and apply it.
`workbook rollback` then has nothing to do: the release holds no earlier revision than the one it was restored to.

**Check:** a failed release is restored (its objects are those of the last good revision); after the fixed commit is
applied, `workbook status` shows each release `deployed` and in sync.

## 7. Let the daemon apply

Commits must be signed for `mode = "apply"` (a `verify` block), unless the servers evaluate stacks in a process of
their own, which the watcher asks them ([unsigned stacks](gitops.md#unsigned-stacks)). Then raise `auto_apply` step by step: one
non-sensitive kind first (`job`), then more; `acl` and `quota` stay for a person unless the team decides otherwise.
A stack that changes a kind outside `auto_apply` is held for `workbook apply`, and the stacks after it too.

**Check:** each step runs a few days before the next; any surprise returns the binding to `plan-only`, or
`gitops pause cluster` stops it at once.

## 8. Prune

Only after the plans are trusted: `--prune` (or `policy.prune`), then `--prune-jobs` and `--prune-data` last and
by hand. A namespace directory that is removed entirely leaves its release behind: a plan or an apply with
`--prune` removes it, also with `--namespace <ns>` alone. `--prune-data` also deletes the secrets of a namespace that
goes: read in the plan which namespaces have some (`deletes its secrets too: ...`), and save what is still needed
first, as they can't be restored.

**Check:** the plan lists exactly the deletes the team expects.

## 9. Drift

`policy.heal` names the kinds whose drift the daemon heals by setting the drifted release back to its deployed
revision; the drift of
every release is in the binding status either way. Jobs are not healed unless named. A changed secret of a CSI
volume or client secret of an auth method is healed by applying the stack of its release again from the last good
commit, with the secrets of the workbook ([Workbook](workbook.md), "Secrets in the drift").

## What goes wrong most often

| Symptom | Answer |
| --- | --- |
| A plan shows changes right after `import` | A difference of the release engine's normalisation: report it, never change the cluster to hide it |
| `version preflight: a server of the region runs Norca 0.2.4, the workbook requires ...` | Upgrade the cluster first with `norca-deployer apply` |
| `the scoped token apps gives no token` | The variable or file of that token is empty or unreadable in the environment of the run |
| `blocked: the run changes 80 resources, more than limits.max_changes (50)` | Check the plan; `--yes-really` when it is meant, or raise the limit |
| `blocked: the delete of the job ... needs --prune-jobs` | A file was removed: give the flag when the delete is meant, or restore the file |
| `blocked: the delete of the namespace ... deletes its secrets too (2 secret(s)): it needs --prune-data` | The namespace still has secrets: move or save those still needed, then give the flag, or restore the file of the namespace |
| `the stack workbook-ns-<ns> has 257 objects, and its release workbook-<ns> can hold at most 256` | A namespace directory is one release of at most 256 objects: move a group of them into a written stack below `stacks/` ([size of a namespace](workbook.md#guards-and-limits)) |
| The binding is `Degraded` | `gitops status` shows the last error; fix it in a new commit, or `gitops resume` after the cause is gone |

