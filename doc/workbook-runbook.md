# Platform workbook: runbook

This runbook brings a Norca platform under a workbook of `norca-deployer workbook` ([Platform workbook](workbook.md)), step by step. It starts with an empty or an existing cluster, and ends with a GitOps daemon that applies the workbook on every push. Each step except the last one has a check, and you can repeat each step. The steps go from read-only to write-enabled in small steps, because the first runs of a new tool are where people get hurt.

## 0. Cluster

Run `norca-deployer apply`. It installs the nodes and bootstraps the ACLs ([Getting started](getting-started.md)).

Keep the management token out of Git.

To check this step, run these commands:

- `norca server members` must show every server `alive`, with one leader.
- `norca node status` must show every client `ready`. Do not use `norca status` for this, because it lists only the jobs.
- `norca-deployer workbook status --versions` must show every server of the region on the same `major.minor`.

## 1. Tokens

For each stack, a run of a workbook needs a token with these rights:

- the right to write the releases in the namespaces of the stack: object `write` on `rigger.norca.io/Release` and `read` on `rigger.norca.io/Operation`
- the right to write every object that the releases hold

The stack `workbook-shared` writes namespaces and ACL policies, so it needs a management token. A plan or a status needs `read` on the releases. The check of the versions before a run (the version preflight) needs `agent:read` and `node:read`.

Two rights are easy to miss:

- Every plan and apply of a workbook stack reads the generated values of the stack. These values are a secret of the namespace of the stack, so the token needs `read-secret`.
- The `policy` of a namespace rule gives no right on Variables. They need a `variables` block of their own.

See [Tokens on the servers](workbook.md#tokens-on-the-servers).

The next two policies are examples, one for the token of a team and one for the read token. The token of the team covers a namespace directory with jobs and Variables. If the directory also holds secrets, the token needs `write-secret`. If it holds custom objects, external services, network policies or intentions, the token needs the rights of those kinds (the permissions of Rigger).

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

If one of these rights is missing, the servers refuse the token and name the missing right (`Generated values not read; namespace apps: Permission denied`, `the token may not write variable ...`).

When `workbook-shared` owns these policies, which is the case after an import, change them in the workbook. The next apply sets each policy back to what its file says, so it also overwrites a change that somebody made by hand.

Put the tokens in the startup configuration. If a team owns a namespace, give the stack of this namespace its own token:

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

To check this step, run `workbook status` with the read token and make sure that it answers. If the token that is named for a stack is empty, the stack is blocked. It is never applied with another token.

## 2. Workbook

For a new platform, run `workbook init -d cluster-config`. For an existing platform, run these commands:

```sh
norca-deployer workbook init -d cluster-config
norca-deployer workbook import -d cluster-config
norca-deployer workbook validate -d cluster-config
norca-deployer workbook plan -d cluster-config
```

`workbook import` writes the objects of these kinds:

- namespaces, quotas and node pools
- ACL policies, roles, auth methods and binding rules
- network policies, admin network policies, service intentions and admission policies
- object kinds and custom objects
- CSI volumes and external services
- jobs, from the HCL source that the servers keep

It writes Variables, the scheduler and autopilot configuration and the keys of the Consul KV only if you name them with `--kind` (`variable`, `scheduler-config`, `autopilot-config`, `kv-entry`). It leaves out `norca-system`, which `norca-deployer apply` creates for the operator modules.

The imported objects exist and no release owns them, so the servers refuse the first apply without `--adopt`. With `--adopt`, the first apply takes the objects over as they are.

The plan file of the cluster (the node plan) can still have `security.acl.policies`, `secrets.bootstrap`, `namespaces` or `node_pools`. If it does, do this:

1. Give the node plan with `--deploy-plan`. An object that both the node plan and the workbook claim is then an error.
2. Move the objects one by one.
3. For the first apply of a moved object, give `--adopt` too, because the node plan created the object.

To check this step, make sure that `workbook validate` is clean, and that `workbook plan` right after the import shows no change to the imported objects. There are only two exceptions. A job gets the owner marks in its meta, and an object of a custom kind gets the owner reference, which is an update without a difference.

Never change the cluster to hide any other difference, because it is a finding of the release engine.

Make this check with a token that may read everything that the plan compares, which is the management token for `workbook-shared`. If the token may not read (or write) a change, the plan shows the change with `not checked: the token may not read acl-policy`. This is no finding. It only shows what the token could not see.

## 3. Pull requests

In the CI of a pull request, run these commands:

```sh
norca-deployer workbook validate -d cluster-config --changed-since origin/main --format json
norca-deployer workbook plan -d cluster-config --detailed-exitcode --format json --out plan.json   # 0, 2 changes, 3 blocked
```

Post the summary on the pull request.

In the merge job, run `workbook apply -d cluster-config plan.json`. If the plan was made with `--prune`, `--prune-jobs` or `--prune-data`, give the same flags here. If the plan does not match the cluster or the workbook anymore, the command refuses it (exit code 3).

A `CODEOWNERS` file gives `shared/` and `modules/` to the platform team, `namespaces/<ns>/` to the team of the namespace, and `stacks/<name>/` to its owner.

To check this step, make sure that a pull request with a deliberate error fails, and that a pull request with a change shows the plan.

## 4. The daemon, read only

Write a workbook binding with `mode = "plan-only"` ([A workbook binding](workbook.md#a-workbook-binding-of-the-gitops-daemon)). It plans all kinds and applies nothing:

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

Then start the daemon:

```sh
norca-deployer -c cluster-deploy.hcl gitops daemon --workbook-config norca-workbook.hcl
```

You can do the same with `workbook watch`. Put the binding into the `watch` block of `norca-workbook.hcl` and run `workbook watch --mode plan-only`. To see its state, run `workbook status --addr :9096` ([the watcher](workbook-watch.md)).

To check this step, run `gitops status`. It must show the plan of every commit (`OutOfSync`, with the stacks that an apply will change) and the drift, that is, the resources that are missing or modified in the cluster. Nothing is written.

## 5. First apply: the foundation

`--adopt` takes over the imported objects and the objects that the node plan created. A later apply needs it only for an object that exists and that no release owns yet.

Apply the stack `workbook-shared` without `--prune`:

```sh
norca-deployer workbook apply -d cluster-config --stack workbook-shared --adopt
```

To check this step, make sure that the operation shows what was created, and that a second `workbook plan --stack workbook-shared` is in sync.

## 6. Workloads

1. Apply one namespace with `workbook apply --namespace apps`.
2. Apply the other namespaces.
3. Apply the written stacks, which are the stacks that you wrote by hand.
4. Try one failure on purpose, for example a job that does not become healthy. Do this in a namespace whose generated stack is applied atomic, so that the servers restore a failed release. This is the default (`limits.on_failure = "rollback"`).
5. Make sure that the release is restored.

`workbook rollback --stack S` applies an earlier revision again.

After the servers restored a release, the objects are those of the last good revision. But `workbook status` shows the failed revision (`revision 2, failed, in sync`) until a commit applies cleanly. So fix the commit, or revert it, and apply it. Do not run `workbook rollback` in this case. It does not repair the failed revision. It takes each release of the stack back to the good revision before the present one, and that is an older state than the one that the servers restored. If a release has no such revision, the command ends with an error.

To check this step, make sure that a failed release is restored, so that its objects are those of the last good revision. After you applied the fixed commit, make sure that `workbook status` shows each release `deployed` and in sync.

## 7. Let the daemon apply

For `mode = "apply"`, the commits must be signed (a `verify` block), unless the servers evaluate stacks in a process of their own. The watcher asks the servers whether they do ([unsigned stacks](gitops.md#unsigned-stacks)).

Set `auto_apply` in the same commit as `mode = "apply"`. If a binding has no `auto_apply`, it applies every kind. Then raise it step by step:

1. Start with one kind that is not sensitive (`auto_apply = ["job"]`).
2. Add more kinds. Leave `acl` and `quota` to a person, unless the team decides otherwise.

If a stack changes a kind outside `auto_apply`, it is held for `workbook apply`, and the stacks after it are held too.

To check this step, let each increase run for a few days before the next one. If anything surprises you, set the binding back to `plan-only`. To stop the binding at once, run `gitops pause cluster`.

## 8. Prune

Do not prune before you trust the plans. When you trust them, go on in this order:

1. Use `--prune` (or `policy.prune`).
2. Read in the plan which of the namespaces that the prune deletes still have secrets (`deletes its secrets too: ...`). Save the secrets that you still need, because `--prune-data` also deletes them, together with the namespace, and they cannot be restored.
3. Use `--prune-jobs` and `--prune-data` last, and by hand.

If you remove a namespace directory entirely, its release stays. A plan with `--prune` plans its removal and an apply with `--prune` removes it, also with `--namespace <ns>` alone.

To check this step, make sure that the plan lists exactly the deletes that the team expects.

## 9. Drift

`policy.heal` names the kinds whose drift the daemon heals. To heal, the daemon sets the drifted release back to its deployed revision. The status of the binding has the drift of every release, healed or not. The daemon does not heal jobs, unless you name them.

A changed secret of a CSI volume and a changed client secret of an auth method are healed in another way. The daemon applies the stack of the release again from the last good commit, with the secrets of the workbook ([Workbook](workbook.md), "Secrets in the drift").

## What goes wrong most often

| Symptom | Answer |
| --- | --- |
| A plan shows changes right after `import` | This difference comes from the normalization in the release engine. Report it, and never change the cluster to hide it |
| `version preflight: a server of the region runs Norca 0.2.4, the workbook requires ...` | Upgrade the cluster first with `norca-deployer apply` |
| `the scoped token apps gives no token` | In the environment of the run, the variable or the file of that token is empty or cannot be read |
| `blocked: the run changes 80 resources, more than limits.max_changes (50)` | Read the plan. If you want these changes, give `--yes-really` or raise the limit |
| `blocked: the delete of the job ... needs --prune-jobs` | A file was removed. If you want the delete, give the flag. If not, restore the file |
| `blocked: the delete of the namespace ... deletes its secrets too (2 secret(s)): it needs --prune-data` | The namespace still has secrets. If you want the delete, move or save those that you still need, and then give the flag. If not, restore the file of the namespace |
| `the stack workbook-ns-<ns> has 257 objects, and its release workbook-<ns> can hold at most 256` | A namespace directory is one release of at most 256 objects. Move a group of them into a written stack below `stacks/` ([size of a namespace](workbook.md#guards-and-limits)) |
| The binding is `Degraded` | `gitops status` shows the last error. Fix it in a new commit, or run `gitops resume` after the cause is gone |
